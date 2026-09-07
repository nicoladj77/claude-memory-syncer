package hooks

import (
	"path/filepath"
	"strings"
	"testing"

	"memsync/internal/settings"
)

func TestInstallIdempotentAndPreserving(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	if err := settings.Write(p, map[string]any{
		"model": "x",
		"hooks": map[string]any{
			"Stop": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "echo other"}}}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := Install(p, "/usr/local/bin/memsync", DefaultSpecs); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := settings.Read(p)
	if m["model"] != "x" {
		t.Error("model lost")
	}
	stop := m["hooks"].(map[string]any)["Stop"].([]any)
	if len(stop) != 2 {
		t.Fatalf("Stop groups = %d, want 2 (other + ours once)", len(stop))
	}
	if !Installed(p) {
		t.Error("Installed() false")
	}
	if err := Uninstall(p); err != nil {
		t.Fatal(err)
	}
	m, _ = settings.Read(p)
	h := m["hooks"].(map[string]any)
	if _, ok := h["SessionStart"]; ok {
		t.Error("SessionStart should be gone")
	}
	if len(h["Stop"].([]any)) != 1 {
		t.Error("other Stop hook should remain")
	}
	in := ReadInput(strings.NewReader(`{"session_id":"s","cwd":"/x","hook_event_name":"Stop"}`))
	if in.Cwd != "/x" || in.HookEventName != "Stop" {
		t.Errorf("input: %+v", in)
	}
}
