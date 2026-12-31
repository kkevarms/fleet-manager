package httpx

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decode(t *testing.T, ct, body string) (int, bool) {
	t.Helper()
	var dst struct {
		A string `json:"a"`
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	if ct != "" {
		r.Header.Set("Content-Type", ct)
	}
	w := httptest.NewRecorder()
	ok := DecodeJSONLimit(w, r, &dst, 64)
	return w.Code, ok
}

func TestDecodeJSONRules(t *testing.T) {
	cases := []struct {
		name, ct, body string
		code           int
		ok             bool
	}{
		{"good", "application/json", `{"a":"x"}`, 200, true},
		{"charset ok", "application/json; charset=utf-8", `{"a":"x"}`, 200, true},
		{"no content type", "", `{"a":"x"}`, http.StatusUnsupportedMediaType, false},
		{"text/plain", "text/plain", `{"a":"x"}`, http.StatusUnsupportedMediaType, false},
		{"form", "application/x-www-form-urlencoded", `a=x`, http.StatusUnsupportedMediaType, false},
		{"unknown field", "application/json", `{"b":1}`, http.StatusBadRequest, false},
		{"trailing data", "application/json", `{"a":"x"}{"a":"y"}`, http.StatusBadRequest, false},
		{"not json", "application/json", `nope`, http.StatusBadRequest, false},
		{"empty", "application/json", ``, http.StatusBadRequest, false},
		{"too big", "application/json", `{"a":"` + strings.Repeat("x", 100) + `"}`, http.StatusRequestEntityTooLarge, false},
	}
	for _, c := range cases {
		code, ok := decode(t, c.ct, c.body)
		if ok != c.ok || (!ok && code != c.code) {
			t.Errorf("%s: got code %d ok=%v, want code %d ok=%v", c.name, code, ok, c.code, c.ok)
		}
	}
}

func TestSecureHeadersAreOnEveryResponse(t *testing.T) {
	h := SecureHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Cache-Control": "no-store", "Referrer-Policy": "no-referrer",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP = %q", csp)
	}
}

func TestWriteErrorKeepsStatusForTypedErrors(t *testing.T) {
	w := httptest.NewRecorder()
	WriteError(w, Conflict("busy %d", 3))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "busy 3") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	WriteError(w, BadRequest("x"))
	if w.Code != 400 {
		t.Errorf("%d", w.Code)
	}
}

// A value that cannot be encoded must not turn into "200 OK" with a cut-off or
// empty body that the page then fails to read.
func TestWriteJSONOfSomethingUnencodableIsAnHonest500(t *testing.T) {
	w := httptest.NewRecorder()
	WriteJSON(w, http.StatusOK, map[string]float64{"watts": math.Inf(1)})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
	var m map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil || m["error"] == "" {
		t.Errorf("body %q is not an error message: %v", w.Body.String(), err)
	}
	w = httptest.NewRecorder()
	WriteJSON(w, http.StatusCreated, map[string]int{"a": 1})
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"a":1`) {
		t.Errorf("a normal answer changed: %d %q", w.Code, w.Body.String())
	}
}
