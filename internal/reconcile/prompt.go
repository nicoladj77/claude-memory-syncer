package reconcile

import (
	"fmt"
	"sort"
	"strings"
)

// Schema constrains the model's answer.
const Schema = `{
  "type": "object",
  "properties": {
    "decisions": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "action": {"type": "string", "enum": ["keep", "merge", "supersede", "drop", "needs-review"]},
          "sources": {"type": "array", "items": {"type": "string"}, "minItems": 1},
          "output_name": {"type": "string"},
          "content": {"type": "string"},
          "reason": {"type": "string"},
          "evidence": {"type": "string"}
        },
        "required": ["action", "sources", "reason"]
      }
    },
    "index": {"type": "string"}
  },
  "required": ["decisions"]
}`

// BuildPrompt renders the consolidation instructions plus every candidate.
func BuildPrompt(key string, cands []Candidate, indexes map[string][]byte) string {
	global := key == GlobalKey
	var b strings.Builder
	if global {
		b.WriteString(globalIntro)
	} else {
		b.WriteString(projectIntro)
	}
	b.WriteString(rules)
	if !global {
		b.WriteString(indexRules)
	}
	b.WriteString("\n# INPUT FILES\n\n")
	for _, c := range cands {
		t := "unknown"
		if c.HasTime || !c.Time.IsZero() {
			t = c.Time.Format("2006-01-02")
		}
		hosts := append([]string{c.Host}, c.AlsoOn...)
		fmt.Fprintf(&b, "### FILE: %s\nhosts: %s\ntime: %s\n```\n%s\n```\n\n", c.Name, strings.Join(hosts, ", "), t, strings.TrimRight(string(c.Content), "\n"))
	}
	if len(indexes) > 0 {
		b.WriteString("# OLD INDEXES (context only; their one-line hooks may carry detail the files lack)\n\n")
		hosts := make([]string, 0, len(indexes))
		for h := range indexes {
			hosts = append(hosts, h)
		}
		sort.Strings(hosts)
		for _, h := range hosts {
			fmt.Fprintf(&b, "### INDEX host=%s\n```\n%s\n```\n\n", h, strings.TrimRight(string(indexes[h]), "\n"))
		}
	}
	b.WriteString("Respond with JSON only, matching the schema.\n")
	return b.String()
}

const projectIntro = `You are consolidating Claude Code auto-memory files for one project. The same project was used on several machines that did not share memory, so the files below come from different hosts and may duplicate, overlap, contradict, or be out of date relative to each other. Each file is one remembered fact with YAML frontmatter (name, description, type, and timestamps). The "time" shown is the best-known date the fact was last written. Later dates reflect newer knowledge.

Produce a consolidated set that a future Claude session should load. Every input file must appear in exactly one decision.

`

const globalIntro = `You are consolidating the user-level instruction files for Claude Code (CLAUDE.md and rules/*.md) from several machines that did not share them. Files with the same path from different hosts are variants of the same file. Produce one coherent set. Every input file must appear in exactly one decision.

`

const rules = `# DECISIONS

- "keep": one source, unique and still current. Output it unchanged. Omit content.
- "merge": two or more sources describe the same fact or the same instruction file. Provide the full merged file in "content" (keep the frontmatter format of the inputs; take name/description/type from the newest, mention nothing that is not in the sources). Set "output_name". Sources are consumed by the merge.
- "supersede": sources contradict each other and the newer one is clearly right about the same thing. The newest source is kept unchanged, the others are dropped. Explain in "reason" and quote the deciding sentence from the newer file in "evidence". Only when the dates are at least 14 days apart; otherwise use "needs-review".
- "drop": a single source that newer material shows is obsolete, such as a "pending" or "in progress" status that another file says has shipped or been abandoned. "evidence" must quote the newer file. Never drop preferences, corrections, or references just because they are old.
- "needs-review": you cannot safely decide (close dates, unclear whether they describe the same thing, or a merge would lose nuance). All sources are kept unchanged for a human to look at. Explain what to check in "reason".

Rules:
- Never invent facts. Every sentence in a merged file must come from a source.
- Prefer merging near-duplicates over keeping both; prefer needs-review over guessing.
- Files named *.superseded-<host>.md are older variants of a file with the same stem; judge them like any other source.
- Keep output names as .md file names without directories for project memory; for global files keep the original relative paths (CLAUDE.md, rules/...).
`

const indexRules = `
# INDEX

Also return "index": the content of MEMORY.md for the consolidated set. One line per output file, in this exact format:
- [Title](file-name.md) — one-line hook saying what the fact is and why it matters
Put the most useful and most current facts first. Under 150 lines. Only list files you kept or produced.
`
