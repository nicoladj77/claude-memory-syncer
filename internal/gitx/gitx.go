// Package gitx is a thin wrapper around the git CLI.
package gitx

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Identity used for commits so the tool works without a global git identity.
var identityArgs = []string{
	"-c", "user.name=memsync",
	"-c", "user.email=memsync@localhost",
	"-c", "core.autocrlf=false",
	"-c", "merge.conflictstyle=merge",
}

// Run executes git in dir and returns trimmed stdout.
func Run(dir string, args ...string) (string, error) {
	full := append(append([]string{}, identityArgs...), args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		return strings.TrimSpace(out.String()), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// Available reports whether git is on PATH.
func Available() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// IsRepo reports whether dir is inside a git work tree.
func IsRepo(dir string) bool {
	out, err := Run(dir, "rev-parse", "--is-inside-work-tree")
	return err == nil && out == "true"
}

// TopLevel returns the work tree root for dir.
func TopLevel(dir string) (string, error) { return Run(dir, "rev-parse", "--show-toplevel") }

// GitDir returns the .git directory (common dir) for dir, resolving worktrees.
func GitDir(dir string) (string, error) { return Run(dir, "rev-parse", "--git-common-dir") }

// RemoteURL returns the origin URL or "" if none.
func RemoteURL(dir string) string {
	out, err := Run(dir, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return out
}

// IsDirty reports whether the work tree has changes (including untracked).
func IsDirty(dir string) (bool, error) {
	out, err := Run(dir, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return false, err
	}
	return out != "", nil
}

// CommitAll stages everything and commits if there is anything to commit.
func CommitAll(dir, msg string) (bool, error) {
	if _, err := Run(dir, "add", "-A"); err != nil {
		return false, err
	}
	dirty, err := IsDirty(dir)
	if err != nil {
		return false, err
	}
	if !dirty {
		return false, nil
	}
	if _, err := Run(dir, "commit", "-q", "-m", msg); err != nil {
		return false, err
	}
	return true, nil
}

// Fetch fetches origin. Returns ErrOffline-wrapped errors on network failure.
func Fetch(dir string) error {
	_, err := Run(dir, "fetch", "-q", "origin")
	return err
}

// HasRemoteBranch reports whether origin/<branch> exists locally after fetch.
func HasRemoteBranch(dir, branch string) bool {
	_, err := Run(dir, "rev-parse", "--verify", "-q", "refs/remotes/origin/"+branch)
	return err == nil
}

// Behind reports whether HEAD is missing commits from origin/<branch>.
func Behind(dir, branch string) (bool, error) {
	out, err := Run(dir, "rev-list", "--count", "HEAD..origin/"+branch)
	if err != nil {
		return false, err
	}
	n, _ := strconv.Atoi(out)
	return n > 0, nil
}

// ErrConflict signals a merge with unresolved paths.
var ErrConflict = errors.New("merge conflict")

// Merge merges origin/<branch>. On conflict it returns ErrConflict and the
// conflicted paths, leaving the merge in progress for the caller to resolve.
func Merge(dir, branch string) ([]string, error) {
	_, err := Run(dir, "merge", "-q", "--no-edit", "origin/"+branch)
	if err == nil {
		return nil, nil
	}
	out, err2 := Run(dir, "diff", "--name-only", "--diff-filter=U")
	if err2 != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), ErrConflict
}

// MergeInProgress reports whether MERGE_HEAD exists.
func MergeInProgress(dir string) bool {
	_, err := Run(dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
	return err == nil
}

// AbortMerge abandons an in-progress merge.
func AbortMerge(dir string) { _, _ = Run(dir, "merge", "--abort") }

// StageContent returns the content of a path at a merge stage (2 = ours, 3 = theirs).
// ok is false if that side has no such file (delete/modify conflict).
func StageContent(dir string, stage int, path string) ([]byte, bool) {
	cmd := exec.Command("git", "show", fmt.Sprintf(":%d:%s", stage, path))
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	return out, true
}

// LastCommitTime returns the commit time of the last change to path on rev.
func LastCommitTime(dir, rev, path string) time.Time {
	out, err := Run(dir, "log", "-1", "--format=%ct", rev, "--", path)
	if err != nil || out == "" {
		return time.Time{}
	}
	n, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(n, 0).UTC()
}

// Add stages paths.
func Add(dir string, paths ...string) error {
	_, err := Run(dir, append([]string{"add", "--"}, paths...)...)
	return err
}

// Commit commits the index with msg (no-op check is the caller's job).
func Commit(dir, msg string) error {
	_, err := Run(dir, "commit", "-q", "-m", msg)
	return err
}

// Push pushes the branch to origin, setting upstream.
func Push(dir, branch string) error {
	_, err := Run(dir, "push", "-q", "-u", "origin", branch)
	return err
}

// Clone clones url into dir.
func Clone(url, dir string) error {
	cmd := exec.Command("git", "clone", "-q", url, dir)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git clone: %w: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// CurrentBranch returns the checked out branch, or "" when detached/unborn.
func CurrentBranch(dir string) string {
	out, err := Run(dir, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return ""
	}
	return out
}

// HasCommits reports whether HEAD resolves.
func HasCommits(dir string) bool {
	_, err := Run(dir, "rev-parse", "-q", "--verify", "HEAD")
	return err == nil
}
