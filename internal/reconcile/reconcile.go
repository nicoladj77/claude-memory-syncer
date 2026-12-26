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
	"path"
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
	Chunks     int // model calls the candidates were split over
	Index      []byte
}

// Options control a run.
type Options struct {
	NoLLM         bool
	Runner        Runner
	MaxChunkFiles int // files per model call; 0 uses the default
	MaxChunkBytes int // candidate bytes per model call; 0 uses the default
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
		parts := chunk(cands, opts.MaxChunkFiles, opts.MaxChunkBytes)
		rep.Chunks = len(parts)
		if len(parts) > 1 {
			logx.Infof("%d files: consolidating in %d parts", len(cands), len(parts))
		}
		var idx []string
		var firstErr error
		failed := 0
		for i, part := range parts {
			p, err := runPart(opts.Runner, key, part, indexes, i+1, len(parts))
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				failed++
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("part %d of %d failed (%v); its %d files were kept unchanged", i+1, len(parts), err, len(part)))
				logx.Warnf("part %d of %d failed: %v", i+1, len(parts), err)
				continue
			}
			rep.Proposal.Decisions = append(rep.Proposal.Decisions, p.Decisions...)
			if t := strings.TrimSpace(p.Index); t != "" {
				idx = append(idx, t)
			}
		}
		if failed == len(parts) {
			return nil, firstErr
		}
		rep.Proposal.Index = combineIndexes(idx)
	}
	if err := materialize(rep, key == GlobalKey); err != nil {
		return nil, err
	}
	if err := writeProposal(cfg, rep); err != nil {
		return nil, err
	}
	return rep, nil
}

// runPart asks the model about one part of the candidate set.
func runPart(r Runner, key string, cands []Candidate, indexes map[string][]byte, part, total int) (Proposal, error) {
	var p Proposal
	if total > 1 {
		logx.Infof("part %d/%d: %d files", part, total, len(cands))
	}
	raw, err := r.Run(BuildChunkPrompt(key, cands, indexes, part, total), Schema)
	if err != nil {
		return p, fmt.Errorf("model call: %w", err)
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("model returned invalid JSON: %w", err)
	}
	return p, nil
}

// combineIndexes joins the index each part returned. Beyond the first part
// only the link lines are kept, so the result has one header.
func combineIndexes(parts []string) string {
	if len(parts) < 2 {
		return strings.Join(parts, "")
	}
	lines := []string{"# Memory index", ""}
	for _, p := range parts {
		for _, e := range memfiles.ParseIndex([]byte(p)) {
			if e.Target != "" {
				lines = append(lines, e.Raw)
			}
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// decisionRank orders competing claims on one source from the most preserving
// to the most destructive. When two decisions claim the same file the safer
// claim wins, so a bookkeeping slip can never silently discard a memory.
var decisionRank = map[string]int{"needs-review": 0, "keep": 1, "merge": 2, "supersede": 3, "drop": 4}

func rankOf(action string) int {
	r, ok := decisionRank[action]
	if !ok {
		return decisionRank["needs-review"]
	}
	return r
}

func decisionTag(i int, d Decision) string {
	return fmt.Sprintf("decision %d (%s)", i+1, d.Action)
}

// resolveOwners picks one decision per source. A source claimed twice is not
// an error: the safer of the two claims takes it and the clash is reported.
func resolveOwners(rep *Report, known map[string]Candidate) (map[string]int, []string) {
	owner := map[string]int{}
	var notes []string
	for i, d := range rep.Proposal.Decisions {
		for _, s := range d.Sources {
			if _, ok := known[s]; !ok {
				continue
			}
			j, taken := owner[s]
			if !taken {
				owner[s] = i
				continue
			}
			win := j
			if rankOf(d.Action) < rankOf(rep.Proposal.Decisions[j].Action) {
				win = i
			}
			owner[s] = win
			notes = append(notes, fmt.Sprintf("%s and %s both claimed %q; %s decides it",
				decisionTag(j, rep.Proposal.Decisions[j]), decisionTag(i, d), s, decisionTag(win, rep.Proposal.Decisions[win])))
		}
	}
	return owner, notes
}

// materialize turns the decisions into the output file set and index. A
// malformed decision is repaired rather than rejected — downgraded to the
// safest action that still fits, and reported as a warning — so one slip in a
// long answer cannot throw away the whole consolidation. Warnings block
// --apply, so every repair still gets a human look.
func materialize(rep *Report, global bool) error {
	byName := map[string]Candidate{}
	for _, c := range rep.Candidates {
		byName[c.Name] = c
	}
	warn := func(format string, a ...any) {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf(format, a...))
	}
	owner, clashes := resolveOwners(rep, byName)
	rep.Warnings = append(rep.Warnings, clashes...)

	seen := map[string]bool{}
	outNames := map[string]bool{}
	addOut := func(o Output) {
		fallback := o.Name
		if len(o.From) > 0 {
			fallback = o.From[0]
		}
		if n := cleanName(o.Name, fallback, global); n != o.Name {
			warn("output name %q is not usable here; written as %s", o.Name, n)
			o.Name = n
		}
		if outNames[o.Name] {
			n := freeName(o.Name, outNames)
			warn("%s was produced twice; the second copy is %s", o.Name, n)
			o.Name = n
		}
		if memfiles.HasConflictMarkers(o.Content) {
			warn("%s still contains conflict markers; fix it before applying", o.Name)
		}
		outNames[o.Name] = true
		rep.Outputs = append(rep.Outputs, o)
	}

	var kept []Decision
	for i := range rep.Proposal.Decisions {
		d := rep.Proposal.Decisions[i]
		tag := decisionTag(i, d)
		action := d.Action
		if !validActions[action] {
			warn("%s: unknown action, treated as needs-review", tag)
			action = "needs-review"
		}
		var srcs []Candidate
		var names []string
		lostAll := len(d.Sources) > 0
		for _, s := range d.Sources {
			c, ok := byName[s]
			if !ok {
				warn("%s: dropped unknown source %q", tag, s)
				continue
			}
			if owner[s] != i {
				continue // already reported by resolveOwners
			}
			if seen[s] {
				continue // repeated inside this decision
			}
			seen[s] = true
			lostAll = false
			srcs = append(srcs, c)
			names = append(names, s)
		}
		if len(srcs) == 0 {
			if !lostAll {
				warn("%s: no usable sources; skipped", tag)
			}
			continue
		}
		newest := srcs[0]
		for _, c := range srcs[1:] {
			if c.Time.After(newest.Time) {
				newest = c
			}
		}

		switch action {
		case "merge":
			switch {
			case strings.TrimSpace(d.Content) == "":
				warn("%s: merge without content; its sources are kept for review", tag)
				action = "needs-review"
			case memfiles.HasConflictMarkers([]byte(d.Content)):
				warn("%s: merged content has conflict markers; its sources are kept for review", tag)
				action = "needs-review"
			case len(names) < len(d.Sources):
				warn("%s: merged file %s no longer covers every source it was written from; check it", tag, mergeName(d, newest))
			}
		case "supersede":
			win := d.OutputName
			if win == "" {
				win = newestOf(d.Sources, byName)
			}
			switch {
			case !contains(names, win):
				warn("%s: the file it keeps (%s) is decided elsewhere; its sources are kept for review", tag, win)
				action = "needs-review"
			case len(srcs) < 2:
				warn("%s: supersede needs two sources; %s is kept unchanged", tag, srcs[0].Name)
				action = "keep"
			}
		case "drop":
			if strings.TrimSpace(d.Evidence) == "" {
				warn("%s: drop without the newer evidence quoted; its sources are kept for review", tag)
				action = "needs-review"
			}
		}

		switch action {
		case "keep", "needs-review":
			for _, c := range srcs {
				addOut(Output{Name: c.Name, Content: c.Content, From: []string{c.Name}, Action: action})
			}
			if action == "needs-review" {
				warn("needs review: %s — %s", strings.Join(names, ", "), d.Reason)
			}
		case "merge":
			name := mergeName(d, newest)
			content := []byte(d.Content)
			if !strings.HasSuffix(d.Content, "\n") {
				content = append(content, '\n')
			}
			if !global {
				if _, _, ok := memfiles.SplitFrontmatter(content); !ok {
					warn("merged file %s has no frontmatter", name)
				}
			}
			addOut(Output{Name: name, Content: content, From: names, Action: "merge"})
		case "supersede":
			winner := newest
			if d.OutputName != "" {
				if c, ok := byName[d.OutputName]; ok {
					winner = c
				}
			}
			addOut(Output{Name: winner.Name, Content: winner.Content, From: names, Action: "supersede"})
		case "drop":
			// the sources are consumed and nothing is written
		}
		d.Action = action
		d.Sources = names
		kept = append(kept, d)
	}

	// Anything the model forgot stays as it is: over-keeping is recoverable,
	// losing a memory is not.
	for _, c := range rep.Candidates {
		if seen[c.Name] {
			continue
		}
		warn("%s was not covered by any decision; kept unchanged", c.Name)
		seen[c.Name] = true
		addOut(Output{Name: c.Name, Content: c.Content, From: []string{c.Name}, Action: "keep"})
		kept = append(kept, Decision{Action: "keep", Sources: []string{c.Name}, Reason: "not covered by the model's answer; kept unchanged"})
	}
	rep.Proposal.Decisions = kept
	if len(rep.Outputs) == 0 && len(rep.Candidates) > 0 {
		return errors.New("proposal produced no files")
	}
	sort.SliceStable(rep.Outputs, func(i, j int) bool { return rep.Outputs[i].Name < rep.Outputs[j].Name })

	if !global {
		rep.Index = buildIndex(rep)
	}
	return nil
}

// mergeName is the file a merge writes to: its output_name, or the newest source.
func mergeName(d Decision, newest Candidate) string {
	if d.OutputName != "" {
		return d.OutputName
	}
	return newest.Name
}

// newestOf returns the newest known name among sources.
func newestOf(sources []string, byName map[string]Candidate) string {
	best := ""
	for _, s := range sources {
		c, ok := byName[s]
		if !ok {
			continue
		}
		if best == "" || c.Time.After(byName[best].Time) {
			best = s
		}
	}
	return best
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// cleanName forces an output name back into the shape the tree allows,
// falling back to the source name when nothing usable is left.
func cleanName(name, fallback string, global bool) string {
	n := strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if !global {
		n = path.Base(n)
	}
	n = strings.TrimPrefix(n, "/")
	if !strings.HasSuffix(strings.ToLower(n), ".md") {
		n += ".md"
	}
	if n == ".md" || n == "MEMORY.md" || strings.Contains(n, "..") || (!global && strings.Contains(n, "/")) {
		return fallback
	}
	return n
}

// freeName derives an unused name for a duplicated output.
func freeName(name string, taken map[string]bool) string {
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		c := fmt.Sprintf("%s.dup%d%s", stem, i, ext)
		if !taken[c] {
			return c
		}
	}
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
	if rep.Chunks > 1 {
		fmt.Fprintf(&b, "The set was large, so it was consolidated in %d parts; files that could describe the same fact were put in the same part.\n\n", rep.Chunks)
	}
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
