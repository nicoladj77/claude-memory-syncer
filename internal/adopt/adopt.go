// Package adopt points a project's auto memory at the shared live directory
// and migrates whatever memory the machine already had for it.
package adopt

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"memsync/internal/config"
	"memsync/internal/gitx"
	"memsync/internal/importer"
	"memsync/internal/logx"
	"memsync/internal/memfiles"
	"memsync/internal/projectkey"
	"memsync/internal/settings"
)

// Outcome describes what Adopt did.
type Outcome struct {
	Key            string
	SettingsPath   string
	SettingsChange bool
	Migrated       int    // files moved into the live dir
	Staged         int    // files copied to staging because live already had content
	Backup         string // where the old memory dir went
}

// LocalSettingsPath is the per-project settings file adopt writes.
func LocalSettingsPath(project string) string {
	return filepath.Join(project, ".claude", "settings.local.json")
}

// IsAdopted reports whether the project already points at the live dir for key.
func IsAdopted(cfg *config.Config, project, key string) bool {
	return settings.GetString(LocalSettingsPath(project), "autoMemoryDirectory") == cfg.LiveDirTilde(key)
}

// Adopt switches project to the live memory dir for key (derived when empty).
func Adopt(cfg *config.Config, project, key string) (*Outcome, error) {
	abs, err := filepath.Abs(project)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", abs)
	}
	if key == "" {
		key, _ = projectkey.KeyForPath(abs)
	}
	if !projectkey.ValidKey(key) {
		return nil, fmt.Errorf("invalid key %q", key)
	}
	out := &Outcome{Key: key, SettingsPath: LocalSettingsPath(abs)}

	changed, err := settings.Set(out.SettingsPath, map[string]any{"autoMemoryDirectory": cfg.LiveDirTilde(key)})
	if err != nil {
		return nil, err
	}
	out.SettingsChange = changed
	if err := excludeLocalSettings(abs); err != nil {
		logx.Warnf("could not add settings.local.json to git exclude: %v", err)
	}

	live := cfg.LiveDir(key)
	if err := os.MkdirAll(live, 0o755); err != nil {
		return nil, err
	}

	// Migrate old memory from every slug dir this path maps to.
	for _, slugDir := range importer.SlugDirsForPath(abs) {
		mem := filepath.Join(slugDir, "memory")
		files := memoryFiles(mem)
		if len(files) == 0 {
			continue
		}
		backup := filepath.Join(config.BackupDir(), filepath.Base(slugDir), time.Now().UTC().Format("20060102T150405Z"))
		if err := copyTree(mem, backup); err != nil {
			return nil, fmt.Errorf("backup %s: %w", mem, err)
		}
		out.Backup = backup
		if len(memoryFiles(live)) == 0 {
			for _, rel := range files {
				if err := moveFile(filepath.Join(mem, rel), filepath.Join(live, rel)); err != nil {
					return nil, err
				}
				out.Migrated++
			}
			logx.Infof("moved %d memory files from %s into %s", len(files), mem, live)
		} else {
			n, err := importer.Snapshot(cfg, key, mem, filepath.Base(slugDir), abs)
			if err != nil {
				return nil, err
			}
			out.Staged += n
			logx.Warnf("live memory for %s already exists; the %d local files were staged under staging/%s/%s. Run: memsync reconcile %s", key, n, key, cfg.Host, key)
		}
		if err := os.RemoveAll(mem); err != nil {
			logx.Warnf("could not remove old memory dir %s: %v", mem, err)
		}
	}
	return out, nil
}

// AutoAdopt is called from the SessionStart hook. It only adopts projects
// that have a git remote, so random directories never get a local key.
func AutoAdopt(cfg *config.Config, cwd string) (*Outcome, bool, error) {
	if !cfg.AutoAdopt || cwd == "" {
		return nil, false, nil
	}
	if !gitx.IsRepo(cwd) {
		return nil, false, nil
	}
	top, err := gitx.TopLevel(cwd)
	if err != nil {
		return nil, false, nil
	}
	key, fromRemote := projectkey.KeyForPath(top)
	if !fromRemote {
		return nil, false, nil
	}
	if IsAdopted(cfg, top, key) {
		return nil, false, nil
	}
	out, err := Adopt(cfg, top, key)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func excludeLocalSettings(project string) error {
	if !gitx.IsRepo(project) {
		return nil
	}
	gd, err := gitx.GitDir(project)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(project, gd)
	}
	p := filepath.Join(gd, "info", "exclude")
	b, _ := os.ReadFile(p)
	const line = ".claude/settings.local.json"
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) == line {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	s := string(b)
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return os.WriteFile(p, []byte(s+line+"\n"), 0o644)
}

// memoryFiles lists relative paths of memory files (topic files and MEMORY.md).
func memoryFiles(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		if d.Name() == "MEMORY.md" || memfiles.IsTopicFile(d.Name()) || !strings.HasSuffix(d.Name(), ".md") {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, rel)
		}
		return nil
	})
	return out
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(src, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		return os.WriteFile(out, b, 0o644)
	})
}

func moveFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		return err
	}
	return os.Remove(src)
}
