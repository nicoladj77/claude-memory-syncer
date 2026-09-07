// Package settings performs read-modify-write on JSON settings files while
// preserving keys it does not know about.
package settings

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Read loads a JSON object file; a missing file yields an empty map.
func Read(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	m := map[string]any{}
	if len(b) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return m, nil
}

// Write stores the map as indented JSON, creating parent directories.
func Write(path string, m map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".memsync-tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Set merges top-level keys into the file. Returns true if anything changed.
func Set(path string, kv map[string]any) (bool, error) {
	m, err := Read(path)
	if err != nil {
		return false, err
	}
	changed := false
	for k, v := range kv {
		if cur, ok := m[k]; !ok || fmt.Sprint(cur) != fmt.Sprint(v) {
			m[k] = v
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	return true, Write(path, m)
}

// GetString returns a top-level string value or "".
func GetString(path, key string) string {
	m, err := Read(path)
	if err != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}
