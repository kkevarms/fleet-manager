package main

import (
	"github.com/kkevarms/fleet-manager/internal/httpx"
)

// Thin local names for the shared helpers, so handler code reads the same as
// before the helpers moved to internal/httpx.

func badRequest(format string, a ...any) error    { return httpx.BadRequest(format, a...) }
func conflict(format string, a ...any) error      { return httpx.Conflict(format, a...) }
func unprocessable(format string, a ...any) error { return httpx.Unprocessable(format, a...) }

var (
	writeJSON     = httpx.WriteJSON
	writeErr      = httpx.WriteErr
	writeError    = httpx.WriteError
	decodeJSON    = httpx.DecodeJSON
	secureHeaders = httpx.SecureHeaders
)

// maxBodyBytes is the cap the shared decoder applies to every agent request.
const maxBodyBytes = httpx.DefaultMaxBody
