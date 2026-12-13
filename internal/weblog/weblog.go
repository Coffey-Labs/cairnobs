// Package weblog watches a web server's own logs (docs/formats.md, Web
// server logs): how many requests each site's access log gained and how
// many were answered 5xx, and the lines its error logs wrote at crit, alert
// or emerg. The root helper follows the files, which only root (or adm) may
// read, and hands the agent counts and cleaned-up error messages, never a
// log line. The agent turns the counts into minutes and keeps a day of
// them, so obs-beacond can tell a surge from a busy hour.
package weblog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Config is agent.yaml's web_logs: shell-style globs of access logs (one
// site per file) and of error logs. Absent, the defaults; [] reads none.
// The root helper reads it from agent.yaml itself: the agent's word isn't
// taken for which files root opens.
type Config struct {
	Access *[]string `yaml:"access"`
	Errors *[]string `yaml:"errors"`
}

// AccessDefaults and ErrorDefaults are where nginx and Apache keep their
// logs on Debian, Ubuntu and the Red Hat family. A file that isn't there
// costs nothing.
var (
	AccessDefaults = []string{"/var/log/nginx/*access.log", "/var/log/apache2/*access.log", "/var/log/httpd/*access_log"}
	ErrorDefaults  = []string{"/var/log/nginx/*error.log", "/var/log/apache2/*error.log", "/var/log/httpd/*error_log"}
)

// MaxFiles is the most files followed at once; MaxMessages the most
// different error messages counted per file (the rest are counted as one).
const (
	MaxFiles    = 256
	MaxMessages = 64
)

// AccessGlobs and ErrorGlobs are the globs in effect.
func (c *Config) AccessGlobs() []string {
	if c == nil || c.Access == nil {
		return AccessDefaults
	}
	return *c.Access
}

func (c *Config) ErrorGlobs() []string {
	if c == nil || c.Errors == nil {
		return ErrorDefaults
	}
	return *c.Errors
}

// Off says both lists are empty: nothing to read.
func (c *Config) Off() bool { return len(c.AccessGlobs())+len(c.ErrorGlobs()) == 0 }

// Validate wants absolute, well-formed globs.
func (c *Config) Validate() error {
	for _, g := range append(append([]string{}, c.AccessGlobs()...), c.ErrorGlobs()...) {
		if !filepath.IsAbs(g) {
			return fmt.Errorf("web_logs: %q is not an absolute path", g)
		}
		if _, err := filepath.Match(g, ""); err != nil {
			return fmt.Errorf("web_logs: %q: %w", g, err)
		}
	}
	return nil
}

// ReadConfig reads web_logs out of agent.yaml, for the helper.
func ReadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c struct {
		WebLogs Config `yaml:"web_logs"`
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.WebLogs.Validate(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c.WebLogs, nil
}

// Reading is what the helper hands the agent: running totals per file since
// the helper first saw it. Epoch changes when the helper restarts and the
// totals start again.
type Reading struct {
	Epoch    int64         `json:"epoch"`
	Access   []AccessCount `json:"access"`
	Errors   []ErrorCount  `json:"errors"`
	Problems []string      `json:"problems,omitempty"` // files it couldn't read, agent.yaml it couldn't parse
}

// AccessCount is one access log's totals.
type AccessCount struct {
	File     string `json:"file"`
	Requests uint64 `json:"requests"`
	Errors   uint64 `json:"errors"`  // answered 5xx
	Skipped  uint64 `json:"skipped"` // bytes jumped over when a file grew faster than it's read
}

// ErrorCount is one error log's totals, per level and message.
type ErrorCount struct {
	File  string      `json:"file"`
	Lines []LineCount `json:"lines"`
}

// LineCount is how often one message was logged at one level.
type LineCount struct {
	Level   string `json:"level"` // emerg, alert or crit
	Message string `json:"message"`
	Count   uint64 `json:"count"`
}

// ErrOff is a helper's answer when web_logs reads nothing.
var ErrOff = errors.New("web_logs reads no files")
