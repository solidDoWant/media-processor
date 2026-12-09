package media

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uber-go/tally/v4"

	"github.com/solidDoWant/media-processor/pkg/medialib"
	"github.com/solidDoWant/media-processor/pkg/webhook"
)

func TestTranscodeActivity_EmitsSyncMetrics(t *testing.T) {
	bursts := speechBursts()
	src := buildSyncFixture(t,
		[]syncFixtureAudio{{}, {Offset: 0.5}},
		[]syncFixtureSubtitle{
			{Cues: randomIntervals(99, syncFixtureSeconds-5, 0.8, 3.0, 0.6, 4.0)},
			{Cues: transformIntervals(bursts, 1, 2.5)},
		},
	)

	probe, err := RunProbe(t.Context(), src, "", true, true)
	require.NoError(t, err)

	scope := tally.NewTestScope("", nil)
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, scope)

	input := MediaInput{FilePath: src, MediaType: medialib.MovieType, MappingName: "downloads", OutputPath: t.TempDir()}
	_, err = env.ExecuteActivity(a.Transcode, input, probe, DetectCropOutput{})
	require.NoError(t, err)

	snap := scope.Snapshot()
	base := map[string]string{"media_type": "movie", "mapping_name": "downloads"}

	withTags := func(extra map[string]string) map[string]string {
		tags := map[string]string{}
		for key, value := range base {
			tags[key] = value
		}

		for key, value := range extra {
			tags[key] = value
		}

		return tags
	}

	tests := []struct {
		name     string
		metric   string
		tags     map[string]string
		expected int64
	}{
		{
			name:     "dropped subtitle stream",
			metric:   metricSyncStreamsChecked,
			tags:     withTags(map[string]string{"stream_type": "subtitle", "outcome": SyncOutcomeDropped}),
			expected: 1,
		},
		{
			name:     "corrected subtitle stream",
			metric:   metricSyncStreamsChecked,
			tags:     withTags(map[string]string{"stream_type": "subtitle", "outcome": SyncOutcomeCorrected}),
			expected: 1,
		},
		{
			name:     "flagged audio streams",
			metric:   metricSyncStreamsChecked,
			tags:     withTags(map[string]string{"stream_type": "audio", "outcome": SyncOutcomeFlagged}),
			expected: 2,
		},
		{
			name:     "file flagged for audio desync",
			metric:   metricSyncFlaggedFiles,
			tags:     withTags(map[string]string{"reason": FlagReasonAudioDesync}),
			expected: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.EqualValues(t, test.expected, findCounter(t, snap, test.metric, test.tags).Value())
		})
	}

	t.Run("correction offset histogram", func(t *testing.T) {
		histograms := findHistograms(snap, metricSubtitleSyncCorrection)
		require.Len(t, histograms, 1)
		assert.Equal(t, "1.0000", histograms[0].Tags()["scale"])
	})
}

func TestTranscodeActivity_OutputDurationMismatchEmitsCounter(t *testing.T) {
	src := buildSyncFixture(t, []syncFixtureAudio{{}}, nil)
	stretched := remuxWithStretchedAudio(t, src, 1.2)

	beforeOutputVerification = func(tempPath string) error {
		data, err := os.ReadFile(stretched)
		if err != nil {
			return err
		}

		return os.WriteFile(tempPath, data, 0o600)
	}

	t.Cleanup(func() { beforeOutputVerification = nil })

	probe, err := RunProbe(t.Context(), src, "", true, true)
	require.NoError(t, err)

	scope := tally.NewTestScope("", nil)
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, scope)

	input := MediaInput{FilePath: src, MediaType: medialib.MovieType, MappingName: "downloads", OutputPath: t.TempDir()}
	_, err = env.ExecuteActivity(a.Transcode, input, probe, DetectCropOutput{})
	require.Error(t, err)

	counter := findCounter(t, scope.Snapshot(), metricOutputDurationMismatch, map[string]string{"media_type": "movie", "mapping_name": "downloads"})
	assert.EqualValues(t, 1, counter.Value())
}

func TestTranscodeActivity_UnusableSpeechEmitsCounter(t *testing.T) {
	src := buildSyncFixtureWithSpeech(t, denseSpeech(),
		[]syncFixtureAudio{{}},
		[]syncFixtureSubtitle{{Cues: randomIntervals(99, syncFixtureSeconds-5, 0.8, 3.0, 0.6, 4.0)}},
	)

	probe, err := RunProbe(t.Context(), src, "", true, true)
	require.NoError(t, err)

	scope := tally.NewTestScope("", nil)
	a, env := newActivityEnv(t, MediaWorkflowConfig{}, &stubLibraryClient{}, &stubLibraryClient{}, &webhook.Client{}, scope)

	input := MediaInput{FilePath: src, MediaType: medialib.MovieType, MappingName: "downloads", OutputPath: t.TempDir()}
	_, err = env.ExecuteActivity(a.Transcode, input, probe, DetectCropOutput{})
	require.NoError(t, err)

	snap := scope.Snapshot()
	base := map[string]string{"media_type": "movie", "mapping_name": "downloads"}

	assert.EqualValues(t, 1, findCounter(t, snap, metricSubtitleSyncSpeechUnusable, base).Value())

	inconclusive := map[string]string{"media_type": "movie", "mapping_name": "downloads", "stream_type": "subtitle", "outcome": SyncOutcomeInconclusive}
	assert.EqualValues(t, 1, findCounter(t, snap, metricSyncStreamsChecked, inconclusive).Value())
}
