package settings

import (
	"path/filepath"
	"testing"
)

func TestSetPreservesUnknownKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.local.json")
	if _, err := Set(p, map[string]any{"foo": map[string]any{"a": 1}, "bar": "x"}); err != nil {
		t.Fatal(err)
	}
	changed, err := Set(p, map[string]any{"autoMemoryDirectory": "~/m"})
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	changed, _ = Set(p, map[string]any{"autoMemoryDirectory": "~/m"})
	if changed {
		t.Error("second identical set should be a no-op")
	}
	m, _ := Read(p)
	if m["bar"] != "x" || m["foo"].(map[string]any)["a"].(float64) != 1 || GetString(p, "autoMemoryDirectory") != "~/m" {
		t.Errorf("unexpected content: %v", m)
	}
}
