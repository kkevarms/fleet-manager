package main

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type GPU struct {
	Index       int     `json:"index"`
	Name        string  `json:"name"`
	TempC       float64 `json:"temp_c"`
	PowerW      float64 `json:"power_w"`
	PowerLimitW float64 `json:"power_limit_w"`
	ClockMHz    int     `json:"clock_mhz"`
	MemClockMHz int     `json:"mem_clock_mhz"`
	UtilPct     int     `json:"util_pct"`
}

type Status struct {
	Hostname string `json:"hostname"`
	GPUs     []GPU  `json:"gpus"`
}

type Command struct {
	Action   string `json:"action"`
	GPUIndex int    `json:"gpu_index"`
	Watts    int    `json:"watts"`
}

// smiTimeout bounds every nvidia-smi call. A wedged driver makes the tool hang
// forever; without a limit each poll would leave another stuck process behind.
const smiTimeout = 10 * time.Second

// smiMu runs nvidia-smi one call at a time (it does not like to be hit in
// parallel, and it keeps a hung one from multiplying).
var smiMu sync.Mutex

// runSMI runs nvidia-smi and returns its stdout. It is a variable so tests can
// stand in for the real tool. Arguments are always separate argv entries, never
// a shell string. On failure the error carries what nvidia-smi said (it
// reports some errors on stdout, some on stderr).
var runSMI = func(args ...string) ([]byte, error) {
	smiMu.Lock()
	defer smiMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), smiTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi", args...)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	if ctx.Err() != nil {
		smiTimedOutAt.Store(time.Now().UnixNano())
		return nil, fmt.Errorf("nvidia-smi did not answer within %s", smiTimeout)
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = strings.TrimSpace(stdout.String())
	}
	if msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return stdout.Bytes(), err
}

// smiTimedOutAt is when nvidia-smi last failed to answer in time (unix
// nanoseconds, 0 = never). While a driver is wedged every call costs the full
// timeout, so callers that can fail fast use smiRecentlyTimedOut.
var smiTimedOutAt atomic.Int64

func smiRecentlyTimedOut(within time.Duration) bool {
	at := smiTimedOutAt.Load()
	return at != 0 && time.Since(time.Unix(0, at)) < within
}

// gpuCacheTTL lets several browsers (or one slow poll after another) share one
// nvidia-smi call, and stops a broken driver being retried on every request.
var gpuCacheTTL = 1500 * time.Millisecond

var gpuCache struct {
	sync.Mutex
	at   time.Time
	gpus []GPU
	err  error
}

// collectGPUs returns the current GPU readings, at most gpuCacheTTL old.
func collectGPUs() ([]GPU, error) {
	gpuCache.Lock()
	defer gpuCache.Unlock()
	if !gpuCache.at.IsZero() && time.Since(gpuCache.at) < gpuCacheTTL {
		return gpuCache.gpus, gpuCache.err
	}
	gpus, err := queryGPUs()
	gpuCache.at, gpuCache.gpus, gpuCache.err = time.Now(), gpus, err
	return gpus, err
}

func queryGPUs() ([]GPU, error) {
	out, err := runSMI(
		"--query-gpu=index,name,temperature.gpu,power.draw,power.limit,clocks.sm,clocks.mem,utilization.gpu",
		"--format=csv,noheader,nounits")
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi query failed: %w", err)
	}

	var gpus []GPU
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) != 8 {
			continue
		}
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
		}
		idx, _ := strconv.Atoi(fields[0])
		temp, _ := strconv.ParseFloat(fields[2], 64)
		power, _ := strconv.ParseFloat(fields[3], 64)
		powerLimit, _ := strconv.ParseFloat(fields[4], 64)
		clock, _ := strconv.Atoi(fields[5])
		memClock, _ := strconv.Atoi(fields[6])
		util, _ := strconv.Atoi(fields[7])
		gpus = append(gpus, GPU{
			Index:       idx,
			Name:        fields[1],
			TempC:       temp,
			PowerW:      power,
			PowerLimitW: powerLimit,
			ClockMHz:    clock,
			MemClockMHz: memClock,
			UtilPct:     util,
		})
	}
	return gpus, nil
}

// powerLimitRange asks the driver what power cap this GPU accepts.
func powerLimitRange(gpuIndex int) (min, max int, err error) {
	out, err := runSMI("-i", strconv.Itoa(gpuIndex),
		"--query-gpu=power.min_limit,power.max_limit", "--format=csv,noheader,nounits")
	if err != nil {
		return 0, 0, badRequest("cannot read the power-limit range of GPU %d: %v", gpuIndex, err)
	}
	fields := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("unexpected nvidia-smi output for GPU %d power range: %q", gpuIndex, strings.TrimSpace(string(out)))
	}
	lo, err1 := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
	hi, err2 := strconv.ParseFloat(strings.TrimSpace(fields[1]), 64)
	if err1 != nil || err2 != nil || lo <= 0 || hi < lo {
		return 0, 0, badRequest("GPU %d does not report a usable power-limit range (%q)", gpuIndex, strings.TrimSpace(string(out)))
	}
	return int(math.Ceil(lo)), int(math.Floor(hi)), nil
}

// setPowerLimit applies a power cap via nvidia-smi -pl, the one OC-adjacent
// control that works identically (and safely) on both Linux and Windows
// without NVAPI/ADLX. Clock-offset control is a separate, platform-specific
// path (NVAPI on Windows, nvidia-settings/ADLX elsewhere) not yet wired up.
//
// The value is checked against the range the driver reports for that GPU
// first, so a typo or a hostile request cannot ask for 1 W or 100000 W.
func setPowerLimit(gpuIndex, watts int) error {
	if gpuIndex < 0 || gpuIndex > 63 {
		return badRequest("gpu_index %d is out of range", gpuIndex)
	}
	lo, hi, err := powerLimitRange(gpuIndex)
	if err != nil {
		return err
	}
	if watts < lo || watts > hi {
		return badRequest("power limit %d W is outside the %d-%d W range GPU %d accepts", watts, lo, hi, gpuIndex)
	}
	if _, err := runSMI("-i", strconv.Itoa(gpuIndex), "-pl", strconv.Itoa(watts)); err != nil {
		return fmt.Errorf("set power limit failed: %w", err)
	}
	// make the next status read show the new limit
	gpuCache.Lock()
	gpuCache.at = time.Time{}
	gpuCache.Unlock()
	return nil
}
