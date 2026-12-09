package avsync

import (
	"math"
)

// MinEnvelopeCorrelation is the lowest normalised correlation peak accepted
// as a confident match between two loudness envelopes. Two encodes of the
// same programme correlate far above this; unrelated audio rarely reaches it.
const MinEnvelopeCorrelation = 0.5

// minEnvelopeOverlapBins is the least number of jointly-decoded bins needed
// for a window comparison to count.
const minEnvelopeOverlapBins = 500

// Window is a range of the timeline, in seconds, in which secondary audio
// streams are decoded for envelope comparison.
type Window struct {
	Start float64
	End   float64
}

// EnvelopeMatch is the result of comparing one audio stream's envelope with
// the reference stream's inside one window.
type EnvelopeMatch struct {
	Window Window
	// Offset is how far the stream lags the reference, in seconds: content at
	// reference time t appears in the stream at t+Offset.
	Offset float64
	// Correlation is the normalised correlation at Offset, in [-1, 1].
	Correlation float64
	// Confident is true when Correlation reached MinEnvelopeCorrelation over
	// enough decoded bins.
	Confident bool
}

// CompareEnvelopes finds, for each window, the lag in [-maxLag, maxLag]
// seconds at which other best matches reference. Both envelopes are indexed
// by absolute bin; NaN bins (not decoded) are ignored.
func CompareEnvelopes(reference, other []float32, windows []Window, maxLag float64) []EnvelopeMatch {
	lagBins := int(math.Round(maxLag / BinSeconds))
	matches := make([]EnvelopeMatch, 0, len(windows))

	for _, window := range windows {
		first := max(0, int(math.Floor(window.Start/BinSeconds)))
		last := int(math.Ceil(window.End / BinSeconds))

		bestLag, bestCorr, bestCount := 0, math.Inf(-1), 0

		for lag := -lagBins; lag <= lagBins; lag++ {
			corr, count := pearson(reference, other, first, last, lag)
			if count < minEnvelopeOverlapBins {
				continue
			}

			if corr > bestCorr {
				bestLag, bestCorr, bestCount = lag, corr, count
			}
		}

		match := EnvelopeMatch{Window: window}

		if bestCount > 0 {
			match.Offset = float64(bestLag) * BinSeconds
			match.Correlation = bestCorr
			match.Confident = bestCorr >= MinEnvelopeCorrelation
		}

		matches = append(matches, match)
	}

	return matches
}

// pearson computes the correlation between reference[i] and other[i+lag] for
// i in [first, last), skipping bins that are NaN in either envelope.
func pearson(reference, other []float32, first, last, lag int) (float64, int) {
	var (
		count                           int
		sumX, sumY, sumXX, sumYY, sumXY float64
	)

	for i := first; i < last; i++ {
		j := i + lag
		if i < 0 || i >= len(reference) || j < 0 || j >= len(other) {
			continue
		}

		x, y := float64(reference[i]), float64(other[j])
		if math.IsNaN(x) || math.IsNaN(y) {
			continue
		}

		count++
		sumX += x
		sumY += y
		sumXX += x * x
		sumYY += y * y
		sumXY += x * y
	}

	if count == 0 {
		return 0, 0
	}

	n := float64(count)
	covariance := sumXY/n - (sumX/n)*(sumY/n)
	varianceX := sumXX/n - (sumX/n)*(sumX/n)
	varianceY := sumYY/n - (sumY/n)*(sumY/n)

	if varianceX <= 0 || varianceY <= 0 {
		return 0, count
	}

	return covariance / math.Sqrt(varianceX*varianceY), count
}
