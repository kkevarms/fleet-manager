package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kkevarms/fleet-manager/agent/minerconfig"
	"github.com/kkevarms/fleet-manager/internal/fsperm"
	"github.com/kkevarms/fleet-manager/internal/httpx"
)

type WalletInput struct {
	Primary     string `json:"primary"`
	Secondary   string `json:"secondary"`
	AccessToken string `json:"access_token"`
}

// FlightSheetRequest covers both a pure render (no side effect) and an apply
// (render + actually do something with the result). It deliberately carries no
// file paths: which binary runs, which config is patched and where the log goes
// are fixed by the miner's profile and the agent's data directory.
type FlightSheetRequest struct {
	Miner   string      `json:"miner"`
	Algo    string      `json:"algo"`
	PoolURL string      `json:"pool_url"`
	Worker  string      `json:"worker"`
	Wallet  WalletInput `json:"wallet"`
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

// pathsFor resolves the only files a profile may touch. Profile ids and file
// names are validated when the profile is loaded; the check here is a second
// lock on the same door.
func (l dataLayout) pathsFor(p minerconfig.MinerProfile) (minerPaths, error) {
	dir := filepath.Join(l.MinersDir, p.ID)
	mp := minerPaths{Dir: dir, Log: filepath.Join(l.LogsDir, p.ID+".log")}
	if p.Binary != "" {
		name := p.Binary
		if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
			name += ".exe"
		}
		mp.Binary = filepath.Join(dir, name)
	}
	if p.ConfigFile != "" {
		mp.Config = filepath.Join(dir, p.ConfigFile)
	}
	if filepath.Dir(dir) != l.MinersDir {
		return minerPaths{}, fmt.Errorf("profile %s resolves outside the miners directory", p.ID)
	}
	for _, f := range []string{mp.Binary, mp.Config} {
		if f != "" && filepath.Dir(f) != dir {
			return minerPaths{}, fmt.Errorf("profile %s resolves outside its install directory", p.ID)
		}
	}
	if filepath.Dir(mp.Log) != l.LogsDir {
		return minerPaths{}, fmt.Errorf("profile %s resolves outside the log directory", p.ID)
	}
	return mp, nil
}

// profileView is a profile plus where the agent expects its files and whether
// they are there, so the UI can tell a user exactly where to put a miner.
type profileView struct {
	minerconfig.MinerProfile
	InstallDir string `json:"install_dir"`
	Target     string `json:"target"`
	Installed  bool   `json:"installed"`
}

func (s *server) handleProfiles(w http.ResponseWriter, r *http.Request) {
	profiles := s.registry.All()
	out := make([]profileView, 0, len(profiles))
	for _, p := range profiles {
		mp, err := s.layout.pathsFor(p)
		if err != nil {
			continue
		}
		target := mp.Binary
		if target == "" {
			target = mp.Config
		}
		_, statErr := os.Stat(target)
		out = append(out, profileView{MinerProfile: p, InstallDir: mp.Dir, Target: target, Installed: statErr == nil})
	}
	writeJSON(w, http.StatusOK, out)
}

// renderSheet validates a request and renders it with its profile.
func (s *server) renderSheet(req FlightSheetRequest) (minerconfig.MinerProfile, minerconfig.Result, error) {
	profile, ok := s.registry.Get(req.Miner)
	if !ok {
		return profile, minerconfig.Result{}, badRequest("unknown miner profile: %q", truncate(req.Miner, 48))
	}
	in := toRenderInput(req)
	if err := in.Validate(); err != nil {
		return profile, minerconfig.Result{}, badRequest("%v", err)
	}
	res, err := profile.Render(in)
	if err != nil {
		return profile, minerconfig.Result{}, httpx.Unprocessable("%s", err.Error())
	}
	return profile, res, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// redacted returns res with the pool access token masked, so a secret the
// caller typed is not echoed back onto a screen or into a log.
func redacted(res minerconfig.Result, secret string) minerconfig.Result {
	if secret == "" {
		return res
	}
	mask := func(v string) string { return strings.ReplaceAll(v, secret, "••••••") }
	out := res
	if res.ConfigPatch != nil {
		out.ConfigPatch = make(map[string]string, len(res.ConfigPatch))
		for k, v := range res.ConfigPatch {
			out.ConfigPatch[k] = mask(v)
		}
	}
	if res.Args != nil {
		out.Args = make([]string, len(res.Args))
		for i, a := range res.Args {
			out.Args[i] = mask(a)
		}
	}
	return out
}

func (s *server) handleRender(w http.ResponseWriter, r *http.Request) {
	var req FlightSheetRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	_, res, err := s.renderSheet(req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, redacted(res, req.Wallet.AccessToken))
}

func (s *server) handleApply(w http.ResponseWriter, r *http.Request) {
	var req FlightSheetRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	profile, res, err := s.renderSheet(req)
	if err != nil {
		writeError(w, err)
		return
	}
	paths, err := s.layout.pathsFor(profile)
	if err != nil {
		writeError(w, err)
		return
	}
	safe := redacted(res, req.Wallet.AccessToken)

	switch res.Mode {
	case "config_file":
		if _, err := os.Stat(paths.Config); err != nil {
			writeError(w, conflict("%s has no config yet: put its %s at %s, then apply again", profile.DisplayName, profile.ConfigFile, paths.Config))
			return
		}
		s.audit(r, "apply miner=%s mode=config_file file=%s", profile.ID, paths.Config)
		if err := patchJSONFile(paths.Config, res.ConfigPatch); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "mode": "config_file", "patched": paths.Config, "keys": safe.ConfigPatch,
		})

	case "cli_args":
		if err := fsperm.CheckRunnable(paths.Binary); err != nil {
			if os.IsNotExist(err) {
				writeError(w, conflict("%s is not installed: put %s at %s, then apply again", profile.DisplayName, filepath.Base(paths.Binary), paths.Binary))
				return
			}
			writeError(w, conflict("cannot run %s: %v", profile.DisplayName, err))
			return
		}
		s.audit(r, "apply miner=%s mode=cli_args binary=%s", profile.ID, paths.Binary)
		proc, err := startMinerProcess(profile.ID, paths.Binary, res.Args, paths.Log)
		if err != nil {
			var ue *httpx.Error
			if !errors.As(err, &ue) {
				err = conflict("cannot start %s: %v", profile.DisplayName, err)
			}
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "mode": "cli_args", "pid": proc.Pid, "args": safe.Args, "log": paths.Log,
		})

	default:
		writeErr(w, http.StatusInternalServerError, "profile produced an unknown mode: "+res.Mode)
	}
}

func (s *server) handleStop(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Miner string `json:"miner"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if _, ok := s.registry.Get(req.Miner); !ok {
		writeError(w, badRequest("unknown miner profile: %q", truncate(req.Miner, 48)))
		return
	}
	s.audit(r, "stop miner=%s", req.Miner)
	if err := stopMinerProcess(req.Miner); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleRunning(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, listRunningMiners())
}
