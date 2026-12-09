package avsync

import (
	"math"
	"slices"
)

const (
	// AnalysisSampleRate is the sample rate audio is resampled to before
	// analysis. 16 kHz covers the speech band with room to spare.
	AnalysisSampleRate = 16000
	// BinSeconds is the width of one analysis bin. Speech activity and
	// loudness envelopes are both expressed as one value per bin.
	BinSeconds = 0.01
	// samplesPerBin is the number of analysis-rate samples in one bin.
	samplesPerBin = int(AnalysisSampleRate * BinSeconds)
	// reanchorThreshold is how far a decoded frame's timestamp may drift from
	// the running sample count before the accumulator re-anchors to the frame
	// timestamp. Larger gaps mean packets were skipped (windowed decoding) or
	// the source has a discontinuity.
	reanchorThreshold = 0.05
)

// VAD tuning. The detector is deliberately simple: band-limited energy against
// a local noise floor, with a zero-crossing-rate guard that rejects broadband
// hiss. It does not have to be accurate per bin — the subtitle search
// aggregates over thousands of bins — it only has to be right more often when
// speech is present than when it is not.
const (
	// speechBandCentreHz and speechBandQ define the RBJ band-pass filter that
	// isolates the speech band (roughly 300–3000 Hz) before measuring energy.
	speechBandCentreHz = 1000.0
	speechBandQ        = 0.7
	// speechMarginDB is how far above the local noise floor a bin's band
	// energy must be to count as speech.
	speechMarginDB = 8.0
	// speechAbsoluteFloorDB rejects bins quieter than this (dBFS) outright.
	speechAbsoluteFloorDB = -55.0
	// speechMaxZCR is the highest zero-crossing rate (crossings per sample)
	// accepted as speech; broadband noise sits around 0.5 at 16 kHz.
	speechMaxZCR = 0.35
	// floorBlockBins and floorBlockRadius define the local noise floor: the
	// 10th percentile of each 1 s block, then the minimum over ±5 blocks.
	floorBlockBins   = 100
	floorBlockRadius = 5
	// speechGapFillBins closes pauses shorter than this inside speech so that
	// a subtitle cue spanning a breath is not penalised.
	speechGapFillBins = 20
	// silenceDB is the value used for bins with no energy at all.
	silenceDB = -120.0
)

// Activity is the per-bin analysis of one decoded audio stream.
type Activity struct {
	// Speech reports, per bin, whether speech was detected. Empty when the
	// accumulator was built without speech detection.
	Speech []bool
	// EnvelopeDB is the full-band loudness of each bin in dBFS. Bins that were
	// never decoded hold NaN.
	EnvelopeDB []float32
}

// SpeechFraction returns the fraction of decoded bins classified as speech.
func (a *Activity) SpeechFraction() float64 {
	if a == nil || len(a.Speech) == 0 {
		return 0
	}

	var speech, decoded int

	for i, active := range a.Speech {
		if math.IsNaN(float64(a.EnvelopeDB[i])) {
			continue
		}

		decoded++

		if active {
			speech++
		}
	}

	if decoded == 0 {
		return 0
	}

	return float64(speech) / float64(decoded)
}

// biquad is a direct-form-I second-order IIR filter.
type biquad struct {
	b0, b1, b2, a1, a2 float64
	x1, x2, y1, y2     float64
}

func newBandPass(centreHz, q, sampleRate float64) biquad {
	w0 := 2 * math.Pi * centreHz / sampleRate
	alpha := math.Sin(w0) / (2 * q)
	a0 := 1 + alpha

	return biquad{
		b0: alpha / a0,
		b1: 0,
		b2: -alpha / a0,
		a1: -2 * math.Cos(w0) / a0,
		a2: (1 - alpha) / a0,
	}
}

func (b *biquad) process(x float64) float64 {
	y := b.b0*x + b.b1*b.x1 + b.b2*b.x2 - b.a1*b.y1 - b.a2*b.y2
	b.x2, b.x1 = b.x1, x
	b.y2, b.y1 = b.y1, y

	return y
}

func (b *biquad) reset() {
	b.x1, b.x2, b.y1, b.y2 = 0, 0, 0, 0
}

// accumulator turns a stream of timestamped 16 kHz mono samples into per-bin
// energy statistics. Samples are placed on the absolute timeline using the
// timestamp of the frame they came from, so windowed (non-contiguous)
// decoding lands each window in the right bins.
type accumulator struct {
	detectSpeech bool
	filter       biquad

	anchorSample int64 // absolute sample index of the current anchor
	count        int64 // samples consumed since the anchor
	anchored     bool
	lastSample   float64

	fullEnergy []float64
	bandEnergy []float64
	crossings  []int32
	samples    []int32
}

func newAccumulator(detectSpeech bool) *accumulator {
	return &accumulator{
		detectSpeech: detectSpeech,
		filter:       newBandPass(speechBandCentreHz, speechBandQ, AnalysisSampleRate),
	}
}

// add consumes samples whose first sample sits at startSeconds on the
// timeline. startSeconds may be NaN when the frame carries no timestamp, in
// which case the samples continue from the previous frame.
func (acc *accumulator) add(startSeconds float64, samples []float32) {
	if !math.IsNaN(startSeconds) {
		expected := float64(acc.anchorSample+acc.count) / AnalysisSampleRate
		if !acc.anchored || math.Abs(startSeconds-expected) > reanchorThreshold {
			acc.anchorSample = int64(math.Round(startSeconds * AnalysisSampleRate))
			acc.count = 0
			acc.anchored = true
			acc.filter.reset()
			acc.lastSample = 0
		}
	}

	if !acc.anchored {
		return
	}

	for _, sample := range samples {
		pos := acc.anchorSample + acc.count
		acc.count++

		if pos < 0 {
			continue
		}

		bin := int(pos / int64(samplesPerBin))
		acc.grow(bin + 1)

		x := float64(sample)
		acc.fullEnergy[bin] += x * x
		acc.samples[bin]++

		if acc.detectSpeech {
			y := acc.filter.process(x)
			acc.bandEnergy[bin] += y * y

			if (x >= 0) != (acc.lastSample >= 0) {
				acc.crossings[bin]++
			}
		}

		acc.lastSample = x
	}
}

func (acc *accumulator) grow(n int) {
	if n <= len(acc.samples) {
		return
	}

	acc.fullEnergy = growTo(acc.fullEnergy, n)
	acc.samples = growTo(acc.samples, n)

	if acc.detectSpeech {
		acc.bandEnergy = growTo(acc.bandEnergy, n)
		acc.crossings = growTo(acc.crossings, n)
	}
}

func growTo[T any](s []T, n int) []T {
	if n <= len(s) {
		return s
	}

	if n <= cap(s) {
		return s[:n]
	}

	grown := make([]T, n, max(n, 2*cap(s)))
	copy(grown, s)

	return grown
}

// finish computes the envelope and, when enabled, the speech classification.
func (acc *accumulator) finish() *Activity {
	n := len(acc.samples)
	activity := &Activity{EnvelopeDB: make([]float32, n)}

	bandDB := make([]float64, n)

	for i := range n {
		if acc.samples[i] == 0 {
			activity.EnvelopeDB[i] = float32(math.NaN())
			bandDB[i] = math.NaN()

			continue
		}

		count := float64(acc.samples[i])
		activity.EnvelopeDB[i] = float32(toDB(acc.fullEnergy[i] / count))

		if acc.detectSpeech {
			bandDB[i] = toDB(acc.bandEnergy[i] / count)
		}
	}

	if acc.detectSpeech {
		activity.Speech = classifySpeech(bandDB, acc.crossings, acc.samples)
	}

	return activity
}

func toDB(meanSquare float64) float64 {
	if meanSquare <= 0 {
		return silenceDB
	}

	return max(10*math.Log10(meanSquare), silenceDB)
}

// classifySpeech applies the local-floor threshold, the ZCR guard and the gap
// fill to per-bin band energies.
func classifySpeech(bandDB []float64, crossings, samples []int32) []bool {
	n := len(bandDB)
	floor := localFloor(bandDB)
	speech := make([]bool, n)

	for i := range n {
		if math.IsNaN(bandDB[i]) || samples[i] == 0 {
			continue
		}

		zcr := float64(crossings[i]) / float64(samples[i])

		speech[i] = bandDB[i] > speechAbsoluteFloorDB &&
			bandDB[i] > floor[i]+speechMarginDB &&
			zcr <= speechMaxZCR
	}

	fillGaps(speech, speechGapFillBins)

	return speech
}

// localFloor estimates the noise floor around each bin as the minimum, over
// neighbouring 1 s blocks, of each block's 10th-percentile band energy.
func localFloor(bandDB []float64) []float64 {
	n := len(bandDB)
	blocks := (n + floorBlockBins - 1) / floorBlockBins
	blockFloor := make([]float64, blocks)
	scratch := make([]float64, 0, floorBlockBins)

	for block := range blocks {
		scratch = scratch[:0]

		for i := block * floorBlockBins; i < min(n, (block+1)*floorBlockBins); i++ {
			if !math.IsNaN(bandDB[i]) {
				scratch = append(scratch, bandDB[i])
			}
		}

		if len(scratch) == 0 {
			blockFloor[block] = math.Inf(1)
			continue
		}

		slices.Sort(scratch)
		blockFloor[block] = scratch[len(scratch)/10]
	}

	floor := make([]float64, n)

	for block := range blocks {
		lowest := math.Inf(1)
		for neighbour := max(0, block-floorBlockRadius); neighbour <= min(blocks-1, block+floorBlockRadius); neighbour++ {
			lowest = min(lowest, blockFloor[neighbour])
		}

		if math.IsInf(lowest, 1) {
			lowest = silenceDB
		}

		for i := block * floorBlockBins; i < min(n, (block+1)*floorBlockBins); i++ {
			floor[i] = lowest
		}
	}

	return floor
}

// fillGaps sets runs of false no longer than maxGap that sit between two true
// values to true.
func fillGaps(values []bool, maxGap int) {
	lastTrue := -1

	for i, value := range values {
		if !value {
			continue
		}

		if lastTrue >= 0 && i-lastTrue-1 <= maxGap {
			for j := lastTrue + 1; j < i; j++ {
				values[j] = true
			}
		}

		lastTrue = i
	}
}
