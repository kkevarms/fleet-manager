package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPatchJSONFilePreservesOtherKeysAndNests(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "appsettings.json")
	original := `{
		"ClientSettings": {
			"qubicAddress": "OLDADDRESS",
			"alias": "old-alias",
			"autoUpdate": false
		},
		"trainer": {"cpuThreads": 28}
	}`
	if err := os.WriteFile(path, []byte(original), 0644); err != nil {
		t.Fatal(err)
	}

	patch := map[string]string{
		"ClientSettings.qubicAddress": "NEWADDRESS",
		"ClientSettings.poolAddress":  "wss://wps.qubic.li/ws",
	}
	if err := patchJSONFile(path, patch); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	cs := doc["ClientSettings"].(map[string]interface{})
	if cs["qubicAddress"] != "NEWADDRESS" {
		t.Errorf("qubicAddress not patched: %v", cs["qubicAddress"])
	}
	if cs["poolAddress"] != "wss://wps.qubic.li/ws" {
		t.Errorf("poolAddress not set: %v", cs["poolAddress"])
	}
	if cs["alias"] != "old-alias" {
		t.Errorf("unrelated key alias was lost: %v", cs["alias"])
	}
	if cs["autoUpdate"] != false {
		t.Errorf("unrelated key autoUpdate was lost: %v", cs["autoUpdate"])
	}
	trainer := doc["trainer"].(map[string]interface{})
	if trainer["cpuThreads"].(float64) != 28 {
		t.Errorf("unrelated top-level section was lost: %v", doc["trainer"])
	}
}

func TestPatchJSONFileCreatesMissingIntermediateObject(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "appsettings.json")
	if err := os.WriteFile(path, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := patchJSONFile(path, map[string]string{"pool.wallet": "ADDR", "pool.url": "wss://x"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	var doc map[string]interface{}
	json.Unmarshal(data, &doc)
	pool := doc["pool"].(map[string]interface{})
	if pool["wallet"] != "ADDR" || pool["url"] != "wss://x" {
		t.Errorf("pool section not built correctly: %v", pool)
	}
}

func TestPatchJSONFileKeepsNumbersAndUrlsAsWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "appsettings.json")
	if err := os.WriteFile(path, []byte(`{"big": 12345678901234567890, "ratio": 1.50, "n": 1e3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := patchJSONFile(path, map[string]string{"pool.url": "wss://h/ws?a=1&b=<2>"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, want := range []string{"12345678901234567890", "1.50", "1e3", "wss://h/ws?a=1&b=<2>"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("%q was rewritten:\n%s", want, data)
		}
	}
}

func TestPatchJSONFileWritesThroughASymlink(t *testing.T) {
	skipOnWindows(t)
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	link := filepath.Join(dir, "link.json")
	if err := os.WriteFile(real, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := patchJSONFile(link, map[string]string{"a": "b"}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced by a regular file")
	}
	if data, _ := os.ReadFile(real); !strings.Contains(string(data), `"a": "b"`) {
		t.Errorf("target not patched: %s", data)
	}
}

func TestPatchJSONFileLeavesAnUnusableFileUntouched(t *testing.T) {
	skipOnWindows(t)
	dir := t.TempDir()
	for name, content := range map[string]string{
		"broken":  `{"a": `,
		"array":   `[1,2]`,
		"null":    `null`,
		"scalar":  `{"pool": "text"}`, // pool.url would need pool to be an object
		"trailer": `{"a":1} {"b":2}`,
	} {
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		patch := map[string]string{"x": "y"}
		if name == "scalar" {
			patch = map[string]string{"pool.url": "u"}
		}
		err := patchJSONFile(path, patch)
		after, _ := os.ReadFile(path)
		if err == nil {
			t.Errorf("%s: expected an error", name)
		}
		if string(after) != content {
			t.Errorf("%s: file was modified: %q", name, after)
		}
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, ".fleet-patch-*"))
	if len(leftovers) != 0 {
		t.Errorf("temp files left behind: %v", leftovers)
	}
	if err := patchJSONFile(filepath.Join(dir, "missing.json"), map[string]string{"a": "b"}); err == nil {
		t.Error("missing file should be an error")
	}
	if err := patchJSONFile(dir, map[string]string{"a": "b"}); err == nil {
		t.Error("a directory should be an error")
	}
}

// The mode a config already has is kept, whatever the temp file started as.
func TestPatchJSONFileKeepsTheExistingMode(t *testing.T) {
	skipOnWindows(t)
	dir := t.TempDir()
	for _, mode := range []os.FileMode{0o600, 0o640, 0o644, 0o664} {
		path := filepath.Join(dir, fmt.Sprintf("c%o.json", mode))
		if err := os.WriteFile(path, []byte(`{}`), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(path, mode)
		if err := patchJSONFile(path, map[string]string{"a": "b"}); err != nil {
			t.Fatal(err)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != mode {
			t.Errorf("mode %o became %o", mode, fi.Mode().Perm())
		}
	}
}

// Without the lock, concurrent read-modify-write cycles lose updates.
func TestPatchJSONFileConcurrentPatchesAllLand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- patchJSONFile(path, map[string]string{fmt.Sprintf("k%d", i): "v"})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("file corrupted: %v\n%s", err, data)
	}
	if len(doc) != n {
		t.Errorf("%d of %d concurrent updates survived", len(doc), n)
	}
}
