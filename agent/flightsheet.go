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
	s.minerMu.Lock()
	out, err := s.applySheet(req, "from "+remoteHost(r))
	s.minerMu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// preparedSheet is a flight sheet that has been rendered and checked against
// what is on this rig, but not yet put into effect.
type preparedSheet struct {
	profile minerconfig.MinerProfile
	res     minerconfig.Result
	paths   minerPaths
	safe    minerconfig.Result // res with secrets masked, safe to show
}

// prepareSheet validates a flight sheet and checks that the rig can carry it
// out (the miner is installed, or its config exists), so a caller can stop what
// is running only when the replacement is ready to start.
func (s *server) prepareSheet(req FlightSheetRequest) (*preparedSheet, error) {
	profile, res, err := s.renderSheet(req)
	if err != nil {
		return nil, err
	}
	paths, err := s.layout.pathsFor(profile)
	if err != nil {
		return nil, err
	}
	ps := &preparedSheet{profile: profile, res: res, paths: paths, safe: redacted(res, req.Wallet.AccessToken)}
	switch res.Mode {
	case "config_file":
		if _, err := os.Stat(paths.Config); err != nil {
			return nil, conflict("%s has no config yet: put its %s at %s, then apply again", profile.DisplayName, profile.ConfigFile, paths.Config)
		}
	case "cli_args":
		if err := fsperm.CheckRunnable(paths.Binary); err != nil {
			if os.IsNotExist(err) {
				return nil, conflict("%s is not installed: put %s at %s, then apply again", profile.DisplayName, filepath.Base(paths.Binary), paths.Binary)
			}
			return nil, conflict("cannot run %s: %v", profile.DisplayName, err)
		}
	default:
		return nil, fmt.Errorf("profile produced an unknown mode: %s", res.Mode)
	}
	return ps, nil
}

// run puts a prepared sheet into effect. who says where the request came from,
// for the audit line.
func (s *server) runSheet(ps *preparedSheet, who string) (map[string]any, error) {
	switch ps.res.Mode {
	case "config_file":
		s.auditWho(who, "apply miner=%s mode=config_file file=%s", ps.profile.ID, ps.paths.Config)
		if err := patchJSONFile(ps.paths.Config, ps.res.ConfigPatch); err != nil {
			return nil, err
		}
		return map[string]any{
			"ok": true, "mode": "config_file", "patched": ps.paths.Config, "keys": ps.safe.ConfigPatch,
		}, nil
	default: // cli_args; prepareSheet allows nothing else
		s.auditWho(who, "apply miner=%s mode=cli_args binary=%s", ps.profile.ID, ps.paths.Binary)
		proc, err := startMinerProcess(ps.profile.ID, ps.paths.Binary, ps.res.Args, ps.paths.Log)
		if err != nil {
			var ue *httpx.Error
			if !errors.As(err, &ue) {
				err = conflict("cannot start %s: %v", ps.profile.DisplayName, err)
			}
			return nil, err
		}
		return map[string]any{
			"ok": true, "mode": "cli_args", "pid": proc.Pid, "args": ps.safe.Args, "log": ps.paths.Log,
		}, nil
	}
}

// applySheet validates and applies a flight sheet, and for a miner the agent
// starts, writes it down so the miner is started again after a restart. The
// caller holds minerMu.
func (s *server) applySheet(req FlightSheetRequest, who string) (map[string]any, error) {
	ps, err := s.prepareSheet(req)
	if err != nil {
		return nil, err
	}
	out, err := s.runSheet(ps, who)
	if err != nil {
		return nil, err
	}
	if ps.res.Mode == "cli_args" {
		if note := s.rememberPlan(req); note != "" {
			out["resume_warning"] = note
		}
	}
	return out, nil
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
	s.minerMu.Lock()
	defer s.minerMu.Unlock()
	stopErr := stopMinerProcess(req.Miner)
	// A stop is a decision that the miner should not come back, also when it was
	// not running (it died, or has not been started again yet) or could not be
	// killed from here. The kill goes first so a slow disk cannot delay it.
	removed, note := s.forgetPlan(req.Miner)
	out := map[string]any{"ok": true}
	if note != "" {
		out["resume_warning"] = note
	}
	switch {
	case stopErr == nil:
	case removed && isConflict(stopErr):
		// Nothing to kill, but the plan was cancelled: that is what was asked.
		out["note"] = req.Miner + " was not running; it will not be started again after a restart"
	default:
		writeError(w, stopErr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func isConflict(err error) bool {
	var he *httpx.Error
	return errors.As(err, &he) && he.Status == http.StatusConflict
}

// handleRunning lists the miners this agent started, and the ones in the saved
// plan that are not running (waiting to start again, or crashed and not yet
// retried), so the dashboard offers a Stop button, which cancels them.
func (s *server) handleRunning(w http.ResponseWriter, r *http.Request) {
	out := listRunningMiners()
	if planned, err := s.plan.Planned(); err == nil {
		have := map[string]bool{}
		for _, m := range out {
			have[m.Miner] = true
		}
		for _, name := range planned {
			if !have[name] {
				out = append(out, runningMiner{Miner: name, Planned: true})
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}
