package reconcile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"memsync/internal/config"
	"memsync/internal/logx"
)

type stubRunner struct {
	answer   Proposal
	gotFiles []string
}

func (s *stubRunner) Run(prompt, schema string) ([]byte, error) {
	for _, l := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(l, "### FILE: ") {
			s.gotFiles = append(s.gotFiles, strings.TrimPrefix(l, "### FILE: "))
		}
	}
	return json.Marshal(s.answer)
}

func mem(name, desc, modified, body string) string {
	return "---\nname: " + name + "\ndescription: " + desc + "\nmetadata:\n  type: project\n  modified: " + modified + "\n---\n\n" + body + "\n"
}

func setup(t *testing.T) *config.Config {
	logx.Quiet = true
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	cfg := &config.Config{RepoTilde: filepath.Join(home, "repo"), Host: "mac", Branch: "main"}
	key := "github.com/o/r"
	w := func(host, name, content string) {
		p := filepath.Join(cfg.StagingDir(key), host, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(content), 0o644)
	}
	// exact duplicate on both hosts
	w("mac", "dup.md", mem("dup", "same everywhere", "2026-05-01T00:00:00Z", "identical"))
	w("wsl", "dup.md", mem("dup", "same everywhere", "2026-05-01T00:00:00Z", "identical"))
	// same fact, different names
	w("mac", "use-pnpm.md", mem("use-pnpm", "pnpm not npm", "2026-08-10T00:00:00Z", "Always use pnpm."))
	w("windows", "package-manager.md", mem("package-manager", "prefers pnpm", "2026-04-02T00:00:00Z", "User prefers pnpm over npm."))
	// contradiction, 3 months apart
	w("mac", "deploy-target.md", mem("deploy-target", "deploys go to Vercel", "2026-08-01T00:00:00Z", "Deploys go to Vercel."))
	w("windows", "deploy-target.md", mem("deploy-target", "deploys go to Netlify", "2026-05-01T00:00:00Z", "Deploys go to Netlify."))
	// contradiction, 5 days apart
	w("mac", "db-choice-a.md", mem("db-choice-a", "Postgres", "2026-08-20T00:00:00Z", "Uses Postgres."))
	w("wsl", "db-choice-b.md", mem("db-choice-b", "SQLite", "2026-08-15T00:00:00Z", "Uses SQLite."))
	// stale pending vs shipped
	w("windows", "pending-auth.md", mem("pending-auth", "auth pending", "2026-04-01T00:00:00Z", "Auth feature still pending deploy."))
	w("mac", "auth-shipped.md", mem("auth-shipped", "auth shipped", "2026-07-01T00:00:00Z", "Auth shipped to prod on 2026-07-01."))
	w("windows", "MEMORY.md", "# Memory index\n\n- [pending-auth](pending-auth.md) — auth pending\n")
	return cfg
}

func TestMechanicalPass(t *testing.T) {
	cfg := setup(t)
	src, err := Sources(cfg, "github.com/o/r")
	if err != nil {
		t.Fatal(err)
	}
	cands, notes, indexes, err := Mechanical(cfg, "github.com/o/r", src)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]Candidate{}
	for _, c := range cands {
		names[c.Name] = c
	}
	if len(cands) != 9 {
		t.Fatalf("got %d candidates: %v", len(cands), keys(names))
	}
	if d := names["dup.md"]; len(d.AlsoOn) != 1 {
		t.Errorf("dup not collapsed: %+v", d)
	}
	if _, ok := names["deploy-target.superseded-windows.md"]; !ok || names["deploy-target.md"].Host != "mac" {
		t.Errorf("same-name handling wrong: %v", keys(names))
	}
	if len(notes) != 2 || len(indexes) != 1 {
		t.Errorf("notes=%v indexes=%d", notes, len(indexes))
	}
}

func keys(m map[string]Candidate) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestRunWithStubAndApply(t *testing.T) {
	cfg := setup(t)
	key := "github.com/o/r"
	stub := &stubRunner{answer: Proposal{
		Decisions: []Decision{
			{Action: "keep", Sources: []string{"dup.md"}, Reason: "unique"},
			{Action: "merge", Sources: []string{"use-pnpm.md", "package-manager.md"}, OutputName: "use-pnpm.md", Reason: "same fact",
				Content: mem("use-pnpm", "pnpm not npm", "2026-08-10T00:00:00Z", "Always use pnpm, never npm.")},
			{Action: "supersede", Sources: []string{"deploy-target.md", "deploy-target.superseded-windows.md"}, Reason: "newer says Vercel", Evidence: "Deploys go to Vercel."},
			{Action: "needs-review", Sources: []string{"db-choice-a.md", "db-choice-b.md"}, Reason: "5 days apart"},
			{Action: "drop", Sources: []string{"pending-auth.md"}, Reason: "shipped", Evidence: "Auth shipped to prod on 2026-07-01."},
			{Action: "keep", Sources: []string{"auth-shipped.md"}, Reason: "current"},
		},
		Index: "# Memory index\n\n- [use-pnpm](use-pnpm.md) — pnpm\n- [ghost](ghost.md) — does not exist\n",
	}}
	rep, err := Run(cfg, key, Options{Runner: stub})
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.gotFiles) != 9 {
		t.Errorf("prompt listed %d files", len(stub.gotFiles))
	}
	want := []string{"auth-shipped.md", "db-choice-a.md", "db-choice-b.md", "deploy-target.md", "dup.md", "use-pnpm.md"}
	var got []string
	for _, o := range rep.Outputs {
		got = append(got, o.Name)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("outputs %v want %v", got, want)
	}
	idx := string(rep.Index)
	if strings.Contains(idx, "ghost.md") || !strings.Contains(idx, "(dup.md)") || !strings.Contains(idx, "(use-pnpm.md)") {
		t.Errorf("index:\n%s", idx)
	}
	report, _ := os.ReadFile(filepath.Join(cfg.ReconcileDir(key), "REPORT.md"))
	for _, s := range []string{"## Needs-review", "## Drop", "Auth shipped to prod", "5 days apart"} {
		if !strings.Contains(string(report), s) {
			t.Errorf("report missing %q", s)
		}
	}
	if !HasProposal(cfg, key) {
		t.Fatal("no proposal dir")
	}
	n, err := Apply(cfg, key)
	if err != nil || n != 7 {
		t.Fatalf("apply n=%d err=%v", n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(cfg.LiveDir(key), "use-pnpm.md")); !strings.Contains(string(b), "never npm") {
		t.Errorf("merged content not applied: %s", b)
	}
	if _, err := os.Stat(filepath.Join(cfg.LiveDir(key), "pending-auth.md")); err == nil {
		t.Error("dropped file present in live dir")
	}
	if HasProposal(cfg, key) {
		t.Error("proposal should be consumed")
	}
	ks, _ := Keys(cfg)
	if len(ks) != 1 || ks[0] != key {
		t.Errorf("keys: %v", ks)
	}
}

func TestValidationRepairs(t *testing.T) {
	cfg := setup(t)
	bad := &stubRunner{answer: Proposal{Decisions: []Decision{
		{Action: "keep", Sources: []string{"dup.md"}, Reason: "x"},
		{Action: "merge", Sources: []string{"use-pnpm.md", "nope.md"}, Reason: "x"},
		{Action: "drop", Sources: []string{"pending-auth.md"}, Reason: "no evidence"},
	}}}
	rep, err := Run(cfg, "github.com/o/r", Options{Runner: bad})
	if err != nil {
		t.Fatalf("a repairable proposal was rejected: %v", err)
	}
	if len(rep.Outputs) != len(rep.Candidates) {
		t.Errorf("%d outputs for %d candidates; nothing should have been lost", len(rep.Outputs), len(rep.Candidates))
	}
	joined := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"unknown source", "merge without content", "drop without", "not covered by any decision"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q:\n%s", want, joined)
		}
	}
	if _, err := Apply(cfg, "github.com/o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.LiveDir("github.com/o/r"), "pending-auth.md")); err != nil {
		t.Error("a drop with no evidence removed the file anyway")
	}
}

// The failure from the field: one file claimed by an early needs-review and
// again by a late keep, in an answer far too long for the model to track.
func TestSourceClaimedTwice(t *testing.T) {
	cfg := setup(t)
	stub := &stubRunner{answer: Proposal{Decisions: []Decision{
		{Action: "needs-review", Sources: []string{"db-choice-a.md", "db-choice-b.md"}, Reason: "5 days apart"},
		{Action: "keep", Sources: []string{"db-choice-a.md"}, Reason: "current"},
	}}}
	rep, err := Run(cfg, "github.com/o/r", Options{Runner: stub})
	if err != nil {
		t.Fatalf("a doubly claimed source was rejected: %v", err)
	}
	n := 0
	for _, o := range rep.Outputs {
		if o.Name != "db-choice-a.md" {
			continue
		}
		n++
		if o.Action != "needs-review" {
			t.Errorf("the safer claim should decide it, got %q", o.Action)
		}
	}
	if n != 1 {
		t.Errorf("db-choice-a.md written %d times, want once", n)
	}
	found := false
	for _, w := range rep.Warnings {
		if strings.Contains(w, "decision 1 (needs-review)") && strings.Contains(w, "decision 2 (keep)") && strings.Contains(w, "db-choice-a.md") {
			found = true
		}
	}
	if !found {
		t.Errorf("no warning naming both decisions:\n%s", strings.Join(rep.Warnings, "\n"))
	}
}

// partRunner answers each part with a keep for exactly the files it was shown.
type partRunner struct {
	parts   [][]string
	prompts []string
}

func (p *partRunner) Run(prompt, schema string) ([]byte, error) {
	var files []string
	for _, l := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(l, "### FILE: ") {
			files = append(files, strings.TrimPrefix(l, "### FILE: "))
		}
	}
	p.parts = append(p.parts, files)
	p.prompts = append(p.prompts, prompt)
	ans := Proposal{Index: "# Memory index\n"}
	for _, f := range files {
		ans.Decisions = append(ans.Decisions, Decision{Action: "keep", Sources: []string{f}, Reason: "unique"})
		ans.Index += "- [" + strings.TrimSuffix(f, ".md") + "](" + f + ") — hook\n"
	}
	return json.Marshal(ans)
}

func TestChunkedRun(t *testing.T) {
	cfg := setup(t)
	r := &partRunner{}
	rep, err := Run(cfg, "github.com/o/r", Options{Runner: r, MaxChunkFiles: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.parts) != 3 || rep.Chunks != 3 {
		t.Fatalf("%d model calls, report says %d", len(r.parts), rep.Chunks)
	}
	seen := map[string]int{}
	for _, part := range r.parts {
		for _, f := range part {
			seen[f]++
		}
	}
	for _, c := range rep.Candidates {
		if seen[c.Name] != 1 {
			t.Errorf("%s shown to the model %d times", c.Name, seen[c.Name])
		}
	}
	if len(rep.Outputs) != len(rep.Candidates) {
		t.Errorf("%d outputs for %d candidates", len(rep.Outputs), len(rep.Candidates))
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("a clean chunked run should not warn: %v", rep.Warnings)
	}
	if n := strings.Count(string(rep.Index), "# Memory index"); n != 1 {
		t.Errorf("%d index headers:\n%s", n, rep.Index)
	}
	if !strings.Contains(r.prompts[0], "This is part 1 of 3") {
		t.Error("the prompt does not say which part it is")
	}
	withIndexLine := 0
	for _, p := range r.prompts {
		if strings.Contains(p, "- [pending-auth](pending-auth.md)") {
			withIndexLine++
		}
	}
	if withIndexLine != 1 {
		t.Errorf("the old index line appears in %d parts; it belongs only to the part holding the file", withIndexLine)
	}
}

func TestChunkKeepsRelatedFilesTogether(t *testing.T) {
	mk := func(name string) Candidate { return Candidate{Name: name, Content: make([]byte, 10)} }
	parts := chunk([]Candidate{
		mk("vapi-a.md"), mk("vapi-b.md"), mk("vapi-c.md"),
		mk("whatsapp-a.md"), mk("whatsapp-b.md"), mk("zeta.md"),
	}, 3, 0)
	var got []string
	for _, p := range parts {
		var names []string
		for _, c := range p {
			names = append(names, c.Name)
		}
		got = append(got, strings.Join(names, " "))
	}
	want := []string{"vapi-a.md vapi-b.md vapi-c.md", "whatsapp-a.md whatsapp-b.md zeta.md"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("parts %v want %v", got, want)
	}
	// a topic bigger than one part is sliced rather than allowed to overflow
	var big []Candidate
	for i := 0; i < 7; i++ {
		big = append(big, mk(fmt.Sprintf("vapi-%d.md", i)))
	}
	n := 0
	for _, p := range chunk(big, 3, 0) {
		if len(p) > 3 {
			t.Errorf("part of %d files exceeds the cap", len(p))
		}
		n += len(p)
	}
	if n != len(big) {
		t.Errorf("%d of %d files made it into a part", n, len(big))
	}
}

func TestNoLLM(t *testing.T) {
	cfg := setup(t)
	rep, err := Run(cfg, "github.com/o/r", Options{NoLLM: true})
	if err != nil || len(rep.Outputs) != 9 || rep.UsedLLM {
		t.Fatalf("%v outputs=%d", err, len(rep.Outputs))
	}
	if !strings.Contains(string(rep.Index), "(deploy-target.superseded-windows.md)") {
		t.Errorf("index:\n%s", rep.Index)
	}
}

func TestExtractStructured(t *testing.T) {
	cases := []string{
		`{"type":"result","is_error":false,"structured_output":{"decisions":[]}}`,
		`{"type":"result","is_error":false,"result":"` + "```json\\n{\\\"decisions\\\":[]}\\n```" + `"}`,
		`{"decisions":[]}`,
	}
	for _, c := range cases {
		out, err := ExtractStructured([]byte(c))
		if err != nil || !strings.Contains(string(out), `"decisions"`) {
			t.Errorf("%s -> %s %v", c, out, err)
		}
	}
	if _, err := ExtractStructured([]byte(`{"is_error":true,"result":"boom"}`)); err == nil {
		t.Error("error envelope accepted")
	}
}
