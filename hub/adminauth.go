package main

import (
	"net/http"
	"strconv"
	"time"

	"github.com/kkevarms/fleet-manager/internal/httpx"
)

// kdfSlots bounds how many password hashes run at once: each one is meant to
// be expensive, so a burst of sign-in attempts must not eat the machine.
var kdfSlots = make(chan struct{}, 2)

func withKDF(fn func()) bool {
	select {
	case kdfSlots <- struct{}{}:
		defer func() { <-kdfSlots }()
		fn()
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

func tooMany(w http.ResponseWriter, wait time.Duration) {
	secs := int(wait.Seconds()) + 1
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	httpx.WriteErr(w, http.StatusTooManyRequests, "too many attempts; try again in "+(time.Duration(secs)*time.Second).String())
}

func (h *hub) startSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    h.sessions.create(h.epoch()),
		Path:     "/",
		MaxAge:   int(sessionMax.Seconds()),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
}

func (h *hub) handleSession(w http.ResponseWriter, r *http.Request) {
	var setUp bool
	h.st.view(func(s *state) { setUp = s.Admin != nil })
	state := "setup"
	if setUp {
		state = "login"
		if c, err := r.Cookie(sessionCookie); err == nil && h.sessions.valid(c.Value, h.epoch()) {
			state = "ok"
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"state": state})
}

func (h *hub) handleSetup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	key := clientKey(r)
	if ok, wait := h.guard.allow(key); !ok {
		tooMany(w, wait)
		return
	}
	if err := checkPassword(req.Password); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var cred *adminCred
	var kdfErr error
	if !withKDF(func() { cred, kdfErr = newAdminCred(req.Password) }) {
		tooMany(w, 5*time.Second)
		return
	}
	if kdfErr != nil {
		httpx.WriteError(w, kdfErr)
		return
	}
	err := h.st.update(func(s *state) error {
		if s.Admin != nil {
			return httpx.Conflict("this hub is already set up; sign in instead")
		}
		if s.SetupCodeHash == "" || !hashEqual(s.SetupCodeHash, setupCodeHash(req.Code)) {
			return httpx.New(http.StatusForbidden, "that setup code is not right")
		}
		s.Admin = cred
		s.SetupCodeHash = ""
		return nil
	})
	if err != nil {
		if e, ok := err.(*httpx.Error); ok && e.Status == http.StatusForbidden {
			h.guard.failed(key)
			h.authLog.printf("auth: wrong setup code from %s", key)
		}
		httpx.WriteError(w, err)
		return
	}
	h.guard.succeeded(key)
	h.audit(r, "admin password set; hub is set up")
	h.startSession(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *hub) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	key := clientKey(r)
	if ok, wait := h.guard.allow(key); !ok {
		tooMany(w, wait)
		return
	}
	var cred *adminCred
	h.st.view(func(s *state) {
		if s.Admin != nil {
			c := *s.Admin
			cred = &c
		}
	})
	if cred == nil {
		httpx.WriteErr(w, http.StatusConflict, "this hub is not set up yet")
		return
	}
	if len(req.Password) > maxPasswordLen {
		h.guard.failed(key)
		httpx.WriteErr(w, http.StatusUnauthorized, "wrong password")
		return
	}
	var good bool
	if !withKDF(func() { good = cred.verify(req.Password) }) {
		tooMany(w, 5*time.Second)
		return
	}
	if !good {
		h.guard.failed(key)
		h.authLog.printf("auth: wrong password from %s", key)
		httpx.WriteErr(w, http.StatusUnauthorized, "wrong password")
		return
	}
	h.guard.succeeded(key)
	h.audit(r, "signed in")
	h.startSession(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *hub) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		h.sessions.destroy(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
