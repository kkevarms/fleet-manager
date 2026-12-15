package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// patchJSONFile merges dotted-key -> string-value patches into an existing
// JSON object file (e.g. qli's or Jetski's appsettings.json), creating
// intermediate objects as needed and preserving every other key already
// in the file.
func patchJSONFile(path string, patch map[string]string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading config %s: %w", path, err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parsing config %s: %w", path, err)
	}
	for dottedKey, value := range patch {
		if err := setDotted(doc, dottedKey, value); err != nil {
			return err
		}
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0644)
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
			return fmt.Errorf("key %q: expected an object at %q, found %T", dottedKey, part, next)
		}
		cur = nextMap
	}
	return nil
}
