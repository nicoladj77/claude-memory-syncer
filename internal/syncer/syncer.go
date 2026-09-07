// Package syncer moves memory between the local clone and the remote:
// commit, fetch, merge with memory-aware conflict resolution, push, and
// the global mirror on both sides of the merge.
package syncer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"memsync/internal/config"
	"memsync/internal/gitx"
	"memsync/internal/globalmirror"
	"memsync/internal/lock"
	"memsync/internal/logx"
	"memsync/internal/memfiles"
)

// Options tune a sync run.
type Options struct {
	Throttle time.Duration // skip if the last sync finished more recently than this
	NoPush   bool          // commit and merge but do not push (tests, offline)
	Message  string        // commit message override
}

const gitattributes = "**/MEMORY.md merge=union\n* -text\n"

// EnsureRepoFiles writes the repo-level files memsync relies on.
func EnsureRepoFiles(repoDir string) (changed bool, err error) {
	p := filepath.Join(repoDir, ".gitattributes")
	if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), "merge=union") {
		return false, nil
	}
	if err := os.WriteFile(p, []byte(gitattributes), 0o644); err != nil {
		return false, err
	}
	readme := filepath.Join(repoDir, "README.md")
	if _, err := os.Stat(readme); os.IsNotExist(err) {
		_ = os.WriteFile(readme, []byte("# Claude memory\n\nManaged by memsync. Do not hand-edit while sessions are running.\n"), 0o644)
	}
	for _, d := range []string{"projects", "global", "staging", "conflicts", "reconcile"} {
		_ = os.MkdirAll(filepath.Join(repoDir, d), 0o755)
		keep := filepath.Join(repoDir, d, ".gitkeep")
		if _, err := os.Stat(keep); os.IsNotExist(err) {
			_ = os.WriteFile(keep, nil, 0o644)
		}
	}
	return true, nil
}

// ErrThrottled means the sync was skipped because one ran recently.
var ErrThrottled = errors.New("sync skipped: ran recently")

// Sync performs one full sync cycle.
func Sync(cfg *config.Config, opts Options) error {
	state, err := config.LoadState()
	if err != nil {
		return err
	}
	if opts.Throttle > 0 && !state.LastSync.IsZero() && time.Since(state.LastSync) < opts.Throttle {
		return ErrThrottled
	}
	release, err := lock.Acquire(config.LockPath(), 5*time.Minute)
	if err != nil {
		return err
	}
	defer release()

	repo := cfg.RepoDir()
	if !gitx.IsRepo(repo) {
		return fmt.Errorf("%s is not a git repository; run memsync init", repo)
	}
	if gitx.MergeInProgress(repo) {
		logx.Warnf("aborting a merge left behind by a previous run")
		gitx.AbortMerge(repo)
	}
	if _, err := EnsureRepoFiles(repo); err != nil {
		return err
	}

	// 1. local global memory -> repo
	conflicts := cfg.ConflictsDir()
	res, err := globalmirror.Sync(config.ClaudeDir(), cfg.GlobalDir(), state.MirrorHashes, conflicts)
	if err != nil {
		return fmt.Errorf("global mirror: %w", err)
	}
	logMirror(res)

	// 2. commit local changes
	msg := opts.Message
	if msg == "" {
		msg = fmt.Sprintf("%s %s", cfg.Host, time.Now().UTC().Format(time.RFC3339))
	}
	if committed, err := gitx.CommitAll(repo, msg); err != nil {
		return err
	} else if committed {
		logx.Debugf("committed local changes")
	}

	// 3. fetch; offline is not an error
	online := true
	if err := gitx.Fetch(repo); err != nil {
		logx.Warnf("fetch failed (offline?): %v", err)
		online = false
	}

	// 4-6. merge, resolve, push; retry when someone pushed in between
	if online {
		for attempt := 1; attempt <= 3; attempt++ {
			if gitx.HasRemoteBranch(repo, cfg.Branch) {
				behind, err := gitx.Behind(repo, cfg.Branch)
				if err != nil {
					return err
				}
				if behind {
					if err := mergeRemote(cfg, conflicts); err != nil {
						return err
					}
				}
			}
			if opts.NoPush {
				break
			}
			if err := gitx.Push(repo, cfg.Branch); err != nil {
				if attempt == 3 {
					logx.Warnf("push failed after %d attempts: %v", attempt, err)
					break
				}
				logx.Debugf("push rejected, refetching (attempt %d)", attempt)
				if err := gitx.Fetch(repo); err != nil {
					logx.Warnf("fetch failed: %v", err)
					break
				}
				continue
			}
			break
		}
	}

	// 7. repo global memory -> local
	res, err = globalmirror.Sync(config.ClaudeDir(), cfg.GlobalDir(), state.MirrorHashes, conflicts)
	if err != nil {
		return fmt.Errorf("global mirror: %w", err)
	}
	logMirror(res)
	if res.Changed() {
		// conflicts dir or repo-side changes may need committing on the next run; commit now if cheap
		if _, err := gitx.CommitAll(repo, msg+" (mirror)"); err != nil {
			logx.Warnf("commit after mirror: %v", err)
		} else if online && !opts.NoPush {
			if err := gitx.Push(repo, cfg.Branch); err != nil {
				logx.Warnf("push after mirror: %v", err)
			}
		}
	}

	// 8. sanity
	sanity(cfg)

	state.LastSync = time.Now()
	return state.Save()
}

func logMirror(r globalmirror.Result) {
	for _, f := range r.ToRepo {
		logx.Infof("global: %s -> repo", f)
	}
	for _, f := range r.ToLocal {
		logx.Infof("global: repo -> %s", f)
	}
	for _, f := range r.Deleted {
		logx.Infof("global: deleted %s", f)
	}
	for _, f := range r.Conflicts {
		logx.Warnf("global: both sides changed %s; newer kept, other saved under conflicts/", f)
	}
}

// mergeRemote merges origin/<branch>, resolving conflicts memory-style.
func mergeRemote(cfg *config.Config, conflictsDir string) error {
	repo := cfg.RepoDir()
	paths, err := gitx.Merge(repo, cfg.Branch)
	if err == nil {
		dedupeIndexes(cfg)
		return nil
	}
	if !errors.Is(err, gitx.ErrConflict) {
		gitx.AbortMerge(repo)
		return fmt.Errorf("merge: %w", err)
	}
	for _, p := range paths {
		if err := resolve(cfg, p, conflictsDir); err != nil {
			gitx.AbortMerge(repo)
			return fmt.Errorf("resolve %s: %w", p, err)
		}
	}
	if err := gitx.Commit(repo, fmt.Sprintf("merge origin/%s on %s (memsync resolved %d conflicts)", cfg.Branch, cfg.Host, len(paths))); err != nil {
		gitx.AbortMerge(repo)
		return err
	}
	logx.Infof("merged remote changes, resolved %d conflicted files", len(paths))
	dedupeIndexes(cfg)
	return nil
}

// resolve settles one conflicted path: union for indexes, newest fact wins
// for everything else, loser preserved under conflicts/.
func resolve(cfg *config.Config, rel string, conflictsDir string) error {
	repo := cfg.RepoDir()
	abs := filepath.Join(repo, filepath.FromSlash(rel))
	ours, okO := gitx.StageContent(repo, 2, rel)
	theirs, okT := gitx.StageContent(repo, 3, rel)

	var winner, loser []byte
	var loserTag string
	switch {
	case filepath.Base(rel) == "MEMORY.md" && okO && okT:
		merged, _ := memfiles.DedupeIndex([]byte(strings.TrimRight(string(ours), "\n") + "\n" + string(theirs)))
		winner = merged
	case !okO && !okT:
		return gitx.Add(repo, rel)
	case !okO:
		winner = theirs
	case !okT:
		winner = ours
	default:
		to, okTo := memfiles.EffectiveTime(ours)
		tt, okTt := memfiles.EffectiveTime(theirs)
		if !okTo || !okTt {
			to = gitx.LastCommitTime(repo, "HEAD", rel)
			tt = gitx.LastCommitTime(repo, "MERGE_HEAD", rel)
		}
		if tt.After(to) {
			winner, loser, loserTag = theirs, ours, "local"
		} else {
			winner, loser, loserTag = ours, theirs, "remote"
		}
	}
	if loser != nil {
		lp := filepath.Join(conflictsDir, filepath.FromSlash(rel)+"."+loserTag)
		if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(lp, loser, 0o644); err != nil {
			return err
		}
		logx.Warnf("conflict in %s: kept newer version, older saved to %s", rel, lp)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(abs, winner, 0o644); err != nil {
		return err
	}
	if loser != nil {
		if rc, err := filepath.Rel(repo, conflictsDir); err == nil {
			if err := gitx.Add(repo, rc); err != nil {
				return err
			}
		}
	}
	return gitx.Add(repo, rel)
}

// dedupeIndexes cleans every live MEMORY.md after a union merge.
func dedupeIndexes(cfg *config.Config) {
	root := filepath.Join(cfg.RepoDir(), "projects")
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || info.Name() != "MEMORY.md" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if out, changed := memfiles.DedupeIndex(b); changed {
			_ = os.WriteFile(p, out, 0o644)
			logx.Infof("deduplicated %s", p)
		}
		return nil
	})
	if _, err := gitx.CommitAll(cfg.RepoDir(), "dedupe memory indexes ("+cfg.Host+")"); err != nil {
		logx.Warnf("commit dedupe: %v", err)
	}
}

// sanity warns about anything that would hurt Claude at load time.
func sanity(cfg *config.Config) {
	for _, sub := range []string{"projects", "global"} {
		root := filepath.Join(cfg.RepoDir(), sub)
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".md") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			if memfiles.HasConflictMarkers(b) {
				logx.Errorf("conflict markers present in %s; fix by hand", p)
			}
			if info.Name() == "MEMORY.md" {
				if l, s, over := memfiles.CheckIndexLimits(b); over {
					logx.Warnf("%s has %d lines / %d bytes; Claude loads only the first %d lines or %d bytes", p, l, s, memfiles.IndexMaxLines, memfiles.IndexMaxBytes)
				}
			}
			return nil
		})
	}
}

// CommitAndPush is used by import/reconcile/adopt after they wrote files.
func CommitAndPush(cfg *config.Config, msg string) error {
	return Sync(cfg, Options{Message: msg})
}
