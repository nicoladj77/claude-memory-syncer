package reconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"memsync/internal/logx"
)

// ClaudeRunner calls the claude CLI in headless mode.
type ClaudeRunner struct {
	Model   string
	Timeout time.Duration
}

// Available reports whether the claude CLI is on PATH.
func (r *ClaudeRunner) Available() bool {
	_, err := exec.LookPath("claude")
	return err == nil
}

// Run sends prompt on stdin and returns the structured JSON answer.
func (r *ClaudeRunner) Run(prompt, schema string) ([]byte, error) {
	if !r.Available() {
		return nil, errors.New("claude CLI not found on PATH; use --no-llm or install Claude Code")
	}
	timeout := r.Timeout
	if timeout == 0 {
		timeout = 20 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	args := []string{"-p", "--output-format", "json", "--json-schema", schema, "--tools", "", "--no-session-persistence", "--permission-mode", "dontAsk"}
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	cmd := exec.CommandContext(ctx, "claude", args...)
	// Run from a neutral directory so no project CLAUDE.md is loaded.
	cmd.Dir = os.TempDir()
	cmd.Env = claudeEnv()
	cmd.Stdin = strings.NewReader(prompt)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	logx.Infof("asking Claude to consolidate (%d KB prompt)...", len(prompt)/1024)
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(errb.String())
		if detail == "" {
			detail = errorMessage(out.Bytes())
		}
		if detail == "" {
			detail = "no output; is claude logged in for this CLAUDE_CONFIG_DIR?"
		}
		return nil, fmt.Errorf("claude -p: %w: %s", err, detail)
	}
	return ExtractStructured(out.Bytes())
}

// claudeEnv returns the environment for the claude subprocess. If
// MEMSYNC_CLAUDE_CONFIG_DIR is set, it replaces CLAUDE_CONFIG_DIR for that
// process (an empty value removes it), so memsync can keep its own state in
// one config dir while the model call uses the logged-in one.
func claudeEnv() []string {
	override, has := os.LookupEnv("MEMSYNC_CLAUDE_CONFIG_DIR")
	if !has {
		return os.Environ()
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			env = append(env, kv)
		}
	}
	if override != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+override)
	}
	return env
}

// ExtractStructured pulls the schema-conforming object out of claude's JSON
// envelope, tolerating a few output shapes.
func ExtractStructured(raw []byte) ([]byte, error) {
	var env struct {
		IsError          bool            `json:"is_error"`
		StructuredOutput json.RawMessage `json:"structured_output"`
		Result           json.RawMessage `json:"result"`
		Decisions        json.RawMessage `json:"decisions"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unexpected claude output: %w: %s", err, truncate(raw))
	}
	if env.Decisions != nil {
		return raw, nil
	}
	if env.IsError {
		return nil, fmt.Errorf("claude reported an error: %s", truncate(env.Result))
	}
	if len(env.StructuredOutput) > 0 && string(env.StructuredOutput) != "null" {
		return env.StructuredOutput, nil
	}
	if len(env.Result) > 0 {
		var s string
		if json.Unmarshal(env.Result, &s) == nil {
			s = strings.TrimSpace(s)
			s = strings.TrimPrefix(s, "```json")
			s = strings.TrimPrefix(s, "```")
			s = strings.TrimSuffix(s, "```")
			return []byte(strings.TrimSpace(s)), nil
		}
		return env.Result, nil
	}
	return nil, fmt.Errorf("claude returned no structured output: %s", truncate(raw))
}

// errorMessage extracts the human-readable message from an error envelope.
func errorMessage(raw []byte) string {
	var env struct {
		Result  string `json:"result"`
		Subtype string `json:"subtype"`
	}
	if json.Unmarshal(raw, &env) == nil && (env.Result != "" || env.Subtype != "") {
		return strings.TrimSpace(env.Subtype + " " + env.Result)
	}
	return truncate(raw)
}

func truncate(b []byte) string {
	s := string(b)
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}
