package main

import (
	"encoding/json"
	"net/http"

	"fleetmanager/agent/agent/minerconfig"
)

type WalletInput struct {
	Primary     string `json:"primary"`
	Secondary   string `json:"secondary"`
	AccessToken string `json:"access_token"`
}

// FlightSheetRequest covers both a pure render (no side effect) and an
// apply (render + actually do something with the result): ConfigPath is
// used only for config_file miners, BinaryPath/LogPath only for cli_args
// miners.
type FlightSheetRequest struct {
	Miner   string      `json:"miner"`
	Algo    string      `json:"algo"`
	PoolURL string      `json:"pool_url"`
	Worker  string      `json:"worker"`
	Wallet  WalletInput `json:"wallet"`

	ConfigPath string `json:"config_path,omitempty"`
	BinaryPath string `json:"binary_path,omitempty"`
	LogPath    string `json:"log_path,omitempty"`
}

var registry *minerconfig.Registry

func initRegistry() error {
	r, err := minerconfig.NewRegistry()
	if err != nil {
		return err
	}
	registry = r
	return nil
}

func toRenderInput(req FlightSheetRequest) minerconfig.RenderInput {
	return minerconfig.RenderInput{
		Algo:    req.Algo,
		PoolURL: req.PoolURL,
		Worker:  req.Worker,
		Wallet: minerconfig.Wallet{
			Primary:     req.Wallet.Primary,
			Secondary:   req.Wallet.Secondary,
			AccessToken: req.Wallet.AccessToken,
		},
	}
}

func profilesHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(registry.All())
}

func renderHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req FlightSheetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	profile, ok := registry.Get(req.Miner)
	if !ok {
		http.Error(w, "unknown miner profile: "+req.Miner, http.StatusBadRequest)
		return
	}
	res, err := profile.Render(toRenderInput(req))
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(res)
}

func applyHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req FlightSheetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	profile, ok := registry.Get(req.Miner)
	if !ok {
		http.Error(w, "unknown miner profile: "+req.Miner, http.StatusBadRequest)
		return
	}
	res, err := profile.Render(toRenderInput(req))
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	switch res.Mode {
	case "config_file":
		if req.ConfigPath == "" {
			http.Error(w, "config_path is required for a config_file miner", http.StatusBadRequest)
			return
		}
		if err := patchJSONFile(req.ConfigPath, res.ConfigPatch); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "mode": "config_file", "patched": req.ConfigPath, "keys": res.ConfigPatch,
		})

	case "cli_args":
		if req.BinaryPath == "" {
			http.Error(w, "binary_path is required for a cli_args miner", http.StatusBadRequest)
			return
		}
		proc, err := startMinerProcess(req.Miner, req.BinaryPath, res.Args, req.LogPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "mode": "cli_args", "pid": proc.Pid, "args": res.Args, "log": req.LogPath,
		})
	}
}

func stopHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Miner string `json:"miner"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := stopMinerProcess(req.Miner); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Write([]byte(`{"ok":true}`))
}

func runningHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(listRunningMiners())
}
