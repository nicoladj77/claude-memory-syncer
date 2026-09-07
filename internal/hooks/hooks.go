// Package hooks handles Claude Code hook I/O, installation into settings.json,
// and detaching background sync processes.
package hooks

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"

	"memsync/internal/settings"
)

// Input is the JSON Claude Code writes to a hook's stdin.
type Input struct {
	SessionID      string `json:"session_id"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	TranscriptPath string `json:"transcript_path"`
}

// ReadInput parses hook stdin; a missing or malformed payload yields an empty Input.
func ReadInput(r io.Reader) Input {
	var in Input
	b, err := io.ReadAll(r)
	if err != nil || len(b) == 0 {
		return in
	}
	_ = json.Unmarshal(b, &in)
	return in
}

// Marker identifies our hook entries so reinstalling is idempotent.
const Marker = "memsync hook"

// Spec describes one hook to install.
type Spec struct {
	Event   string
	Args    string // e.g. "hook stop"
	Timeout int    // seconds, 0 = default
}

// DefaultSpecs are the hooks memsync installs.
var DefaultSpecs = []Spec{
	{Event: "SessionStart", Args: "hook session-start", Timeout: 30},
	{Event: "UserPromptSubmit", Args: "hook prompt", Timeout: 10},
	{Event: "Stop", Args: "hook stop", Timeout: 10},
	{Event: "SessionEnd", Args: "hook session-end", Timeout: 10},
}

// Install writes the hooks into the settings file at path, replacing any
// previous memsync entries and leaving everything else untouched.
func Install(path, binary string, specs []Spec) error {
	m, err := settings.Read(path)
	if err != nil {
		return err
	}
	hooksAny, _ := m["hooks"].(map[string]any)
	if hooksAny == nil {
		hooksAny = map[string]any{}
	}
	// Remove our entries everywhere first.
	for ev, v := range hooksAny {
		hooksAny[ev] = stripOurs(v)
	}
	for _, s := range specs {
		cmd := quote(binary) + " " + s.Args
		entry := map[string]any{"type": "command", "command": cmd}
		if s.Timeout > 0 {
			entry["timeout"] = s.Timeout
		}
		group := map[string]any{"hooks": []any{entry}}
		list, _ := hooksAny[s.Event].([]any)
		hooksAny[s.Event] = append(list, group)
	}
	// Drop events that ended up empty.
	for ev, v := range hooksAny {
		if l, ok := v.([]any); ok && len(l) == 0 {
			delete(hooksAny, ev)
		}
	}
	m["hooks"] = hooksAny
	return settings.Write(path, m)
}

// Uninstall removes memsync hooks from the settings file.
func Uninstall(path string) error {
	m, err := settings.Read(path)
	if err != nil {
		return err
	}
	hooksAny, _ := m["hooks"].(map[string]any)
	if hooksAny == nil {
		return nil
	}
	for ev, v := range hooksAny {
		hooksAny[ev] = stripOurs(v)
		if l, ok := hooksAny[ev].([]any); ok && len(l) == 0 {
			delete(hooksAny, ev)
		}
	}
	if len(hooksAny) == 0 {
		delete(m, "hooks")
	} else {
		m["hooks"] = hooksAny
	}
	return settings.Write(path, m)
}

// Installed reports whether every default event has a memsync hook.
func Installed(path string) bool {
	m, err := settings.Read(path)
	if err != nil {
		return false
	}
	hooksAny, _ := m["hooks"].(map[string]any)
	for _, s := range DefaultSpecs {
		found := false
		list, _ := hooksAny[s.Event].([]any)
		for _, g := range list {
			if isOurs(g) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func isOurs(group any) bool {
	g, ok := group.(map[string]any)
	if !ok {
		return false
	}
	inner, _ := g["hooks"].([]any)
	for _, h := range inner {
		hm, _ := h.(map[string]any)
		if c, _ := hm["command"].(string); strings.Contains(c, Marker) {
			return true
		}
	}
	return false
}

func stripOurs(v any) any {
	list, ok := v.([]any)
	if !ok {
		return v
	}
	out := make([]any, 0, len(list))
	for _, g := range list {
		if !isOurs(g) {
			out = append(out, g)
		}
	}
	return out
}

func quote(p string) string {
	if strings.ContainsAny(p, " \t") {
		return `"` + p + `"`
	}
	return p
}

// Detach starts the current binary again with args as a background process
// that outlives this one, so hooks can return immediately.
func Detach(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	setDetached(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
