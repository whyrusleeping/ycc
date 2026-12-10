package docs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"
)

// specConfig is the optional per-workspace docs configuration loaded from
// <workspace>/.ycc/config.toml. It names the spec ENTRY POINT and
// the docs SET that together make up the project's design-documentation surface.
// Both fields are optional; a missing or malformed config falls back to defaults
// (spec.md at the workspace root, no extra doc globs) and never fails Store
// construction.
type specConfig struct {
	// SpecPath is the workspace-relative path to the spec entry point (default
	// "spec.md"). A configured value that escapes the workspace (absolute, or
	// ".." after Clean) is rejected and falls back to the default.
	SpecPath string `toml:"spec_path"`
	// DocGlobs lists slash-separated globs, relative to the workspace root, that
	// name the rest of the docs set (e.g. "docs/**", "ARCHITECTURE.md", "adr/*.md").
	// An edit to any matching file — or to the entry point — is treated as a docs
	// edit (IsDoc) and fires doc_updated.
	DocGlobs []string `toml:"doc_globs"`
	// Backlog holds per-project backlog maintenance switches.
	Backlog struct {
		// AutoGroom (default true) lets the daemon schedule unattended
		// backlog-groom runs for this project; false opts the project out.
		AutoGroom *bool `toml:"auto_groom"`
	} `toml:"backlog"`
	// Chat holds per-project chat-session policy.
	Chat struct {
		// FinishedWork says what a chat agent does with finished, verified
		// work: "commit" (default), "commit+push", or "ask".
		FinishedWork string `toml:"finished_work"`
	} `toml:"chat"`
	// WorkLoop holds per-project work-loop settings.
	WorkLoop struct {
		// MaxWaiting caps the loop sessions left waiting on their own
		// background shell jobs while the loop moves on (default 2; 0 makes
		// the loop wait for every session to finish).
		MaxWaiting *int `toml:"max_waiting"`
		// Parallel is how many loop sessions may work at once (default 1).
		Parallel *int `toml:"parallel"`
	} `toml:"work_loop"`
	// Review holds per-project review settings.
	Review struct {
		// CandidateCheck is the shell command that checks a separated
		// candidate tree builds before reviewers start (spec §7.3). Empty
		// uses `go vet ./...` for a Go module and no check otherwise.
		CandidateCheck string `toml:"candidate_check"`
	} `toml:"review"`
}

// Policies for finished chat work ([chat] finished_work).
const (
	ChatCommit     = "commit"
	ChatCommitPush = "commit+push"
	ChatAsk        = "ask"
)

// defaultSpecPath is the workspace-relative spec entry point when none is
// configured: spec.md at the workspace root, alongside backlog/.
const defaultSpecPath = "spec.md"

// loadSpecConfig reads <workspaceRoot>/.ycc/config.toml, tolerating a missing or
// malformed file by returning defaults. The returned SpecPath is always a clean,
// workspace-relative slash path that never escapes the workspace.
func loadSpecConfig(workspaceRoot string) specConfig {
	cfg := specConfig{SpecPath: defaultSpecPath}
	data, err := os.ReadFile(filepath.Join(workspaceRoot, ".ycc", "config.toml"))
	if err != nil {
		return cfg
	}
	var raw specConfig
	if err := toml.Unmarshal(data, &raw); err != nil {
		return cfg // garbage config → defaults
	}
	if p := cleanRelPath(raw.SpecPath); p != "" {
		cfg.SpecPath = p
	}
	cfg.DocGlobs = raw.DocGlobs
	cfg.Backlog = raw.Backlog
	cfg.Chat = raw.Chat
	cfg.WorkLoop = raw.WorkLoop
	cfg.Review = raw.Review
	return cfg
}

// BacklogAutoGroom reports whether the project allows daemon-scheduled backlog
// grooming ([backlog] auto_groom in .ycc/config.toml; default true).
func (s *Store) BacklogAutoGroom() bool {
	return s.cfg.Backlog.AutoGroom == nil || *s.cfg.Backlog.AutoGroom
}

// DefaultWorkLoopMaxWaiting is the default cap on work-loop sessions waiting
// on their own background shell jobs.
const DefaultWorkLoopMaxWaiting = 2

// WorkLoopMaxWaiting returns the project's cap on loop sessions waiting on
// their own background shell jobs ([work_loop] max_waiting; default
// DefaultWorkLoopMaxWaiting). A negative value falls back to the default.
func (s *Store) WorkLoopMaxWaiting() int {
	if v := s.cfg.WorkLoop.MaxWaiting; v != nil && *v >= 0 {
		return *v
	}
	return DefaultWorkLoopMaxWaiting
}

// MaxWorkLoopParallel bounds how many loop sessions may work at once.
const MaxWorkLoopParallel = 16

// WorkLoopParallel returns how many loop sessions the project lets work at
// once ([work_loop] parallel; default 1), clamped to 1..MaxWorkLoopParallel.
func (s *Store) WorkLoopParallel() int {
	v := s.cfg.WorkLoop.Parallel
	if v == nil || *v < 1 {
		return 1
	}
	return min(*v, MaxWorkLoopParallel)
}

// CandidateCheck returns the project's configured candidate build check
// command ([review] candidate_check in .ycc/config.toml), or "" when unset.
func (s *Store) CandidateCheck() string {
	return strings.TrimSpace(s.cfg.Review.CandidateCheck)
}

// ChatFinishedWork returns the project's policy for finished chat work
// ([chat] finished_work): ChatCommit, ChatCommitPush, or ChatAsk. A missing or
// unrecognized value is ChatCommit, so pushing always needs the exact setting.
func (s *Store) ChatFinishedWork() string {
	switch v := strings.ToLower(strings.TrimSpace(s.cfg.Chat.FinishedWork)); v {
	case ChatCommitPush, ChatAsk:
		return v
	default:
		return ChatCommit
	}
}

// projectConfigPath is the per-project configuration file.
func projectConfigPath(root string) string {
	return filepath.Join(root, ".ycc", "config.toml")
}

// experimentalConfig is the [experimental] table of .ycc/config.toml.
type experimentalConfig struct {
	Experimental struct {
		SessionCoordination bool `toml:"session_coordination"`
	} `toml:"experimental"`
}

// SessionCoordination reports the project's experimental session-coordination
// setting ([experimental] session_coordination in <root>/.ycc/config.toml;
// default off). It reads the file on every call, so a change applies at once;
// a missing or malformed file reads as off.
func SessionCoordination(root string) bool {
	data, err := os.ReadFile(projectConfigPath(root))
	if err != nil {
		return false
	}
	var cfg experimentalConfig
	if toml.Unmarshal(data, &cfg) != nil {
		return false
	}
	return cfg.Experimental.SessionCoordination
}

var projectConfigMu sync.Mutex

// SetSessionCoordination persists the setting in <root>/.ycc/config.toml,
// editing only the session_coordination line (or adding it) so the rest of the
// file, comments included, is kept. A file that is not valid TOML is refused
// rather than rewritten.
func SetSessionCoordination(root string, on bool) error {
	projectConfigMu.Lock()
	defer projectConfigMu.Unlock()
	path := projectConfigPath(root)
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var current experimentalConfig
	if err := toml.Unmarshal(data, &current); err != nil {
		return fmt.Errorf("%s is not valid TOML: %w", path, err)
	}
	if current.Experimental.SessionCoordination == on {
		return nil
	}
	updated := setTOMLKey(string(data), "experimental", "session_coordination", fmt.Sprintf("%t", on))
	var check experimentalConfig
	if err := toml.Unmarshal([]byte(updated), &check); err != nil || check.Experimental.SessionCoordination != on {
		return fmt.Errorf("could not locate [experimental] session_coordination in %s to change it (an unusual TOML form); edit the file by hand", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.toml")
	if err != nil {
		return err
	}
	_, writeErr := tmp.WriteString(updated)
	closeErr := tmp.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr == nil {
		writeErr = os.Rename(tmp.Name(), path)
	}
	if writeErr != nil {
		os.Remove(tmp.Name())
	}
	return writeErr
}

// cleanRelPath normalizes a configured workspace-relative path to a clean slash
// path. It returns "" when the path is empty, absolute, or escapes the workspace
// (a leading ".." after cleaning), so callers fall back to their default.
func cleanRelPath(p string) string {
	p = strings.TrimSpace(filepath.ToSlash(p))
	if p == "" || strings.HasPrefix(p, "/") {
		return ""
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

// matchGlob reports whether the slash-separated path name matches the glob
// pattern. Supported wildcards:
//   - '?'  matches any single character except '/'
//   - '*'  matches any run (possibly empty) of characters except '/' (i.e. it
//     stays within a single path segment)
//   - '**' matches any run (possibly empty) of characters INCLUDING '/', so it
//     spans directories; a trailing "/" after "**" is optional, so "docs/**"
//     matches "docs/a" and "docs/a/b" alike, and "**/x" matches "x" as well as
//     "a/b/x".
//
// All other characters match literally. Both pattern and name are expected to be
// slash-separated (the caller passes workspace-relative slash paths).
func matchGlob(pattern, name string) bool {
	if pattern == "" {
		return name == ""
	}
	switch {
	case strings.HasPrefix(pattern, "**"):
		rest := pattern[2:]
		// "**/" may match zero leading directories.
		if strings.HasPrefix(rest, "/") && matchGlob(rest[1:], name) {
			return true
		}
		// '**' consumes any prefix of name, including '/'.
		for j := 0; j <= len(name); j++ {
			if matchGlob(rest, name[j:]) {
				return true
			}
		}
		return false
	case pattern[0] == '*':
		rest := pattern[1:]
		for j := 0; j <= len(name); j++ {
			if matchGlob(rest, name[j:]) {
				return true
			}
			if j < len(name) && name[j] == '/' {
				break // '*' does not cross a path separator
			}
		}
		return false
	case pattern[0] == '?':
		if name == "" || name[0] == '/' {
			return false
		}
		return matchGlob(pattern[1:], name[1:])
	default:
		if name == "" || name[0] != pattern[0] {
			return false
		}
		return matchGlob(pattern[1:], name[1:])
	}
}
