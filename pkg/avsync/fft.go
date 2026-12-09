package avsync

import (
	"math"
	"math/bits"
	"math/cmplx"
)

// fft performs an in-place iterative radix-2 Cooley–Tukey FFT on a, whose
// length must be a power of two. When inverse is true the inverse transform is
// computed, including the 1/N normalisation.
func fft(a []complex128, inverse bool) {
	n := len(a)
	if n <= 1 {
		return
	}

	shift := 64 - bits.TrailingZeros64(uint64(n))

	for i := range n {
		j := int(bits.Reverse64(uint64(i)) >> shift)
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}

	sign := -1.0
	if inverse {
		sign = 1.0
	}

	for size := 2; size <= n; size <<= 1 {
		half := size >> 1
		step := cmplx.Rect(1, sign*2*math.Pi/float64(size))

		for start := 0; start < n; start += size {
			w := complex(1, 0)

			for k := range half {
				u := a[start+k]
				v := a[start+k+half] * w
				a[start+k] = u + v
				a[start+k+half] = u - v
				w *= step
			}
		}
	}

	if inverse {
		scale := complex(1/float64(n), 0)
		for i := range a {
			a[i] *= scale
		}
	}
}

// nextPow2 returns the smallest power of two that is >= n (and at least 1).
func nextPow2(n int) int {
	if n <= 1 {
		return 1
	}

	return 1 << bits.Len(uint(n-1))
}

// correlator computes r[d] = Σ x[n]·y[n+d] for a fixed y and many x via FFT.
// The transform of y is computed once and reused for every x, which is what
// makes trying several candidate scale factors against the same speech signal
// cheap.
type correlator struct {
	size   int
	maxLag int
	yHat   []complex128
}

// newCorrelator prepares y for correlation against signals no longer than
// maxXLen at lags in [-maxLag, maxLag]. The FFT size is chosen so that
// circular wrap-around never aliases into the requested lag range.
func newCorrelator(y []float64, maxXLen, maxLag int) *correlator {
	size := nextPow2(max(len(y), maxXLen) + maxLag + 1)

	yHat := make([]complex128, size)
	for i, value := range y {
		yHat[i] = complex(value, 0)
	}

	fft(yHat, false)

	return &correlator{size: size, maxLag: maxLag, yHat: yHat}
}

// correlate returns r[d] for d in [-maxLag, maxLag], stored at index d+maxLag.
func (c *correlator) correlate(x []float64) []float64 {
	buf := make([]complex128, c.size)
	for i, value := range x {
		if i >= c.size {
			break
		}

		buf[i] = complex(value, 0)
	}

	fft(buf, false)

	for i := range buf {
		buf[i] = cmplx.Conj(buf[i]) * c.yHat[i]
	}

	fft(buf, true)

	out := make([]float64, 2*c.maxLag+1)
	for d := -c.maxLag; d <= c.maxLag; d++ {
		idx := d
		if idx < 0 {
			idx += c.size
		}

		out[d+c.maxLag] = real(buf[idx])
	}

	return out
}
