package main

import (
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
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

// runSMI runs nvidia-smi and returns its stdout. It is a variable so tests can
// stand in for the real tool. Arguments are always separate argv entries, never
// a shell string.
var runSMI = func(args ...string) ([]byte, error) {
	out, err := exec.Command("nvidia-smi", args...).Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}

func collectGPUs() ([]GPU, error) {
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
	return nil
}
