package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"

	"github.com/solidDoWant/media-processor/internal/watcherconfig"
	"github.com/solidDoWant/media-processor/pkg/medialib"
	mediatypes "github.com/solidDoWant/media-processor/workflows/media/types"
)

// noopInstruments returns a scanInstruments registered against a private throwaway registry.
func noopInstruments(t *testing.T) *scanInstruments {
	t.Helper()

	inst, err := newScanInstruments(prometheus.NewRegistry())
	require.NoError(t, err)

	return inst
}

// newTestInstruments returns a scanInstruments backed by a fresh registry so
// metric values can be inspected in acceptance tests.
func newTestInstruments(t *testing.T) (*scanInstruments, *prometheus.Registry) {
	t.Helper()

	reg := prometheus.NewRegistry()

	inst, err := newScanInstruments(reg)
	require.NoError(t, err)

	return inst, reg
}

// findMetricFamily returns the *dto.MetricFamily whose name matches, or nil.
func findMetricFamily(t *testing.T, reg prometheus.Gatherer, name string) *dto.MetricFamily {
	t.Helper()

	mfs, err := reg.Gather()
	require.NoError(t, err)

	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf
		}
	}

	return nil
}

// labelValue returns the value of the named label on m, or ("", false) if absent.
func labelValue(m *dto.Metric, name string) (string, bool) {
	for _, lp := range m.GetLabel() {
		if lp.GetName() == name {
			return lp.GetValue(), true
		}
	}

	return "", false
}

// findCounter returns the *dto.Metric in mf whose label set matches attrs, or nil.
// Each entry of attrs must be present and equal on the metric.
func findCounter(mf *dto.MetricFamily, attrs map[string]string) *dto.Metric {
	if mf == nil {
		return nil
	}

	for _, m := range mf.GetMetric() {
		match := true

		for k, v := range attrs {
			actual, ok := labelValue(m, k)
			if !ok || actual != v {
				match = false
				break
			}
		}

		if match {
			return m
		}
	}

	return nil
}

// TestValidateWatchDirs verifies that validateWatchDirs returns a descriptive error
// when a configured watch directory does not exist, and succeeds when all dirs are present.
func TestValidateWatchDirs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     *Config
		errFunc require.ErrorAssertionFunc
	}{
		{
			name: "existing directory passes",
			cfg: &Config{
				Watches: []WatchEntry{
					{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: t.TempDir()}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
				},
			},
			errFunc: require.NoError,
		},
		{
			name: "missing directory returns error",
			cfg: &Config{
				Watches: []WatchEntry{
					{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: "/nonexistent/path/abc123"}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
				},
			},
			errFunc: require.Error,
		},
		{
			name: "all errors reported when multiple dirs are missing",
			cfg: &Config{
				Watches: []WatchEntry{
					{Name: "alpha", Input: watcherconfig.WatchEntryInput{Path: "/nonexistent/alpha"}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
					{Name: "beta", Input: watcherconfig.WatchEntryInput{Path: "/nonexistent/beta"}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
				},
			},
			errFunc: func(t require.TestingT, err error, msgAndArgs ...any) {
				require.Error(t, err, msgAndArgs...)
				assert.Contains(t, err.Error(), "/nonexistent/alpha")
				assert.Contains(t, err.Error(), "/nonexistent/beta")
			},
		},
		{
			name:    "empty watch list passes",
			cfg:     &Config{},
			errFunc: require.NoError,
		},
		{
			name: "path that exists but is a file returns error",
			cfg: func() *Config {
				f, err := os.CreateTemp(t.TempDir(), "notadir")
				require.NoError(t, err)
				require.NoError(t, f.Close())

				return &Config{Watches: []WatchEntry{{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: f.Name()}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}}}}
			}(),
			errFunc: func(t require.TestingT, err error, msgAndArgs ...any) {
				require.Error(t, err, msgAndArgs...)
				assert.Contains(t, err.Error(), "not a directory")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.errFunc(t, validateWatchDirs(tt.cfg))
		})
	}
}

// TestScan_FileInWatchedDir verifies that a file present in a configured watch directory
// is dispatched with the correct media type and absolute file path.
func TestScan_FileInWatchedDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "movie.mkv")
	require.NoError(t, os.WriteFile(filePath, []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	type call struct {
		filePath    string
		mediaType   medialib.MediaType
		mappingName string
	}

	var calls []call

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		calls = append(calls, call{input.FilePath, input.MediaType, input.MappingName})
		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	require.Len(t, calls, 1)
	assert.Equal(t, filePath, calls[0].filePath)
	assert.Equal(t, medialib.MovieType, calls[0].mediaType)
	assert.Equal(t, "movies", calls[0].mappingName)
}

// TestScan_SubdirectoryFilesUseParentMapping verifies that files within subdirectories
// of a configured watch path are dispatched using the parent watch entry's media type.
func TestScan_SubdirectoryFilesUseParentMapping(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	subdir := filepath.Join(dir, "show-title")
	require.NoError(t, os.MkdirAll(subdir, 0o755))
	filePath := filepath.Join(subdir, "episode.mkv")
	require.NoError(t, os.WriteFile(filePath, []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "shows", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.ShowType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var dispatched []string

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		dispatched = append(dispatched, input.FilePath)
		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	require.Len(t, dispatched, 1)
	assert.Equal(t, filePath, dispatched[0])
}

// TestScan_DispatchErrorsAreAggregated verifies that dispatch errors do not abort the
// scan — all files are still processed — and the aggregate error is returned.
func TestScan_DispatchErrorsAreAggregated(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.mkv"), []byte{}, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var count int

	dispatch := func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		count++
		return errors.New("simulated dispatch failure")
	}

	require.Error(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	assert.Equal(t, 2, count)
}

// TestScan_ContextCancellationStopsWalk verifies that cancelling the context causes scan
// to stop walking and return the context error rather than an aggregate scan error.
func TestScan_ContextCancellationStopsWalk(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.mkv"), []byte{}, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // cancel immediately before scan starts

	err := scan(ctx, cfg, noopInstruments(t), func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return nil
	})
	assert.ErrorIs(t, err, context.Canceled)
}

// TestScan_MultipleWatchEntries verifies that files in separate watch directories are
// each dispatched with their respective configured media types.
func TestScan_MultipleWatchEntries(t *testing.T) {
	t.Parallel()

	movieDir := t.TempDir()
	showDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(movieDir, "movie.mkv"), []byte{}, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(showDir, "show.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: movieDir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
			{Name: "shows", Input: watcherconfig.WatchEntryInput{Path: showDir}, MediaType: medialib.ShowType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	dispatched := make(map[string]medialib.MediaType) // path → media type
	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		dispatched[input.FilePath] = input.MediaType
		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))

	assert.Equal(t, medialib.MovieType, dispatched[filepath.Join(movieDir, "movie.mkv")])
	assert.Equal(t, medialib.ShowType, dispatched[filepath.Join(showDir, "show.mkv")])
}

// TestScan_MetricsPresenceAfterScan verifies that watcher_scans_total,
// watcher_scan_duration_seconds, and watcher_last_successful_scan_unix_seconds are
// all present in the metric output after at least one scan has completed.
func TestScan_MetricsPresenceAfterScan(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	require.NoError(t, scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return nil
	}))

	for _, name := range []string{
		"watcher_scans_total",
		"watcher_scan_duration_seconds",
		"watcher_last_successful_scan_unix_seconds",
	} {
		assert.NotNil(t, findMetricFamily(t, reg, name), "expected metric %q to be present", name)
	}
}

// TestScan_SuccessCounterIncrements verifies that watcher_scans_total{status="success",
// mapping_name="..."} increments by 1 when a mapping's walk completes without errors.
func TestScan_SuccessCounterIncrements(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	require.NoError(t, scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return nil
	}))

	mf := findMetricFamily(t, reg, "watcher_scans_total")
	require.NotNil(t, mf, "watcher_scans_total should be present")

	m := findCounter(mf, map[string]string{"mapping_name": "movies", "status": "success"})
	require.NotNil(t, m, "expected data point with mapping_name=movies status=success")
	assert.EqualValues(t, 1, m.GetCounter().GetValue())
}

// TestScan_ErrorCounterIncrements verifies that watcher_scans_total{status="error",
// mapping_name="..."} increments when a mapping's walk or dispatch produces at least one error.
func TestScan_ErrorCounterIncrements(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	_ = scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return errors.New("simulated dispatch failure")
	})

	mf := findMetricFamily(t, reg, "watcher_scans_total")
	require.NotNil(t, mf)

	m := findCounter(mf, map[string]string{"mapping_name": "movies", "status": "error"})
	require.NotNil(t, m, "expected data point with mapping_name=movies status=error")
	assert.EqualValues(t, 1, m.GetCounter().GetValue())
}

// TestScan_DurationObservedPerMapping verifies that watcher_scan_duration_seconds
// records one observation per mapping, labelled with mapping_name.
func TestScan_DurationObservedPerMapping(t *testing.T) {
	t.Parallel()

	movieDir := t.TempDir()
	showDir := t.TempDir()

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: movieDir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
			{Name: "shows", Input: watcherconfig.WatchEntryInput{Path: showDir}, MediaType: medialib.ShowType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	require.NoError(t, scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return nil
	}))

	mf := findMetricFamily(t, reg, "watcher_scan_duration_seconds")
	require.NotNil(t, mf)

	require.Len(t, mf.GetMetric(), 2, "expected one histogram series per mapping")

	mappingNames := make(map[string]bool)

	for _, m := range mf.GetMetric() {
		val, ok := labelValue(m, "mapping_name")
		require.True(t, ok, "mapping_name label should be present")

		mappingNames[val] = true

		assert.EqualValues(t, 1, m.GetHistogram().GetSampleCount(), "each mapping should have exactly one observation")
	}

	assert.True(t, mappingNames["movies"])
	assert.True(t, mappingNames["shows"])
}

// TestScan_LastSuccessfulScanSetOnSuccess verifies that watcher_last_successful_scan_unix_seconds
// is set to a non-zero Unix timestamp after a successful mapping scan.
func TestScan_LastSuccessfulScanSetOnSuccess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	require.NoError(t, scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return nil
	}))

	mf := findMetricFamily(t, reg, "watcher_last_successful_scan_unix_seconds")
	require.NotNil(t, mf)

	require.Len(t, mf.GetMetric(), 1)
	assert.Greater(t, mf.GetMetric()[0].GetGauge().GetValue(), float64(0), "last successful scan timestamp should be non-zero")
}

// TestScan_FilesDiscoveredCounter verifies that watcher_files_discovered_total increments
// by the number of files found, with correct mapping_name and media_type labels.
func TestScan_FilesDiscoveredCounter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.mkv"), []byte{}, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	require.NoError(t, scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return nil
	}))

	mf := findMetricFamily(t, reg, "watcher_files_discovered_total")
	require.NotNil(t, mf)

	m := findCounter(mf, map[string]string{
		"mapping_name": "movies",
		"media_type":   string(medialib.MovieType),
	})
	require.NotNil(t, m, "expected data point with mapping_name=movies media_type=movie")
	assert.EqualValues(t, 2, m.GetCounter().GetValue())
}

// TestScan_DispatchesTotalCounter verifies that watcher_dispatches_total increments by 1
// per successful dispatch with correct mapping_name and media_type labels.
func TestScan_DispatchesTotalCounter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	require.NoError(t, scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return nil
	}))

	mf := findMetricFamily(t, reg, "watcher_dispatches_total")
	require.NotNil(t, mf)

	m := findCounter(mf, map[string]string{
		"mapping_name": "movies",
		"media_type":   string(medialib.MovieType),
	})
	require.NotNil(t, m, "expected data point with mapping_name=movies media_type=movie")
	assert.EqualValues(t, 1, m.GetCounter().GetValue())
}

// TestScan_IgnorePatternSkipsMatchingFile verifies that a file whose absolute path matches
// an ignorePatterns entry is not dispatched and no dispatch error is recorded.
func TestScan_IgnorePatternSkipsMatchingFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "video.mkv.!qB"), []byte{}, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "video.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, IgnorePatterns: []CompiledRegexp{{Regexp: regexp.MustCompile(`\.!qB$`)}}, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var dispatched []string

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		dispatched = append(dispatched, input.FilePath)
		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	require.Len(t, dispatched, 1)
	assert.Equal(t, filepath.Join(dir, "video.mkv"), dispatched[0])
}

// TestScan_IgnorePatternPrunesMatchingDirectory verifies that when a directory's absolute
// path matches an ignorePatterns entry, the directory and its entire subtree are skipped.
func TestScan_IgnorePatternPrunesMatchingDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	unpackDir := filepath.Join(dir, "_unpack")
	require.NoError(t, os.MkdirAll(unpackDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(unpackDir, "video.mkv"), []byte{}, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, IgnorePatterns: []CompiledRegexp{{Regexp: regexp.MustCompile(`(^|/)_unpack(/|$)`)}}, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var dispatched []string

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		dispatched = append(dispatched, input.FilePath)
		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	require.Len(t, dispatched, 1)
	assert.Equal(t, filepath.Join(dir, "movie.mkv"), dispatched[0])
}

// TestScan_NonMatchingFileDispatchedWithIgnorePatterns verifies that a file whose absolute
// path does not match any ignorePatterns entry is dispatched normally alongside ignored files.
func TestScan_NonMatchingFileDispatchedWithIgnorePatterns(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "partial.mkv.!qB"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, IgnorePatterns: []CompiledRegexp{{Regexp: regexp.MustCompile(`\.!qB$`)}}, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var dispatched []string

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		dispatched = append(dispatched, input.FilePath)
		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	require.Len(t, dispatched, 1)
	assert.Equal(t, filepath.Join(dir, "movie.mkv"), dispatched[0])
}

// TestScan_DispatchErrorsCounter verifies that watcher_dispatch_errors_total increments
// by 1 when a dispatch call fails, with correct labels.
func TestScan_DispatchErrorsCounter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	_ = scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return errors.New("temporal unavailable")
	})

	mf := findMetricFamily(t, reg, "watcher_dispatch_errors_total")
	require.NotNil(t, mf)

	m := findCounter(mf, map[string]string{
		"mapping_name": "movies",
		"media_type":   string(medialib.MovieType),
	})
	require.NotNil(t, m, "expected data point with mapping_name=movies media_type=movie")
	assert.EqualValues(t, 1, m.GetCounter().GetValue())
}

// TestScan_AlreadyStartedNotCountedAsDispatchOrError verifies that a dispatch returning
// errWorkflowAlreadyStarted (the multi-watcher dedup case) is treated as a normal
// no-op: neither watcher_dispatches_total nor watcher_dispatch_errors_total increments,
// and the surrounding scan still completes with status=success.
func TestScan_AlreadyStartedNotCountedAsDispatchOrError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	instruments, reg := newTestInstruments(t)
	require.NoError(t, scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
		return errWorkflowAlreadyStarted
	}))

	dispatches := findMetricFamily(t, reg, "watcher_dispatches_total")
	assert.Nil(t, dispatches, "watcher_dispatches_total should not be emitted when dedup suppressed dispatch")

	dispatchErrors := findMetricFamily(t, reg, "watcher_dispatch_errors_total")
	assert.Nil(t, dispatchErrors, "watcher_dispatch_errors_total should not be emitted on dedup")

	scans := findMetricFamily(t, reg, "watcher_scans_total")
	require.NotNil(t, scans, "watcher_scans_total should be present")

	m := findCounter(scans, map[string]string{"mapping_name": "movies", "status": "success"})
	require.NotNil(t, m, "scan should be recorded as success when dedup suppresses dispatch")
	assert.EqualValues(t, 1, m.GetCounter().GetValue())
}

// TestWorkflowID_DeterministicAndPathSensitive verifies that workflowID is
// stable for the same input across calls and produces a different ID for two
// paths whose basenames are identical but whose absolute paths differ.
func TestWorkflowID_DeterministicAndPathSensitive(t *testing.T) {
	t.Parallel()

	a := workflowID(mediatypes.MediaInput{FilePath: "/watch/movies/movie.mkv", MappingName: "movies"})
	b := workflowID(mediatypes.MediaInput{FilePath: "/watch/movies/movie.mkv", MappingName: "movies"})
	sameBasename := workflowID(mediatypes.MediaInput{FilePath: "/watch/other/movie.mkv", MappingName: "movies"})

	assert.Equal(t, a, b, "same input should produce the same WorkflowID")
	assert.NotEqual(t, a, sameBasename, "different absolute paths should produce different WorkflowIDs even when basenames match")
}

// TestWorkflowID_Format verifies that the WorkflowID has the structure
// "{mappingName}-{basename}-{shortHash}" with a 12-hex-character hash derived
// from the absolute path.
func TestWorkflowID_Format(t *testing.T) {
	t.Parallel()

	path := "/watch/movies/movie.mkv"
	id := workflowID(mediatypes.MediaInput{FilePath: path, MappingName: "movies"})

	sum := sha256.Sum256([]byte(path))
	expectedHash := hex.EncodeToString(sum[:])[:workflowIDShortHashLen]

	assert.Equal(t, "movies-movie.mkv-"+expectedHash, id)
	assert.LessOrEqual(t, len(id), workflowIDMaxLen)
}

// TestWorkflowID_BasenameSanitization verifies that characters outside
// [A-Za-z0-9._-] in the basename are replaced with underscores, adjacent
// underscores are collapsed, and leading dots are stripped.
func TestWorkflowID_BasenameSanitization(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		path             string
		expectedBasename string
	}{
		{name: "spaces and brackets", path: "/watch/show/Show Title (S01E01) [1080p].mkv", expectedBasename: "Show_Title_S01E01_1080p_.mkv"},
		{name: "unicode runes replaced", path: "/watch/show/résumé.mkv", expectedBasename: "r_sum_.mkv"},
		{name: "leading dots stripped", path: "/watch/show/.hidden.mkv", expectedBasename: "hidden.mkv"},
		{name: "adjacent specials collapse", path: "/watch/show/a   b.mkv", expectedBasename: "a_b.mkv"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			id := workflowID(mediatypes.MediaInput{FilePath: test.path, MappingName: "show"})

			sum := sha256.Sum256([]byte(test.path))
			expectedHash := hex.EncodeToString(sum[:])[:workflowIDShortHashLen]
			assert.Equal(t, "show-"+test.expectedBasename+"-"+expectedHash, id)
		})
	}
}

// TestWorkflowID_MappingNameSanitization verifies that characters outside
// [A-Za-z0-9._-] in the mapping name are replaced with underscores and
// adjacent underscores are collapsed.
func TestWorkflowID_MappingNameSanitization(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		mappingName     string
		expectedMapping string
	}{
		{name: "space replaced", mappingName: "my movies", expectedMapping: "my_movies"},
		{name: "punctuation collapsed", mappingName: "my!@#movies", expectedMapping: "my_movies"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			id := workflowID(mediatypes.MediaInput{FilePath: "/watch/x/movie.mkv", MappingName: test.mappingName})
			assert.True(t, strings.HasPrefix(id, test.expectedMapping+"-"), "expected sanitized mapping segment %q at start of %q", test.expectedMapping, id)
		})
	}
}

// TestWorkflowID_LengthCapPreservesHash verifies that when the assembled ID
// would exceed Temporal's 1000-character WorkflowID limit, the basename
// segment is truncated while the trailing -{shortHash} suffix is preserved
// unchanged.
func TestWorkflowID_LengthCapPreservesHash(t *testing.T) {
	t.Parallel()

	longBasename := strings.Repeat("a", 2000) + ".mkv"
	path := "/watch/movies/" + longBasename
	id := workflowID(mediatypes.MediaInput{FilePath: path, MappingName: "movies"})

	sum := sha256.Sum256([]byte(path))
	expectedHash := hex.EncodeToString(sum[:])[:workflowIDShortHashLen]

	assert.Equal(t, workflowIDMaxLen, len(id), "ID should be truncated to exactly the cap")
	assert.True(t, strings.HasPrefix(id, "movies-"), "mapping prefix must be preserved")
	assert.True(t, strings.HasSuffix(id, "-"+expectedHash), "short hash suffix must be preserved unchanged")
}

// TestWorkflowID_LengthCapTrimsMappingWhenItAloneOverflows verifies that when
// the mapping name alone is already long enough to overflow the 1000-char
// cap, mapping is also trimmed (after basename is fully consumed) so the
// resulting ID still fits and the trailing -{shortHash} suffix survives.
func TestWorkflowID_LengthCapTrimsMappingWhenItAloneOverflows(t *testing.T) {
	t.Parallel()

	longMapping := strings.Repeat("m", 2000)
	path := "/watch/x/movie.mkv"
	id := workflowID(mediatypes.MediaInput{FilePath: path, MappingName: longMapping})

	sum := sha256.Sum256([]byte(path))
	expectedHash := hex.EncodeToString(sum[:])[:workflowIDShortHashLen]

	assert.LessOrEqual(t, len(id), workflowIDMaxLen, "ID must respect the 1000-char cap even when mapping alone overflows")
	assert.True(t, strings.HasSuffix(id, "-"+expectedHash), "short hash suffix must be preserved unchanged")
}

// TestScan_PreserveSourceForwardedToDispatch verifies that the preserveSource value from a
// WatchEntry is forwarded verbatim to the dispatch callback for each discovered file.
func TestScan_PreserveSourceForwardedToDispatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		preserveSource bool
	}{
		{name: "preserveSource true is forwarded", preserveSource: true},
		{name: "preserveSource false is forwarded", preserveSource: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

			cfg := &Config{
				Watches: []WatchEntry{
					{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, PreserveSource: tt.preserveSource, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
				},
			}

			var gotPreserveSource bool

			var dispatched bool

			dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
				gotPreserveSource = input.PreserveSource
				dispatched = true

				return nil
			}

			require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
			require.True(t, dispatched, "expected dispatch to be called")
			assert.Equal(t, tt.preserveSource, gotPreserveSource)
		})
	}
}

// TestScan_WatchRootForwardedToDispatch verifies that the watch entry's Path is forwarded
// as watchRoot to the dispatch callback for each discovered file.
func TestScan_WatchRootForwardedToDispatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var gotWatchRoot string

	var dispatched bool

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		gotWatchRoot = input.WatchRoot
		dispatched = true

		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	require.True(t, dispatched, "expected dispatch to be called")
	assert.Equal(t, dir, gotWatchRoot)
}

// TestScan_RetainEmptyDirsForwardedToDispatch verifies that the retainEmptyDirectories value
// from a WatchEntry is forwarded verbatim to the dispatch callback for each discovered file.
func TestScan_RetainEmptyDirsForwardedToDispatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                   string
		retainEmptyDirectories bool
	}{
		{name: "retainEmptyDirectories true is forwarded", retainEmptyDirectories: true},
		{name: "retainEmptyDirectories false is forwarded", retainEmptyDirectories: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

			cfg := &Config{
				Watches: []WatchEntry{
					{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, RetainEmptyDirectories: tt.retainEmptyDirectories, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
				},
			}

			var gotRetainEmptyDirs bool

			var dispatched bool

			dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
				gotRetainEmptyDirs = input.RetainEmptyDirectories
				dispatched = true

				return nil
			}

			require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
			require.True(t, dispatched, "expected dispatch to be called")
			assert.Equal(t, tt.retainEmptyDirectories, gotRetainEmptyDirs)
		})
	}
}

// TestScan_SkipsSentinelledFile verifies that a file is not dispatched when its
// corresponding sentinel (.BASENAME.done) already exists in the same directory.
func TestScan_SkipsSentinelledFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".movie.mkv.done"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var dispatched []string

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		dispatched = append(dispatched, input.FilePath)
		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	assert.Empty(t, dispatched, "file with sentinel should not be dispatched")
}

// TestScan_SkipsSentinelFileItself verifies that a hidden .BASENAME.done sentinel file
// is not dispatched as a media file even when no ignore patterns are configured.
func TestScan_SkipsSentinelFileItself(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".movie.mkv.done"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var dispatched []string

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		dispatched = append(dispatched, input.FilePath)
		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	assert.Empty(t, dispatched, "sentinel file itself should not be dispatched")
}

// TestScan_OutputPathForwardedToDispatch verifies that the watch entry's output.path is
// forwarded as an absolute path to the dispatch callback for each discovered file.
func TestScan_OutputPathForwardedToDispatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	outputDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: outputDir}},
		},
	}

	var gotOutputPath string

	var dispatched bool

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		gotOutputPath = input.OutputPath
		dispatched = true

		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	require.True(t, dispatched, "expected dispatch to be called")

	absOutputDir, err := filepath.Abs(outputDir)
	require.NoError(t, err)
	assert.Equal(t, absOutputDir, gotOutputPath)
}

// TestScan_OutputRemotePathForwardedToDispatch verifies that the watch entry's output.remotePath
// is forwarded verbatim to the dispatch callback for each discovered file.
func TestScan_OutputRemotePathForwardedToDispatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: dir, RemotePath: "/remote/movies"}},
		},
	}

	var gotOutputRemotePath string

	var dispatched bool

	dispatch := func(_ context.Context, input mediatypes.MediaInput, _ sourceFileState) error {
		gotOutputRemotePath = input.OutputRemotePath
		dispatched = true

		return nil
	}

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), dispatch))
	require.True(t, dispatched, "expected dispatch to be called")
	assert.Equal(t, "/remote/movies", gotOutputRemotePath)
}

// TestBuildWorkflowMemo verifies that buildWorkflowMemo produces the correct
// five fields from the input, using the basename for MediaTitle and the
// original FilePath (not the rewritten OutputRemotePath) for MediaFilePath.
func TestBuildWorkflowMemo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    mediatypes.MediaInput
		expected map[string]interface{}
	}{
		{
			name: "all fields populated correctly",
			input: mediatypes.MediaInput{
				FilePath:         "/downloads/movies/movie.mkv",
				MediaType:        medialib.MovieType,
				MappingName:      "movies",
				WatchRoot:        "/downloads/movies",
				OutputRemotePath: "/remote/movies",
			},
			expected: map[string]interface{}{
				"MediaFilePath":    "/downloads/movies/movie.mkv",
				"MediaTitle":       "movie.mkv",
				"MediaType":        string(medialib.MovieType),
				"MediaMappingName": "movies",
				"MediaWatchRoot":   "/downloads/movies",
			},
		},
		{
			name: "show type",
			input: mediatypes.MediaInput{
				FilePath:    "/downloads/tv/Show (2020)/S01E01.mkv",
				MediaType:   medialib.ShowType,
				MappingName: "shows",
				WatchRoot:   "/downloads/tv",
			},
			expected: map[string]interface{}{
				"MediaFilePath":    "/downloads/tv/Show (2020)/S01E01.mkv",
				"MediaTitle":       "S01E01.mkv",
				"MediaType":        string(medialib.ShowType),
				"MediaMappingName": "shows",
				"MediaWatchRoot":   "/downloads/tv",
			},
		},
		{
			name: "original input path used, not output remote path",
			input: mediatypes.MediaInput{
				FilePath:         "/input/file.mkv",
				MediaType:        medialib.MovieType,
				MappingName:      "movies",
				WatchRoot:        "/input",
				OutputRemotePath: "/remote/different/path",
			},
			expected: map[string]interface{}{
				"MediaFilePath":    "/input/file.mkv",
				"MediaTitle":       "file.mkv",
				"MediaType":        string(medialib.MovieType),
				"MediaMappingName": "movies",
				"MediaWatchRoot":   "/input",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			memo := buildWorkflowMemo(test.input)

			assert.Equal(t, test.expected, memo)

			for _, memoValue := range memo {
				assert.NotEqual(t, test.input.OutputRemotePath, memoValue, "memo must not contain the output remote path")
			}
		})
	}
}

func TestBuildSearchAttributes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		input           mediatypes.MediaInput
		wantSegments    []string
		wantTitle       string
		wantMediaType   string
		wantMappingName string
		wantNotRemote   string
	}{
		{
			name: "file directly under watch root",
			input: mediatypes.MediaInput{
				FilePath:         "/downloads/movies/movie.mkv",
				MediaType:        medialib.MovieType,
				MappingName:      "movies",
				WatchRoot:        "/downloads/movies",
				OutputRemotePath: "/remote/movies",
			},
			wantSegments:    []string{"movie.mkv"},
			wantTitle:       "movie.mkv",
			wantMediaType:   string(medialib.MovieType),
			wantMappingName: "movies",
			wantNotRemote:   "/remote/movies",
		},
		{
			name: "file nested several directories under watch root",
			input: mediatypes.MediaInput{
				FilePath:    "/downloads/tv/Show (2020)/Season 01/S01E01.mkv",
				MediaType:   medialib.ShowType,
				MappingName: "shows",
				WatchRoot:   "/downloads/tv",
			},
			wantSegments:    []string{"Show (2020)", "Season 01", "S01E01.mkv"},
			wantTitle:       "S01E01.mkv",
			wantMediaType:   string(medialib.ShowType),
			wantMappingName: "shows",
		},
		{
			name: "watch root prefix shared with file does not bleed into segments",
			input: mediatypes.MediaInput{
				FilePath:    "/media/input/usenet/Series/Show.Name-RELEASEGROUP/Show.Name-RELEASEGROUP/file.mkv",
				MediaType:   medialib.ShowType,
				MappingName: "usenet-shows",
				WatchRoot:   "/media/input/usenet/Series",
			},
			wantSegments:    []string{"Show.Name-RELEASEGROUP", "Show.Name-RELEASEGROUP", "file.mkv"},
			wantTitle:       "file.mkv",
			wantMediaType:   string(medialib.ShowType),
			wantMappingName: "usenet-shows",
		},
		{
			name: "long mapping name is truncated",
			input: mediatypes.MediaInput{
				FilePath:    "/downloads/movies/movie.mkv",
				MediaType:   medialib.MovieType,
				MappingName: strings.Repeat("m", 256),
				WatchRoot:   "/downloads/movies",
			},
			wantSegments:    []string{"movie.mkv"},
			wantTitle:       "movie.mkv",
			wantMediaType:   string(medialib.MovieType),
			wantMappingName: strings.Repeat("m", maxKeywordValueRunes),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			sa := buildSearchAttributes(test.input)

			segments, ok := sa.GetKeywordList(mediaFilePathSegmentsKey)
			require.True(t, ok, "MediaFilePathSegments should be present")
			assert.Equal(t, test.wantSegments, segments)

			title, ok := sa.GetString(mediaTitleKey)
			require.True(t, ok, "MediaTitle should be present")
			assert.Equal(t, test.wantTitle, title)

			mt, ok := sa.GetKeyword(mediaTypeKey)
			require.True(t, ok, "MediaType should be present")
			assert.Equal(t, test.wantMediaType, mt)

			mn, ok := sa.GetKeyword(mediaMappingNameKey)
			require.True(t, ok, "MediaMappingName should be present")
			assert.Equal(t, test.wantMappingName, mn)

			if test.wantNotRemote != "" {
				untyped := sa.GetUntypedValues()
				for _, v := range untyped {
					assert.NotEqual(t, test.wantNotRemote, v, "search attributes must not contain the output remote path")
				}
			}
		})
	}
}

func TestPathSegments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		path     string
		expected []string
	}{
		{
			name:     "absolute path with empty leading segment dropped",
			path:     "/a/b/c.mkv",
			expected: []string{"a", "b", "c.mkv"},
		},
		{
			name:     "trailing separator yields no empty tail segment",
			path:     "/a/b/",
			expected: []string{"a", "b"},
		},
		{
			name:     "consecutive separators collapse",
			path:     "/a//b///c.mkv",
			expected: []string{"a", "b", "c.mkv"},
		},
		{
			name:     "relative path without leading separator",
			path:     "a/b/c.mkv",
			expected: []string{"a", "b", "c.mkv"},
		},
		{
			name:     "single filename",
			path:     "movie.mkv",
			expected: []string{"movie.mkv"},
		},
		{
			name:     "empty path",
			path:     "",
			expected: []string{},
		},
		{
			name:     "exactly 255 ASCII characters in a segment is preserved",
			path:     "/" + strings.Repeat("a", 255) + "/file.mkv",
			expected: []string{strings.Repeat("a", 255), "file.mkv"},
		},
		{
			name:     "256 ASCII characters truncates to 255",
			path:     "/" + strings.Repeat("a", 256) + "/file.mkv",
			expected: []string{strings.Repeat("a", 255), "file.mkv"},
		},
		{
			name:     "many short segments unaffected",
			path:     "/media/input/usenet/Series/Show.Name.S01E01-RELEASEGROUP/Show.Name.S01E01-RELEASEGROUP/file.mkv",
			expected: []string{"media", "input", "usenet", "Series", "Show.Name.S01E01-RELEASEGROUP", "Show.Name.S01E01-RELEASEGROUP", "file.mkv"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := pathSegments(test.path)
			assert.Equal(t, test.expected, got)

			for _, segment := range got {
				assert.LessOrEqual(t, len([]rune(segment)), maxKeywordValueRunes,
					"segment %q exceeds max rune length", segment)
			}
		})
	}
}

func TestTruncateToRunes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		max      int
		expected string
	}{
		{
			name:     "ASCII shorter than max is returned unchanged",
			input:    "hello",
			max:      255,
			expected: "hello",
		},
		{
			name:     "ASCII exactly at max is returned unchanged",
			input:    strings.Repeat("a", 255),
			max:      255,
			expected: strings.Repeat("a", 255),
		},
		{
			name:     "ASCII over max is truncated by rune count",
			input:    strings.Repeat("a", 300),
			max:      255,
			expected: strings.Repeat("a", 255),
		},
		{
			name:     "multi-byte runes are not split",
			input:    strings.Repeat("é", 300), // é is 2 bytes in UTF-8
			max:      255,
			expected: strings.Repeat("é", 255),
		},
		{
			name:     "string fits in bytes but not byte-equal to runes is unchanged when under cap",
			input:    "café",
			max:      10,
			expected: "café",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := truncateToRunes(test.input, test.max)
			assert.Equal(t, test.expected, got)
			assert.True(t, utf8.ValidString(got), "result must be valid UTF-8")
		})
	}
}

// TestIsMissingSearchAttributeError verifies detection of InvalidArgument errors
// that indicate unregistered custom search attributes.
func TestIsMissingSearchAttributeError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "InvalidArgument mentioning search attribute",
			err:  &serviceerror.InvalidArgument{Message: "invalid search attributes: MediaFilePath is not a registered search attribute"},
			want: true,
		},
		{
			name: "InvalidArgument with uppercase Search Attribute",
			err:  &serviceerror.InvalidArgument{Message: "Search Attribute MediaMappingName not found"},
			want: true,
		},
		{
			name: "InvalidArgument about something else",
			err:  &serviceerror.InvalidArgument{Message: "invalid task queue name"},
			want: false,
		},
		{
			name: "non-InvalidArgument error",
			err:  errors.New("connection refused"),
			want: false,
		},
		{
			name: "wrapped InvalidArgument mentioning search attribute",
			err:  fmt.Errorf("dispatch failed: %w", &serviceerror.InvalidArgument{Message: "invalid search attributes: MediaType is not registered"}),
			want: true,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, isMissingSearchAttributeError(test.err))
		})
	}
}
