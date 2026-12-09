package ffmpeg

import (
	"math"
	"sort"
	"time"

	"github.com/asticode/go-astiav"
)

// TimestampTransform maps a packet presented at time t (seconds on the
// zero-based output timeline) to t*Scale + Offset. Durations are multiplied
// by Scale.
type TimestampTransform struct {
	// Scale is the time-scale factor. Zero is treated as 1.
	Scale float64
	// Offset is added after scaling.
	Offset time.Duration
}

// WithStreamTimestampTransforms re-times the packets of the given input
// streams (keyed by input stream index) on the copy path. It is meant for
// subtitle streams whose cues are offset or scaled relative to the audio:
// only packet timestamps change, so it works for text and bitmap subtitles
// alike. Packets that would land before zero are dropped. Streams without an
// entry are untouched and stay bit-identical.
func (b *TranscodeBuilder) WithStreamTimestampTransforms(transforms map[int]TimestampTransform) *TranscodeBuilder {
	b.timestampTransforms = transforms
	return b
}

// streamRetimer applies TimestampTransforms to demuxed packets after the
// timeline has been rebased to zero.
type streamRetimer struct {
	transforms map[int]TimestampTransform
	timeBases  []astiav.Rational
}

func newStreamRetimer(inputFmt *astiav.FormatContext, transforms map[int]TimestampTransform) *streamRetimer {
	if len(transforms) == 0 {
		return &streamRetimer{}
	}

	streams := inputFmt.Streams()
	timeBases := make([]astiav.Rational, 0, len(streams))

	for _, stream := range streams {
		timeBases = append(timeBases, stream.TimeBase())
	}

	return &streamRetimer{transforms: transforms, timeBases: timeBases}
}

// apply re-times pkt in place and reports whether pkt must be dropped
// because its re-timed presentation time is negative.
func (sr *streamRetimer) apply(pkt *astiav.Packet) (drop bool) {
	index := pkt.StreamIndex()

	transform, ok := sr.transforms[index]
	if !ok || index < 0 || index >= len(sr.timeBases) {
		return false
	}

	scale := transform.Scale
	if scale == 0 {
		scale = 1
	}

	timeBase := sr.timeBases[index]
	offsetTicks := transform.Offset.Seconds() * float64(timeBase.Den()) / float64(timeBase.Num())

	retime := func(ts int64) int64 {
		if ts == astiav.NoPtsValue {
			return ts
		}

		return int64(math.Round(float64(ts)*scale + offsetTicks))
	}

	pts := retime(pkt.Pts())
	if pts != astiav.NoPtsValue && pts < 0 {
		return true
	}

	pkt.SetPts(pts)
	pkt.SetDts(retime(pkt.Dts()))

	if duration := pkt.Duration(); duration > 0 {
		pkt.SetDuration(int64(math.Round(float64(duration) * scale)))
	}

	return false
}

// OutputStreamSource identifies the input stream an output stream was
// produced from.
type OutputStreamSource struct {
	// OutputIndex is the stream's index in the output file.
	OutputIndex int
	// InputIndex is the index of the input stream the output stream was
	// copied, encoded, or (for the downmix) synthesised from.
	InputIndex int
	// Downmix is true for the synthesised downmix stream.
	Downmix bool
}

// OutputStreamSources reports, after a successful Run, which input stream
// each output stream came from, ordered by output index. Output streams with
// no input counterpart (the cover-art attachment) are omitted.
func (t *Transcoder) OutputStreamSources() []OutputStreamSource {
	return t.outputSources
}

// collectOutputSources records the output→input mapping once the output
// streams have been created.
func collectOutputSources(streams map[int]stream, downmix *audioStreamState) []OutputStreamSource {
	sources := make([]OutputStreamSource, 0, len(streams)+1)

	for inputIndex, s := range streams {
		if out := s.outputStream(); out != nil {
			sources = append(sources, OutputStreamSource{OutputIndex: out.Index(), InputIndex: inputIndex})
		}
	}

	if downmix != nil && downmix.outputStream() != nil {
		sources = append(sources, OutputStreamSource{
			OutputIndex: downmix.outputStream().Index(),
			InputIndex:  downmix.inputStream().Index(),
			Downmix:     true,
		})
	}

	sort.Slice(sources, func(i, j int) bool { return sources[i].OutputIndex < sources[j].OutputIndex })

	return sources
}
