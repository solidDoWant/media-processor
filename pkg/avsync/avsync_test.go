package avsync

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syntheticDialogue returns non-overlapping intervals with lengths in
// [0.8, 3) s and gaps in [0.6, 4) s, starting at 2 s and ending before end.
func syntheticDialogue(seed uint64, end float64) []Interval {
	rng := rand.New(rand.NewPCG(seed, seed+1))

	var intervals []Interval

	for t := 2.0; ; {
		length := 0.8 + rng.Float64()*2.2
		if t+length > end {
			break
		}

		intervals = append(intervals, Interval{Start: t, End: t + length})
		t += length + 0.6 + rng.Float64()*3.4
	}

	return intervals
}

// speechFromIntervals rasterises intervals into speech bins, flipping each
// bin with probability noise to imitate an imperfect detector.
func speechFromIntervals(intervals []Interval, seconds, noise float64, seed uint64) []bool {
	rng := rand.New(rand.NewPCG(seed, seed+7))
	speech := make([]bool, int(seconds/BinSeconds))

	for _, interval := range intervals {
		for i := int(interval.Start / BinSeconds); i < min(len(speech), int(interval.End/BinSeconds)); i++ {
			speech[i] = true
		}
	}

	for i := range speech {
		if rng.Float64() < noise {
			speech[i] = !speech[i]
		}
	}

	return speech
}

func mapIntervals(intervals []Interval, scale, offset float64) []Interval {
	out := make([]Interval, len(intervals))
	for i, interval := range intervals {
		out[i] = Interval{Start: interval.Start*scale + offset, End: interval.End*scale + offset}
	}

	return out
}

func TestCorrelatorMatchesDirectComputation(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))

	x := make([]float64, 300)
	y := make([]float64, 257)

	for i := range x {
		x[i] = rng.Float64() - 0.5
	}

	for i := range y {
		y[i] = rng.Float64() - 0.5
	}

	const maxLag = 40

	got := newCorrelator(y, len(x), maxLag).correlate(x)
	require.Len(t, got, 2*maxLag+1)

	for d := -maxLag; d <= maxLag; d++ {
		var expected float64

		for n := range x {
			if n+d >= 0 && n+d < len(y) {
				expected += x[n] * y[n+d]
			}
		}

		assert.InDelta(t, expected, got[d+maxLag], 1e-9, "lag %d", d)
	}
}

func TestFitSubtitle(t *testing.T) {
	const seconds = 1800.0

	dialogue := syntheticDialogue(11, seconds-60)
	speech := speechFromIntervals(dialogue, seconds, 0.15, 5)

	tests := []struct {
		name           string
		cues           []Interval
		expectedOffset float64
		expectedScale  float64
		confident      bool
	}{
		{
			name:           "aligned cues",
			cues:           dialogue,
			expectedOffset: 0,
			expectedScale:  1,
			confident:      true,
		},
		{
			name:           "cues late by 2.5 s",
			cues:           mapIntervals(dialogue, 1, 2.5),
			expectedOffset: -2.5,
			expectedScale:  1,
			confident:      true,
		},
		{
			name:           "cues early by 41 s",
			cues:           mapIntervals(dialogue[30:], 1, -41),
			expectedOffset: 41,
			expectedScale:  1,
			confident:      true,
		},
		{
			name:           "cues authored at 25 fps for 23.976 fps video",
			cues:           mapIntervals(dialogue, 25/(24000.0/1001), 0),
			expectedOffset: 0,
			expectedScale:  (24000.0 / 1001) / 25,
			confident:      true,
		},
		{
			name:           "cues authored at 23.976 fps for 24 fps video, then delayed",
			cues:           mapIntervals(dialogue, (24000.0/1001)/24, 1.2),
			expectedOffset: -1.2,
			expectedScale:  24 / (24000.0 / 1001),
			confident:      true,
		},
		{
			name:      "random cues",
			cues:      syntheticDialogue(77, seconds-60),
			confident: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fit, ok := FitSubtitle(speech, test.cues, 60)
			require.True(t, ok)

			if !test.confident {
				assert.Less(t, fit.Confidence, 6.0, "random cues must not produce a confident fit: %+v", fit)
				return
			}

			assert.Greater(t, fit.Confidence, 15.0, "fit: %+v", fit)
			assert.InDelta(t, test.expectedOffset, fit.Offset, 0.05, "fit: %+v", fit)
			assert.InDelta(t, test.expectedScale, fit.Scale, 1e-9, "fit: %+v", fit)
		})
	}
}

func TestFitSubtitle_NothingToFit(t *testing.T) {
	_, ok := FitSubtitle(nil, []Interval{{Start: 1, End: 2}}, 60)
	assert.False(t, ok)

	_, ok = FitSubtitle([]bool{true, false}, nil, 60)
	assert.False(t, ok)
}

// pgsDisplaySet builds a PGS packet holding a PCS with the given number of
// composition objects, followed by an END segment.
func pgsDisplaySet(objects byte) []byte {
	pcs := []byte{0x07, 0x80, 0x04, 0x38, 0x10, 0x00, 0x01, 0x80, 0x00, 0x00, objects}
	if objects > 0 {
		pcs = append(pcs, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00)
	}

	packet := []byte{0x16, byte(len(pcs) >> 8), byte(len(pcs))}
	packet = append(packet, pcs...)

	return append(packet, 0x80, 0x00, 0x00)
}

func TestCueBuilder(t *testing.T) {
	type packet struct {
		pts      float64
		duration float64
		payload  []byte
	}

	tests := []struct {
		name     string
		kind     CueKind
		packets  []packet
		expected []Interval
	}{
		{
			name: "timed cues use their own duration",
			kind: CueKindTimed,
			packets: []packet{
				{pts: 1, duration: 2, payload: []byte("a")},
				{pts: 5, duration: 1.5, payload: []byte("b")},
			},
			expected: []Interval{{Start: 1, End: 3}, {Start: 5, End: 6.5}},
		},
		{
			name: "timed cue without duration lasts until the next packet",
			kind: CueKindTimed,
			packets: []packet{
				{pts: 1, payload: []byte("a")},
				{pts: 4, duration: 1, payload: []byte("b")},
			},
			expected: []Interval{{Start: 1, End: 4}, {Start: 4, End: 5}},
		},
		{
			name: "overlong cue is capped",
			kind: CueKindTimed,
			packets: []packet{
				{pts: 1, duration: 60, payload: []byte("a")},
			},
			expected: []Interval{{Start: 1, End: 1 + maxCueSeconds}},
		},
		{
			name: "PGS display set is shown until cleared",
			kind: CueKindPGS,
			packets: []packet{
				{pts: 10, payload: pgsDisplaySet(1)},
				{pts: 12.5, payload: pgsDisplaySet(0)},
				{pts: 20, payload: pgsDisplaySet(2)},
				{pts: 21, payload: pgsDisplaySet(1)},
				{pts: 23, payload: pgsDisplaySet(0)},
			},
			expected: []Interval{{Start: 10, End: 12.5}, {Start: 20, End: 21}, {Start: 21, End: 23}},
		},
		{
			name: "PGS packet without a composition segment is ignored",
			kind: CueKindPGS,
			packets: []packet{
				{pts: 10, payload: pgsDisplaySet(1)},
				{pts: 11, payload: []byte{0x14, 0x00, 0x02, 0x00, 0x00}},
				{pts: 12, payload: pgsDisplaySet(0)},
			},
			expected: []Interval{{Start: 10, End: 12}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			builder := &cueBuilder{kind: test.kind}
			for _, p := range test.packets {
				builder.addPacket(p.pts, p.duration, p.payload)
			}

			assert.Equal(t, test.expected, builder.finish())
		})
	}
}

// envelopeFromIntervals builds a loudness envelope that is loud during the
// intervals and quiet elsewhere, delayed by offset seconds.
func envelopeFromIntervals(intervals []Interval, seconds, offset float64) []float32 {
	envelope := make([]float32, int(seconds/BinSeconds))
	for i := range envelope {
		envelope[i] = -70
	}

	for _, interval := range intervals {
		first := max(0, int((interval.Start+offset)/BinSeconds))
		for i := first; i < min(len(envelope), int((interval.End+offset)/BinSeconds)); i++ {
			envelope[i] = -20
		}
	}

	return envelope
}

func TestCompareEnvelopes(t *testing.T) {
	const seconds = 600.0

	dialogue := syntheticDialogue(21, seconds-20)
	reference := envelopeFromIntervals(dialogue, seconds, 0)
	windows := []Window{{Start: 100, End: 160}, {Start: 300, End: 360}, {Start: 500, End: 560}}

	tests := []struct {
		name     string
		other    []float32
		expected float64
	}{
		{name: "same timing", other: envelopeFromIntervals(dialogue, seconds, 0), expected: 0},
		{name: "delayed by 0.5 s", other: envelopeFromIntervals(dialogue, seconds, 0.5), expected: 0.5},
		{name: "early by 1.3 s", other: envelopeFromIntervals(dialogue, seconds, -1.3), expected: -1.3},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			matches := CompareEnvelopes(reference, test.other, windows, 5)
			require.Len(t, matches, len(windows))

			for _, match := range matches {
				assert.True(t, match.Confident, "match: %+v", match)
				assert.InDelta(t, test.expected, match.Offset, 0.015, "match: %+v", match)
			}
		})
	}

	t.Run("unrelated audio is not a confident match", func(t *testing.T) {
		other := envelopeFromIntervals(syntheticDialogue(99, seconds-20), seconds, 0)

		for _, match := range CompareEnvelopes(reference, other, windows, 5) {
			assert.False(t, match.Confident, "match: %+v", match)
		}
	})

	t.Run("undecoded bins are not compared", func(t *testing.T) {
		other := make([]float32, len(reference))
		for i := range other {
			other[i] = float32(math.NaN())
		}

		for _, match := range CompareEnvelopes(reference, other, windows, 5) {
			assert.False(t, match.Confident)
		}
	})
}

func TestAccumulatorDetectsToneBurstsAsSpeech(t *testing.T) {
	const seconds = 60.0

	bursts := syntheticDialogue(31, seconds-5)
	rng := rand.New(rand.NewPCG(8, 9))
	samples := make([]float32, int(seconds*AnalysisSampleRate))

	for i := range samples {
		// Low-level background hiss everywhere.
		samples[i] = float32(0.002 * (rng.Float64() - 0.5))
	}

	for _, burst := range bursts {
		for i := int(burst.Start * AnalysisSampleRate); i < int(burst.End*AnalysisSampleRate); i++ {
			ts := float64(i) / AnalysisSampleRate
			samples[i] += float32(0.2*math.Sin(2*math.Pi*400*ts) + 0.1*math.Sin(2*math.Pi*900*ts))
		}
	}

	acc := newAccumulator(true)

	// Feed in 1024-sample frames, the way a decoder would, starting at 0.
	for start := 0; start < len(samples); start += 1024 {
		acc.add(float64(start)/AnalysisSampleRate, samples[start:min(len(samples), start+1024)])
	}

	activity := acc.finish()
	expected := speechFromIntervals(bursts, seconds, 0, 0)

	require.Len(t, activity.Speech, len(expected))

	var agree int

	for i := range expected {
		if activity.Speech[i] == expected[i] {
			agree++
		}
	}

	assert.Greater(t, float64(agree)/float64(len(expected)), 0.97)
}

func TestAccumulatorPlacesWindowsOnTheTimeline(t *testing.T) {
	acc := newAccumulator(false)

	loud := make([]float32, AnalysisSampleRate) // 1 s
	for i := range loud {
		loud[i] = 0.5
	}

	acc.add(10, loud)
	acc.add(30, loud)

	activity := acc.finish()
	require.Len(t, activity.EnvelopeDB, int(31/BinSeconds))

	assert.True(t, math.IsNaN(float64(activity.EnvelopeDB[500])), "bins before the first window are undecoded")
	assert.InDelta(t, 10*math.Log10(0.25), activity.EnvelopeDB[1050], 0.01)
	assert.True(t, math.IsNaN(float64(activity.EnvelopeDB[2000])), "bins between windows are undecoded")
	assert.InDelta(t, 10*math.Log10(0.25), activity.EnvelopeDB[3050], 0.01)
}

func TestFitSubtitleReportsAuthoredAndBackgroundScores(t *testing.T) {
	const seconds = 1800.0

	dialogue := syntheticDialogue(11, seconds-60)
	speech := speechFromIntervals(dialogue, seconds, 0.15, 5)

	t.Run("aligned cues score as authored far above the background", func(t *testing.T) {
		fit, ok := FitSubtitle(speech, dialogue, 60)
		require.True(t, ok)

		assert.InDelta(t, fit.Score, fit.AuthoredScore, 1e-9, "fit: %+v", fit)
		assert.Positive(t, fit.BackgroundSpread, "fit: %+v", fit)
		assert.Greater(t, fit.AuthoredScore, fit.BackgroundScore+5*fit.BackgroundSpread, "fit: %+v", fit)
	})

	t.Run("delayed cues score as authored well below the best fit", func(t *testing.T) {
		fit, ok := FitSubtitle(speech, mapIntervals(dialogue, 1, 2.5), 60)
		require.True(t, ok)

		assert.Greater(t, fit.Score, fit.AuthoredScore*1.2, "fit: %+v", fit)
	})

	t.Run("random cues score as authored the same as the background", func(t *testing.T) {
		fit, ok := FitSubtitle(speech, syntheticDialogue(77, seconds-60), 60)
		require.True(t, ok)

		assert.InDelta(t, fit.BackgroundScore, fit.AuthoredScore, 2*fit.BackgroundSpread, "fit: %+v", fit)
	})
}
