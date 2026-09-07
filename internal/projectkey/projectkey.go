// Package projectkey derives a machine-independent identity for a project
// and recovers project paths from Claude Code's per-project directories.
package projectkey

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"memsync/internal/gitx"
)

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]+`)

// NormalizeRemote turns any common git URL form into host/owner/repo, lowercased.
//
//	git@github.com:TurinAI/x.git      -> github.com/turinai/x
//	ssh://git@github.com/TurinAI/x    -> github.com/turinai/x
//	https://github.com/TurinAI/x.git/ -> github.com/turinai/x
func NormalizeRemote(url string) (string, error) {
	u := strings.TrimSpace(url)
	if u == "" {
		return "", errors.New("empty remote url")
	}
	// scp-like syntax: [user@]host:path
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	} else if i := strings.Index(u, ":"); i >= 0 && !strings.Contains(u[:i], "/") {
		u = u[:i] + "/" + u[i+1:]
	}
	if i := strings.Index(u, "@"); i >= 0 && !strings.Contains(u[:i], "/") {
		u = u[i+1:]
	}
	u = strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git")
	u = strings.TrimSuffix(u, "/")
	// strip port
	if i := strings.Index(u, "/"); i >= 0 {
		host := u[:i]
		if j := strings.LastIndex(host, ":"); j >= 0 {
			host = host[:j]
		}
		u = host + u[i:]
	}
	u = strings.ToLower(u)
	parts := strings.Split(u, "/")
	clean := parts[:0]
	for _, p := range parts {
		if p != "" && p != "." && p != ".." {
			clean = append(clean, p)
		}
	}
	if len(clean) < 2 {
		return "", errors.New("cannot parse remote url: " + url)
	}
	return strings.Join(clean, "/"), nil
}

// LocalKey builds a key for a directory without a usable git remote.
func LocalKey(path string) string {
	base := filepath.Base(filepath.Clean(path))
	base = strings.Trim(nonAlnum.ReplaceAllString(strings.ToLower(base), "-"), "-")
	if base == "" {
		base = "root"
	}
	return "local/" + base
}

// KeyForPath returns the project key for a directory: the normalized origin
// remote of the enclosing git repo, else a local key. fromRemote says which.
func KeyForPath(path string) (key string, fromRemote bool) {
	if gitx.IsRepo(path) {
		if url := gitx.RemoteURL(path); url != "" {
			if k, err := NormalizeRemote(url); err == nil {
				return k, true
			}
		}
		if top, err := gitx.TopLevel(path); err == nil {
			return LocalKey(top), false
		}
	}
	return LocalKey(path), false
}

// ValidKey reports whether k is a safe relative path made of simple segments.
func ValidKey(k string) bool {
	if k == "" || strings.HasPrefix(k, "/") || strings.Contains(k, "\\") || strings.Contains(k, "..") {
		return false
	}
	for _, seg := range strings.Split(k, "/") {
		if seg == "" || seg == "." {
			return false
		}
	}
	return true
}

// Slugify mirrors Claude Code's project directory naming: every run of
// non-alphanumeric characters becomes a single "-".
func Slugify(path string) string { return nonAlnum.ReplaceAllString(path, "-") }

// CwdFromSessions scans session .jsonl files in a Claude project dir for a
// "cwd" field and returns the most common value.
func CwdFromSessions(projectDir string) string {
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		return ""
	}
	counts := map[string]int{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if cwd := cwdFromFile(filepath.Join(projectDir, e.Name())); cwd != "" {
			counts[cwd]++
		}
	}
	best, bestN := "", 0
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if counts[k] > bestN {
			best, bestN = k, counts[k]
		}
	}
	return best
}

func cwdFromFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for i := 0; sc.Scan() && i < 50; i++ {
		var rec struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Cwd != "" {
			return rec.Cwd
		}
	}
	return ""
}

// DecodeSlug tries to recover a path from a slug by walking the filesystem:
// at each level it picks the directory entry whose own slug is the longest
// prefix of the remaining slug. Returns "" if no full match exists.
func DecodeSlug(slug string) string {
	var root, rest string
	switch {
	case strings.HasPrefix(slug, "-"):
		root, rest = "/", slug[1:]
	case len(slug) > 3 && slug[1] == '-' && slug[2] == '-' && isLetter(slug[0]):
		root, rest = string(slug[0])+`:\`, slug[3:]
	case runtime.GOOS == "windows" && len(slug) > 2 && slug[1] == '-' && isLetter(slug[0]):
		root, rest = string(slug[0])+`:\`, slug[2:]
	default:
		return ""
	}
	return walk(root, rest)
}

func isLetter(c byte) bool { return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') }

func walk(dir, rest string) string {
	if rest == "" {
		return dir
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	type cand struct {
		name string
		n    int
	}
	var cands []cand
	for _, e := range entries {
		if !e.IsDir() {
			// follow symlinks such as /var -> /private/var on macOS
			if st, err := os.Stat(filepath.Join(dir, e.Name())); err != nil || !st.IsDir() {
				continue
			}
		}
		s := Slugify(e.Name())
		if s == rest {
			cands = append(cands, cand{e.Name(), len(s) + 1})
		} else if strings.HasPrefix(rest, s+"-") {
			cands = append(cands, cand{e.Name(), len(s) + 1})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].n > cands[j].n })
	for _, c := range cands {
		next := ""
		if c.n-1 < len(rest) {
			next = rest[c.n:]
		}
		if p := walk(filepath.Join(dir, c.name), next); p != "" {
			return p
		}
	}
	return ""
}
