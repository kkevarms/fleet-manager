package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// bearerToken extracts the token from "Authorization: Bearer <token>".
func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(h[len(prefix):]), true
}

// requireAuth lets a request through only with the current agent token.
func (s *server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := bearerToken(r)
		if !ok || !s.tokens.valid(tok) {
			reason := "missing or wrong token"
			if err := s.tokens.problem(); err != nil {
				reason = "the token file cannot be used: " + err.Error()
			}
			s.authFailures.note(r, reason)
			w.Header().Set("WWW-Authenticate", `Bearer realm="fleet-agent"`)
			writeErr(w, http.StatusUnauthorized, "unauthorized: send the agent token as 'Authorization: Bearer <token>' (run `fleet-agent token` on the rig to see it)")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// failureLog writes at most one line per interval about rejected requests, so
// a scan of the port cannot flood the log.
type failureLog struct {
	mu       sync.Mutex
	interval time.Duration
	last     time.Time
	skipped  int
	now      func() time.Time
}

func newFailureLog() *failureLog {
	return &failureLog{interval: 10 * time.Second, now: time.Now}
}

func (f *failureLog) note(r *http.Request, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.now()
	if !f.last.IsZero() && t.Sub(f.last) < f.interval {
		f.skipped++
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// The method and path come from an unauthenticated client: quote them so
	// a crafted path cannot add lines to the log.
	what := fmt.Sprintf("%q %q", truncate(r.Method, 16), truncate(r.URL.Path, 200))
	if f.skipped > 0 {
		log.Printf("auth: rejected %s from %s: %s (and %d more since the last line)", what, host, reason, f.skipped)
	} else {
		log.Printf("auth: rejected %s from %s: %s", what, host, reason)
	}
	f.last, f.skipped = t, 0
}
