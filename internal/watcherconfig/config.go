package watcherconfig

import (
	"fmt"
	"regexp"
	"time"

	"github.com/invopop/jsonschema"
	"gopkg.in/yaml.v3"

	"github.com/solidDoWant/media-processor/pkg/medialib"
)

// DefaultScanInterval is the duration between directory scans when none is specified in the config.
const DefaultScanInterval = Interval(5 * time.Second)

// Defaults for the failureRetry block, applied to any field left unset.
const (
	DefaultFailureRetryMaxAttempts    = 5
	DefaultFailureRetryInitialBackoff = Interval(time.Minute)
	DefaultFailureRetryMaxBackoff     = Interval(time.Hour)
)

// Interval is a Go duration parsed from a YAML scalar like "5s" or "1m30s". It exists because
// yaml.v3 does not natively understand time.Duration values.
type Interval time.Duration

// Duration returns the interval as a time.Duration for use with time.NewTicker etc.
func (i Interval) Duration() time.Duration { return time.Duration(i) }

// String returns the canonical Go duration representation of the interval.
func (i Interval) String() string { return time.Duration(i).String() }

// JSONSchema returns a JSON Schema describing the on-disk shape of Interval (a duration string).
func (Interval) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:        "string",
		Description: "Go duration string (e.g. \"5s\", \"1m30s\"). Must be positive.",
	}
}

// UnmarshalYAML parses a YAML scalar string as a Go duration. An explicit
// non-positive duration is rejected so it cannot silently fall back to the
// default in SetDefaults. Error messages name scanInterval because that is the
// only top-level Interval field; nested blocks such as FailureRetry decode
// their Interval fields through parseInterval with their own field names.
func (i *Interval) UnmarshalYAML(value *yaml.Node) error {
	return parseInterval(value, "scanInterval", i)
}

// parseInterval decodes value into dst as a positive Go duration, naming
// field in any error so the operator can find the offending key.
func parseInterval(value *yaml.Node, field string, dst *Interval) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("%s must be a string, got YAML node kind %v", field, value.Kind)
	}

	d, err := time.ParseDuration(value.Value)
	if err != nil {
		return fmt.Errorf("invalid %s %q: %w", field, value.Value, err)
	}

	if d <= 0 {
		return fmt.Errorf("%s must be positive, got %q", field, value.Value)
	}

	*dst = Interval(d)

	return nil
}

// MarshalYAML emits the interval as its canonical Go duration string.
func (i Interval) MarshalYAML() (any, error) {
	return time.Duration(i).String(), nil
}

// CompiledRegexp is a Go regular expression that is compiled at YAML parse time. An invalid
// expression causes YAML unmarshaling (and therefore config loading) to fail with a descriptive
// error, so no separate validation step is required.
type CompiledRegexp struct {
	*regexp.Regexp
}

// JSONSchema returns a JSON Schema for CompiledRegexp. The type serialises as a scalar string
// (the regex pattern) at YAML parse time; reflecting the Go struct would produce an empty object
// schema, so this method overrides that to describe the on-disk shape accurately.
func (CompiledRegexp) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:        "string",
		Format:      "regex",
		Description: "Go regular expression matched against the absolute path of each file or directory. A matching file is skipped; a matching directory prunes its entire subtree.",
	}
}

// UnmarshalYAML compiles the scalar YAML string as a Go regular expression. It returns an error
// if the node is not a scalar string, if the string is empty, or if the expression is invalid.
func (c *CompiledRegexp) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
		return fmt.Errorf("ignorePatterns entry must be a string, got YAML node kind %v (tag %s)", value.Kind, value.Tag)
	}

	if value.Value == "" {
		return fmt.Errorf("ignorePatterns entry must not be empty")
	}

	re, err := regexp.Compile(value.Value)
	if err != nil {
		return fmt.Errorf("invalid regular expression %q: %w", value.Value, err)
	}

	c.Regexp = re

	return nil
}

// WatchEntryInput describes the input source for a watch entry.
type WatchEntryInput struct {
	// Path is the filesystem path to the directory the watcher scans. Relative paths are
	// resolved against the watcher's working directory.
	Path string `yaml:"path" jsonschema:"minLength=1"`
}

// WatchEntryOutput describes the output destination for a watch entry.
type WatchEntryOutput struct {
	// Path is the filesystem path to the directory where processed files are written.
	Path string `yaml:"path" jsonschema:"minLength=1"`
	// RemotePath is the path by which the output directory is known to the arr service (Radarr/Sonarr).
	// Set this when the worker and the arr service mount the output volume at different paths.
	// When empty, no path translation is applied.
	RemotePath string `yaml:"remotePath,omitempty"`
}

// WatchEntry describes a watched location, mapping a filesystem path to a media type for dispatch
// and carrying a human-readable name for identification.
type WatchEntry struct {
	// Name is a human-readable label for this watch entry, used in logs and metrics.
	Name string `yaml:"name" jsonschema:"minLength=1"`
	// Input describes the directory the watcher scans for media files.
	Input WatchEntryInput `yaml:"input"`
	// MediaType indicates whether this directory contains movies or TV show episodes.
	MediaType medialib.MediaType `yaml:"mediaType" validate:"mediatype"`
	// IgnorePatterns is an optional list of Go regular expressions matched against the absolute
	// path of each file and directory encountered during a scan. A matching file is silently
	// skipped; a matching directory causes its entire subtree to be pruned. Patterns are
	// compiled when the configuration is loaded; an invalid expression causes configuration loading to fail.
	IgnorePatterns []CompiledRegexp `yaml:"ignorePatterns,omitempty" validate:"omitempty"`
	// PreserveSource controls whether the source file is deleted after successful processing.
	// When true, the source file is kept; when false or omitted, the source file is deleted
	// (default behaviour).
	PreserveSource bool `yaml:"preserveSource,omitempty"`
	// RetainEmptyDirectories controls whether empty parent directories are removed after the
	// source file is deleted. When false or omitted (the default), parent directories that
	// become empty as a result of source-file deletion are pruned bottom-up, stopping at the
	// watch root. When true, no directory removal is performed.
	RetainEmptyDirectories bool `yaml:"retainEmptyDirectories,omitempty"`
	// SkipCropDetection disables the crop-detection step for files from this watch. When true,
	// the workflow does not run the detect-crop activity and transcodes the full frame without
	// a crop filter. When false or omitted (the default), crop detection runs as normal.
	SkipCropDetection bool `yaml:"skipCropDetection,omitempty"`
	// Output describes where processed files are written and how the output path is translated
	// for the arr service.
	Output WatchEntryOutput `yaml:"output"`
}

// FailureRetry controls how the watcher re-dispatches a file whose previous workflow run
// failed, timed out, was terminated or was cancelled. Each consecutive failed run for an
// unchanged file doubles the wait before the next dispatch, starting at InitialBackoff and
// capped at MaxBackoff. After MaxAttempts consecutive failed runs, or after a run that failed
// with a non-retryable error, the file is quarantined: it is not dispatched again until its
// size or modification time changes.
type FailureRetry struct {
	// MaxAttempts is the number of consecutive failed runs after which a file is quarantined.
	// Defaults to 5 when omitted.
	MaxAttempts int `yaml:"maxAttempts,omitempty" validate:"omitempty,gt=0" jsonschema:"minimum=1"`
	// InitialBackoff is the wait after the first failed run before the file is dispatched
	// again, as a Go duration string. Defaults to "1m" when omitted.
	InitialBackoff Interval `yaml:"initialBackoff,omitempty" validate:"omitempty,gt=0"`
	// MaxBackoff caps the doubling wait between failed runs, as a Go duration string. Must be
	// greater than or equal to initialBackoff. Defaults to "1h" when omitted.
	MaxBackoff Interval `yaml:"maxBackoff,omitempty" validate:"omitempty,gt=0,gtefield=InitialBackoff"`
}

// UnmarshalYAML decodes the failureRetry block, parsing its durations with error messages
// that name the failureRetry key rather than scanInterval.
func (f *FailureRetry) UnmarshalYAML(value *yaml.Node) error {
	var raw struct {
		MaxAttempts    int       `yaml:"maxAttempts"`
		InitialBackoff yaml.Node `yaml:"initialBackoff"`
		MaxBackoff     yaml.Node `yaml:"maxBackoff"`
	}

	if err := value.Decode(&raw); err != nil {
		return fmt.Errorf("invalid failureRetry: %w", err)
	}

	out := FailureRetry{MaxAttempts: raw.MaxAttempts}

	if !raw.InitialBackoff.IsZero() {
		if err := parseInterval(&raw.InitialBackoff, "failureRetry.initialBackoff", &out.InitialBackoff); err != nil {
			return err
		}
	}

	if !raw.MaxBackoff.IsZero() {
		if err := parseInterval(&raw.MaxBackoff, "failureRetry.maxBackoff", &out.MaxBackoff); err != nil {
			return err
		}
	}

	*f = out

	return nil
}

// SetDefaults fills every unset FailureRetry field with its package default.
func (f *FailureRetry) SetDefaults() {
	if f.MaxAttempts == 0 {
		f.MaxAttempts = DefaultFailureRetryMaxAttempts
	}

	if f.InitialBackoff == 0 {
		f.InitialBackoff = DefaultFailureRetryInitialBackoff
	}

	if f.MaxBackoff == 0 {
		f.MaxBackoff = DefaultFailureRetryMaxBackoff
	}
}

// Backoff returns the wait after the given 1-based count of consecutive failed runs:
// InitialBackoff * 2^(failedRuns-1), capped at MaxBackoff.
func (f FailureRetry) Backoff(failedRuns int) time.Duration {
	backoff := f.InitialBackoff.Duration()
	limit := f.MaxBackoff.Duration()

	for range failedRuns - 1 {
		if backoff > limit/2 {
			return limit
		}

		backoff *= 2
	}

	return min(backoff, limit)
}

// Config is the top-level watcher configuration loaded from the YAML config file.
type Config struct {
	// ScanInterval controls how often the watcher walks each configured watch directory.
	// Specified as a Go duration string (e.g. "5s", "1m30s"). Defaults to 5 seconds when omitted.
	ScanInterval Interval `yaml:"scanInterval,omitempty" validate:"gt=0"`
	// FailureRetry controls backoff and quarantine for files whose workflows keep failing.
	FailureRetry FailureRetry `yaml:"failureRetry,omitempty"`
	// Watches lists the directories to monitor and their associated media types.
	Watches []WatchEntry `yaml:"watches,omitempty" validate:"dive"`
}

// SetDefaults implements defaults.Setter to initialize Config fields from package constants,
// avoiding duplicate literal values in struct tags.
func (cfg *Config) SetDefaults() {
	if cfg.ScanInterval == 0 {
		cfg.ScanInterval = DefaultScanInterval
	}

	cfg.FailureRetry.SetDefaults()
}
