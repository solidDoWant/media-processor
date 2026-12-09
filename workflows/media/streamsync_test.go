package media

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/asticode/go-astiav"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"github.com/solidDoWant/media-processor/pkg/avsync"
)

// transcodeFixture probes and transcodes src with the given sync config and
// returns the output.
func transcodeFixture(t *testing.T, src string, cfg SyncCheckConfig) (TranscodeOutput, error) {
	t.Helper()

	probe, err := RunProbe(t.Context(), src, "", true, true)
	require.NoError(t, err)
	require.True(t, probe.IsValidMedia)

	return RunTranscode(t.Context(), TranscodeRequest{
		FilePath:  src,
		Probe:     probe,
		OutputDir: t.TempDir(),
		SyncCheck: cfg,
	})
}

func subtitleResult(t *testing.T, report *SyncReport, index int) SubtitleSyncResult {
	t.Helper()
	require.NotNil(t, report)

	for _, result := range report.Subtitles {
		if result.Index == index {
			return result
		}
	}

	require.Failf(t, "no subtitle result", "stream %d not in report %+v", index, report.Subtitles)

	return SubtitleSyncResult{}
}

func audioResult(t *testing.T, report *SyncReport, index int) AudioSyncResult {
	t.Helper()
	require.NotNil(t, report)

	for _, result := range report.Audio {
		if result.Index == index {
			return result
		}
	}

	require.Failf(t, "no audio result", "stream %d not in report %+v", index, report.Audio)

	return AudioSyncResult{}
}

// assertCuesNear asserts that the packets' presentation times and durations
// match the expected packets' within tolerance seconds.
func assertCuesNear(t *testing.T, expected, packets []testPacket, tolerance float64) {
	t.Helper()
	require.Len(t, packets, len(expected))

	for i, packet := range packets {
		assert.InDelta(t, expected[i].Pts, packet.Pts, tolerance, "cue %d start", i)
		assert.InDelta(t, expected[i].Duration, packet.Duration, tolerance, "cue %d duration", i)
	}
}

func TestRunTranscode_SubtitleSync(t *testing.T) {
	bursts := speechBursts()
	random := randomIntervals(99, syncFixtureSeconds-5, 0.8, 3.0, 0.6, 4.0)

	// Stream layout: 0 video, 1 audio, 2 random (marked default), 3 aligned,
	// 4 shifted +2.5 s, 5 scaled by 25/23.976.
	src := buildSyncFixture(t,
		[]syncFixtureAudio{{}},
		[]syncFixtureSubtitle{
			{Cues: random, Title: "random"},
			{Cues: bursts, Title: "aligned"},
			{Cues: transformIntervals(bursts, 1, 2.5), Title: "shifted"},
			{Cues: transformIntervals(bursts, ntscFilmScale, 0), Title: "scaled"},
		},
	)

	out, err := transcodeFixture(t, src, SyncCheckConfig{})
	require.NoError(t, err)

	t.Run("random cues are dropped", func(t *testing.T) {
		assert.Equal(t, SyncOutcomeDropped, subtitleResult(t, out.Sync, 2).Outcome)
	})

	t.Run("aligned stream is left untouched", func(t *testing.T) {
		result := subtitleResult(t, out.Sync, 3)
		assert.Equal(t, SyncOutcomeAligned, result.Outcome)
	})

	t.Run("shifted stream is corrected by the inverse offset", func(t *testing.T) {
		result := subtitleResult(t, out.Sync, 4)
		assert.Equal(t, SyncOutcomeCorrected, result.Outcome)
		assert.InDelta(t, -2.5, result.Offset, 0.05)
		assert.InDelta(t, 1.0, result.Scale, 1e-9)
	})

	t.Run("scaled stream is corrected by the inverse scale", func(t *testing.T) {
		result := subtitleResult(t, out.Sync, 5)
		assert.Equal(t, SyncOutcomeCorrected, result.Outcome)
		assert.InDelta(t, 1/ntscFilmScale, result.Scale, 1e-9)
		assert.InDelta(t, 0, result.Offset, 0.05)
	})

	// Output layout: 0 video, 1 audio, 2 aligned, 3 shifted, 4 scaled.
	subtitleIndices, defaults := streamsOfType(t, out.DestFilePath, astiav.MediaTypeSubtitle)
	require.Equal(t, []int{2, 3, 4}, subtitleIndices, "the random stream must be removed from the output")

	t.Run("default moves to the aligned stream when the default is dropped", func(t *testing.T) {
		assert.Equal(t, []bool{true, false, false}, defaults)
	})

	t.Run("aligned stream packets are bit-identical to the source", func(t *testing.T) {
		assert.Equal(t, readStreamPackets(t, src, 3), readStreamPackets(t, out.DestFilePath, 2))
	})

	t.Run("corrected streams line up with the aligned stream", func(t *testing.T) {
		aligned := readStreamPackets(t, src, 3)
		assertCuesNear(t, aligned, readStreamPackets(t, out.DestFilePath, 3), 0.05)

		// The scaled stream loses the cues that ran past the end of the
		// fixture, so compare only the ones it carries.
		scaled := readStreamPackets(t, out.DestFilePath, 4)
		require.NotEmpty(t, scaled)
		assertCuesNear(t, aligned[:len(scaled)], scaled, 0.05)
	})
}

func TestRunTranscode_SubtitleSyncDisabledLeavesStreamsUntouched(t *testing.T) {
	bursts := speechBursts()
	shifted := transformIntervals(bursts, 1, 2.5)

	src := buildSyncFixture(t, []syncFixtureAudio{{}}, []syncFixtureSubtitle{{Cues: shifted}})

	out, err := transcodeFixture(t, src, SyncCheckConfig{DisableAnalysis: true})
	require.NoError(t, err)

	require.NotNil(t, out.Sync)
	assert.Empty(t, out.Sync.Subtitles)
	assert.Equal(t, readStreamPackets(t, src, 2), readStreamPackets(t, out.DestFilePath, 2))
}

func TestRunTranscode_AudioSync(t *testing.T) {
	tests := []struct {
		name            string
		audio           []syncFixtureAudio
		expected        map[int]string
		expectedOutput  []int
		expectedFlagged []string
	}{
		{
			name:            "offset stream is dropped when the others agree",
			audio:           []syncFixtureAudio{{}, {}, {Offset: 0.5}},
			expected:        map[int]string{1: SyncOutcomeAligned, 2: SyncOutcomeAligned, 3: SyncOutcomeDropped},
			expectedOutput:  []int{1, 2},
			expectedFlagged: nil,
		},
		{
			name:            "file is flagged when no stream can be singled out",
			audio:           []syncFixtureAudio{{}, {Offset: 0.5}},
			expected:        map[int]string{1: SyncOutcomeFlagged, 2: SyncOutcomeFlagged},
			expectedOutput:  []int{1, 2},
			expectedFlagged: []string{FlagReasonAudioDesync},
		},
		{
			name:            "streams in sync are kept",
			audio:           []syncFixtureAudio{{}, {}},
			expected:        map[int]string{1: SyncOutcomeAligned, 2: SyncOutcomeAligned},
			expectedOutput:  []int{1, 2},
			expectedFlagged: nil,
		},
		{
			// Commentary is removed before the timing checks run, so the
			// offset commentary track is neither compared nor flagged.
			name:            "commentary streams are not compared",
			audio:           []syncFixtureAudio{{}, {Offset: 0.5, Title: "Director's Commentary"}},
			expected:        map[int]string{},
			expectedOutput:  []int{1},
			expectedFlagged: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			src := buildSyncFixture(t, test.audio, nil)

			out, err := transcodeFixture(t, src, SyncCheckConfig{})
			require.NoError(t, err)

			require.NotNil(t, out.Sync)
			require.Len(t, out.Sync.Audio, len(test.expected))

			for index, outcome := range test.expected {
				assert.Equal(t, outcome, audioResult(t, out.Sync, index).Outcome, "stream %d", index)
			}

			assert.Equal(t, test.expectedFlagged, out.Sync.FlagReasons)

			audioIndices, _ := streamsOfType(t, out.DestFilePath, astiav.MediaTypeAudio)
			assert.Equal(t, test.expectedOutput, audioIndices)
		})
	}
}

// TestRunTranscode_OutputDurationMismatchFails simulates a transcoder bug
// that stretches an audio stream's timestamps by 1.2× (as a stream-copy
// timestamp bug would) and checks that the output is refused.
func TestRunTranscode_OutputDurationMismatchFails(t *testing.T) {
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

	outputDir := t.TempDir()
	_, err = RunTranscode(t.Context(), TranscodeRequest{FilePath: src, Probe: probe, OutputDir: outputDir})
	require.Error(t, err)

	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr), "error must be a Temporal application error: %v", err)
	assert.True(t, appErr.NonRetryable())
	assert.Equal(t, errTypeOutputDurationMismatch, appErr.Type())
	assert.Contains(t, appErr.Error(), "output stream 1")

	entries, err := os.ReadDir(outputDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "neither the output nor the temp file may be left behind")
}

func TestRunTranscode_SourceDurationMismatchIsFlaggedNotFailed(t *testing.T) {
	src := remuxWithStretchedAudio(t, buildSyncFixture(t, []syncFixtureAudio{{}}, nil), 1.2)

	out, err := transcodeFixture(t, src, SyncCheckConfig{})
	require.NoError(t, err)

	require.NotNil(t, out.Sync)
	assert.Equal(t, []string{FlagReasonSourceDurationMismatch}, out.Sync.FlagReasons)

	_, statErr := os.Stat(out.DestFilePath)
	require.NoError(t, statErr)
	assert.Equal(t, ".mkv", filepath.Ext(out.DestFilePath))
}

func TestOffVideo(t *testing.T) {
	video := avsync.Extent{MediaType: avsync.MediaTypeVideo, Start: 0, End: 1000, Packets: 1}

	tests := []struct {
		name     string
		extent   avsync.Extent
		expected bool
	}{
		{
			name:     "audio matching the video",
			extent:   avsync.Extent{MediaType: avsync.MediaTypeAudio, Start: 0, End: 1001, Packets: 1},
			expected: false,
		},
		{
			name:     "audio stretched by 1.2",
			extent:   avsync.Extent{MediaType: avsync.MediaTypeAudio, Start: 0, End: 1200, Packets: 1},
			expected: true,
		},
		{
			name:     "audio much shorter than the video",
			extent:   avsync.Extent{MediaType: avsync.MediaTypeAudio, Start: 0, End: 900, Packets: 1},
			expected: true,
		},
		{
			name:     "subtitle ending early is normal",
			extent:   avsync.Extent{MediaType: avsync.MediaTypeSubtitle, Start: 10, End: 600, Packets: 1},
			expected: false,
		},
		{
			name:     "subtitle ending long after the video",
			extent:   avsync.Extent{MediaType: avsync.MediaTypeSubtitle, Start: 10, End: 1050, Packets: 1},
			expected: true,
		},
		{
			name:     "stream without packets",
			extent:   avsync.Extent{MediaType: avsync.MediaTypeAudio},
			expected: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, offVideo(test.extent, video))
		})
	}
}
