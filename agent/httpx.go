package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
)

// maxBodyBytes caps every request body. Real requests are well under 8 KB; the
// largest legitimate field is a ~1 KB pool access token.
const maxBodyBytes = 64 << 10

// userError is a problem with what the caller asked for (as opposed to a fault
// in the agent), so handlers answer it with a 4xx and its text.
type userError struct {
	status int
	msg    string
}

func (e *userError) Error() string { return e.msg }

func badRequest(format string, a ...any) error {
	return &userError{http.StatusBadRequest, fmt.Sprintf(format, a...)}
}

// unprocessable is for input that is well-formed but cannot be acted on, for
// example a config file that is not valid JSON.
func unprocessable(format string, a ...any) error {
	return &userError{http.StatusUnprocessableEntity, fmt.Sprintf(format, a...)}
}

func conflict(format string, a ...any) error {
	return &userError{http.StatusConflict, fmt.Sprintf(format, a...)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeError answers err: its own status if it is a userError, else 500.
func writeError(w http.ResponseWriter, err error) {
	var ue *userError
	if errors.As(err, &ue) {
		writeErr(w, ue.status, ue.msg)
		return
	}
	writeErr(w, http.StatusInternalServerError, err.Error())
}

// decodeJSON reads a request body into dst and writes the error response
// itself when it cannot. It insists on Content-Type: application/json, which a
// web page on another origin cannot send without a CORS preflight that this
// server never approves. It caps the size, rejects unknown fields (so a
// removed field like binary_path fails loudly instead of being ignored), and
// rejects trailing data.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeErr(w, http.StatusUnsupportedMediaType, "send the body as Content-Type: application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body over %d bytes", maxBodyBytes))
			return false
		}
		writeErr(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		writeErr(w, http.StatusBadRequest, "invalid request body: unexpected data after the JSON value")
		return false
	}
	return true
}

// contentSecurityPolicy lets the page load only its own script and style and
// talk only to its own origin; no inline script, no framing, no form posts.
const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; " +
	"connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// secureHeaders is the outermost wrapper, so every response carries them.
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
