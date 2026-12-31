package main

import (
	"strings"
	"testing"

	"github.com/kkevarms/fleet-manager/internal/buildinfo"
)

func TestInstallBaseDefaults(t *testing.T) {
	old := buildinfo.Version
	t.Cleanup(func() { buildinfo.Version = old })

	buildinfo.Version = "dev"
	got, err := installBase("")
	if err != nil || got != releasesURL+"/latest/download" {
		t.Fatalf("hand-made build: %q, %v", got, err)
	}
	buildinfo.Version = "v1.4.2"
	got, err = installBase("")
	if err != nil || got != releasesURL+"/download/v1.4.2" {
		t.Fatalf("release build must pin its own version so rigs match the hub: %q, %v", got, err)
	}
	// A version that is not a clean tag never reaches a command.
	buildinfo.Version = "v1.4.2'; reboot; '"
	got, _ = installBase("")
	if strings.ContainsAny(got, "' ;") {
		t.Fatalf("unsafe version leaked into the address: %q", got)
	}
}

func TestInstallBaseOverrideIsChecked(t *testing.T) {
	good := map[string]string{
		"https://mirror.example.com/fleet":           "https://mirror.example.com/fleet",
		"https://mirror.example.com:8443/a/b-c_d.e/": "https://mirror.example.com:8443/a/b-c_d.e",
		"https://192.168.1.5/fleet/v1.2.3":           "https://192.168.1.5/fleet/v1.2.3",
	}
	for in, want := range good {
		got, err := installBase(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	// Each of these would put something other than an address into a command
	// that people paste into a root shell.
	for _, bad := range []string{
		"http://mirror.example.com/fleet",
		"file:///etc/passwd",
		"https://mirror.example.com/a b",
		"https://mirror.example.com/a'b",
		"https://mirror.example.com/a;reboot",
		"https://mirror.example.com/$(id)",
		"https://mirror.example.com/`id`",
		"https://mirror.example.com/a|b",
		"https://mirror.example.com/a&b",
		"https://mirror.example.com/?x=1",
		"https://mirror.example.com/#x",
		"https://user:pw@mirror.example.com/x",
		"https://mirror.example.com/a\nb",
		"https://",
		"mirror.example.com/fleet",
		"https://mirror.example.com/" + strings.Repeat("a", 300),
	} {
		if got, err := installBase(bad); err == nil {
			t.Errorf("%q was accepted as %q", bad, got)
		}
	}
}

func TestJoinCommands(t *testing.T) {
	linux, windows, manual := joinCommands("https://example.com/r", "FM1.abc-DEF_123")
	for name, c := range map[string]string{"linux": linux, "windows": windows} {
		if !strings.Contains(c, "https://example.com/r/install.") {
			t.Errorf("%s command does not fetch the installer: %s", name, c)
		}
		if !strings.Contains(c, "FM1.abc-DEF_123") {
			t.Errorf("%s command lacks the join code: %s", name, c)
		}
	}
	if !strings.HasPrefix(linux, "curl --proto '=https' --tlsv1.2 -fsSL ") || !strings.Contains(linux, "| sudo sh -s -- agent --join FM1.") {
		t.Errorf("linux command: %s", linux)
	}
	if !strings.Contains(windows, "Tls12") || !strings.Contains(windows, "agent -Join FM1.") {
		t.Errorf("windows command: %s", windows)
	}
	if manual != "fleet-agent join FM1.abc-DEF_123" {
		t.Errorf("manual command: %s", manual)
	}
}

func TestJoinCodeResponseHasEveryCommand(t *testing.T) {
	e := newHubEnv(t)
	e.signIn()
	r := e.api("POST", "/api/enrollments", map[string]int{"uses": 2})
	if r.code != 200 {
		t.Fatalf("status %d: %s", r.code, r.errText())
	}
	got := r.json(t)
	code, _ := got["code"].(string)
	if !strings.HasPrefix(code, "FM1.") {
		t.Fatalf("no join code in %v", got)
	}
	for _, k := range []string{"command", "command_windows", "command_manual"} {
		c, _ := got[k].(string)
		if !strings.Contains(c, code) {
			t.Errorf("%s does not carry the join code: %q", k, c)
		}
	}
	if c, _ := got["command"].(string); !strings.Contains(c, "install.sh") {
		t.Errorf("the main command should be the installer one-liner: %q", c)
	}
}

func TestVersionAndURLCommands(t *testing.T) {
	var out strings.Builder
	if err := run([]string{"version"}, &out); err != nil || out.String() != "fleet-hub "+buildinfo.Version+"\n" {
		t.Fatalf("version: %q, %v", out.String(), err)
	}
	t.Setenv("FLEET_HUB_ADDR", "0.0.0.0:9500")
	t.Setenv("FLEET_HUB_ADVERTISE", "hub.lan")
	out.Reset()
	if err := run([]string{"url"}, &out); err != nil || out.String() != "https://hub.lan:9500\n" {
		t.Fatalf("url: %q, %v", out.String(), err)
	}
	t.Setenv("FLEET_HUB_ADVERTISE", "bad host/x")
	if err := run([]string{"url"}, &out); err == nil {
		t.Fatal("url accepted a bad advertise name")
	}
	if err := run([]string{"version", "extra"}, &out); err == nil {
		t.Fatal("version took an argument")
	}
}
