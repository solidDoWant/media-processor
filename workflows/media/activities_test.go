package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uber-go/tally/v4"
	contribtally "go.temporal.io/sdk/contrib/tally"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/solidDoWant/media-processor/pkg/ffmpeg"
	"github.com/solidDoWant/media-processor/pkg/medialib"
	"github.com/solidDoWant/media-processor/pkg/webhook"
)

// newActivityEnv builds an Activities backed by the supplied stubs and a
// TestActivityEnvironment with all activities registered. The supplied tally
// TestScope is wired through as the SDK metrics handler so emissions made via
// activity.GetMetricsHandler land in the snapshot.
func newActivityEnv(t *testing.T, cfg MediaWorkflowConfig, radarr, sonarr medialib.ArrLibrary, wh *webhook.Client, scope tally.TestScope) (*Activities, *testsuite.TestActivityEnvironment) {
	t.Helper()

	a, err := NewActivities(cfg, radarr, sonarr, wh)
	require.NoError(t, err)

	suite := &testsuite.WorkflowTestSuite{}
	if scope != nil {
		suite.SetMetricsHandler(contribtally.NewMetricsHandler(scope))
	}

	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(a.Probe)
	env.RegisterActivity(a.DetectCrop)
	env.RegisterActivity(a.Transcode)
	env.RegisterActivity(a.Notify)
	env.RegisterActivity(a.Cleanup)
	env.RegisterActivity(a.NotifyFailure)

	return a, env
}

func TestNotify_CallsLibraryImport(t *testing.T) {
	radarr := &stubLibraryClient{}
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, radarr, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Notify,
		MediaInput{FilePath: "/in/movie.mkv", MediaType: medialib.MovieType, OutputPath: "/out"},
		TranscodeOutput{DestFilePath: "/out/movie.mkv", DestFileSizeBytes: 745_031_981},
	)
	require.NoError(t, err)

	require.Len(t, radarr.importCalls, 1)
	assert.Equal(t, "/out/movie.mkv", radarr.importCalls[0])
	assert.Equal(t, int64(745_031_981), radarr.importCallSizes[0])
}

func TestNotify_OutputRemotePathSubstitutedInImportCall(t *testing.T) {
	radarr := &stubLibraryClient{}
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, radarr, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Notify,
		MediaInput{
			FilePath: "/in/movie.mkv", MediaType: medialib.MovieType,
			OutputPath: "/processed", OutputRemotePath: "/remote/movies",
		},
		TranscodeOutput{DestFilePath: "/processed/movie.mkv"},
	)
	require.NoError(t, err)

	require.Len(t, radarr.importCalls, 1)
	assert.Equal(t, "/remote/movies/movie.mkv", radarr.importCalls[0])
}

func TestNotify_LibraryImportFailurePropagates(t *testing.T) {
	radarr := &stubLibraryClient{err: errors.New("radarr unreachable")}
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, radarr, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Notify,
		MediaInput{FilePath: "/in/movie.mkv", MediaType: medialib.MovieType, OutputPath: "/out"},
		TranscodeOutput{DestFilePath: "/out/movie.mkv"},
	)
	require.Error(t, err, "library import failure should propagate")
}

// TestNotify_NotInLibrarySkipsWithoutError verifies that when the library
// reports the media item is no longer present (medialib.ErrNotFound), Notify
// treats it as a benign skip: it returns no error (so the workflow does not
// retry or fire the failure webhook) and signals ImportSkipped so Cleanup
// removes the orphaned output file.
func TestNotify_NotInLibrarySkipsWithoutError(t *testing.T) {
	radarr := &stubLibraryClient{err: fmt.Errorf("notify: %w", medialib.ErrNotFound)}
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, radarr, &stubLibraryClient{}, &webhook.Client{}, nil)

	val, err := env.ExecuteActivity(a.Notify,
		MediaInput{FilePath: "/in/movie.mkv", MediaType: medialib.MovieType, OutputPath: "/out"},
		TranscodeOutput{DestFilePath: "/out/movie.mkv"},
	)
	require.NoError(t, err, "a media item no longer in the library is a benign skip, not a failure")

	var got NotifyOutput
	require.NoError(t, val.Get(&got))
	assert.True(t, got.ImportSkipped, "Notify should signal the import was skipped")
}

// TestNotify_NotUpgradeSkipsWithoutError verifies that when the library rejects
// the import because its existing file is already an equal or better version
// (medialib.ErrNotUpgrade), Notify treats it as a benign skip: it returns no
// error (so the workflow does not retry or fire the failure webhook) and signals
// ImportSkipped so Cleanup removes the orphaned output file.
func TestNotify_NotUpgradeSkipsWithoutError(t *testing.T) {
	radarr := &stubLibraryClient{err: fmt.Errorf("notify: %w", medialib.ErrNotUpgrade)}
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, radarr, &stubLibraryClient{}, &webhook.Client{}, nil)

	val, err := env.ExecuteActivity(a.Notify,
		MediaInput{FilePath: "/in/movie.mkv", MediaType: medialib.MovieType, OutputPath: "/out"},
		TranscodeOutput{DestFilePath: "/out/movie.mkv"},
	)
	require.NoError(t, err, "an existing equal-or-better library file is a benign skip, not a failure")

	var got NotifyOutput
	require.NoError(t, val.Get(&got))
	assert.True(t, got.ImportSkipped, "Notify should signal the import was skipped")
}

func TestCleanup_DeletesSource(t *testing.T) {
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "movie.mkv")
	require.NoError(t, os.WriteFile(srcPath, []byte("source"), 0o600))

	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Cleanup, MediaInput{FilePath: srcPath, MediaType: medialib.MovieType}, TranscodeOutput{}, NotifyOutput{})
	require.NoError(t, err)

	_, statErr := os.Stat(srcPath)
	assert.True(t, os.IsNotExist(statErr), "source should be deleted")
}

func TestCleanup_PreserveSourceWritesSentinel(t *testing.T) {
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "movie.mkv")
	require.NoError(t, os.WriteFile(srcPath, []byte("source"), 0o600))

	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Cleanup, MediaInput{
		FilePath: srcPath, MediaType: medialib.MovieType, PreserveSource: true,
	}, TranscodeOutput{}, NotifyOutput{})
	require.NoError(t, err)

	_, statErr := os.Stat(srcPath)
	assert.NoError(t, statErr, "source should be preserved when PreserveSource is true")

	sentinel := filepath.Join(srcDir, ".movie.mkv.done")
	_, sentErr := os.Stat(sentinel)
	assert.NoError(t, sentErr, "sentinel should be written next to the preserved source")
}

// TestCleanup_ImportSkippedRemovesOutputFile verifies that when Notify skipped
// the import (the media item is no longer in the library), Cleanup removes the
// orphaned transcoded output file — which a successful arr import would
// normally have consumed — and then prunes the now-empty output directory.
func TestCleanup_ImportSkippedRemovesOutputFile(t *testing.T) {
	srcRoot := t.TempDir()
	srcPath := filepath.Join(srcRoot, "movie.mkv")
	require.NoError(t, os.WriteFile(srcPath, []byte("source"), 0o600))

	outputRoot := t.TempDir()
	outSub := filepath.Join(outputRoot, "Movie.2020")
	require.NoError(t, os.MkdirAll(outSub, 0o755))
	destFilePath := filepath.Join(outSub, "movie.mkv")
	require.NoError(t, os.WriteFile(destFilePath, []byte("transcoded"), 0o600))

	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Cleanup, MediaInput{
		FilePath:   srcPath,
		MediaType:  medialib.MovieType,
		WatchRoot:  srcRoot,
		OutputPath: outputRoot,
	}, TranscodeOutput{DestFilePath: destFilePath}, NotifyOutput{ImportSkipped: true})
	require.NoError(t, err)

	_, statErr := os.Stat(destFilePath)
	assert.True(t, os.IsNotExist(statErr), "orphaned output file should be removed when the import was skipped")

	_, statErr = os.Stat(outSub)
	assert.True(t, os.IsNotExist(statErr), "emptied output subdir should be pruned after the output file is removed")

	_, statErr = os.Stat(srcPath)
	assert.True(t, os.IsNotExist(statErr), "source should still be deleted")
}

// TestCleanup_ImportNotSkippedLeavesExistingOutputFile verifies that in the
// normal (import succeeded) case Cleanup does not delete the output file. The
// arr service is responsible for moving it; Cleanup only prunes empty dirs.
func TestCleanup_ImportNotSkippedLeavesExistingOutputFile(t *testing.T) {
	srcRoot := t.TempDir()
	srcPath := filepath.Join(srcRoot, "movie.mkv")
	require.NoError(t, os.WriteFile(srcPath, []byte("source"), 0o600))

	outputRoot := t.TempDir()
	outSub := filepath.Join(outputRoot, "Movie.2020")
	require.NoError(t, os.MkdirAll(outSub, 0o755))
	destFilePath := filepath.Join(outSub, "movie.mkv")
	require.NoError(t, os.WriteFile(destFilePath, []byte("transcoded"), 0o600))

	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Cleanup, MediaInput{
		FilePath:   srcPath,
		MediaType:  medialib.MovieType,
		WatchRoot:  srcRoot,
		OutputPath: outputRoot,
	}, TranscodeOutput{DestFilePath: destFilePath}, NotifyOutput{})
	require.NoError(t, err)

	_, statErr := os.Stat(destFilePath)
	assert.NoError(t, statErr, "output file must be left in place when the import was not skipped")
}

func TestCleanup_AlreadyDeletedSourceIsNotAnError(t *testing.T) {
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "movie.mkv")
	// Do NOT create the file: simulate a retried cleanup after the previous
	// attempt already removed it.

	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Cleanup, MediaInput{FilePath: srcPath, MediaType: medialib.MovieType}, TranscodeOutput{}, NotifyOutput{})
	require.NoError(t, err, "cleanup must be idempotent so retries do not fail when the file is already gone")
}

// TestCleanup_PrunesOutputDirAfterImport verifies that the mirrored output
// subdirectory is removed once Notify has drained the transcoded file (so by
// the time Cleanup runs, the file is gone and the directory is empty).
func TestCleanup_PrunesOutputDirAfterImport(t *testing.T) {
	srcRoot := t.TempDir()
	srcSub := filepath.Join(srcRoot, "Show.S01E01")
	require.NoError(t, os.MkdirAll(srcSub, 0o755))

	srcPath := filepath.Join(srcSub, "video.mkv")
	require.NoError(t, os.WriteFile(srcPath, []byte("source"), 0o600))

	outputRoot := t.TempDir()
	outSub := filepath.Join(outputRoot, "Show.S01E01")
	require.NoError(t, os.MkdirAll(outSub, 0o755))
	// destFilePath points at the (now-moved) transcoded file. The directory
	// is empty, mirroring the post-import state.
	destFilePath := filepath.Join(outSub, "video.mkv")

	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Cleanup, MediaInput{
		FilePath:   srcPath,
		MediaType:  medialib.MovieType,
		WatchRoot:  srcRoot,
		OutputPath: outputRoot,
	}, TranscodeOutput{DestFilePath: destFilePath}, NotifyOutput{})
	require.NoError(t, err)

	_, statErr := os.Stat(outSub)
	assert.True(t, os.IsNotExist(statErr), "empty output subdir should be pruned after Notify drains the file")

	_, statErr = os.Stat(outputRoot)
	assert.NoError(t, statErr, "output root must not be removed")
}

// TestCleanup_RetainEmptyDirsSkipsOutputPruning verifies that when the user
// has opted to retain empty directories, the output side is also skipped.
func TestCleanup_RetainEmptyDirsSkipsOutputPruning(t *testing.T) {
	srcRoot := t.TempDir()
	srcPath := filepath.Join(srcRoot, "video.mkv")
	require.NoError(t, os.WriteFile(srcPath, []byte("source"), 0o600))

	outputRoot := t.TempDir()
	outSub := filepath.Join(outputRoot, "release")
	require.NoError(t, os.MkdirAll(outSub, 0o755))
	destFilePath := filepath.Join(outSub, "video.mkv")

	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.Cleanup, MediaInput{
		FilePath:               srcPath,
		MediaType:              medialib.MovieType,
		WatchRoot:              srcRoot,
		OutputPath:             outputRoot,
		RetainEmptyDirectories: true,
	}, TranscodeOutput{DestFilePath: destFilePath}, NotifyOutput{})
	require.NoError(t, err)

	_, statErr := os.Stat(outSub)
	assert.NoError(t, statErr, "output subdir must be kept when RetainEmptyDirectories is true")
}

func TestNotifyFailure_SendsWebhookPayload(t *testing.T) {
	var (
		called    bool
		payload   map[string]string
		bodyError error
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		bodyError = json.NewDecoder(r.Body).Decode(&payload)

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{URL: srv.URL}, nil)

	_, err := env.ExecuteActivity(a.NotifyFailure, MediaInput{FilePath: "/in/movie.mkv"}, "transcode", "ffmpeg exited with code 1")
	require.NoError(t, err)
	require.NoError(t, bodyError)
	require.True(t, called, "webhook should be invoked")

	assert.Equal(t, MediaWorkflowName, payload["workflow"])
	assert.Equal(t, "/in/movie.mkv", payload["file_path"])
	assert.Equal(t, "transcode", payload["step"])
	assert.Equal(t, "transcode: ffmpeg exited with code 1", payload["error"])
}

func TestNotifyFailure_NoWebhookUrlIsNoop(t *testing.T) {
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, nil)

	_, err := env.ExecuteActivity(a.NotifyFailure, MediaInput{FilePath: "/in/movie.mkv"}, "probe", "boom")
	require.NoError(t, err, "missing webhook URL is acceptable; activity must not error")
}

// TestResolveHighCardinalityLabels_StableKeySetAcrossOutcomes guards against
// the tally→Prometheus registration-conflict pitfall: every outcome of the
// arr-library lookup (success, error, nil-info) must produce the same set
// of tag keys, otherwise the tally cached reporter would attempt two
// Prometheus registrations of the same metric name with different label
// names — the second one becoming a noopMetric and silently dropping
// observations for whichever outcome registered second.
func TestResolveHighCardinalityLabels_StableKeySetAcrossOutcomes(t *testing.T) {
	tests := []struct {
		name   string
		stub   *stubLibraryClient
		input  MediaInput
		assert func(t *testing.T, tags map[string]string)
	}{
		{
			name:  "success movie populates id/title/year and leaves episode keys empty",
			stub:  &stubLibraryClient{infoResult: medialib.NewMovie(1, "Movie", 2020)},
			input: MediaInput{MediaType: medialib.MovieType, FilePath: "/x"},
			assert: func(t *testing.T, tags map[string]string) {
				assert.Equal(t, "1", tags["id"])
				assert.Equal(t, "", tags["series_title"])
			},
		},
		{
			name:   "GetInfo error returns empty values for every key",
			stub:   &stubLibraryClient{infoErr: errors.New("radarr down")},
			input:  MediaInput{MediaType: medialib.MovieType, FilePath: "/x"},
			assert: func(t *testing.T, tags map[string]string) { assert.Equal(t, "", tags["id"]) },
		},
		{
			name:   "GetInfo nil result returns empty values for every key",
			stub:   &stubLibraryClient{},
			input:  MediaInput{MediaType: medialib.MovieType, FilePath: "/x"},
			assert: func(t *testing.T, tags map[string]string) { assert.Equal(t, "", tags["id"]) },
		},
	}

	wantKeys := []string{"episode_number", "id", "season_number", "series_title", "title", "year"}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a, err := NewActivities(MediaWorkflowConfig{HighCardinalityLabels: true}, test.stub, &stubLibraryClient{}, &webhook.Client{})
			require.NoError(t, err)

			// resolveHighCardinalityLabels is a method, not a registered
			// activity. Wrap it in an inline activity so its inner
			// activity.GetMetricsHandler / GetLogger calls find a real
			// activity context.
			wrap := func(ctx context.Context, in MediaInput) (map[string]string, error) {
				return a.resolveHighCardinalityLabels(ctx, in, test.stub), nil
			}

			suite := &testsuite.WorkflowTestSuite{}
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivity(wrap)

			val, err := env.ExecuteActivity(wrap, test.input)
			require.NoError(t, err)

			var got map[string]string
			require.NoError(t, val.Get(&got))

			assert.Equal(t, wantKeys, slices.Sorted(maps.Keys(got)),
				"key set must be identical across all GetInfo outcomes")
			test.assert(t, got)
		})
	}
}

// TestEmitTranscodeMetrics_FullTagSetAndArtworkCounter verifies the
// post-transcode emission path: source/destination file-size histograms and
// the transcode-duration histogram all carry the full transcode tag set
// (with HC labels merged in when supplied), and the artwork-fetch-skipped
// counter only fires when the corresponding TranscodeOutput flag is set.
func TestEmitTranscodeMetrics_FullTagSetAndArtworkCounter(t *testing.T) {
	tests := []struct {
		name              string
		artworkSkipped    bool
		hcTags            map[string]string
		extraTagAssertion func(t *testing.T, tags map[string]string)
	}{
		{
			name:              "no HC, no artwork skip",
			extraTagAssertion: func(t *testing.T, tags map[string]string) { assert.NotContains(t, tags, "id") },
		},
		{
			name:           "artwork skipped fires counter",
			artworkSkipped: true,
		},
		{
			name: "HC tags merged into transcode tag set",
			hcTags: map[string]string{
				"id": "42", "title": "Movie", "year": "2020",
				"series_title": "", "season_number": "", "episode_number": "",
			},
			extraTagAssertion: func(t *testing.T, tags map[string]string) {
				assert.Equal(t, "42", tags["id"])
				assert.Equal(t, "Movie", tags["title"])
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scope := tally.NewTestScope("", nil)
			suite := &testsuite.WorkflowTestSuite{}
			suite.SetMetricsHandler(contribtally.NewMetricsHandler(scope))
			env := suite.NewTestActivityEnvironment()

			input := MediaInput{MediaType: medialib.MovieType, MappingName: "downloads"}
			probe := ProbeOutput{IsValidMedia: true, VideoCodec: "h264", Format: "mp4"}
			out := TranscodeOutput{
				DestCodec:                "hevc",
				DestContainer:            "mkv",
				SourceFileSizeBytes:      5_000_000_000,
				DestFileSizeBytes:        2_000_000_000,
				TranscodeDurationSeconds: 1800,
				HardwareAccelerated:      true,
				ArtworkFetchSkipped:      test.artworkSkipped,
			}

			wrap := func(ctx context.Context) error {
				emitTranscodeMetrics(ctx, input, probe, out, test.hcTags)
				return nil
			}
			env.RegisterActivity(wrap)
			_, err := env.ExecuteActivity(wrap)
			require.NoError(t, err)

			snap := scope.Snapshot()

			expectedBaseTags := map[string]string{
				"media_type":            "movie",
				"mapping_name":          "downloads",
				"source_codec":          "h264",
				"destination_codec":     "hevc",
				"source_container":      "mp4",
				"destination_container": "mkv",
				"hardware_accelerated":  "true",
				"crop_applied":          "false",
			}

			for _, name := range []string{
				"media_workflow_source_file_size_bytes",
				"media_workflow_destination_file_size_bytes",
				"media_workflow_transcode_duration_seconds",
			} {
				h := findHistogram(t, snap, name, expectedBaseTags)
				assertHistogramSampleCount(t, h, 1)

				if test.extraTagAssertion != nil {
					test.extraTagAssertion(t, h.Tags())
				}
			}

			counters := findCounters(snap, "media_workflow_artwork_fetch_skipped")
			if test.artworkSkipped {
				require.Len(t, counters, 1, "artwork-fetch-skipped counter should fire when flag is set")
				assert.EqualValues(t, 1, counters[0].Value())
			} else {
				assert.Empty(t, counters, "artwork-fetch-skipped counter must not fire when flag is unset")
			}
		})
	}
}

// TestEmitTranscodeMetrics_DurationHistogramSuppressedOnReuse verifies that
// when RunTranscode reuses an existing output (signalled by
// TranscodeDurationSeconds == 0), the duration histogram is not emitted, so
// the metric reflects only real transcode work. The file-size histograms
// still fire because the corpus shape is meaningful regardless of reuse.
func TestEmitTranscodeMetrics_DurationHistogramSuppressedOnReuse(t *testing.T) {
	scope := tally.NewTestScope("", nil)
	suite := &testsuite.WorkflowTestSuite{}
	suite.SetMetricsHandler(contribtally.NewMetricsHandler(scope))
	env := suite.NewTestActivityEnvironment()

	input := MediaInput{MediaType: medialib.MovieType, MappingName: "downloads"}
	probe := ProbeOutput{IsValidMedia: true, VideoCodec: "h264", Format: "mp4"}
	out := TranscodeOutput{
		DestCodec:                "h264",
		DestContainer:            "mkv",
		SourceFileSizeBytes:      5_000_000_000,
		DestFileSizeBytes:        2_000_000_000,
		TranscodeDurationSeconds: 0,
	}

	wrap := func(ctx context.Context) error {
		emitTranscodeMetrics(ctx, input, probe, out, nil)
		return nil
	}
	env.RegisterActivity(wrap)
	_, err := env.ExecuteActivity(wrap)
	require.NoError(t, err)

	snap := scope.Snapshot()

	assert.NotEmpty(t, findHistograms(snap, "media_workflow_source_file_size_bytes"),
		"source-size histogram should still fire on reuse so corpus stats remain accurate")
	assert.NotEmpty(t, findHistograms(snap, "media_workflow_destination_file_size_bytes"),
		"destination-size histogram should still fire on reuse so corpus stats remain accurate")
	assert.Empty(t, findHistograms(snap, "media_workflow_transcode_duration_seconds"),
		"transcode-duration histogram must be suppressed when no encoding ran")
}

// TestEmitTranscodeMetrics_CorruptPacketsCounter verifies that the skipped
// corrupt packet count is added to its counter, with the base tags, and that
// the counter is not emitted for a clean transcode.
func TestEmitTranscodeMetrics_CorruptPacketsCounter(t *testing.T) {
	tests := []struct {
		name     string
		skipped  int64
		expected []int64
	}{
		{
			name: "clean transcode emits nothing",
		},
		{
			name:     "skipped packets are added to the counter",
			skipped:  7,
			expected: []int64{7},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scope := tally.NewTestScope("", nil)
			suite := &testsuite.WorkflowTestSuite{}
			suite.SetMetricsHandler(contribtally.NewMetricsHandler(scope))
			env := suite.NewTestActivityEnvironment()

			input := MediaInput{MediaType: medialib.MovieType, MappingName: "downloads"}
			out := TranscodeOutput{DestCodec: "hevc", DestContainer: "mkv", CorruptPacketsSkipped: test.skipped}

			wrap := func(ctx context.Context) error {
				emitTranscodeMetrics(ctx, input, ProbeOutput{}, out, nil)
				return nil
			}
			env.RegisterActivity(wrap)
			_, err := env.ExecuteActivity(wrap)
			require.NoError(t, err)

			var values []int64

			for _, counter := range findCounters(scope.Snapshot(), "media_workflow_transcode_corrupt_packets_skipped") {
				assert.Equal(t, "movie", counter.Tags()["media_type"])
				assert.Equal(t, "downloads", counter.Tags()["mapping_name"])

				values = append(values, counter.Value())
			}

			assert.Equal(t, test.expected, values)
		})
	}
}

// TestTranscodeActivityError verifies that a transcode failed by too many
// corrupt packets becomes a non-retryable MediaInputError, and that other
// failures are returned unchanged so Temporal retries them.
func TestTranscodeActivityError(t *testing.T) {
	corruptErr := fmt.Errorf("transcode: %w: input stream 0: 60 of 100 packets sent to the decoder were corrupt", ffmpeg.ErrTooManyCorruptPackets)
	otherErr := errors.New("transcode: ffmpeg: writing header: I/O error")

	tests := []struct {
		name                 string
		err                  error
		expectedNonRetryable bool
	}{
		{
			name:                 "too many corrupt packets is non-retryable",
			err:                  corruptErr,
			expectedNonRetryable: true,
		},
		{
			name: "other errors stay retryable",
			err:  otherErr,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := transcodeActivityError(test.err)
			require.ErrorIs(t, err, test.err)

			var appErr *temporal.ApplicationError
			if !test.expectedNonRetryable {
				assert.False(t, errors.As(err, &appErr), "error must not be wrapped in an ApplicationError: %v", err)
				return
			}

			require.ErrorAs(t, err, &appErr)
			assert.True(t, appErr.NonRetryable())
			assert.Equal(t, errTypeNonRetryable, appErr.Type())
			assert.Contains(t, appErr.Error(), "input stream 0")
		})
	}
}

// findCounters returns every counter snapshot whose metric name matches
// (after the _total suffix is appended by the naming scope, the on-snapshot
// name is "media_workflow_artwork_fetch_skipped+..." with no suffix because
// tally tracks the raw name; the test scope does not apply the naming scope).
func findCounters(snap tally.Snapshot, name string) []tally.CounterSnapshot {
	var out []tally.CounterSnapshot

	for _, c := range snap.Counters() {
		if c.Name() == name {
			out = append(out, c)
		}
	}

	return out
}

// TestProbe_InvalidMediaEmitsCounterOnly probes a non-media input and verifies
// only the invalid-files counter is incremented; the per-run histograms and
// gauges are skipped because there is no media to describe.
func TestProbe_InvalidMediaEmitsCounterOnly(t *testing.T) {
	scope := tally.NewTestScope("", nil)
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, scope)

	notMedia := filepath.Join(t.TempDir(), "not-a-video.txt")
	require.NoError(t, os.WriteFile(notMedia, []byte("hello"), 0o600))

	_, err := env.ExecuteActivity(a.Probe, MediaInput{
		FilePath: notMedia, MediaType: medialib.MovieType, MappingName: "downloads",
	})
	require.NoError(t, err)

	snap := scope.Snapshot()
	wantTags := map[string]string{"media_type": "movie", "mapping_name": "downloads"}

	counter := findCounter(t, snap, "media_workflow_invalid_files", wantTags)
	assert.EqualValues(t, 1, counter.Value())

	// Track counts are gauges and source-duration is a histogram; neither
	// should fire on an invalid-media probe. (Asserting against the wrong
	// snapshot map here would silently pass — gauge entries don't appear in
	// snap.Histograms() regardless of whether they were emitted.)
	assert.Empty(t, findGauges(snap, "media_workflow_audio_track_count"), "audio gauge must not be emitted for invalid files")
	assert.Empty(t, findGauges(snap, "media_workflow_subtitle_track_count"), "subtitle gauge must not be emitted for invalid files")
	assert.Empty(t, findHistograms(snap, "media_workflow_source_duration_seconds"), "source-duration histogram must not be emitted for invalid files")
}

// TestProbe_ValidMediaEmitsHistogramsAndGauges runs probe against a real
// fixture video and verifies the source-duration histogram + audio/subtitle
// gauges are emitted with the base tag set.
func TestProbe_ValidMediaEmitsHistogramsAndGauges(t *testing.T) {
	scope := tally.NewTestScope("", nil)
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, scope)

	srcPath := copyTestVideo(t)

	_, err := env.ExecuteActivity(a.Probe, MediaInput{
		FilePath: srcPath, MediaType: medialib.MovieType, MappingName: "downloads",
	})
	require.NoError(t, err)

	snap := scope.Snapshot()
	wantTags := map[string]string{"media_type": "movie", "mapping_name": "downloads"}

	durHist := findHistogram(t, snap, "media_workflow_source_duration_seconds", wantTags)
	assertHistogramSampleCount(t, durHist, 1)

	audioGauge := findGauge(t, snap, "media_workflow_audio_track_count", wantTags)
	assert.GreaterOrEqual(t, audioGauge.Value(), float64(0))

	_ = findGauge(t, snap, "media_workflow_subtitle_track_count", wantTags)
}

// hasSubsetTags returns true when actual contains every key/value pair in
// want. Used to look up tally snapshots by metric name + an application
// subset of tags, ignoring SDK-injected worker tags
// (activity_type, namespace, task_queue, workflow_type) that vary by env.
//
// The two-value map lookup is required so that an entry in want with an
// empty-string value (e.g. an HC tag like series_title="" on a movie
// observation) only matches snapshots that actually carry that key, not
// snapshots that simply omit it (Go's zero-value map lookup would otherwise
// return "" for missing keys and false-positive a match).
func hasSubsetTags(actual, want map[string]string) bool {
	for k, v := range want {
		got, ok := actual[k]
		if !ok || got != v {
			return false
		}
	}

	return true
}

func findCounter(t *testing.T, snap tally.Snapshot, name string, wantTags map[string]string) tally.CounterSnapshot {
	t.Helper()

	for _, c := range snap.Counters() {
		if c.Name() == name && hasSubsetTags(c.Tags(), wantTags) {
			return c
		}
	}

	t.Fatalf("counter %q with tags %v not in snapshot; got %v", name, wantTags, allCounterKeys(snap))

	return nil
}

func findGauge(t *testing.T, snap tally.Snapshot, name string, wantTags map[string]string) tally.GaugeSnapshot {
	t.Helper()

	for _, g := range snap.Gauges() {
		if g.Name() == name && hasSubsetTags(g.Tags(), wantTags) {
			return g
		}
	}

	t.Fatalf("gauge %q with tags %v not in snapshot; got %v", name, wantTags, allGaugeKeys(snap))

	return nil
}

func findHistogram(t *testing.T, snap tally.Snapshot, name string, wantTags map[string]string) tally.HistogramSnapshot {
	t.Helper()

	for _, h := range snap.Histograms() {
		if h.Name() == name && hasSubsetTags(h.Tags(), wantTags) {
			return h
		}
	}

	t.Fatalf("histogram %q with tags %v not in snapshot; got %v", name, wantTags, allHistogramKeys(snap))

	return nil
}

// findHistograms returns every snapshot whose metric name matches.
func findHistograms(snap tally.Snapshot, name string) []tally.HistogramSnapshot {
	var out []tally.HistogramSnapshot

	for _, h := range snap.Histograms() {
		if h.Name() == name {
			out = append(out, h)
		}
	}

	return out
}

// findGauges returns every gauge snapshot whose metric name matches.
func findGauges(snap tally.Snapshot, name string) []tally.GaugeSnapshot {
	var out []tally.GaugeSnapshot

	for _, g := range snap.Gauges() {
		if g.Name() == name {
			out = append(out, g)
		}
	}

	return out
}

// assertHistogramSampleCount verifies that exactly want samples were recorded
// across all of the histogram's buckets (value- or duration-typed).
func assertHistogramSampleCount(t *testing.T, h tally.HistogramSnapshot, want int64) {
	t.Helper()

	var total int64
	for _, n := range h.Values() {
		total += n
	}

	for _, n := range h.Durations() {
		total += n
	}

	assert.EqualValues(t, want, total, "histogram %q should have %d samples", h.Name(), want)
}

func allCounterKeys(snap tally.Snapshot) []string {
	out := make([]string, 0, len(snap.Counters()))
	for k := range snap.Counters() {
		out = append(out, k)
	}

	return out
}

func allGaugeKeys(snap tally.Snapshot) []string {
	out := make([]string, 0, len(snap.Gauges()))
	for k := range snap.Gauges() {
		out = append(out, k)
	}

	return out
}

func allHistogramKeys(snap tally.Snapshot) []string {
	out := make([]string, 0, len(snap.Histograms()))
	for k := range snap.Histograms() {
		out = append(out, k)
	}

	return out
}
