package main

import (
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"sync"

	"github.com/kkevarms/fleet-manager/agent/minerconfig"
)

// server is the agent's HTTP API: everything except the static UI files sits
// behind the bearer token.
type server struct {
	layout       dataLayout
	registry     *minerconfig.Registry
	tokens       *tokenStore
	authFailures *failureLog
	static       http.Handler

	// plan is what the rig should be mining; resume starts it again after a
	// restart. minerMu is held while the plan or the running miners change
	// (an apply, a stop, a resume), so two of them cannot interleave: a
	// resume must not start a miner that a stop or a new plan just removed.
	plan    *planStore
	minerMu sync.Mutex
}

func newServer(layout dataLayout) (*server, error) {
	reg, err := minerconfig.NewRegistry()
	if err != nil {
		return nil, fmt.Errorf("loading miner profiles: %w", err)
	}
	webFS, err := fs.Sub(webUI, "web")
	if err != nil {
		return nil, err
	}
	s := &server{
		layout:       layout,
		registry:     reg,
		tokens:       newTokenStore(layout.TokenFile),
		authFailures: newFailureLog(),
		static:       http.FileServer(http.FS(webFS)),
		plan:         newPlanStore(layout.PlanFile),
	}
	// One folder per supported miner, so "where do I put it" is answered by
	// looking in the data directory.
	for _, p := range reg.All() {
		mp, err := layout.pathsFor(p)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(mp.Dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating %s: %w", mp.Dir, err)
		}
	}
	return s, nil
}

// publicAssets are the UI files: no secrets in them, and the page has to load
// before it can ask for the token. Everything else needs the token, including
// paths that do not exist, so a route added later is protected by default.
var publicAssets = map[string]bool{
	"/":           true,
	"/index.html": true,
	"/app.js":     true,
	"/style.css":  true,
}

func (s *server) handler() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /status", s.handleStatus)
	api.HandleFunc("POST /command", s.handleCommand)
	api.HandleFunc("GET /profiles", s.handleProfiles)
	api.HandleFunc("POST /flightsheet/render", s.handleRender)
	api.HandleFunc("POST /flightsheet/apply", s.handleApply)
	api.HandleFunc("POST /flightsheet/stop", s.handleStop)
	api.HandleFunc("GET /flightsheet/running", s.handleRunning)
	protected := s.requireAuth(api)

	return secureHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && publicAssets[r.URL.Path] {
			s.static.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	}))
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	gpus, err := collectGPUs()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	hostname, _ := os.Hostname()
	writeJSON(w, http.StatusOK, Status{Hostname: hostname, GPUs: gpus})
}

func (s *server) handleCommand(w http.ResponseWriter, r *http.Request) {
	var cmd Command
	if !decodeJSON(w, r, &cmd) {
		return
	}
	switch cmd.Action {
	case "set_power_limit":
		s.audit(r, "set_power_limit gpu=%d watts=%d", cmd.GPUIndex, cmd.Watts)
		if err := setPowerLimit(cmd.GPUIndex, cmd.Watts); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeError(w, badRequest("unknown action: %q", truncate(cmd.Action, 48)))
	}
}

// audit logs one line per change made to the rig and who asked. It never logs
// wallet addresses, tokens or request bodies.
func (s *server) audit(r *http.Request, format string, a ...any) {
	s.auditWho("from "+remoteHost(r), format, a...)
}

func (s *server) auditWho(who, format string, a ...any) {
	log.Printf("audit: %s: %s", who, fmt.Sprintf(format, a...))
}

func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
