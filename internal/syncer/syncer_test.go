package syncer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"memsync/internal/config"
	"memsync/internal/gitx"
	"memsync/internal/logx"
)

type host struct {
	name string
	cfg  *config.Config
	home string
}

func newHost(t *testing.T, name, bare string) host {
	home := t.TempDir()
	repo := filepath.Join(home, "repo")
	if err := gitx.Clone(bare, repo); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{RepoTilde: repo, Host: name, Branch: "main", Remote: bare}
	return host{name: name, cfg: cfg, home: home}
}

func (h host) activate(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(h.home, ".claude"))
	os.MkdirAll(config.StateDir(), 0o755)
}

func (h host) write(t *testing.T, rel, s string) {
	p := filepath.Join(h.cfg.RepoDir(), rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (h host) read(rel string) string {
	b, _ := os.ReadFile(filepath.Join(h.cfg.RepoDir(), rel))
	return string(b)
}

func (h host) sync(t *testing.T) {
	h.activate(t)
	if err := Sync(h.cfg, Options{}); err != nil {
		t.Fatalf("%s sync: %v", h.name, err)
	}
}

func TestTwoHostsConverge(t *testing.T) {
	logx.Quiet = true
	bare := filepath.Join(t.TempDir(), "remote.git")
	if _, err := gitx.Run(t.TempDir(), "init", "-q", "--bare", "-b", "main", bare); err != nil {
		t.Fatal(err)
	}
	a := newHost(t, "mac", bare)
	// seed the repo from A
	a.activate(t)
	if _, err := gitx.Run(a.cfg.RepoDir(), "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	a.write(t, "projects/k/MEMORY.md", "# Memory index\n\n- [Base](base.md) — base\n")
	a.write(t, "projects/k/base.md", "---\nname: base\nmodified: 2026-01-01T00:00:00Z\n---\nbase\n")
	a.write(t, "projects/k/fact.md", "---\nname: fact\nmodified: 2026-01-01T00:00:00Z\n---\nv0\n")
	os.MkdirAll(filepath.Join(a.home, ".claude"), 0o755)
	os.WriteFile(filepath.Join(a.home, ".claude", "CLAUDE.md"), []byte("global v1\n"), 0o644)
	a.sync(t)

	b := newHost(t, "wsl", bare)
	b.sync(t)
	if b.read("projects/k/base.md") == "" || b.read("global/CLAUDE.md") != "global v1\n" {
		t.Fatal("B did not receive A's files")
	}
	if got, _ := os.ReadFile(filepath.Join(b.home, ".claude", "CLAUDE.md")); string(got) != "global v1\n" {
		t.Fatalf("B local CLAUDE.md = %q", got)
	}

	// divergent edits
	a.write(t, "projects/k/MEMORY.md", "# Memory index\n\n- [Base](base.md) — base\n- [From A](a.md) — a\n")
	a.write(t, "projects/k/a.md", "a\n")
	a.write(t, "projects/k/fact.md", "---\nname: fact\nmodified: 2026-08-01T00:00:00Z\n---\nnewer from A\n")
	b.write(t, "projects/k/MEMORY.md", "# Memory index\n\n- [Base](base.md) — base\n- [From B](b.md) — b\n")
	b.write(t, "projects/k/b.md", "b\n")
	b.write(t, "projects/k/fact.md", "---\nname: fact\nmodified: 2026-03-01T00:00:00Z\n---\nolder from B\n")

	a.sync(t)
	b.sync(t) // merges A's push, conflicts on fact.md and MEMORY.md
	a.sync(t) // picks up B's merge

	for _, h := range []host{a, b} {
		idx := h.read("projects/k/MEMORY.md")
		if !strings.Contains(idx, "(a.md)") || !strings.Contains(idx, "(b.md)") || strings.Count(idx, "(base.md)") != 1 {
			t.Errorf("%s index:\n%s", h.name, idx)
		}
		if f := h.read("projects/k/fact.md"); !strings.Contains(f, "newer from A") {
			t.Errorf("%s fact.md = %q", h.name, f)
		}
		if h.read("projects/k/a.md") != "a\n" || h.read("projects/k/b.md") != "b\n" {
			t.Errorf("%s missing files", h.name)
		}
		if strings.Contains(idx, "<<<<<<<") {
			t.Errorf("%s has conflict markers", h.name)
		}
	}
	// loser preserved
	var found bool
	filepath.Walk(filepath.Join(b.cfg.RepoDir(), "conflicts"), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.Contains(p, "fact.md") {
			found = true
		}
		return nil
	})
	if !found {
		t.Error("older fact.md not preserved under conflicts/")
	}
	if dirty, _ := gitx.IsDirty(a.cfg.RepoDir()); dirty {
		t.Error("A repo left dirty")
	}
}
