package adopt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"memsync/internal/config"
	"memsync/internal/gitx"
	"memsync/internal/importer"
	"memsync/internal/logx"
	"memsync/internal/projectkey"
	"memsync/internal/settings"
)

func TestImportThenAdopt(t *testing.T) {
	logx.Quiet = true
	home := t.TempDir()
	claude := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	cfg := &config.Config{RepoTilde: filepath.Join(home, "repo"), Host: "mac", Branch: "main", AutoAdopt: true}
	os.MkdirAll(cfg.RepoDir(), 0o755)

	// a project with a remote
	proj := filepath.Join(home, "work", "my-app")
	os.MkdirAll(proj, 0o755)
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:Me/My-App.git"}} {
		if _, err := gitx.Run(proj, args...); err != nil {
			t.Fatal(err)
		}
	}
	// its old memory dir, as Claude Code would have named it
	slugDir := filepath.Join(claude, "projects", projectkey.Slugify(proj))
	mem := filepath.Join(slugDir, "memory")
	os.MkdirAll(mem, 0o755)
	os.WriteFile(filepath.Join(mem, "MEMORY.md"), []byte("# idx\n- [f](fact.md) — x\n"), 0o644)
	os.WriteFile(filepath.Join(mem, "fact.md"), []byte("---\nname: f\n---\nhello\n"), 0o644)
	os.WriteFile(filepath.Join(slugDir, "s.jsonl"), []byte(`{"cwd":"`+strings.ReplaceAll(proj, `\`, `\\`)+`","type":"user"}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(claude, "CLAUDE.md"), []byte("global\n"), 0o644)

	// import
	res, err := importer.ImportAll(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Projects) != 1 || res.Projects[0].Key != "github.com/me/my-app" || !res.Projects[0].Resolved || res.Global != 1 {
		t.Fatalf("%+v", res.Projects)
	}
	staged, _ := os.ReadFile(filepath.Join(cfg.StagingDir("github.com/me/my-app"), "mac", "fact.md"))
	if !strings.Contains(string(staged), "memsync_mtime:") || !strings.Contains(string(staged), "hello") {
		t.Errorf("staged file:\n%s", staged)
	}
	if importer.LoadManifest(filepath.Join(cfg.StagingDir("github.com/me/my-app"), "mac")) == nil {
		t.Error("manifest missing")
	}

	// adopt with empty live dir -> migration
	out, err := Adopt(cfg, proj, "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Key != "github.com/me/my-app" || out.Migrated != 2 || !out.SettingsChange {
		t.Fatalf("%+v", out)
	}
	if got := settings.GetString(LocalSettingsPath(proj), "autoMemoryDirectory"); got != cfg.LiveDirTilde(out.Key) {
		t.Errorf("setting = %q", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.LiveDir(out.Key), "fact.md")); err != nil {
		t.Error("fact.md not in live dir")
	}
	if _, err := os.Stat(mem); !os.IsNotExist(err) {
		t.Error("old memory dir still present")
	}
	if out.Backup == "" {
		t.Error("no backup")
	} else if _, err := os.Stat(filepath.Join(out.Backup, "fact.md")); err != nil {
		t.Error("backup missing fact.md")
	}
	excl, _ := os.ReadFile(filepath.Join(proj, ".git", "info", "exclude"))
	if !strings.Contains(string(excl), ".claude/settings.local.json") {
		t.Error("exclude not written")
	}
	if !IsAdopted(cfg, proj, out.Key) {
		t.Error("IsAdopted false")
	}
	// auto adopt is a no-op now
	if _, did, err := AutoAdopt(cfg, filepath.Join(proj)); err != nil || did {
		t.Errorf("auto adopt: did=%v err=%v", did, err)
	}
	// second adopt with new local memory while live has content -> staged
	os.MkdirAll(mem, 0o755)
	os.WriteFile(filepath.Join(mem, "late.md"), []byte("late\n"), 0o644)
	out, err = Adopt(cfg, proj, "")
	if err != nil || out.Staged != 1 || out.Migrated != 0 {
		t.Fatalf("%+v %v", out, err)
	}
}
