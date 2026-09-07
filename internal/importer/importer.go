// Package importer captures each machine's existing memory into per-host
// staging directories in the repo, losslessly and without conflicts.
package importer

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"memsync/internal/config"
	"memsync/internal/gitx"
	"memsync/internal/globalmirror"
	"memsync/internal/logx"
	"memsync/internal/memfiles"
	"memsync/internal/projectkey"
)

// Project is one Claude Code project directory that holds memory.
type Project struct {
	Slug     string // directory name under ~/.claude/projects
	Dir      string // absolute path of that directory
	MemDir   string // Dir/memory
	Cwd      string // recovered project path, "" if unknown
	Key      string // project key, or _unresolved/<slug>
	Resolved bool   // Cwd exists on disk
	Files    int    // memory files present
}

// UnresolvedPrefix marks staging entries whose project could not be identified.
const UnresolvedPrefix = "_unresolved/"

// Manifest is written next to each imported snapshot.
type Manifest struct {
	Slug       string            `json:"slug"`
	Cwd        string            `json:"cwd"`
	Key        string            `json:"key"`
	Host       string            `json:"host"`
	ImportedAt time.Time         `json:"imported_at"`
	Mtimes     map[string]string `json:"mtimes"` // rel path -> RFC3339 mtime
}

// ManifestName is the manifest file name inside a snapshot directory.
const ManifestName = ".memsync-source.json"

// Discover lists project dirs that contain memory files. maps overrides
// slug -> key for projects whose path no longer exists.
func Discover(maps map[string]string) ([]Project, error) {
	entries, err := os.ReadDir(config.ProjectsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Project
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := Project{Slug: e.Name(), Dir: filepath.Join(config.ProjectsDir(), e.Name())}
		p.MemDir = filepath.Join(p.Dir, "memory")
		p.Files = countMemoryFiles(p.MemDir)
		if p.Files == 0 {
			continue
		}
		p.Cwd = projectkey.CwdFromSessions(p.Dir)
		if p.Cwd == "" {
			p.Cwd = projectkey.DecodeSlug(p.Slug)
		}
		if p.Cwd != "" {
			if st, err := os.Stat(p.Cwd); err == nil && st.IsDir() {
				p.Resolved = true
			}
		}
		switch {
		case maps[p.Slug] != "":
			p.Key = maps[p.Slug]
		case p.Resolved:
			p.Key, _ = projectkey.KeyForPath(p.Cwd)
		default:
			p.Key = UnresolvedPrefix + p.Slug
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out, nil
}

func countMemoryFiles(dir string) int {
	n := 0
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			n++
		}
		return nil
	})
	return n
}

// SlugDirsForPath returns the Claude project dirs that a project path maps to
// (the repo root's slug and the path's own slug).
func SlugDirsForPath(path string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		s := projectkey.Slugify(p)
		if !seen[s] {
			seen[s] = true
			out = append(out, filepath.Join(config.ProjectsDir(), s))
		}
	}
	if top, err := gitx.TopLevel(path); err == nil && top != "" {
		add(top)
	}
	add(filepath.Clean(path))
	return out
}

// Snapshot copies memDir into staging/<key>/<host>/, stamping topic files
// with memsync_host and memsync_mtime and writing a manifest. Returns the
// number of files copied.
func Snapshot(cfg *config.Config, key, memDir, slug, cwd string) (int, error) {
	dst := filepath.Join(cfg.StagingDir(key), cfg.Host)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, err
	}
	man := Manifest{Slug: slug, Cwd: cwd, Key: key, Host: cfg.Host, ImportedAt: time.Now().UTC(), Mtimes: map[string]string{}}
	n := 0
	err := filepath.WalkDir(memDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		rel, err := filepath.Rel(memDir, p)
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		mt := info.ModTime().UTC().Format(time.RFC3339)
		man.Mtimes[filepath.ToSlash(rel)] = mt
		if memfiles.IsTopicFile(d.Name()) {
			b = memfiles.WithFields(b, map[string]string{"memsync_host": cfg.Host, "memsync_mtime": mt})
		}
		out := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(out, b, 0o644); err != nil {
			return err
		}
		n++
		return nil
	})
	if err != nil {
		return n, err
	}
	mb, _ := json.MarshalIndent(man, "", "  ")
	return n, os.WriteFile(filepath.Join(dst, ManifestName), append(mb, '\n'), 0o644)
}

// SnapshotGlobal copies ~/.claude/CLAUDE.md and rules/ into staging/global/<host>/.
func SnapshotGlobal(cfg *config.Config) (int, error) {
	src := config.ClaudeDir()
	files := globalmirror.Files(src)
	if len(files) == 0 {
		return 0, nil
	}
	dst := filepath.Join(cfg.RepoDir(), "staging", "global", cfg.Host)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, err
	}
	man := Manifest{Key: "global", Host: cfg.Host, ImportedAt: time.Now().UTC(), Mtimes: map[string]string{}}
	for _, rel := range files {
		p := filepath.Join(src, filepath.FromSlash(rel))
		b, err := os.ReadFile(p)
		if err != nil {
			return 0, err
		}
		st, _ := os.Stat(p)
		man.Mtimes[rel] = st.ModTime().UTC().Format(time.RFC3339)
		out := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return 0, err
		}
		if err := os.WriteFile(out, b, 0o644); err != nil {
			return 0, err
		}
	}
	mb, _ := json.MarshalIndent(man, "", "  ")
	return len(files), os.WriteFile(filepath.Join(dst, ManifestName), append(mb, '\n'), 0o644)
}

// Result of an import run.
type Result struct {
	Projects []Project
	Copied   map[string]int // key -> files
	Global   int
}

// ImportAll snapshots every discovered project and the global memory.
func ImportAll(cfg *config.Config, maps map[string]string) (*Result, error) {
	projects, err := Discover(maps)
	if err != nil {
		return nil, err
	}
	res := &Result{Projects: projects, Copied: map[string]int{}}
	for _, p := range projects {
		if !projectkey.ValidKey(p.Key) {
			return nil, fmt.Errorf("invalid key %q for %s", p.Key, p.Slug)
		}
		n, err := Snapshot(cfg, p.Key, p.MemDir, p.Slug, p.Cwd)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", p.Slug, err)
		}
		res.Copied[p.Key] += n
		if strings.HasPrefix(p.Key, UnresolvedPrefix) {
			logx.Warnf("%s: project path unknown; staged as %s. Re-run with --map %s=<host/owner/repo> or git mv it later", p.Slug, p.Key, p.Slug)
		} else {
			logx.Infof("%s: %d files -> staging/%s/%s", p.Slug, n, p.Key, cfg.Host)
		}
	}
	g, err := SnapshotGlobal(cfg)
	if err != nil {
		return nil, err
	}
	res.Global = g
	if g > 0 {
		logx.Infof("global: %d files -> staging/global/%s", g, cfg.Host)
	}
	return res, nil
}

// ImportOne snapshots the memory of a single project path under key.
func ImportOne(cfg *config.Config, path, key string) (int, error) {
	if key == "" {
		key, _ = projectkey.KeyForPath(path)
	}
	if !projectkey.ValidKey(key) {
		return 0, fmt.Errorf("invalid key %q", key)
	}
	total := 0
	for _, dir := range SlugDirsForPath(path) {
		mem := filepath.Join(dir, "memory")
		if countMemoryFiles(mem) == 0 {
			continue
		}
		n, err := Snapshot(cfg, key, mem, filepath.Base(dir), path)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// LoadManifest reads the manifest of a snapshot dir, if any.
func LoadManifest(dir string) *Manifest {
	b, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		return nil
	}
	var m Manifest
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}
