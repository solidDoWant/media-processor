package avsync

import (
	"math"
	"slices"
)

// FrameRateScales are the playback-speed ratios between common film and
// video frame rates. A subtitle authored against a release at one rate and
// muxed with a release at another drifts linearly by one of these factors.
var FrameRateScales = []float64{
	25 / (24000.0 / 1001),
	(24000.0 / 1001) / 25,
	24 / (24000.0 / 1001),
	(24000.0 / 1001) / 24,
}

// SubtitleFit is the best constant offset and scale found for one subtitle
// stream. A cue originally at time t belongs at t*Scale + Offset.
type SubtitleFit struct {
	// Offset is the shift in seconds applied after scaling.
	Offset float64
	// Scale is the time-scale factor; 1 when no frame-rate correction is
	// needed.
	Scale float64
	// Score is the fraction of total cue time that overlaps detected speech
	// at the best fit.
	Score float64
	// AuthoredScore is the same fraction for the stream as authored (offset
	// 0, scale 1).
	AuthoredScore float64
	// BackgroundScore is the median overlap fraction at scale 1 over the
	// offsets more than 5 s away from the as-authored position: what a
	// subtitle stream unrelated to this audio typically scores.
	BackgroundScore float64
	// BackgroundSpread is the robust standard deviation (1.4826 × median
	// absolute deviation) of those background scores.
	BackgroundSpread float64
	// Confidence is how far the best score stands out from the scores at
	// offsets more than 5 s away from it, in standard deviations. Random cue
	// placement typically stays below ~4. On dense dialogue, where most of
	// the audio is speech, even correct fits can score low.
	Confidence float64
}

// FitSubtitle searches for the offset in [-maxOffset, maxOffset] seconds and
// the scale in {1} ∪ FrameRateScales that maximise the overlap between the
// cue intervals and the speech bins. It uses one FFT cross-correlation per
// candidate scale, so the cost is O(N log N) in the file length regardless of
// the search range. ok is false when there is nothing to fit (no cues or no
// speech).
func FitSubtitle(speech []bool, cues []Interval, maxOffset float64) (fit SubtitleFit, ok bool) {
	if len(speech) == 0 || len(cues) == 0 {
		return SubtitleFit{}, false
	}

	maxLag := int(math.Round(maxOffset / BinSeconds))

	speechSignal := make([]float64, len(speech))
	for i, active := range speech {
		if active {
			speechSignal[i] = 1
		}
	}

	maxScale := 1.0
	for _, scale := range FrameRateScales {
		maxScale = max(maxScale, scale)
	}

	cueEnd := 0.0
	for _, cue := range cues {
		cueEnd = max(cueEnd, cue.End)
	}

	maxCueLen := int(math.Ceil(cueEnd*maxScale/BinSeconds)) + 1
	corr := newCorrelator(speechSignal, maxCueLen, maxLag)

	scales := append([]float64{1}, FrameRateScales...)
	fit = SubtitleFit{Confidence: math.Inf(-1)}
	found := false

	for _, scale := range scales {
		cueSignal, cueBins := rasterize(cues, scale)
		if cueBins == 0 {
			continue
		}

		overlaps := corr.correlate(cueSignal)

		if scale == 1 {
			fit.AuthoredScore = overlaps[maxLag] / cueBins
			fit.BackgroundScore, fit.BackgroundSpread = background(overlaps, maxLag, cueBins)
		}

		bestLag, bestOverlap := 0, math.Inf(-1)

		for i, overlap := range overlaps {
			// Prefer the smaller |offset| among equal overlaps so that an
			// aligned stream reports an offset of exactly zero.
			lag := i - maxLag
			if overlap > bestOverlap+1e-9 || (math.Abs(overlap-bestOverlap) <= 1e-9 && abs(lag) < abs(bestLag)) {
				bestLag, bestOverlap = lag, overlap
			}
		}

		score := bestOverlap / cueBins
		if found && score <= fit.Score {
			continue
		}

		found = true
		fit.Offset = float64(bestLag) * BinSeconds
		fit.Scale = scale
		fit.Score = score
		fit.Confidence = peakConfidence(overlaps, bestLag+maxLag)
	}

	if !found {
		return SubtitleFit{}, false
	}

	return fit, true
}

// minBackgroundSamples is the fewest lags needed outside the exclusion zone
// for the background estimate; with a smaller search range every lag is used.
const minBackgroundSamples = 100

// background returns the median and robust spread of the overlap fractions
// at lags more than peakExclusionBins away from centre (the as-authored
// position).
func background(overlaps []float64, centre int, cueBins float64) (median, spread float64) {
	samples := make([]float64, 0, len(overlaps))

	for i, overlap := range overlaps {
		if abs(i-centre) > peakExclusionBins {
			samples = append(samples, overlap/cueBins)
		}
	}

	if len(samples) < minBackgroundSamples {
		samples = samples[:0]
		for _, overlap := range overlaps {
			samples = append(samples, overlap/cueBins)
		}
	}

	median = medianOf(samples)

	deviations := make([]float64, len(samples))
	for i, sample := range samples {
		deviations[i] = math.Abs(sample - median)
	}

	return median, 1.4826 * medianOf(deviations)
}

// medianOf returns the median of values, reordering them.
func medianOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}

	slices.Sort(values)

	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}

	return (values[middle-1] + values[middle]) / 2
}

// rasterize converts cue intervals, scaled by scale, into a per-bin 0/1
// signal and returns it with the number of bins covered.
func rasterize(cues []Interval, scale float64) ([]float64, float64) {
	end := 0.0
	for _, cue := range cues {
		end = max(end, cue.End*scale)
	}

	signal := make([]float64, int(math.Ceil(end/BinSeconds))+1)

	var covered float64

	for _, cue := range cues {
		first := max(0, int(math.Round(cue.Start*scale/BinSeconds)))
		last := min(len(signal), int(math.Round(cue.End*scale/BinSeconds)))

		for i := first; i < last; i++ {
			if signal[i] == 0 {
				signal[i] = 1
				covered++
			}
		}
	}

	return signal, covered
}

// peakExclusionBins is how far either side of the best lag is left out when
// estimating the background distribution of correlation values, so that the
// peak's own shoulders do not inflate it.
const peakExclusionBins = int(5 / BinSeconds)

// peakConfidence expresses the value at peakIndex as a z-score against the
// distribution of the correlation values away from the peak.
func peakConfidence(values []float64, peakIndex int) float64 {
	var sum, sumSquares, n float64

	for i, value := range values {
		if abs(i-peakIndex) <= peakExclusionBins {
			continue
		}

		sum += value
		sumSquares += value * value
		n++
	}

	if n < 2 {
		return 0
	}

	mean := sum / n
	variance := sumSquares/n - mean*mean

	if variance <= 0 {
		return 0
	}

	return (values[peakIndex] - mean) / math.Sqrt(variance)
}

func abs(v int) int {
	if v < 0 {
		return -v
	}

	return v
}
