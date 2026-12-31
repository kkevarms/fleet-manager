// Package httpx holds the small HTTP helpers the agent and the hub share, so
// the request-hardening rules (JSON only, size cap, strict fields, security
// headers) live in one place.
package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
)

// DefaultMaxBody caps a request body unless a caller asks for another limit.
// Real agent and dashboard requests are well under 8 KB.
const DefaultMaxBody = 64 << 10

// Error is a problem with what the caller asked for (as opposed to a fault in
// the server), so handlers answer it with its status and text.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func New(status int, format string, a ...any) error {
	return &Error{status, fmt.Sprintf(format, a...)}
}

func BadRequest(format string, a ...any) error { return New(http.StatusBadRequest, format, a...) }
func Conflict(format string, a ...any) error   { return New(http.StatusConflict, format, a...) }
func Unprocessable(format string, a ...any) error {
	return New(http.StatusUnprocessableEntity, format, a...)
}

// WriteJSON answers with v as JSON. The body is built before anything is sent,
// so a value that cannot be encoded gives a clean 500 instead of a "200 OK"
// with an empty body.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		log.Printf("httpx: cannot encode a %d response: %v", status, err)
		status, body = http.StatusInternalServerError, []byte(`{"error":"the response could not be built; see the server log"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

func WriteErr(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]string{"error": msg})
}

// WriteError answers err: its own status if it is an *Error, else 500 with the
// error's text. Use it only where the caller may see that text; the hub uses
// its own variant that keeps internal detail in the log.
func WriteError(w http.ResponseWriter, err error) {
	var e *Error
	if errors.As(err, &e) {
		WriteErr(w, e.Status, e.Msg)
		return
	}
	WriteErr(w, http.StatusInternalServerError, err.Error())
}

// DecodeJSON reads a request body into dst and writes the error response
// itself when it cannot. It insists on Content-Type: application/json, which a
// web page on another origin cannot send without a CORS preflight that these
// servers never approve. It caps the size, rejects unknown fields (so a removed
// field fails loudly instead of being ignored), and rejects trailing data.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	return DecodeJSONLimit(w, r, dst, DefaultMaxBody)
}

func DecodeJSONLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		WriteErr(w, http.StatusUnsupportedMediaType, "send the body as Content-Type: application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body over %d bytes", limit))
			return false
		}
		WriteErr(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		WriteErr(w, http.StatusBadRequest, "invalid request body: unexpected data after the JSON value")
		return false
	}
	return true
}

// PageCSP lets a page load only its own script and style and talk only to its
// own origin; no inline script, no framing, no form posts.
const PageCSP = "default-src 'none'; script-src 'self'; style-src 'self'; " +
	"connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// SecureHeaders wraps next so every response carries the standard headers.
func SecureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Content-Security-Policy", PageCSP)
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
