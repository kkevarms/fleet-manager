package main

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kkevarms/fleet-manager/agent/minerconfig"
	"github.com/kkevarms/fleet-manager/internal/httpx"
	"github.com/kkevarms/fleet-manager/internal/proto"
)

//go:embed web/index.html web/app.js web/style.css
var webUI embed.FS

// pollSeconds is how often agents check in. Commands reach a rig within about
// this long; a rig counts as offline after three missed check-ins.
const pollSeconds = 5

const (
	maxPendingRigs = 25
	maxRigs        = 100
	maxCommands    = 50 // remembered per rig
)

// hub ties the pieces together: the on-disk state, what is only in memory
// (latest telemetry, the command queue), sign-ins, and the HTTP handlers.
type hub struct {
	st          *store
	registry    *minerconfig.Registry
	sessions    *sessionStore
	guard       *throttle // setup and sign-in guesses
	joinGuard   *throttle // join-code guesses
	advertise   string    // https://host:port that rigs and the join code use
	installBase string    // where the rig installers are downloaded from (https://, no trailing slash)
	fingerprint string
	static      http.Handler
	now         func() time.Time
	minSyncGap  time.Duration // closest two check-ins from one rig may be
	authLog     *rateLimitedLog

	mu sync.Mutex // guards rt
	rt map[string]*rigRuntime
}

type cmdRecord struct {
	Cmd     proto.Command
	Title   string // short human description for the dashboard
	State   string // queued | sent | ok | failed
	Detail  string
	Created time.Time
	Sent    time.Time
	Done    time.Time
	plan    *planSummary // applied to the rig's record when the command succeeds
}

type rigRuntime struct {
	lastSeen time.Time
	lastCall time.Time // wall clock of the last check-in, for the rate limit
	status   proto.Status
	cmds     []*cmdRecord
}

func newHub(st *store, advertise, fingerprint string) (*hub, error) {
	reg, err := minerconfig.NewRegistry()
	if err != nil {
		return nil, err
	}
	webFS, err := fs.Sub(webUI, "web")
	if err != nil {
		return nil, err
	}
	return &hub{
		st:          st,
		registry:    reg,
		sessions:    newSessionStore(),
		guard:       newThrottle(),
		joinGuard:   newThrottle(),
		advertise:   advertise,
		installBase: defaultInstallBase(),
		fingerprint: fingerprint,
		static:      http.FileServer(http.FS(webFS)),
		now:         time.Now,
		minSyncGap:  500 * time.Millisecond,
		authLog:     newRateLimitedLog(),
		rt:          map[string]*rigRuntime{},
	}, nil
}

// runtimeFor returns (creating) the in-memory record for a rig. h.mu held.
func (h *hub) runtimeFor(id string) *rigRuntime {
	r := h.rt[id]
	if r == nil {
		r = &rigRuntime{}
		h.rt[id] = r
	}
	return r
}

func (h *hub) audit(r *http.Request, format string, a ...any) {
	log.Printf("audit: %s: %s", peerAddr(r), fmt.Sprintf(format, a...))
}

// rateLimitedLog writes at most one line per interval for rejected requests.
type rateLimitedLog struct {
	mu      sync.Mutex
	last    time.Time
	skipped int
	now     func() time.Time
}

func newRateLimitedLog() *rateLimitedLog { return &rateLimitedLog{now: time.Now} }

func (l *rateLimitedLog) printf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	if !l.last.IsZero() && t.Sub(l.last) < 10*time.Second {
		l.skipped++
		return
	}
	msg := fmt.Sprintf(format, a...)
	if l.skipped > 0 {
		msg += fmt.Sprintf(" (and %d more since the last line)", l.skipped)
	}
	log.Print(msg)
	l.last, l.skipped = t, 0
}

func quote(s string) string { return fmt.Sprintf("%q", truncate(s, 200)) }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ---- routing -----------------------------------------------------------------

// Routes that carry their own authentication (a session cookie is not
// required): the page itself, sign-in, and the two calls rigs make.
var publicRoutes = map[string]bool{
	"GET /api/session":         true,
	"POST /api/setup":          true,
	"POST /api/login":          true,
	"POST " + proto.EnrollPath: true,
	"POST " + proto.SyncPath:   true,
}

var publicAssets = map[string]bool{
	"/":           true,
	"/index.html": true,
	"/app.js":     true,
	"/style.css":  true,
}

func (h *hub) handler() http.Handler {
	public := http.NewServeMux()
	public.HandleFunc("GET /api/session", h.handleSession)
	public.HandleFunc("POST /api/setup", h.handleSetup)
	public.HandleFunc("POST /api/login", h.handleLogin)
	public.HandleFunc("POST "+proto.EnrollPath, h.handleEnroll)
	public.HandleFunc("POST "+proto.SyncPath, h.handleSync)

	admin := http.NewServeMux()
	admin.HandleFunc("POST /api/logout", h.handleLogout)
	admin.HandleFunc("POST /api/activity", h.handleActivity)
	admin.HandleFunc("GET /api/state", h.handleState)
	admin.HandleFunc("GET /api/profiles", h.handleProfiles)
	admin.HandleFunc("POST /api/enrollments", h.handleNewEnrollment)
	admin.HandleFunc("POST /api/enrollments/{id}/revoke", h.handleRevokeEnrollment)
	admin.HandleFunc("POST /api/rigs/{id}/accept", h.handleAccept)
	admin.HandleFunc("POST /api/rigs/{id}/rename", h.handleRename)
	admin.HandleFunc("POST /api/rigs/{id}/remove", h.handleRemove)
	admin.HandleFunc("POST /api/rigs/{id}/plan", h.handlePlan)
	admin.HandleFunc("POST /api/rigs/{id}/stop", h.handleStop)
	admin.HandleFunc("POST /api/rigs/{id}/power", h.handlePower)
	protected := h.requireSession(admin)

	return httpx.SecureHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && publicAssets[r.URL.Path]:
			h.static.ServeHTTP(w, r)
		case publicRoutes[r.Method+" "+r.URL.Path]:
			if strings.HasPrefix(r.URL.Path, "/api/") && r.Method != http.MethodGet && !sameOrigin(r) {
				httpx.WriteErr(w, http.StatusForbidden, "this request did not come from the dashboard page")
				return
			}
			public.ServeHTTP(w, r)
		default:
			protected.ServeHTTP(w, r)
		}
	}))
}

// sameOrigin rejects a state-changing browser request that another website
// started. The session cookie is SameSite=Strict and the body must be JSON, so
// this is a third lock on the same door.
func sameOrigin(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	return true
}

const sessionCookie = "fm_session"

// maxAdminBody is the most a dashboard request may carry (a plan is a few hundred bytes).
const maxAdminBody = httpx.DefaultMaxBody

func (h *hub) epoch() string {
	var e string
	h.st.view(func(s *state) {
		if s.Admin != nil {
			e = hashHex(s.Admin.Hash)
		}
	})
	return e
}

func (h *hub) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := r.Method != http.MethodGet && r.Method != http.MethodHead
		c, err := r.Cookie(sessionCookie)
		// Something the owner did (not the page polling) keeps the session from going idle.
		if err != nil || !h.sessions.valid(c.Value, h.epoch(), write) {
			h.authLog.printf("auth: rejected %s %s from %s: no valid session", quote(r.Method), quote(r.URL.Path), peerAddr(r))
			httpx.WriteErr(w, http.StatusUnauthorized, "sign in required")
			return
		}
		if write {
			if !sameOrigin(r) {
				httpx.WriteErr(w, http.StatusForbidden, "this request did not come from the dashboard page")
				return
			}
			// Always JSON, even when there is nothing to say: a web page on
			// another site cannot send that without a CORS preflight.
			if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
				httpx.WriteErr(w, http.StatusUnsupportedMediaType, "send the request as Content-Type: application/json")
				return
			}
			// Take the whole body before the handler runs, and check the
			// session once more afterwards. A request whose body trickles in
			// for 30 seconds must not get past a password reset (or a sign-out)
			// that happened while it was on the way.
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAdminBody))
			if err != nil {
				httpx.WriteErr(w, http.StatusRequestEntityTooLarge, "the request body is too large or did not arrive")
				return
			}
			if !h.sessions.valid(c.Value, h.epoch(), false) {
				httpx.WriteErr(w, http.StatusUnauthorized, "sign in required")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next.ServeHTTP(w, r)
	})
}

// advertiseURL builds the https://host:port rigs should use, from the listen
// address and an optional operator-chosen name (FLEET_HUB_ADVERTISE: a host, a
// host:port, or a URL).
func advertiseURL(listen, override string) (string, error) {
	listenHost, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	host := strings.TrimSpace(override)
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	host = strings.TrimSuffix(host, "/")
	switch {
	case host == "":
		// listening on one specific address: that is the address to use
		if ip := net.ParseIP(listenHost); listenHost != "" && (ip == nil || !ip.IsUnspecified()) {
			host = listenHost
		} else if host, err = guessLANAddress(); err != nil {
			return "", err
		}
	default:
		if h, p, splitErr := net.SplitHostPort(host); splitErr == nil {
			host, port = h, p
		}
	}
	host = strings.Trim(host, "[]")
	if host == "" || strings.ContainsAny(host, " \t/\\?#@") {
		return "", fmt.Errorf("FLEET_HUB_ADVERTISE %q is not a host name or address", override)
	}
	return "https://" + net.JoinHostPort(host, port), nil
}

// guessLANAddress picks this machine's private IPv4 address, the one rigs on
// the same network can reach.
func guessLANAddress() (string, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	var fallback string
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.To4() == nil || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() {
			continue
		}
		if ipn.IP.IsPrivate() {
			return ipn.IP.String(), nil
		}
		if fallback == "" {
			fallback = ipn.IP.String()
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("could not find this machine's network address; set FLEET_HUB_ADVERTISE to the address rigs should use")
}

// parseMinerNameForLog keeps unknown values from reaching the log raw.
func logSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, truncate(s, 100))
}

var _ = minerconfig.NewRegistry

// writeHubError answers err. A deliberate error (*httpx.Error) is shown as it
// is; anything else is an internal failure whose detail (a file path, say) goes
// to the log, not to whoever asked.
func writeHubError(w http.ResponseWriter, err error) {
	var he *httpx.Error
	if errors.As(err, &he) {
		httpx.WriteError(w, err)
		return
	}
	log.Printf("hub: internal error: %v", err)
	httpx.WriteErr(w, http.StatusInternalServerError, "the hub hit an internal problem; see its log")
}
