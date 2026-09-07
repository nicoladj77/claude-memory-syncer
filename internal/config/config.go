// Package config holds machine-local configuration and state for memsync.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// DefaultRepoTilde is the repo location expressed relative to the home
// directory. It must be identical on every machine because it is written
// into per-project settings files that Windows and WSL may share.
const DefaultRepoTilde = "~/.claude-memory-sync"

// Config is persisted at <claude dir>/memsync/config.json.
type Config struct {
	RepoTilde  string `json:"repo_tilde"`  // e.g. ~/.claude-memory-sync
	Host       string `json:"host"`        // mac | windows | wsl | linux
	Remote     string `json:"remote"`      // git remote URL
	Branch     string `json:"branch"`      // main
	AutoAdopt  bool   `json:"auto_adopt"`  // adopt projects on SessionStart
	Model      string `json:"model"`       // model for reconcile, empty = claude default
	BinaryPath string `json:"binary_path"` // absolute path of memsync used in hooks
}

// State is persisted at <claude dir>/memsync/state.json.
type State struct {
	LastSync     time.Time         `json:"last_sync"`
	MirrorHashes map[string]string `json:"mirror_hashes"` // rel path -> sha256 at last sync
}

// ClaudeDir returns the Claude Code configuration directory.
func ClaudeDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	return filepath.Join(Home(), ".claude")
}

// Home returns the user's home directory.
func Home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		if runtime.GOOS == "windows" {
			return os.Getenv("USERPROFILE")
		}
		return os.Getenv("HOME")
	}
	return h
}

// ExpandTilde turns ~/x into <home>/x. Other paths are returned unchanged.
func ExpandTilde(p string) string {
	if p == "~" {
		return Home()
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(Home(), p[2:])
	}
	return p
}

// StateDir is where memsync keeps its local files.
func StateDir() string { return filepath.Join(ClaudeDir(), "memsync") }

func configPath() string { return filepath.Join(StateDir(), "config.json") }
func statePath() string  { return filepath.Join(StateDir(), "state.json") }

// LogPath is the memsync log file.
func LogPath() string { return filepath.Join(StateDir(), "memsync.log") }

// LockPath is the sync lock file.
func LockPath() string { return filepath.Join(StateDir(), "lock") }

// BackupDir holds untouched copies of memory dirs before migration.
func BackupDir() string { return filepath.Join(StateDir(), "backup") }

// ProjectsDir is where Claude Code stores per-project data.
func ProjectsDir() string { return filepath.Join(ClaudeDir(), "projects") }

// UserSettingsPath is ~/.claude/settings.json.
func UserSettingsPath() string { return filepath.Join(ClaudeDir(), "settings.json") }

// ErrNotInitialized is returned when config.json does not exist.
var ErrNotInitialized = errors.New("memsync is not initialized on this machine; run: memsync init --repo <url>")

// Load reads the config file.
func Load() (*Config, error) {
	b, err := os.ReadFile(configPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotInitialized
		}
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", configPath(), err)
	}
	if c.RepoTilde == "" {
		c.RepoTilde = DefaultRepoTilde
	}
	if c.Branch == "" {
		c.Branch = "main"
	}
	return &c, nil
}

// Save writes the config file.
func (c *Config) Save() error {
	if err := os.MkdirAll(StateDir(), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(configPath(), append(b, '\n'), 0o644)
}

// RepoDir is the absolute path of the local clone.
func (c *Config) RepoDir() string { return ExpandTilde(c.RepoTilde) }

// RepoTildeSlash returns the tilde path with forward slashes, for settings values.
func (c *Config) RepoTildeSlash() string { return strings.ReplaceAll(c.RepoTilde, `\`, "/") }

// LiveDirTilde is the value written into autoMemoryDirectory for a key.
func (c *Config) LiveDirTilde(key string) string {
	return c.RepoTildeSlash() + "/projects/" + key
}

// LiveDir is the absolute live memory dir for a key.
func (c *Config) LiveDir(key string) string {
	return filepath.Join(c.RepoDir(), "projects", filepath.FromSlash(key))
}

// StagingDir is where host snapshots of a key live.
func (c *Config) StagingDir(key string) string {
	return filepath.Join(c.RepoDir(), "staging", filepath.FromSlash(key))
}

// ReconcileDir holds the report and proposed tree for a key.
func (c *Config) ReconcileDir(key string) string {
	return filepath.Join(c.RepoDir(), "reconcile", filepath.FromSlash(key))
}

// GlobalDir is the repo-side copy of the global memory.
func (c *Config) GlobalDir() string { return filepath.Join(c.RepoDir(), "global") }

// ConflictsDir returns a fresh conflicts directory for this moment.
func (c *Config) ConflictsDir() string {
	return filepath.Join(c.RepoDir(), "conflicts", time.Now().UTC().Format("20060102T150405Z")+"-"+c.Host)
}

// LoadState reads state.json, returning an empty state if absent.
func LoadState() (*State, error) {
	s := &State{MirrorHashes: map[string]string{}}
	b, err := os.ReadFile(statePath())
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", statePath(), err)
	}
	if s.MirrorHashes == nil {
		s.MirrorHashes = map[string]string{}
	}
	return s, nil
}

// Save writes state.json.
func (s *State) Save() error {
	if err := os.MkdirAll(StateDir(), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(statePath(), append(b, '\n'), 0o644)
}

// DetectHost guesses the host label.
func DetectHost() string {
	switch runtime.GOOS {
	case "darwin":
		return "mac"
	case "windows":
		return "windows"
	case "linux":
		if b, err := os.ReadFile("/proc/version"); err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft") {
			return "wsl"
		}
		return "linux"
	}
	return runtime.GOOS
}
