package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// configMu serializes config rewrites so two requests cannot interleave a
// read-modify-write of the same file.
var configMu sync.Mutex

// patchJSONFile merges dotted-key -> string-value patches into an existing
// JSON object file (e.g. qli's or Jetski's appsettings.json), creating
// intermediate objects as needed and preserving every other key already
// in the file.
//
// The file is replaced atomically (temp file, fsync, rename) and keeps its
// existing permissions, so a crash cannot leave half a config and a file that
// holds a wallet or access token is never made more readable than it was.
func patchJSONFile(path string, patch map[string]string) error {
	configMu.Lock()
	defer configMu.Unlock()

	// Write through a symlink rather than replacing it.
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("reading config %s: %w", path, err)
	}
	info, err := os.Stat(real)
	if err != nil {
		return fmt.Errorf("reading config %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("config %s is not a regular file", path)
	}
	data, err := os.ReadFile(real)
	if err != nil {
		return fmt.Errorf("reading config %s: %w", path, err)
	}
	// .NET tools (qli, Jetski) and Windows editors often save a UTF-8 BOM.
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	// UseNumber keeps numbers exactly as written instead of round-tripping
	// them through float64.
	var doc map[string]interface{}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return unprocessable("%s is not valid JSON (comments and trailing commas are not allowed, and the agent will not guess): %v", path, err)
	}
	if doc == nil {
		return unprocessable("%s: the top level is not a JSON object", path)
	}
	if _, err := dec.Token(); err != io.EOF {
		return unprocessable("%s: unexpected data after the JSON object", path)
	}
	for dottedKey, value := range patch {
		if err := setDotted(doc, dottedKey, value); err != nil {
			return err
		}
	}

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // keep '&', '<' and '>' in URLs as written
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(real), ".fleet-patch-*")
	if err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { tmp.Close(); os.Remove(tmpName) }
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		cleanup()
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	if _, err := tmp.Write(out.Bytes()); err != nil {
		cleanup()
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	if err := os.Rename(tmpName, real); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	return nil
}

func setDotted(doc map[string]interface{}, dottedKey, value string) error {
	parts := strings.Split(dottedKey, ".")
	cur := doc
	for i, part := range parts {
		if i == len(parts)-1 {
			cur[part] = value
			return nil
		}
		next, ok := cur[part]
		if !ok {
			nextMap := map[string]interface{}{}
			cur[part] = nextMap
			cur = nextMap
			continue
		}
		nextMap, ok := next.(map[string]interface{})
		if !ok {
			return unprocessable("cannot set %q: %q is not an object in this config (it holds %v)", dottedKey, part, next)
		}
		cur = nextMap
	}
	return nil
}
