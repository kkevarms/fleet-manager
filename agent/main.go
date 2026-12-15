package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type GPU struct {
	Index        int     `json:"index"`
	Name         string  `json:"name"`
	TempC        float64 `json:"temp_c"`
	PowerW       float64 `json:"power_w"`
	PowerLimitW  float64 `json:"power_limit_w"`
	ClockMHz     int     `json:"clock_mhz"`
	MemClockMHz  int     `json:"mem_clock_mhz"`
	UtilPct      int     `json:"util_pct"`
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

func collectGPUs() ([]GPU, error) {
	out, err := exec.Command("nvidia-smi",
		"--query-gpu=index,name,temperature.gpu,power.draw,power.limit,clocks.sm,clocks.mem,utilization.gpu",
		"--format=csv,noheader,nounits").Output()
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

// setPowerLimit applies a power cap via nvidia-smi -pl, the one OC-adjacent
// control that works identically (and safely) on both Linux and Windows
// without NVAPI/ADLX. Clock-offset control is a separate, platform-specific
// path (NVAPI on Windows, nvidia-settings/ADLX elsewhere) not yet wired up.
func setPowerLimit(gpuIndex, watts int) error {
	cmd := exec.Command("nvidia-smi", "-i", strconv.Itoa(gpuIndex), "-pl", strconv.Itoa(watts))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("set power limit failed: %w (output: %s)", err, string(out))
	}
	return nil
}

func statusHandler(w http.ResponseWriter, r *http.Request) {
	gpus, err := collectGPUs()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	hostname, _ := os.Hostname()
	resp := Status{Hostname: hostname, GPUs: gpus}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func commandHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var cmd Command
	if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch cmd.Action {
	case "set_power_limit":
		if err := setPowerLimit(cmd.GPUIndex, cmd.Watts); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	default:
		http.Error(w, "unknown action: "+cmd.Action, http.StatusBadRequest)
	}
}

func main() {
	addr := ":9400"
	if v := os.Getenv("FLEET_AGENT_ADDR"); v != "" {
		addr = v
	}
	if err := initRegistry(); err != nil {
		log.Fatalf("loading miner profiles: %v", err)
	}

	webFS, err := fs.Sub(webUI, "web")
	if err != nil {
		log.Fatal(err)
	}
	http.Handle("/", http.FileServer(http.FS(webFS)))

	http.HandleFunc("/status", statusHandler)
	http.HandleFunc("/command", commandHandler)
	http.HandleFunc("/profiles", profilesHandler)
	http.HandleFunc("/flightsheet/render", renderHandler)
	http.HandleFunc("/flightsheet/apply", applyHandler)
	http.HandleFunc("/flightsheet/stop", stopHandler)
	http.HandleFunc("/flightsheet/running", runningHandler)

	log.Printf("fleet agent listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
