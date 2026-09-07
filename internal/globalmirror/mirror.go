// Package globalmirror keeps ~/.claude/CLAUDE.md and ~/.claude/rules/ in
// sync with the repo's global/ directory using a three-way comparison
// against the hashes recorded at the last sync.
package globalmirror

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Result summarises what a mirror pass did.
type Result struct {
	ToRepo    []string // copied local -> repo
	ToLocal   []string // copied repo -> local
	Deleted   []string // deleted on one side to match the other
	Conflicts []string // both changed; loser saved under conflicts dir
}

// Changed reports whether any file moved.
func (r Result) Changed() bool {
	return len(r.ToRepo)+len(r.ToLocal)+len(r.Deleted)+len(r.Conflicts) > 0
}

// tracked returns the relative paths of global memory files under root.
func tracked(root string) map[string]struct{} {
	out := map[string]struct{}{}
	if st, err := os.Stat(filepath.Join(root, "CLAUDE.md")); err == nil && !st.IsDir() {
		out["CLAUDE.md"] = struct{}{}
	}
	rules := filepath.Join(root, "rules")
	_ = filepath.WalkDir(rules, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		out[filepath.ToSlash(rel)] = struct{}{}
		return nil
	})
	return out
}

func hashFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

func mtime(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.ModTime().UnixNano()
}

// Sync reconciles localRoot (the Claude dir) with repoRoot (repo/global).
// hashes is the per-file state from the last sync and is updated in place.
// Losers of two-sided conflicts are written under conflictsDir.
func Sync(localRoot, repoRoot string, hashes map[string]string, conflictsDir string) (Result, error) {
	var res Result
	local := tracked(localRoot)
	repo := tracked(repoRoot)
	union := map[string]struct{}{}
	for k := range local {
		union[k] = struct{}{}
	}
	for k := range repo {
		union[k] = struct{}{}
	}
	for k := range hashes {
		union[k] = struct{}{}
	}
	rels := make([]string, 0, len(union))
	for k := range union {
		rels = append(rels, k)
	}
	sort.Strings(rels)

	for _, rel := range rels {
		lp := filepath.Join(localRoot, filepath.FromSlash(rel))
		rp := filepath.Join(repoRoot, filepath.FromSlash(rel))
		ha, hb, hl := "", "", hashes[rel]
		if _, ok := local[rel]; ok {
			ha = hashFile(lp)
		}
		if _, ok := repo[rel]; ok {
			hb = hashFile(rp)
		}
		set := func(h string) {
			if h == "" {
				delete(hashes, rel)
			} else {
				hashes[rel] = h
			}
		}
		switch {
		case ha == hb:
			set(ha)
		case hb == hl: // repo untouched since last sync: local side wins
			if ha == "" {
				if err := os.Remove(rp); err != nil && !os.IsNotExist(err) {
					return res, err
				}
				res.Deleted = append(res.Deleted, "repo:"+rel)
			} else {
				if err := copyFile(lp, rp); err != nil {
					return res, err
				}
				res.ToRepo = append(res.ToRepo, rel)
			}
			set(ha)
		case ha == hl: // local untouched: repo side wins
			if hb == "" {
				if err := os.Remove(lp); err != nil && !os.IsNotExist(err) {
					return res, err
				}
				res.Deleted = append(res.Deleted, "local:"+rel)
			} else {
				if err := copyFile(rp, lp); err != nil {
					return res, err
				}
				res.ToLocal = append(res.ToLocal, rel)
			}
			set(hb)
		default: // both changed
			localWins := true
			switch {
			case ha == "":
				localWins = false
			case hb == "":
				localWins = true
			default:
				localWins = mtime(lp) >= mtime(rp)
			}
			if localWins {
				if hb != "" {
					if err := copyFile(rp, filepath.Join(conflictsDir, "global", filepath.FromSlash(rel))); err != nil {
						return res, err
					}
				}
				if err := copyFile(lp, rp); err != nil {
					return res, err
				}
				set(ha)
			} else {
				if ha != "" {
					if err := copyFile(lp, filepath.Join(conflictsDir, "global", filepath.FromSlash(rel))); err != nil {
						return res, err
					}
				}
				if err := copyFile(rp, lp); err != nil {
					return res, err
				}
				set(hb)
			}
			res.Conflicts = append(res.Conflicts, rel)
		}
	}
	return res, nil
}

// Files lists the global memory files present under root (relative, slash paths).
func Files(root string) []string {
	m := tracked(root)
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
