package avsync

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"

	"github.com/asticode/go-astiav"
)

// windowMargin is decoded on either side of each window so the envelope
// comparison has data to slide into at its maximum lag.
const windowMargin = 6.0

// MediaType identifies the kind of stream an Extent describes.
type MediaType string

const (
	MediaTypeVideo    MediaType = "video"
	MediaTypeAudio    MediaType = "audio"
	MediaTypeSubtitle MediaType = "subtitle"
	MediaTypeOther    MediaType = "other"
)

// Extent is the range of a stream's packet timestamps.
type Extent struct {
	MediaType MediaType
	// Start is the earliest packet presentation time, in seconds.
	Start float64
	// End is the latest packet presentation time plus that packet's duration,
	// in seconds. For subtitle streams this is the end of the last cue.
	End float64
	// Packets is the number of timestamped packets seen.
	Packets int
	// AttachedPicture is true for cover-art "video" streams.
	AttachedPicture bool
	// Forced is true for streams carrying the forced disposition flag.
	Forced bool
}

// Span is End-Start, or zero for a stream with no packets.
func (e Extent) Span() float64 {
	if e.Packets == 0 {
		return 0
	}

	return e.End - e.Start
}

// ScanRequest selects what Scan measures beyond stream extents.
type ScanRequest struct {
	// Path is the media file to read.
	Path string
	// SpeechStream is the input index of the audio stream decoded in full for
	// speech detection, or -1 for none.
	SpeechStream int
	// EnvelopeStreams are audio streams decoded only inside Windows for
	// loudness-envelope comparison.
	EnvelopeStreams []int
	// Windows are the timeline ranges in which EnvelopeStreams are decoded.
	Windows []Window
	// CollectCues enables cue extraction from subtitle streams.
	CollectCues bool
}

// ScanResult is the outcome of Scan.
type ScanResult struct {
	// Extents holds every stream's timestamp extent, keyed by input index.
	Extents map[int]Extent
	// Speech is the analysis of SpeechStream; nil when not requested or when
	// the stream could not be decoded.
	Speech *Activity
	// Envelopes holds the windowed analysis of each EnvelopeStreams entry
	// that could be decoded, keyed by input index.
	Envelopes map[int]*Activity
	// Cues holds the cue intervals of each subtitle stream, keyed by input
	// index, when CollectCues was set.
	Cues map[int][]Interval
}

// Scan reads every packet of the file once. It records stream extents,
// decodes the requested audio streams to 16 kHz mono for analysis, and turns
// subtitle packets into cue intervals. Timestamps are rebased so the file's
// start time is zero, matching the transcoder's output timeline.
func Scan(ctx context.Context, req ScanRequest) (*ScanResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	inputFmt, closeInput, interrupted, err := openInput(ctx, req.Path)
	if err != nil {
		return nil, err
	}
	defer closeInput()

	offset := 0.0
	if start := inputFmt.StartTime(); start != astiav.NoPtsValue {
		offset = -float64(start) / float64(astiav.TimeBase)
	}

	streams := inputFmt.Streams()
	result := &ScanResult{
		Extents:   make(map[int]Extent, len(streams)),
		Envelopes: make(map[int]*Activity),
		Cues:      make(map[int][]Interval),
	}

	cueBuilders := make(map[int]*cueBuilder)
	decoders := make(map[int]*audioDecoder)

	defer func() {
		for _, decoder := range decoders {
			decoder.free()
		}
	}()

	envelopeSet := make(map[int]bool, len(req.EnvelopeStreams))
	for _, index := range req.EnvelopeStreams {
		envelopeSet[index] = true
	}

	for _, stream := range streams {
		index := stream.Index()
		params := stream.CodecParameters()
		extent := Extent{MediaType: mediaTypeOf(params.MediaType())}
		extent.AttachedPicture = stream.DispositionFlags().Has(astiav.DispositionFlagAttachedPic)
		extent.Forced = stream.DispositionFlags().Has(astiav.DispositionFlagForced)
		result.Extents[index] = extent

		if req.CollectCues && params.MediaType() == astiav.MediaTypeSubtitle {
			kind := CueKindTimed
			if params.CodecID() == astiav.CodecIDHdmvPgsSubtitle {
				kind = CueKindPGS
			}

			cueBuilders[index] = &cueBuilder{kind: kind}
		}

		if params.MediaType() != astiav.MediaTypeAudio || (index != req.SpeechStream && !envelopeSet[index]) {
			continue
		}

		decoder, decErr := newAudioDecoder(stream, index == req.SpeechStream)
		if decErr != nil {
			slog.WarnContext(ctx, "avsync: cannot decode audio stream for analysis",
				slog.Int("stream", index), slog.Any("error", decErr))

			continue
		}

		decoders[index] = decoder
	}

	packet := astiav.AllocPacket()
	defer packet.Free()

	for {
		if err := inputFmt.ReadFrame(packet); err != nil {
			if errors.Is(err, astiav.ErrEof) {
				break
			}

			if interrupted() {
				return nil, ctx.Err()
			}

			return nil, fmt.Errorf("avsync: reading packet: %w", err)
		}

		index := packet.StreamIndex()
		if index < 0 || index >= len(streams) {
			packet.Unref()
			continue
		}

		timeBase := streams[index].TimeBase()
		pts := packet.Pts()

		if pts == astiav.NoPtsValue {
			pts = packet.Dts()
		}

		if pts != astiav.NoPtsValue && !isEmptySubtitlePacket(streams[index].CodecParameters(), packet.Data()) {
			start := float64(pts)*timeBase.Float64() + offset
			duration := float64(packet.Duration()) * timeBase.Float64()

			extent := result.Extents[index]
			if extent.Packets == 0 || start < extent.Start {
				extent.Start = start
			}

			if extent.Packets == 0 || start+duration > extent.End {
				extent.End = start + max(duration, 0)
			}

			extent.Packets++
			result.Extents[index] = extent

			if builder, ok := cueBuilders[index]; ok {
				builder.addPacket(start, duration, packet.Data())
			}

			if decoder, ok := decoders[index]; ok && (decoder.full || inWindows(start, req.Windows)) {
				decoder.decode(packet, offset)
			}
		}

		packet.Unref()
	}

	for index, builder := range cueBuilders {
		result.Cues[index] = builder.finish()
	}

	for index, decoder := range decoders {
		activity := decoder.acc.finish()
		if index == req.SpeechStream {
			result.Speech = activity
		}

		if envelopeSet[index] {
			result.Envelopes[index] = activity
		}
	}

	return result, nil
}

// isEmptySubtitlePacket reports whether a subtitle packet displays nothing.
// mp4 mov_text streams fill every gap between cues with an empty sample (a
// zero 16-bit text length); counting those would turn the gaps into cues and
// stretch the stream's extent to wherever the last filler ends. The ASS
// conversion drops them, so the output never carries them either.
func isEmptySubtitlePacket(params *astiav.CodecParameters, data []byte) bool {
	if params.MediaType() != astiav.MediaTypeSubtitle {
		return false
	}

	if len(data) == 0 {
		return true
	}

	return params.CodecID() == astiav.CodecIDMovText && (len(data) < 2 || binary.BigEndian.Uint16(data) == 0)
}

// inWindows reports whether t falls inside any window, widened by
// windowMargin.
func inWindows(t float64, windows []Window) bool {
	for _, window := range windows {
		if t >= window.Start-windowMargin && t < window.End+windowMargin {
			return true
		}
	}

	return false
}

func mediaTypeOf(mediaType astiav.MediaType) MediaType {
	switch mediaType {
	case astiav.MediaTypeVideo:
		return MediaTypeVideo
	case astiav.MediaTypeAudio:
		return MediaTypeAudio
	case astiav.MediaTypeSubtitle:
		return MediaTypeSubtitle
	default:
		return MediaTypeOther
	}
}

// openInput opens path with an IO interrupter tied to ctx. The returned
// interrupted func reports whether a failure was caused by cancellation.
func openInput(ctx context.Context, path string) (*astiav.FormatContext, func(), func() bool, error) {
	inputFmt := astiav.AllocFormatContext()
	if inputFmt == nil {
		return nil, nil, nil, errors.New("avsync: failed to allocate format context")
	}

	// Since go-astiav v0.43.0 the interrupt flag lives in C memory owned by
	// the IOInterrupter and FFmpeg's interrupt callback reads it, so the
	// interrupter is freed only after inputFmt has been closed and freed and
	// the watcher goroutine has exited.
	interrupter := astiav.NewIOInterrupter()
	inputFmt.SetIOInterrupter(interrupter)

	watchDone := make(chan struct{})
	watchExited := make(chan struct{})

	go func() {
		defer close(watchExited)

		select {
		case <-ctx.Done():
			interrupter.Interrupt()
		case <-watchDone:
		}
	}()

	stopWatch := func() {
		close(watchDone)
		<-watchExited
		interrupter.Free()
	}

	if err := inputFmt.OpenInput(path, nil, nil); err != nil {
		inputFmt.Free()
		stopWatch()

		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}

		return nil, nil, nil, fmt.Errorf("avsync: opening %q: %w", path, err)
	}

	if err := inputFmt.FindStreamInfo(nil); err != nil {
		inputFmt.CloseInput()
		inputFmt.Free()
		stopWatch()

		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}

		return nil, nil, nil, fmt.Errorf("avsync: finding stream info for %q: %w", path, err)
	}

	closeInput := func() {
		inputFmt.CloseInput()
		inputFmt.Free()
		stopWatch()
	}

	return inputFmt, closeInput, func() bool { return ctx.Err() != nil }, nil
}

// audioDecoder decodes one audio stream and feeds 16 kHz mono samples to an
// accumulator.
type audioDecoder struct {
	full      bool
	timeBase  astiav.Rational
	context   *astiav.CodecContext
	frame     *astiav.Frame
	resampled *astiav.Frame
	resampler *astiav.SoftwareResampleContext
	acc       *accumulator
	errors    int
}

func newAudioDecoder(stream *astiav.Stream, full bool) (*audioDecoder, error) {
	codec := astiav.FindDecoder(stream.CodecParameters().CodecID())
	if codec == nil {
		return nil, fmt.Errorf("no decoder for codec %v", stream.CodecParameters().CodecID())
	}

	decoder := &audioDecoder{
		full:     full,
		timeBase: stream.TimeBase(),
		acc:      newAccumulator(full),
	}

	decoder.context = astiav.AllocCodecContext(codec)
	if decoder.context == nil {
		return nil, errors.New("failed to allocate decoder context")
	}

	if err := stream.CodecParameters().ToCodecContext(decoder.context); err != nil {
		decoder.free()
		return nil, fmt.Errorf("copying codec parameters: %w", err)
	}

	decoder.context.SetTimeBase(stream.TimeBase())

	// pkt_timebase lets the decoder move frame timestamps past discarded
	// encoder-delay samples (e.g. AAC priming); without it every frame would
	// be reported early by the codec delay.
	options := astiav.NewDictionary()
	defer options.Free()

	timeBase := stream.TimeBase()
	if err := options.Set("pkt_timebase", fmt.Sprintf("%d/%d", timeBase.Num(), timeBase.Den()), astiav.NewDictionaryFlags()); err != nil {
		decoder.free()
		return nil, fmt.Errorf("setting decoder packet timebase: %w", err)
	}

	if err := decoder.context.Open(codec, options); err != nil {
		decoder.free()
		return nil, fmt.Errorf("opening decoder: %w", err)
	}

	decoder.frame = astiav.AllocFrame()
	decoder.resampled = astiav.AllocFrame()
	decoder.resampler = astiav.AllocSoftwareResampleContext()

	if decoder.frame == nil || decoder.resampled == nil || decoder.resampler == nil {
		decoder.free()
		return nil, errors.New("failed to allocate decoder resources")
	}

	return decoder, nil
}

func (d *audioDecoder) free() {
	if d.context != nil {
		d.context.Free()
	}

	if d.frame != nil {
		d.frame.Free()
	}

	if d.resampled != nil {
		d.resampled.Free()
	}

	if d.resampler != nil {
		d.resampler.Free()
	}
}

// decode sends one packet to the decoder and accumulates every frame it
// produces. Decode errors are tolerated: a damaged packet only leaves a gap
// in the analysis.
func (d *audioDecoder) decode(packet *astiav.Packet, offset float64) {
	if err := d.context.SendPacket(packet); err != nil {
		d.errors++
		return
	}

	for {
		if err := d.context.ReceiveFrame(d.frame); err != nil {
			if !errors.Is(err, astiav.ErrEof) && !errors.Is(err, astiav.ErrEagain) {
				d.errors++
			}

			return
		}

		start := math.NaN()
		if pts := d.frame.Pts(); pts != astiav.NoPtsValue {
			start = float64(pts)*d.timeBase.Float64() + offset
		}

		samples, err := d.resample()
		if err == nil {
			d.acc.add(start, samples)
		} else {
			d.errors++
		}

		d.frame.Unref()
	}
}

// resample converts the current decoded frame to 16 kHz mono float samples.
func (d *audioDecoder) resample() ([]float32, error) {
	d.resampled.Unref()
	d.resampled.SetChannelLayout(astiav.ChannelLayoutMono)
	d.resampled.SetSampleFormat(astiav.SampleFormatFlt)
	d.resampled.SetSampleRate(AnalysisSampleRate)

	err := d.resampler.ConvertFrame(d.frame, d.resampled)
	if errors.Is(err, astiav.ErrInputChanged) {
		// Some decoders (e.g. DTS-HD MA) switch sample format mid-stream;
		// rebuild the resampler so it reconfigures from the new frame.
		d.resampler.Free()

		d.resampler = astiav.AllocSoftwareResampleContext()
		if d.resampler == nil {
			return nil, errors.New("reallocating resampler")
		}

		d.resampled.Unref()
		d.resampled.SetChannelLayout(astiav.ChannelLayoutMono)
		d.resampled.SetSampleFormat(astiav.SampleFormatFlt)
		d.resampled.SetSampleRate(AnalysisSampleRate)
		err = d.resampler.ConvertFrame(d.frame, d.resampled)
	}

	if err != nil {
		return nil, err
	}

	size, err := d.resampled.SamplesBufferSize(1)
	if err != nil {
		return nil, err
	}

	buf := make([]byte, size)
	if _, err := d.resampled.SamplesCopyToBuffer(buf, 1); err != nil {
		return nil, err
	}

	samples := make([]float32, len(buf)/4)
	for i := range samples {
		samples[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
	}

	return samples, nil
}
