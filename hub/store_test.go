package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kkevarms/fleet-manager/internal/proto"
)

func TestAdminPassword(t *testing.T) {
	c, err := newAdminCred("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !c.verify("correct horse battery") || c.verify("correct horse batterz") || c.verify("") {
		t.Error("password check is wrong")
	}
	c2, _ := newAdminCred("correct horse battery")
	if c.Salt == c2.Salt || c.Hash == c2.Hash {
		t.Error("two hashes of one password share a salt")
	}
	for _, bad := range []string{"", "short", strings.Repeat("x", maxPasswordLen+1)} {
		if checkPassword(bad) == nil {
			t.Errorf("%d-character password accepted", len(bad))
		}
	}
}

func TestSetupCodeFormat(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		c := newSetupCode()
		if len(c) != 14 || c[4] != '-' || c[9] != '-' {
			t.Fatalf("code %q is not XXXX-XXXX-XXXX", c)
		}
		for _, r := range strings.ReplaceAll(c, "-", "") {
			if !strings.ContainsRune(setupAlphabet, r) {
				t.Fatalf("code %q has the look-alike or odd character %q", c, r)
			}
		}
		if seen[c] {
			t.Fatalf("code %q repeated", c)
		}
		seen[c] = true
	}
	if setupCodeHash(" abcd-efgh jkmn ") != setupCodeHash("ABCD-EFGH-JKMN") {
		t.Error("typed variants of a code must hash the same")
	}
}

func TestStoreFileIsPrivateAndSurvivesRestart(t *testing.T) {
	dir := privateTempDir(t)
	path := filepath.Join(dir, "hub.json")
	st, _ := openStore(path)
	if err := st.update(func(s *state) error { s.Rigs = append(s.Rigs, &rigRecord{ID: "r_1", Name: "a"}); return nil }); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Errorf("hub.json mode %o, want 600", fi.Mode().Perm())
		}
	}
	again, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	again.view(func(s *state) {
		if len(s.Rigs) != 1 || s.Rigs[0].ID != "r_1" {
			t.Errorf("reloaded %+v", s.Rigs)
		}
	})
	// a failed change leaves nothing half-done
	err = st.update(func(s *state) error { s.Rigs = nil; return io.ErrUnexpectedEOF })
	st.view(func(s *state) {
		if err == nil || len(s.Rigs) != 1 {
			t.Errorf("failed update changed the state: %v %+v", err, s.Rigs)
		}
	})
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}
}

func TestStoreRefusesAFileOthersCanRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes")
	}
	path := filepath.Join(privateTempDir(t), "hub.json")
	st, _ := openStore(path)
	st.update(func(s *state) error { return nil })
	os.Chmod(path, 0o644)
	if _, err := openStore(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("a world-readable hub.json was accepted: %v", err)
	}
}

// The command line edits hub.json while the hub runs; the hub must pick the
// change up and must not overwrite it with an older copy on its next save.
func TestStorePicksUpChangesMadeByTheCommandLine(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "hub.json")
	running, _ := openStore(path)
	running.update(func(s *state) error { s.Admin = &adminCred{Salt: "s", Hash: "h", Iter: 1}; return nil })
	cli, _ := openStore(path)
	time.Sleep(10 * time.Millisecond)
	cli.update(func(s *state) error { s.Admin = nil; s.SetupCodeHash = "new"; return nil })
	running.update(func(s *state) error { s.Rigs = append(s.Rigs, &rigRecord{ID: "r_2"}); return nil })
	running.view(func(s *state) {
		if s.Admin != nil || s.SetupCodeHash != "new" || len(s.Rigs) != 1 {
			t.Errorf("the hub overwrote the command line's change: %+v", s)
		}
	})
}

func TestStoreRejectsUnknownFieldsAndVersions(t *testing.T) {
	for name, content := range map[string]string{
		"unknown field": `{"version":1,"rigs":[],"enrollments":[],"surprise":true}`,
		"newer version": `{"version":99,"rigs":[],"enrollments":[]}`,
		"garbage":       `not json`,
	} {
		path := filepath.Join(privateTempDir(t), "hub.json")
		os.WriteFile(path, []byte(content), 0o600)
		if _, err := openStore(path); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestTLSCertificateIsStableAndPrivate(t *testing.T) {
	dir := privateTempDir(t)
	cert, fp, err := loadOrCreateTLS(dir, []string{"192.168.1.20", "hub.lan"})
	if err != nil {
		t.Fatal(err)
	}
	if fp != proto.Fingerprint(cert.Certificate[0]) {
		t.Error("fingerprint does not match the certificate")
	}
	if runtime.GOOS != "windows" {
		for _, f := range []string{"cert.pem", "key.pem"} {
			if fi, _ := os.Stat(filepath.Join(dir, f)); fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode %o, want 600", f, fi.Mode().Perm())
			}
		}
	}
	_, fp2, err := loadOrCreateTLS(dir, nil)
	if err != nil || fp2 != fp {
		t.Errorf("the certificate changed on restart: %v %s", err, fp2)
	}
	if got, err := storedFingerprint(dir); err != nil || got != fp {
		t.Errorf("storedFingerprint = %q, %v", got, err)
	}
	if leaf := cert.Leaf; leaf != nil && leaf.NotAfter.Before(time.Now().AddDate(9, 0, 0)) {
		t.Error("certificate expires too soon")
	}
}

func TestCommandLine(t *testing.T) {
	dir := privateTempDir(t)
	t.Setenv("FLEET_HUB_DATA", dir)
	var out bytes.Buffer

	// before setup: a new code replaces the old one
	if err := run([]string{"setup-code"}, &out); err != nil {
		t.Fatal(err)
	}
	first := out.String()
	out.Reset()
	run([]string{"setup-code"}, &out)
	if out.String() == first {
		t.Error("setup-code printed the same code twice")
	}
	st, _ := openStore(filepath.Join(dir, "hub.json"))
	st.update(func(s *state) error {
		cred, _ := newAdminCred("correct horse battery")
		s.Admin, s.SetupCodeHash = cred, ""
		return nil
	})
	// once there is a password, setup-code refuses and reset-password does the job
	if err := run([]string{"setup-code"}, &out); err == nil || !strings.Contains(err.Error(), "reset-password") {
		t.Errorf("setup-code after setup: %v", err)
	}
	out.Reset()
	if err := run([]string{"reset-password"}, &out); err != nil || !strings.Contains(out.String(), "Setup code:") {
		t.Errorf("reset-password: %v %q", err, out.String())
	}
	st2, _ := openStore(filepath.Join(dir, "hub.json"))
	st2.view(func(s *state) {
		if s.Admin != nil || s.SetupCodeHash == "" {
			t.Errorf("reset-password left %+v", s)
		}
	})
	for _, bad := range [][]string{{"nonsense"}, {"setup-code", "extra"}, {"fingerprint", "x"}} {
		if err := run(bad, io.Discard); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if err := run([]string{"fingerprint"}, io.Discard); err == nil {
		t.Error("fingerprint with no certificate yet should explain itself")
	}
	if err := run([]string{"help"}, &out); err != nil {
		t.Error(err)
	}
}

func TestAdvertiseURL(t *testing.T) {
	if u, err := advertiseURL("0.0.0.0:9500", "192.168.1.20"); err != nil || u != "https://192.168.1.20:9500" {
		t.Errorf("%q %v", u, err)
	}
	if u, _ := advertiseURL("0.0.0.0:9500", "fe80::1"); u != "https://[fe80::1]:9500" {
		t.Errorf("IPv6 host = %q", u)
	}
	if _, err := advertiseURL("nonsense", "x"); err == nil {
		t.Error("bad listen address accepted")
	}
	t.Setenv("FLEET_HUB_ADVERTISE", "hub.lan:1234")
	if u, host, err := advertiseHost("0.0.0.0:9500"); err != nil || u != "https://hub.lan:9500" || host != "hub.lan" {
		t.Errorf("FLEET_HUB_ADVERTISE: %q %q %v", u, host, err)
	}
}
