package memfiles

import (
	"strings"
	"testing"
	"time"
)

const sample = `---
name: no-backward-compat-shims
description: Never add shims — Turin is not live yet
metadata: 
  node_type: memory
  type: feedback
  modified: 2026-08-15T19:39:21.633Z
---

Do NOT add backward-compatibility code.
`

func TestFieldAndTime(t *testing.T) {
	c := []byte(sample)
	if Field(c, "name") != "no-backward-compat-shims" || Field(c, "type") != "feedback" {
		t.Errorf("fields: %q %q", Field(c, "name"), Field(c, "type"))
	}
	ts, ok := EffectiveTime(c)
	if !ok || ts.Year() != 2026 || ts.Month() != 8 {
		t.Errorf("time: %v %v", ts, ok)
	}
	_, body, ok := SplitFrontmatter(c)
	if !ok || !strings.HasPrefix(string(body), "\nDo NOT") {
		t.Errorf("body: %q", body)
	}
}

func TestWithFields(t *testing.T) {
	out := WithFields([]byte(sample), map[string]string{"memsync_host": "mac", "memsync_mtime": "2026-09-01T00:00:00Z"})
	if Field(out, "memsync_host") != "mac" || Field(out, "modified") == "" || Field(out, "name") == "" {
		t.Fatalf("bad output:\n%s", out)
	}
	if !strings.HasSuffix(string(out), "Do NOT add backward-compatibility code.\n") {
		t.Errorf("body lost:\n%s", out)
	}
	// modified still wins over memsync_mtime
	ts, _ := EffectiveTime(out)
	if ts.Month() != time.August {
		t.Errorf("modified should win: %v", ts)
	}
	// second application replaces, does not duplicate
	out2 := WithFields(out, map[string]string{"memsync_host": "wsl"})
	if strings.Count(string(out2), "memsync_host:") != 1 || Field(out2, "memsync_host") != "wsl" {
		t.Errorf("duplicate keys:\n%s", out2)
	}
	// no frontmatter -> created
	plain := WithFields([]byte("just text\n"), map[string]string{"memsync_mtime": "2026-01-01T00:00:00Z"})
	if !strings.HasPrefix(string(plain), "---\nmemsync_mtime: 2026-01-01T00:00:00Z\n---\n\njust text") {
		t.Errorf("plain:\n%s", plain)
	}
	if ts, ok := EffectiveTime(plain); !ok || ts.Year() != 2026 {
		t.Errorf("fallback time: %v %v", ts, ok)
	}
}

func TestDedupeIndex(t *testing.T) {
	in := "# Memory index\n\n- [A](a.md) — old\n- [B](b.md) — b\n\n\n- [A](a.md) — new\n- [B](b.md) — b\n"
	out, changed := DedupeIndex([]byte(in))
	want := "# Memory index\n\n- [A](a.md) — new\n- [B](b.md) — b\n"
	if !changed || string(out) != want {
		t.Errorf("got:\n%s", out)
	}
	_, changed = DedupeIndex(out)
	if changed {
		t.Error("idempotent")
	}
}

func TestBuildIndexAndLimits(t *testing.T) {
	files := []File{
		{Name: "old.md", Content: []byte("---\nname: Old\ndescription: d1\nmodified: 2026-01-01T00:00:00Z\n---\nx")},
		{Name: "new.md", Content: []byte("---\nname: New\ndescription: d2\nmodified: 2026-08-01T00:00:00Z\n---\nx")},
		{Name: "plain.md", Content: []byte("no frontmatter")},
	}
	idx := string(BuildIndex(files))
	if !strings.Contains(idx, "- [New](new.md) — d2\n- [Old](old.md) — d1\n- [plain](plain.md)\n") {
		t.Errorf("index:\n%s", idx)
	}
	if l, s, over := CheckIndexLimits([]byte(idx)); over || l != 5 || s == 0 {
		t.Errorf("limits: %d %d %v", l, s, over)
	}
	if !HasConflictMarkers([]byte("a\n<<<<<<< HEAD\nb\n")) || HasConflictMarkers([]byte("a <<<<<<< b")) {
		t.Error("markers")
	}
}
