// Package memfiles understands Claude Code auto-memory files: YAML-ish
// frontmatter, timestamps, and the MEMORY.md index.
package memfiles

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Limits Claude Code applies when loading MEMORY.md.
const (
	IndexMaxLines = 200
	IndexMaxBytes = 25 * 1024
)

// File is a memory topic file.
type File struct {
	Name    string // file name, e.g. feedback-testing.md
	Content []byte
}

var (
	fmDelim     = []byte("---")
	keyLineRe   = regexp.MustCompile(`(?m)^\s*([A-Za-z_][A-Za-z0-9_-]*):[ \t]*(.*?)[ \t]*$`)
	indexLinkRe = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	markerRe    = regexp.MustCompile(`(?m)^(<{7}|={7}|>{7})( |$)`)
)

// SplitFrontmatter separates the frontmatter block (without delimiters) from
// the body. ok is false when the file has no frontmatter.
func SplitFrontmatter(content []byte) (fm, body []byte, ok bool) {
	c := bytes.TrimPrefix(content, []byte("\xEF\xBB\xBF"))
	if !bytes.HasPrefix(c, fmDelim) {
		return nil, content, false
	}
	rest := c[len(fmDelim):]
	if len(rest) > 0 && rest[0] == '\r' {
		rest = rest[1:]
	}
	if len(rest) == 0 || rest[0] != '\n' {
		return nil, content, false
	}
	rest = rest[1:]
	// find closing delimiter on its own line
	idx := 0
	for {
		nl := bytes.IndexByte(rest[idx:], '\n')
		var line []byte
		if nl < 0 {
			line = rest[idx:]
		} else {
			line = rest[idx : idx+nl]
		}
		if bytes.Equal(bytes.TrimRight(line, "\r"), fmDelim) {
			fm = rest[:idx]
			if nl < 0 {
				return fm, nil, true
			}
			return fm, rest[idx+nl+1:], true
		}
		if nl < 0 {
			return nil, content, false
		}
		idx += nl + 1
	}
}

// Field returns the value of a key found anywhere in the frontmatter
// (top level or nested under metadata:), or "".
func Field(content []byte, key string) string {
	fm, _, ok := SplitFrontmatter(content)
	if !ok {
		return ""
	}
	for _, m := range keyLineRe.FindAllSubmatch(fm, -1) {
		if string(m[1]) == key {
			v := strings.TrimSpace(string(m[2]))
			v = strings.Trim(v, `"'`)
			return v
		}
	}
	return ""
}

// WithFields returns content with the given keys set at the top level of the
// frontmatter (replacing existing top-level values). Files without frontmatter
// get a minimal block. Keys are written in sorted order for determinism.
func WithFields(content []byte, kv map[string]string) []byte {
	fm, body, ok := SplitFrontmatter(content)
	var lines []string
	if ok {
		for _, l := range strings.Split(strings.TrimRight(string(fm), "\n"), "\n") {
			keep := true
			for k := range kv {
				if strings.HasPrefix(l, k+":") {
					keep = false
				}
			}
			if keep {
				lines = append(lines, l)
			}
		}
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		lines = append(lines, k+": "+kv[k])
	}
	var out bytes.Buffer
	out.WriteString("---\n")
	out.WriteString(strings.Join(lines, "\n"))
	out.WriteString("\n---\n")
	if !ok {
		out.WriteString("\n")
	}
	out.Write(body)
	return out.Bytes()
}

// ParseTime accepts RFC3339 and a few lenient variants.
func ParseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// EffectiveTime is the best-known time of a fact: the modified field written
// by Claude Code, else the mtime captured by memsync at import.
func EffectiveTime(content []byte) (time.Time, bool) {
	for _, k := range []string{"modified", "memsync_mtime"} {
		if t, ok := ParseTime(Field(content, k)); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

// HasConflictMarkers reports git conflict markers at line starts.
func HasConflictMarkers(content []byte) bool { return markerRe.Match(content) }

// IndexEntry is one line of MEMORY.md.
type IndexEntry struct {
	Raw    string
	Target string // link target file name, "" for non-link lines
}

// ParseIndex splits MEMORY.md into entries.
func ParseIndex(content []byte) []IndexEntry {
	var out []IndexEntry
	for _, l := range strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n") {
		e := IndexEntry{Raw: l}
		if m := indexLinkRe.FindStringSubmatch(l); m != nil {
			e.Target = m[1]
		}
		out = append(out, e)
	}
	return out
}

// DedupeIndex removes repeated link lines (keeping the last occurrence of
// each target) and repeated identical non-empty lines. It also collapses
// runs of blank lines. Returns the new content and whether it changed.
func DedupeIndex(content []byte) ([]byte, bool) {
	entries := ParseIndex(content)
	lastForTarget := map[string]int{}
	lastForRaw := map[string]int{}
	for i, e := range entries {
		if e.Target != "" {
			lastForTarget[e.Target] = i
		} else if strings.TrimSpace(e.Raw) != "" {
			lastForRaw[e.Raw] = i
		}
	}
	var lines []string
	prevBlank := false
	for i, e := range entries {
		if e.Target != "" && lastForTarget[e.Target] != i {
			continue
		}
		if e.Target == "" && strings.TrimSpace(e.Raw) != "" && lastForRaw[e.Raw] != i {
			continue
		}
		blank := strings.TrimSpace(e.Raw) == ""
		if blank && prevBlank {
			continue
		}
		prevBlank = blank
		lines = append(lines, e.Raw)
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return []byte(out), out != string(content)
}

// IndexLine renders one index line for a topic file from its frontmatter.
func IndexLine(f File) string {
	name := Field(f.Content, "name")
	if name == "" {
		name = strings.TrimSuffix(f.Name, ".md")
	}
	desc := Field(f.Content, "description")
	if desc == "" {
		return fmt.Sprintf("- [%s](%s)", name, f.Name)
	}
	return fmt.Sprintf("- [%s](%s) — %s", name, f.Name, desc)
}

// BuildIndex creates a MEMORY.md from topic files, newest first.
func BuildIndex(files []File) []byte {
	sorted := append([]File{}, files...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ti, _ := EffectiveTime(sorted[i].Content)
		tj, _ := EffectiveTime(sorted[j].Content)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return sorted[i].Name < sorted[j].Name
	})
	var b strings.Builder
	b.WriteString("# Memory index\n\n")
	for _, f := range sorted {
		if f.Name == "MEMORY.md" {
			continue
		}
		b.WriteString(IndexLine(f))
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// CheckIndexLimits reports line and byte counts and whether either exceeds
// what Claude Code loads.
func CheckIndexLimits(content []byte) (lines, size int, over bool) {
	lines = bytes.Count(content, []byte("\n"))
	if len(content) > 0 && !bytes.HasSuffix(content, []byte("\n")) {
		lines++
	}
	size = len(content)
	return lines, size, lines > IndexMaxLines || size > IndexMaxBytes
}

// IsTopicFile reports whether a name is a memory topic file (not the index).
func IsTopicFile(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".md") && name != "MEMORY.md"
}
