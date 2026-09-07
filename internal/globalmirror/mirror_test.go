package globalmirror

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(p string) string { b, _ := os.ReadFile(p); return string(b) }

func TestThreeWay(t *testing.T) {
	local, repo, conf := t.TempDir(), t.TempDir(), t.TempDir()
	hashes := map[string]string{}

	// initial: only local has files -> go to repo
	write(t, filepath.Join(local, "CLAUDE.md"), "v1")
	write(t, filepath.Join(local, "rules", "a.md"), "a1")
	res, err := Sync(local, repo, hashes, conf)
	if err != nil || len(res.ToRepo) != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	// repo changes (as if pulled) -> to local
	write(t, filepath.Join(repo, "CLAUDE.md"), "v2")
	write(t, filepath.Join(repo, "rules", "b.md"), "b1")
	res, _ = Sync(local, repo, hashes, conf)
	if len(res.ToLocal) != 2 || read(filepath.Join(local, "CLAUDE.md")) != "v2" {
		t.Fatalf("%+v", res)
	}
	// local delete -> repo delete
	os.Remove(filepath.Join(local, "rules", "a.md"))
	res, _ = Sync(local, repo, hashes, conf)
	if len(res.Deleted) != 1 || read(filepath.Join(repo, "rules", "a.md")) != "" {
		t.Fatalf("%+v", res)
	}
	// both changed: newer mtime wins, loser saved
	write(t, filepath.Join(repo, "CLAUDE.md"), "repo3")
	old := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(repo, "CLAUDE.md"), old, old)
	write(t, filepath.Join(local, "CLAUDE.md"), "local3")
	res, _ = Sync(local, repo, hashes, conf)
	if len(res.Conflicts) != 1 || read(filepath.Join(repo, "CLAUDE.md")) != "local3" || read(filepath.Join(conf, "global", "CLAUDE.md")) != "repo3" {
		t.Fatalf("%+v repo=%q", res, read(filepath.Join(repo, "CLAUDE.md")))
	}
	// steady state: nothing
	res, _ = Sync(local, repo, hashes, conf)
	if res.Changed() {
		t.Fatalf("expected no-op, got %+v", res)
	}
}
