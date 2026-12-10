package media

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/media-processor/pkg/avsync"
)

func TestDecideSubtitle(t *testing.T) {
	tests := []struct {
		name     string
		fit      avsync.SubtitleFit
		expected string
	}{
		{
			name:     "aligned fit with low prominence is kept",
			fit:      avsync.SubtitleFit{Offset: 0.04, Scale: 1, Score: 0.62, AuthoredScore: 0.61, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 2.5},
			expected: SyncOutcomeAligned,
		},
		{
			name:     "fit far from zero whose as-authored score is within two percent of the best is kept",
			fit:      avsync.SubtitleFit{Offset: 17.3, Scale: 1, Score: 0.70, AuthoredScore: 0.69, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 20},
			expected: SyncOutcomeAligned,
		},
		{
			name:     "low-confidence fit far from zero whose as-authored score beats the background is kept",
			fit:      avsync.SubtitleFit{Offset: -23.1, Scale: 1, Score: 0.80, AuthoredScore: 0.62, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 4},
			expected: SyncOutcomeUncertain,
		},
		{
			name:     "low-confidence fit at another scale whose as-authored score beats the background is kept",
			fit:      avsync.SubtitleFit{Offset: 0, Scale: 1.0427, Score: 0.80, AuthoredScore: 0.62, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 4},
			expected: SyncOutcomeUncertain,
		},
		{
			name:     "as-authored score equal to the background is dropped",
			fit:      avsync.SubtitleFit{Offset: -23.1, Scale: 1, Score: 0.56, AuthoredScore: 0.5, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 4},
			expected: SyncOutcomeDropped,
		},
		{
			name:     "unrelated stream whose best fit is near zero but only at background level is dropped",
			fit:      avsync.SubtitleFit{Offset: 0.1, Scale: 1, Score: 0.505, AuthoredScore: 0.504, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 4.6},
			expected: SyncOutcomeDropped,
		},
		{
			name:     "unrelated stream whose as-authored score is within two percent of the best but only at background level is dropped",
			fit:      avsync.SubtitleFit{Offset: 31.4, Scale: 1, Score: 0.51, AuthoredScore: 0.504, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 4.6},
			expected: SyncOutcomeDropped,
		},
		{
			name:     "near-zero fit between one and two spreads above background is not treated as aligned",
			fit:      avsync.SubtitleFit{Offset: 0.1, Scale: 1, Score: 0.531, AuthoredScore: 0.53, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 4.6},
			expected: SyncOutcomeUncertain,
		},
		{
			name:     "near-zero fit with no background spread is still aligned",
			fit:      avsync.SubtitleFit{Offset: 0.1, Scale: 1, Score: 0.62, AuthoredScore: 0.61, BackgroundScore: 0.61, BackgroundSpread: 0, Confidence: 4.6},
			expected: SyncOutcomeAligned,
		},
		{
			name:     "confident fit that clearly beats the as-authored timing is corrected",
			fit:      avsync.SubtitleFit{Offset: -2.5, Scale: 1, Score: 0.85, AuthoredScore: 0.45, BackgroundScore: 0.46, BackgroundSpread: 0.01, Confidence: 30},
			expected: SyncOutcomeCorrected,
		},
		{
			name:     "confident fit that barely beats the as-authored timing is not corrected",
			fit:      avsync.SubtitleFit{Offset: -2.5, Scale: 1, Score: 0.72, AuthoredScore: 0.70, BackgroundScore: 0.5, BackgroundSpread: 0.02, Confidence: 30},
			expected: SyncOutcomeUncertain,
		},
	}

	plan := &streamSyncPlan{cfg: SyncCheckConfig{}.withDefaults()}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, plan.decideSubtitle(test.fit))
		})
	}
}

func TestRunTranscode_SubtitleSyncSkipsSparseAndForcedStreams(t *testing.T) {
	bursts := speechBursts()
	require.GreaterOrEqual(t, len(bursts), DefaultSubtitleSyncMinCues, "the fixture dialogue must be dense enough to judge")

	shifted := transformIntervals(bursts, 1, 2.5)

	// Short cues at every burst start: enough cues, but well under 5% of the
	// runtime.
	short := make([]avsync.Interval, len(shifted))
	for i, cue := range shifted {
		short[i] = avsync.Interval{Start: cue.Start, End: cue.Start + 0.1}
	}

	// Stream layout: 0 video, 1 audio, 2 aligned (marked default), then every
	// skipped stream, each delayed by 2.5 s so it would otherwise be corrected.
	src := buildSyncFixture(t,
		[]syncFixtureAudio{{}},
		[]syncFixtureSubtitle{
			{Cues: bursts},
			{Cues: shifted, Forced: true},
			{Cues: shifted, Title: "English (Forced)"},
			{Cues: shifted[:15]},
			{Cues: short},
		},
	)

	out, err := transcodeFixture(t, src, SyncCheckConfig{})
	require.NoError(t, err)

	tests := []struct {
		name           string
		index          int
		expectedReason string
	}{
		{name: "forced disposition", index: 3, expectedReason: subtitleReasonForced},
		{name: "forced title", index: 4, expectedReason: subtitleReasonForced},
		{name: "too few cues", index: 5, expectedReason: subtitleReasonTooFewCues},
		{name: "low cue coverage", index: 6, expectedReason: subtitleReasonLowCoverage},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := subtitleResult(t, out.Sync, test.index)
			assert.Equal(t, SyncOutcomeSkipped, result.Outcome)
			assert.Equal(t, test.expectedReason, result.Reason)
			assert.Equal(t, readStreamPackets(t, src, test.index), readStreamPackets(t, out.DestFilePath, test.index),
				"a skipped stream must be copied unchanged")
		})
	}
}

// denseSpeech is dialogue with almost no pauses, so that well over 80% of
// the runtime is detected as speech.
func denseSpeech() []avsync.Interval {
	return randomIntervals(5, syncFixtureSeconds-5, 2.0, 5.0, 0.25, 0.6)
}

func TestRunTranscode_SubtitleSyncKeepsEveryStreamWhenSpeechIsUnusable(t *testing.T) {
	random := randomIntervals(99, syncFixtureSeconds-5, 0.8, 3.0, 0.6, 4.0)

	// Stream layout: 0 video, 1 audio, 2 random cues, 3 cues delayed by 2.5 s.
	src := buildSyncFixtureWithSpeech(t, denseSpeech(),
		[]syncFixtureAudio{{}},
		[]syncFixtureSubtitle{
			{Cues: random},
			{Cues: transformIntervals(denseSpeech(), 1, 2.5)},
		},
	)

	out, err := transcodeFixture(t, src, SyncCheckConfig{})
	require.NoError(t, err)
	require.NotNil(t, out.Sync)

	assert.True(t, out.Sync.SpeechUnusable)

	for _, index := range []int{2, 3} {
		result := subtitleResult(t, out.Sync, index)
		assert.Equal(t, SyncOutcomeInconclusive, result.Outcome, "stream %d", index)
		assert.Equal(t, subtitleReasonSpeechUnusable, result.Reason, "stream %d", index)
		assert.Equal(t, readStreamPackets(t, src, index), readStreamPackets(t, out.DestFilePath, index),
			"stream %d must be copied unchanged", index)
	}
}
