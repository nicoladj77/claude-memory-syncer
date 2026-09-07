// Package reconcile builds one consolidated memory set from several host
// snapshots: a deterministic pass first, then a Claude-assisted pass that
// produces reviewable decisions, then an explicit apply step.
package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"memsync/internal/config"
	"memsync/internal/importer"
	"memsync/internal/logx"
	"memsync/internal/memfiles"
)

// GlobalKey is the pseudo key for CLAUDE.md + rules.
const GlobalKey = "global"

// Candidate is one input file after the mechanical pass.
type Candidate struct {
	Name     string // name presented to the model and used for output
	OrigName string // name in the snapshot
	Host     string
	Time     time.Time
	HasTime  bool
	Content  []byte
	Hash     string
	AlsoOn   []string // hosts that had byte-identical copies
}

// Decision is one entry of the model's answer.
type Decision struct {
	Action     string   `json:"action"`
	Sources    []string `json:"sources"`
	OutputName string   `json:"output_name,omitempty"`
	Content    string   `json:"content,omitempty"`
	Reason     string   `json:"reason"`
	Evidence   string   `json:"evidence,omitempty"`
}

// Proposal is the model's structured answer.
type Proposal struct {
	Decisions []Decision `json:"decisions"`
	Index     string     `json:"index,omitempty"`
}

// Output is a file in the proposed tree.
type Output struct {
	Name    string
	Content []byte
	From    []string
	Action  string
}

// Report summarises a run.
type Report struct {
	Key        string
	Hosts      []string
	Candidates []Candidate
	Collapsed  []string // notes from the mechanical pass
	Proposal   Proposal
	Outputs    []Output
	Warnings   []string
	UsedLLM    bool
	Index      []byte
}

// Options control a run.
type Options struct {
	NoLLM  bool
	Runner Runner
}

// Runner executes the model call. Implemented by ClaudeRunner; tests stub it.
type Runner interface {
	Run(prompt, schema string) ([]byte, error)
}

var validActions = map[string]bool{"keep": true, "merge": true, "supersede": true, "drop": true, "needs-review": true}

// Sources lists the snapshot dirs for key: staging/<key>/<host> plus the live
// dir (as host "live") when it already has content.
func Sources(cfg *config.Config, key string) (map[string]string, error) {
	out := map[string]string{}
	var staging, live string
	if key == GlobalKey {
		staging = filepath.Join(cfg.RepoDir(), "staging", "global")
		live = cfg.GlobalDir()
	} else {
		staging = cfg.StagingDir(key)
		live = cfg.LiveDir(key)
	}
	entries, _ := os.ReadDir(staging)
	for _, e := range entries {
		if e.IsDir() {
			out[e.Name()] = filepath.Join(staging, e.Name())
		}
	}
	if len(listFiles(live, key == GlobalKey)) > 0 {
		out["live"] = live
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("nothing staged for %s; run memsync import on each machine first", key)
	}
	return out, nil
}

// listFiles returns relative slash paths of reconcilable files under dir.
func listFiles(dir string, global bool) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if global {
			if rel == "CLAUDE.md" || (strings.HasPrefix(rel, "rules/") && strings.HasSuffix(rel, ".md")) {
				out = append(out, rel)
			}
			return nil
		}
		if memfiles.IsTopicFile(d.Name()) && !strings.Contains(rel, "/") {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// Mechanical performs the deterministic pass and returns candidates plus notes.
func Mechanical(cfg *config.Config, key string, sources map[string]string) ([]Candidate, []string, map[string][]byte, error) {
	global := key == GlobalKey
	hosts := make([]string, 0, len(sources))
	for h := range sources {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)

	var all []Candidate
	indexes := map[string][]byte{}
	for _, h := range hosts {
		dir := sources[h]
		man := importer.LoadManifest(dir)
		if b, err := os.ReadFile(filepath.Join(dir, "MEMORY.md")); err == nil {
			indexes[h] = b
		}
		for _, rel := range listFiles(dir, global) {
			b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
			if err != nil {
				return nil, nil, nil, err
			}
			c := Candidate{Name: rel, OrigName: rel, Host: h, Content: b, Hash: hash(b)}
			if t, ok := memfiles.EffectiveTime(b); ok && !global {
				c.Time, c.HasTime = t, true
			} else if man != nil {
				if t, ok := memfiles.ParseTime(man.Mtimes[rel]); ok {
					c.Time, c.HasTime = t, true
				}
			}
			if !c.HasTime {
				if st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err == nil {
					c.Time = st.ModTime().UTC()
				}
			}
			all = append(all, c)
		}
	}

	// 1. collapse byte-identical copies
	var notes []string
	byHash := map[string]int{}
	var uniq []Candidate
	for _, c := range all {
		if i, ok := byHash[c.Hash]; ok {
			uniq[i].AlsoOn = append(uniq[i].AlsoOn, c.Host)
			if c.Time.After(uniq[i].Time) {
				uniq[i].Time = c.Time
			}
			continue
		}
		byHash[c.Hash] = len(uniq)
		uniq = append(uniq, c)
	}
	for _, c := range uniq {
		if len(c.AlsoOn) > 0 {
			notes = append(notes, fmt.Sprintf("%s: identical on %s and %s, kept one copy", c.Name, c.Host, strings.Join(c.AlsoOn, ", ")))
		}
	}

	// 2. same name, different content: newest keeps the name
	byName := map[string][]int{}
	for i, c := range uniq {
		byName[c.Name] = append(byName[c.Name], i)
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		idx := byName[n]
		if len(idx) < 2 {
			continue
		}
		sort.SliceStable(idx, func(a, b int) bool { return uniq[idx[a]].Time.After(uniq[idx[b]].Time) })
		for _, i := range idx[1:] {
			c := &uniq[i]
			ext := filepath.Ext(c.Name)
			stem := strings.TrimSuffix(c.Name, ext)
			c.Name = fmt.Sprintf("%s.superseded-%s%s", stem, c.Host, ext)
			notes = append(notes, fmt.Sprintf("%s: older variant from %s renamed to %s for review", n, c.Host, c.Name))
		}
	}
	sort.SliceStable(uniq, func(a, b int) bool { return uniq[a].Name < uniq[b].Name })
	return uniq, notes, indexes, nil
}

func hash(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Run executes the mechanical pass, optionally the model pass, validates the
// result and writes reconcile/<key>/{REPORT.md,proposed/}.
func Run(cfg *config.Config, key string, opts Options) (*Report, error) {
	sources, err := Sources(cfg, key)
	if err != nil {
		return nil, err
	}
	cands, notes, indexes, err := Mechanical(cfg, key, sources)
	if err != nil {
		return nil, err
	}
	rep := &Report{Key: key, Candidates: cands, Collapsed: notes}
	for h := range sources {
		rep.Hosts = append(rep.Hosts, h)
	}
	sort.Strings(rep.Hosts)

	if opts.NoLLM || len(cands) == 0 {
		for _, c := range cands {
			rep.Proposal.Decisions = append(rep.Proposal.Decisions, Decision{Action: "keep", Sources: []string{c.Name}, Reason: "mechanical pass only"})
		}
	} else {
		if opts.Runner == nil {
			opts.Runner = &ClaudeRunner{Model: cfg.Model}
		}
		rep.UsedLLM = true
		prompt := BuildPrompt(key, cands, indexes)
		raw, err := opts.Runner.Run(prompt, Schema)
		if err != nil {
			return nil, fmt.Errorf("model call: %w", err)
		}
		if err := json.Unmarshal(raw, &rep.Proposal); err != nil {
			return nil, fmt.Errorf("model returned invalid JSON: %w", err)
		}
	}
	if err := materialize(rep, key == GlobalKey); err != nil {
		return nil, err
	}
	if err := writeProposal(cfg, rep); err != nil {
		return nil, err
	}
	return rep, nil
}

// materialize validates decisions and builds the output file set and index.
func materialize(rep *Report, global bool) error {
	byName := map[string]Candidate{}
	for _, c := range rep.Candidates {
		byName[c.Name] = c
	}
	seen := map[string]string{}
	outNames := map[string]bool{}
	var errs []string
	addOut := func(o Output) {
		if outNames[o.Name] {
			errs = append(errs, fmt.Sprintf("output %q produced twice", o.Name))
			return
		}
		if !global && (strings.Contains(o.Name, "/") || !strings.HasSuffix(o.Name, ".md") || o.Name == "MEMORY.md") {
			errs = append(errs, fmt.Sprintf("invalid output name %q", o.Name))
			return
		}
		if memfiles.HasConflictMarkers(o.Content) {
			errs = append(errs, fmt.Sprintf("output %q contains conflict markers", o.Name))
			return
		}
		outNames[o.Name] = true
		rep.Outputs = append(rep.Outputs, o)
	}

	for i, d := range rep.Proposal.Decisions {
		tag := fmt.Sprintf("decision %d (%s)", i+1, d.Action)
		if !validActions[d.Action] {
			errs = append(errs, tag+": unknown action")
			continue
		}
		if len(d.Sources) == 0 {
			errs = append(errs, tag+": no sources")
			continue
		}
		var srcs []Candidate
		bad := false
		for _, s := range d.Sources {
			c, ok := byName[s]
			if !ok {
				errs = append(errs, fmt.Sprintf("%s: unknown source %q", tag, s))
				bad = true
				continue
			}
			if prev, dup := seen[s]; dup {
				errs = append(errs, fmt.Sprintf("%s: source %q already used by %s", tag, s, prev))
				bad = true
				continue
			}
			seen[s] = tag
			srcs = append(srcs, c)
		}
		if bad {
			continue
		}
		newest := srcs[0]
		for _, c := range srcs[1:] {
			if c.Time.After(newest.Time) {
				newest = c
			}
		}
		switch d.Action {
		case "keep":
			for _, c := range srcs {
				addOut(Output{Name: c.Name, Content: c.Content, From: []string{c.Name}, Action: "keep"})
			}
		case "needs-review":
			for _, c := range srcs {
				addOut(Output{Name: c.Name, Content: c.Content, From: []string{c.Name}, Action: "needs-review"})
			}
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("needs review: %s — %s", strings.Join(d.Sources, ", "), d.Reason))
		case "merge":
			if strings.TrimSpace(d.Content) == "" {
				errs = append(errs, tag+": merge without content")
				continue
			}
			name := d.OutputName
			if name == "" {
				name = newest.Name
			}
			content := []byte(d.Content)
			if !strings.HasSuffix(d.Content, "\n") {
				content = append(content, '\n')
			}
			if !global {
				if _, _, ok := memfiles.SplitFrontmatter(content); !ok {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("merged file %s has no frontmatter", name))
				}
			}
			addOut(Output{Name: name, Content: content, From: d.Sources, Action: "merge"})
		case "supersede":
			if len(srcs) < 2 {
				errs = append(errs, tag+": needs at least two sources")
				continue
			}
			winner := newest
			if d.OutputName != "" {
				if c, ok := byName[d.OutputName]; ok {
					winner = c
				}
			}
			addOut(Output{Name: winner.Name, Content: winner.Content, From: d.Sources, Action: "supersede"})
		case "drop":
			if strings.TrimSpace(d.Evidence) == "" {
				errs = append(errs, tag+": drop must quote the newer evidence")
			}
		}
	}
	for _, c := range rep.Candidates {
		if _, ok := seen[c.Name]; !ok {
			errs = append(errs, fmt.Sprintf("candidate %q was not covered by any decision", c.Name))
		}
	}
	if len(errs) > 0 {
		return errors.New("proposal rejected:\n  " + strings.Join(errs, "\n  "))
	}
	sort.SliceStable(rep.Outputs, func(i, j int) bool { return rep.Outputs[i].Name < rep.Outputs[j].Name })

	if !global {
		rep.Index = buildIndex(rep)
	}
	return nil
}

// buildIndex uses the model's index where valid and fills in gaps.
func buildIndex(rep *Report) []byte {
	files := make([]memfiles.File, 0, len(rep.Outputs))
	have := map[string]bool{}
	for _, o := range rep.Outputs {
		files = append(files, memfiles.File{Name: o.Name, Content: o.Content})
		have[o.Name] = true
	}
	if strings.TrimSpace(rep.Proposal.Index) == "" {
		return memfiles.BuildIndex(files)
	}
	var lines []string
	listed := map[string]bool{}
	for _, e := range memfiles.ParseIndex([]byte(rep.Proposal.Index)) {
		if e.Target != "" {
			if !have[e.Target] || listed[e.Target] {
				continue
			}
			listed[e.Target] = true
		}
		lines = append(lines, e.Raw)
	}
	for _, f := range files {
		if !listed[f.Name] {
			lines = append(lines, memfiles.IndexLine(f))
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("index line for %s was missing and has been added", f.Name))
		}
	}
	out, _ := memfiles.DedupeIndex([]byte(strings.Join(lines, "\n") + "\n"))
	if l, s, over := memfiles.CheckIndexLimits(out); over {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("MEMORY.md is %d lines / %d bytes, over Claude's load limit; shorten it before applying", l, s))
	}
	return out
}

func writeProposal(cfg *config.Config, rep *Report) error {
	dir := cfg.ReconcileDir(rep.Key)
	proposed := filepath.Join(dir, "proposed")
	if err := os.RemoveAll(proposed); err != nil {
		return err
	}
	if err := os.MkdirAll(proposed, 0o755); err != nil {
		return err
	}
	for _, o := range rep.Outputs {
		p := filepath.Join(proposed, filepath.FromSlash(o.Name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, o.Content, 0o644); err != nil {
			return err
		}
	}
	if rep.Index != nil {
		if err := os.WriteFile(filepath.Join(proposed, "MEMORY.md"), rep.Index, 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "REPORT.md"), []byte(RenderReport(rep)), 0o644)
}

// RenderReport produces the human-readable decision report.
func RenderReport(rep *Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Reconcile report: %s\n\n", rep.Key)
	fmt.Fprintf(&b, "Generated %s. Sources: %s. Model pass: %v.\n\n", time.Now().UTC().Format(time.RFC3339), strings.Join(rep.Hosts, ", "), rep.UsedLLM)
	fmt.Fprintf(&b, "Inputs: %d candidate files after the mechanical pass. Outputs: %d files.\n\n", len(rep.Candidates), len(rep.Outputs))
	if len(rep.Warnings) > 0 {
		b.WriteString("## Needs your attention\n\n")
		for _, w := range rep.Warnings {
			fmt.Fprintf(&b, "- %s\n", w)
		}
		b.WriteString("\n")
	}
	byName := map[string]Candidate{}
	for _, c := range rep.Candidates {
		byName[c.Name] = c
	}
	describe := func(name string) string {
		c, ok := byName[name]
		if !ok {
			return name
		}
		t := "no timestamp"
		if c.HasTime {
			t = c.Time.Format("2006-01-02")
		}
		hosts := append([]string{c.Host}, c.AlsoOn...)
		return fmt.Sprintf("`%s` (%s, %s)", name, strings.Join(hosts, "+"), t)
	}
	for _, action := range []string{"needs-review", "merge", "supersede", "drop", "keep"} {
		var items []Decision
		for _, d := range rep.Proposal.Decisions {
			if d.Action == action {
				items = append(items, d)
			}
		}
		if len(items) == 0 {
			continue
		}
		fmt.Fprintf(&b, "## %s (%d)\n\n", strings.ToUpper(action[:1])+action[1:], len(items))
		for _, d := range items {
			srcs := make([]string, len(d.Sources))
			for i, s := range d.Sources {
				srcs[i] = describe(s)
			}
			switch action {
			case "keep":
				fmt.Fprintf(&b, "- %s\n", strings.Join(srcs, ", "))
			case "merge":
				fmt.Fprintf(&b, "- **→ `%s`** from %s\n  - %s\n", outputFor(d, byName), strings.Join(srcs, ", "), d.Reason)
			case "supersede":
				fmt.Fprintf(&b, "- **keeps `%s`**, drops the rest of %s\n  - %s\n", outputFor(d, byName), strings.Join(srcs, ", "), d.Reason)
				if d.Evidence != "" {
					fmt.Fprintf(&b, "  - evidence: %s\n", strings.ReplaceAll(strings.TrimSpace(d.Evidence), "\n", " "))
				}
			case "drop":
				fmt.Fprintf(&b, "- **dropped** %s\n  - %s\n  - evidence: %s\n", strings.Join(srcs, ", "), d.Reason, strings.ReplaceAll(strings.TrimSpace(d.Evidence), "\n", " "))
			case "needs-review":
				fmt.Fprintf(&b, "- %s\n  - %s\n  - both files kept as-is; edit or delete in `proposed/` before applying\n", strings.Join(srcs, ", "), d.Reason)
			}
		}
		b.WriteString("\n")
	}
	if len(rep.Collapsed) > 0 {
		b.WriteString("## Mechanical pass\n\n")
		for _, n := range rep.Collapsed {
			fmt.Fprintf(&b, "- %s\n", n)
		}
		b.WriteString("\n")
	}
	b.WriteString("## How to proceed\n\n")
	fmt.Fprintf(&b, "Review and edit files under `reconcile/%s/proposed/`, then run `memsync reconcile %s --apply`.\n", rep.Key, rep.Key)
	return b.String()
}

func outputFor(d Decision, byName map[string]Candidate) string {
	if d.OutputName != "" {
		return d.OutputName
	}
	newest := d.Sources[0]
	for _, s := range d.Sources[1:] {
		if byName[s].Time.After(byName[newest].Time) {
			newest = s
		}
	}
	return newest
}

// HasProposal reports whether a proposed tree exists for key.
func HasProposal(cfg *config.Config, key string) bool {
	st, err := os.Stat(filepath.Join(cfg.ReconcileDir(key), "proposed"))
	return err == nil && st.IsDir()
}

// Apply replaces the live dir with the proposed tree.
func Apply(cfg *config.Config, key string) (int, error) {
	dir := cfg.ReconcileDir(key)
	proposed := filepath.Join(dir, "proposed")
	if !HasProposal(cfg, key) {
		return 0, fmt.Errorf("no proposal for %s; run memsync reconcile %s first", key, key)
	}
	global := key == GlobalKey
	live := cfg.LiveDir(key)
	if global {
		live = cfg.GlobalDir()
	}
	// remove current live files (only the kinds we manage)
	for _, rel := range listFiles(live, global) {
		_ = os.Remove(filepath.Join(live, filepath.FromSlash(rel)))
	}
	if !global {
		_ = os.Remove(filepath.Join(live, "MEMORY.md"))
	}
	n := 0
	err := filepath.WalkDir(proposed, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(proposed, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if memfiles.HasConflictMarkers(b) {
			return fmt.Errorf("%s contains conflict markers", p)
		}
		out := filepath.Join(live, rel)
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
	if err := os.RemoveAll(proposed); err != nil {
		return n, err
	}
	logx.Infof("applied %d files to %s", n, live)
	return n, nil
}

// Keys lists every key with a staging snapshot (excluding global). A key is
// a directory whose immediate children are host snapshots holding files.
func Keys(cfg *config.Config) ([]string, error) {
	root := filepath.Join(cfg.RepoDir(), "staging")
	var keys []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == root {
			return nil
		}
		if d.Name() == "global" && filepath.Dir(p) == root {
			return filepath.SkipDir
		}
		if isSnapshot(p) {
			rel, _ := filepath.Rel(root, filepath.Dir(p))
			keys = append(keys, filepath.ToSlash(rel))
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	sort.Strings(keys)
	uniq := keys[:0]
	for i, k := range keys {
		if i == 0 || k != keys[i-1] {
			uniq = append(uniq, k)
		}
	}
	return uniq, nil
}

// isSnapshot reports whether dir directly contains a manifest or a .md file.
func isSnapshot(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && (e.Name() == importer.ManifestName || strings.HasSuffix(e.Name(), ".md")) {
			return true
		}
	}
	return false
}
