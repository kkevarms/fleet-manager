package main

import (
	"encoding/json"
	"os"
	"path/filepath"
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
