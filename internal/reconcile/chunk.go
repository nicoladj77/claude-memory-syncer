package reconcile

import (
	"path/filepath"
	"strings"
	"unicode"
)

// Chunk budgets. A part is capped both by file count, which bounds how much
// bookkeeping the model has to do in one answer, and by the bytes it adds to
// the prompt.
const (
	defaultMaxChunkFiles = 25
	defaultMaxChunkBytes = 60 << 10
)

// promptCost estimates the bytes one candidate adds to the prompt.
func promptCost(c Candidate) int { return len(c.Content) + len(c.Name) + 120 }

// chunk splits candidates into parts small enough for one reliable model call.
// Candidates that may describe the same fact stay in the same part, so the
// model never has to compare across parts.
func chunk(cands []Candidate, maxFiles, maxBytes int) [][]Candidate {
	if maxFiles <= 0 {
		maxFiles = defaultMaxChunkFiles
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxChunkBytes
	}
	total := 0
	for _, c := range cands {
		total += promptCost(c)
	}
	if len(cands) <= maxFiles && total <= maxBytes {
		return [][]Candidate{cands}
	}
	var out [][]Candidate
	var cur []Candidate
	curBytes := 0
	flush := func() {
		if len(cur) > 0 {
			out = append(out, cur)
			cur, curBytes = nil, 0
		}
	}
	for _, g := range relatedGroups(cands) {
		// A group larger than one part goes out on its own, in slices.
		for len(g) > maxFiles {
			flush()
			out = append(out, g[:maxFiles])
			g = g[maxFiles:]
		}
		n := 0
		for _, c := range g {
			n += promptCost(c)
		}
		if len(cur) > 0 && (len(cur)+len(g) > maxFiles || curBytes+n > maxBytes) {
			flush()
		}
		cur = append(cur, g...)
		curBytes += n
	}
	flush()
	return out
}

// relatedGroups clusters candidates that may describe the same fact: variants
// of one file, and files whose names open with the same topic word, the way
// these names are written (vapi-…, whatsapp-…, meeting-…). Groups come back in
// candidate order and are never split across parts unless one alone is too big.
func relatedGroups(cands []Candidate) [][]Candidate {
	groups := map[string][]Candidate{}
	var order []string
	for _, c := range cands {
		k := topicKey(c.Name)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], c)
	}
	out := make([][]Candidate, 0, len(order))
	for _, k := range order {
		out = append(out, groups[k])
	}
	return out
}

// topicKey is the leading word of a file name: the topic these names are
// prefixed with. Variants of one file share it, since baseStem drops the
// .superseded-<host> suffix the mechanical pass adds.
func topicKey(name string) string {
	stem := baseStem(name)
	for i, r := range stem {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			if i > 0 {
				return stem[:i]
			}
		}
	}
	return stem
}

// baseStem is the file name without directory, extension and the
// .superseded-<host> suffix the mechanical pass adds.
func baseStem(name string) string {
	n := filepath.Base(name)
	n = strings.TrimSuffix(n, filepath.Ext(n))
	if i := strings.Index(n, ".superseded-"); i >= 0 {
		n = n[:i]
	}
	return strings.ToLower(n)
}
