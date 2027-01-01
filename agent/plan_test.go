package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func planReq(miner, worker string) FlightSheetRequest {
	return FlightSheetRequest{Miner: miner, Algo: "pearl", PoolURL: "stratum+tcp://pool.example.com:3333", Worker: worker,
		Wallet: WalletInput{Primary: "abc123", AccessToken: "pool-secret-token"}}
}

func newPlanStoreInDir(t *testing.T) (*planStore, string) {
	t.Helper()
	dir := privateTempDir(t)
	path := filepath.Join(dir, "plan.json")
	return newPlanStore(path), path
}

func TestPlanRoundTripsAndIsPrivate(t *testing.T) {
	p, path := newPlanStoreInDir(t)
	if names, err := p.Planned(); err != nil || len(names) != 0 {
		t.Fatalf("a missing file is an empty plan: %v %v", names, err)
	}
	if err := p.Remember(planReq("onezero", "rig1")); err != nil {
		t.Fatal(err)
	}
	if err := p.Remember(planReq("wildrig-multi", "rig1")); err != nil {
		t.Fatal(err)
	}
	if err := p.Remember(planReq("onezero", "rig2")); err != nil { // the same miner again replaces its entry
		t.Fatal(err)
	}
	names, err := p.Planned()
	if err != nil || strings.Join(names, ",") != "onezero,wildrig-multi" {
		t.Fatalf("planned = %v, %v", names, err)
	}
	got, ok, err := p.Get("onezero")
	if err != nil || !ok || got.Worker != "rig2" || got.Wallet.AccessToken != "pool-secret-token" {
		t.Fatalf("get = %+v %v %v", got, ok, err)
	}
	if _, ok, _ := p.Get("nope"); ok {
		t.Error("an unknown miner was found")
	}
	if runtimeHasUnixModes() {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("plan file mode = %o, want 600 (it holds the pool access token)", fi.Mode().Perm())
		}
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".plan.json.*"))
	if len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

func TestForgetOneAndAll(t *testing.T) {
	p, path := newPlanStoreInDir(t)
	p.Remember(planReq("onezero", "a"))
	p.Remember(planReq("wildrig-multi", "b"))
	if removed, err := p.Forget("nothing-here"); err != nil || removed {
		t.Fatalf("forgetting a miner that is not planned: %v %v", removed, err)
	}
	if removed, err := p.Forget("onezero"); err != nil || !removed {
		t.Fatalf("forgetting a planned miner: %v %v", removed, err)
	}
	if names, _ := p.Planned(); strings.Join(names, ",") != "wildrig-multi" {
		t.Errorf("after forgetting one: %v", names)
	}
	if _, err := p.Forget("wildrig-multi"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("an empty plan should not leave a file behind: %v", err)
	}
	p.Remember(planReq("onezero", "a"))
	p.Remember(planReq("wildrig-multi", "b"))
	if n, err := p.ForgetAll(); err != nil || n != 2 {
		t.Fatalf("forgetting all: %d %v", n, err)
	}
	if names, _ := p.Planned(); len(names) != 0 {
		t.Errorf("after forgetting all: %v", names)
	}
	if n, err := p.ForgetAll(); err != nil || n != 0 { // nothing to forget is fine
		t.Errorf("forgetting an empty plan: %d %v", n, err)
	}
}

// The file is read afresh every time, so deleting it is a real way to cancel.
func TestDeletingThePlanFileCancelsIt(t *testing.T) {
	p, path := newPlanStoreInDir(t)
	p.Remember(planReq("onezero", "a"))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := p.Get("onezero"); ok {
		t.Error("a deleted plan came back from memory")
	}
	p.Remember(planReq("wildrig-multi", "b"))
	if names, _ := p.Planned(); strings.Join(names, ",") != "wildrig-multi" {
		t.Errorf("a deleted entry came back: %v", names)
	}
}

func TestAPlanFileThatCannotBeTrustedIsNotUsed(t *testing.T) {
	good := `{"v":1,"miners":{"onezero":{"request":{"miner":"onezero","algo":"pearl","pool_url":"stratum+tcp://p:1","worker":"w","wallet":{"primary":"a","secondary":"","access_token":""}},"saved":"2026-12-31T00:00:00Z"}}}`
	many := `{"v":1,"miners":{`
	for i := 0; i <= maxPlanned; i++ {
		if i > 0 {
			many += ","
		}
		name := "m" + strings.Repeat("x", i)
		many += `"` + name + `":{"request":{"miner":"` + name + `"}}`
	}
	many += `}}`
	cases := map[string]string{
		"not json":            "hello",
		"a newer version":     strings.Replace(good, `"v":1`, `"v":2`, 1),
		"an unknown field":    strings.Replace(good, `"v":1,`, `"v":1,"run":"/bin/sh",`, 1),
		"text after the plan": good + "\n{}",
		"a mismatched name":   strings.Replace(good, `"miners":{"onezero"`, `"miners":{"other"`, 1),
		"an empty name":       `{"v":1,"miners":{"":{"request":{"miner":""}}}}`,
		"too many entries":    many,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			p, path := newPlanStoreInDir(t)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Planned(); err == nil {
				t.Errorf("%s was accepted", name)
			}
			// writing a new plan sets the unreadable one aside instead of failing for good
			if err := p.Remember(planReq("onezero", "fresh")); err != nil {
				t.Fatalf("a new plan could not replace %s: %v", name, err)
			}
			if got, ok, err := p.Get("onezero"); err != nil || !ok || got.Worker != "fresh" {
				t.Errorf("new plan not saved: %+v %v %v", got, ok, err)
			}
			if b, err := os.ReadFile(path + ".unreadable"); err != nil || string(b) != content {
				t.Errorf("the unreadable file was not kept for the owner to look at: %v", err)
			}
		})
	}
	// the plan itself is fine
	p, path := newPlanStoreInDir(t)
	os.WriteFile(path, []byte(good), 0o600)
	if names, err := p.Planned(); err != nil || len(names) != 1 {
		t.Errorf("a good file was refused: %v %v", names, err)
	}
}

func TestASetAsideFileStaysPrivateIsKeptAndIsNeverOverwritten(t *testing.T) {
	skipOnWindows(t)
	p, path := newPlanStoreInDir(t)
	p.Remember(planReq("onezero", "first"))
	os.Chmod(path, 0o644) // a restore or an editor loosened it
	if err := p.Remember(planReq("wildrig-multi", "second")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path + ".unreadable")
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the set-aside copy (it holds the pool token) must be private: %v %v", fi, err)
	}
	// a second one does not overwrite the first
	os.WriteFile(path, []byte("garbage"), 0o600)
	if err := p.Remember(planReq("wildrig-multi", "third")); err != nil {
		t.Fatal(err)
	}
	asides, _ := filepath.Glob(path + ".unreadable*")
	if len(asides) != 2 {
		t.Errorf("set-aside files = %v, want two", asides)
	}
}

// A file that could not be reached is not the same as a file that cannot be
// trusted: the first is left alone.
func TestAPlanFileThatCannotBeReachedIsNotReplaced(t *testing.T) {
	skipOnWindows(t)
	dir := privateTempDir(t)
	blocker := filepath.Join(dir, "sub")
	os.WriteFile(blocker, []byte("x"), 0o600) // "sub" is a file, so sub/plan.json cannot be looked at
	p := newPlanStore(filepath.Join(blocker, "plan.json"))
	if err := p.Remember(planReq("onezero", "a")); err == nil || strings.Contains(err.Error(), "set aside") {
		t.Errorf("a plan that could not be looked at must be reported as it is, not treated as damaged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub.unreadable")); err == nil {
		t.Error("something was set aside")
	}
}

func TestAPlanFileThatIsTooBigIsNotRead(t *testing.T) {
	p, path := newPlanStoreInDir(t)
	os.WriteFile(path, []byte(`{"v":1,"miners":{},"pad":"`+strings.Repeat("x", maxPlanSize)+`"}`), 0o600)
	if _, err := p.Planned(); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("an oversized plan was read: %v", err)
	}
}

func TestAPlanFileOthersCanReadOrThatIsALinkIsRefused(t *testing.T) {
	skipOnWindows(t)
	p, path := newPlanStoreInDir(t)
	if err := p.Remember(planReq("onezero", "a")); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, 0o644)
	if _, err := p.Planned(); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("a world-readable plan (it holds a pool token) was used: %v", err)
	}
	os.Remove(path)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.json")
	os.WriteFile(elsewhere, []byte(`{"v":1,"miners":{}}`), 0o600)
	if err := os.Symlink(elsewhere, path); err != nil {
		t.Skip("cannot make symlinks here")
	}
	if _, err := p.Planned(); err == nil {
		t.Error("a plan file that is a symbolic link was used")
	}
}
