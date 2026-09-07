package reconcile

import (
	"encoding/json"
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

func TestValidationRejects(t *testing.T) {
	cfg := setup(t)
	bad := &stubRunner{answer: Proposal{Decisions: []Decision{
		{Action: "keep", Sources: []string{"dup.md"}, Reason: "x"},
		{Action: "merge", Sources: []string{"use-pnpm.md", "nope.md"}, Reason: "x"},
		{Action: "drop", Sources: []string{"pending-auth.md"}, Reason: "no evidence"},
	}}}
	_, err := Run(cfg, "github.com/o/r", Options{Runner: bad})
	if err == nil {
		t.Fatal("expected rejection")
	}
	for _, s := range []string{"unknown source", "not covered", "must quote"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error missing %q: %v", s, err)
		}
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
