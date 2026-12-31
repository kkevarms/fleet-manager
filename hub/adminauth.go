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
	case <-time.After(3 * time.Second):
		return false
	}
}

func tooMany(w http.ResponseWriter, wait time.Duration) {
	secs := int(wait.Seconds()) + 1
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	httpx.WriteErr(w, http.StatusTooManyRequests, "too many attempts; try again in "+(time.Duration(secs)*time.Second).String())
}

// startSession signs the browser in. epoch is the credential the sign-in was
// checked against: a password changed in the meantime leaves the new session
// invalid instead of inheriting the new password's standing.
func (h *hub) startSession(w http.ResponseWriter, epoch string) {
	http.SetCookie(w, &http.Cookie{
		Name:  sessionCookie,
		Value: h.sessions.create(epoch),
		Path:  "/",
		// no Max-Age: a session cookie, gone when the browser closes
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
		if c, err := r.Cookie(sessionCookie); err == nil && h.sessions.valid(c.Value, h.epoch(), false) {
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
	if err := checkPassword(req.Password); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Every try counts from here on, including one that arrives after the hub
	// is set up, so nobody can use this route to keep the machine busy.
	key := clientKey(r)
	if ok, wait := h.guard.attempt(key); !ok {
		tooMany(w, wait)
		return
	}
	var setupCode *adminCred
	var already bool
	h.st.view(func(s *state) {
		already = s.Admin != nil
		if s.SetupCode != nil {
			c := *s.SetupCode
			setupCode = &c
		}
	})
	if already {
		httpx.WriteErr(w, http.StatusConflict, "this hub is already set up; sign in instead")
		return
	}
	var codeOK bool
	if setupCode != nil && len(req.Code) <= 64 {
		if !withKDF(func() { codeOK = setupCode.verifySetupCode(req.Code) }) {
			tooMany(w, 3*time.Second)
			return
		}
	}
	if !codeOK {
		h.authLog.printf("auth: wrong setup code from %s", peerAddr(r))
		httpx.WriteErr(w, http.StatusForbidden, "that setup code is not right")
		return
	}
	var cred *adminCred
	var kdfErr error
	if !withKDF(func() { cred, kdfErr = newAdminCred(req.Password) }) {
		tooMany(w, 3*time.Second)
		return
	}
	if kdfErr != nil {
		writeHubError(w, kdfErr)
		return
	}
	err := h.st.update(func(s *state) error {
		if s.Admin != nil {
			return httpx.Conflict("this hub is already set up; sign in instead")
		}
		if s.SetupCode == nil || s.SetupCode.Hash != setupCode.Hash { // the code was replaced while we worked
			return httpx.New(http.StatusForbidden, "that setup code is not right")
		}
		s.Admin = cred
		s.SetupCode = nil
		return nil
	})
	if err != nil {
		writeHubError(w, err)
		return
	}
	h.guard.forgive(key)
	h.audit(r, "admin password set; hub is set up")
	h.startSession(w, hashHex(cred.Hash))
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
	if ok, wait := h.guard.attempt(key); !ok {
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
		httpx.WriteErr(w, http.StatusUnauthorized, "wrong password")
		return
	}
	var good bool
	if !withKDF(func() { good = cred.verify(req.Password) }) {
		tooMany(w, 3*time.Second)
		return
	}
	if !good {
		h.authLog.printf("auth: wrong password from %s", peerAddr(r))
		httpx.WriteErr(w, http.StatusUnauthorized, "wrong password")
		return
	}
	epoch := hashHex(cred.Hash)
	if h.epoch() != epoch { // the password was changed while we were checking
		httpx.WriteErr(w, http.StatusUnauthorized, "the password changed; try again")
		return
	}
	h.guard.forgive(key)
	h.audit(r, "signed in")
	h.startSession(w, epoch)
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleActivity does nothing but count as the owner being there: the page
// calls it when someone clicks or types, because its background polling does
// not keep a session from going idle.
func (h *hub) handleActivity(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *hub) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		h.sessions.destroy(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
