package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// fakeSMI stands in for nvidia-smi: it answers the power-range query for GPU 0
// and 1 and records every other call, so nothing here touches a real GPU.
func fakeSMI(t *testing.T) *[][]string {
	t.Helper()
	var calls [][]string
	orig := runSMI
	t.Cleanup(func() { runSMI = orig })
	runSMI = func(args ...string) ([]byte, error) {
		for _, a := range args {
			if strings.HasPrefix(a, "--query-gpu=power.min_limit") {
				if args[1] == "0" || args[1] == "1" {
					return []byte("100.00, 450.50\n"), nil
				}
				return nil, errors.New("exit status 6: No devices were found")
			}
		}
		calls = append(calls, args)
		return nil, nil
	}
	return &calls
}

func TestPowerLimitIsCheckedAgainstTheDriversRange(t *testing.T) {
	e := newTestEnv(t)
	calls := fakeSMI(t)
	cmd := func(gpu, watts int) (int, string) {
		code, body := e.authed("POST", "/command", map[string]any{"action": "set_power_limit", "gpu_index": gpu, "watts": watts})
		return code, string(body)
	}

	for _, c := range []struct{ gpu, watts int }{
		{0, 99},   // under the minimum
		{0, 451},  // over the (floored) maximum
		{0, 0},    // zero
		{0, -300}, // negative
		{0, 100000},
		{-1, 200}, // bad index
		{9, 200},  // no such GPU
		{64, 200},
	} {
		if code, body := cmd(c.gpu, c.watts); code != http.StatusBadRequest {
			t.Errorf("gpu %d, %d W: %d %s, want 400", c.gpu, c.watts, code, body)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("nvidia-smi was asked to change a limit for a bad request: %v", *calls)
	}

	if code, body := cmd(1, 300); code != http.StatusOK {
		t.Fatalf("valid limit: %d %s", code, body)
	}
	if len(*calls) != 1 || strings.Join((*calls)[0], " ") != "-i 1 -pl 300" {
		t.Errorf("nvidia-smi calls = %v, want one call: -i 1 -pl 300", *calls)
	}
	// range edges are allowed
	if code, body := cmd(0, 100); code != http.StatusOK {
		t.Errorf("min edge: %d %s", code, body)
	}
	if code, body := cmd(0, 450); code != http.StatusOK {
		t.Errorf("max edge: %d %s", code, body)
	}
}

func TestUnknownCommandActionIsRejected(t *testing.T) {
	e := newTestEnv(t)
	fakeSMI(t)
	for _, action := range []string{"", "reboot", "shell", "set_power_limit;id"} {
		if code, body := e.authed("POST", "/command", map[string]any{"action": action}); code != http.StatusBadRequest {
			t.Errorf("action %q: %d %s, want 400", action, code, body)
		}
	}
}
