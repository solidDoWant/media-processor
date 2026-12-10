package ffmpeg

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/asticode/go-astiav"
)

// Default corrupt-packet tolerance. A transcode fails once a decoded stream's
// skipped packet count is above both values: more than
// DefaultCorruptPacketMinCount packets and more than
// DefaultCorruptPacketMaxPercent percent of the packets sent to that stream's
// decoder so far.
const (
	DefaultCorruptPacketMaxPercent = 1.0
	DefaultCorruptPacketMinCount   = 50
)

// ErrTooManyCorruptPackets is returned (wrapped) by Transcoder.Run when a
// decoded stream holds more corrupt packets than the configured tolerance
// allows. The input cannot be decoded reliably, so retrying will not help.
var ErrTooManyCorruptPackets = errors.New("ffmpeg: too many corrupt packets")

// corruptPacketTracker counts packets a decoder rejected as invalid data
// (AVERROR_INVALIDDATA) and decides when there are too many of them. Like the
// ffmpeg CLI, the transcode skips such packets instead of failing, so a few
// damaged packets become a brief glitch in the output.
type corruptPacketTracker struct {
	streamIndex int     // input stream index, for logs and errors
	maxPercent  float64 // tolerated share of sent packets, in percent
	minCount    int64   // skipped packets always tolerated
	sent        int64   // packets sent to the decoder
	skipped     int64   // packets skipped as corrupt
}

// configure sets the stream index and tolerance and resets the counters.
func (cpt *corruptPacketTracker) configure(streamIndex int, maxPercent float64, minCount int) {
	*cpt = corruptPacketTracker{
		streamIndex: streamIndex,
		maxPercent:  maxPercent,
		minCount:    int64(minCount),
	}
}

// skip records one corrupt packet, logs the first one, and returns an error
// wrapping ErrTooManyCorruptPackets once the tolerance is exceeded. seconds is
// the packet's position in the media, or a negative value when unknown.
func (cpt *corruptPacketTracker) skip(seconds float64, cause error) error {
	cpt.skipped++

	if cpt.skipped == 1 {
		attrs := []any{
			slog.Int("stream", cpt.streamIndex),
			slog.String("error", cause.Error()),
		}
		if seconds >= 0 {
			attrs = append(attrs, slog.Float64("pts_seconds", seconds))
		}

		slog.Warn("ffmpeg: skipping corrupt packet; further corrupt packets on this stream are counted but not logged", attrs...)
	}

	return cpt.check()
}

// check returns an error wrapping ErrTooManyCorruptPackets when the skipped
// count is above both the absolute floor and the tolerated share of sent
// packets.
func (cpt *corruptPacketTracker) check() error {
	if cpt.skipped <= cpt.minCount {
		return nil
	}

	if float64(cpt.skipped) <= float64(cpt.sent)*cpt.maxPercent/100 {
		return nil
	}

	return fmt.Errorf("%w: input stream %d: %d of %d packets sent to the decoder were corrupt (tolerance: up to %d packets or %g%%, whichever is larger)",
		ErrTooManyCorruptPackets, cpt.streamIndex, cpt.skipped, cpt.sent, cpt.minCount, cpt.maxPercent)
}

// sendPacket sends packet to the decoder. Invalid-data errors are counted and
// swallowed (the packet is skipped); other errors are returned. kind names the
// stream type in error messages.
func (sd *streamDecoderState) sendPacket(packet *astiav.Packet, kind string) error {
	sd.corrupt.sent++

	err := sd.codecContext.SendPacket(packet)
	if err == nil {
		return nil
	}

	if !errors.Is(err, astiav.ErrInvaliddata) {
		return fmt.Errorf("ffmpeg: sending %s packet to decoder: %w", kind, err)
	}

	seconds := -1.0
	if packet.Pts() != astiav.NoPtsValue {
		seconds = float64(packet.Pts()) * sd.codecContext.TimeBase().Float64()
	}

	return sd.corrupt.skip(seconds, err)
}

// receiveFrame reads the next decoded frame into sd.frame. It reports
// (true, nil) when a frame is ready and (false, nil) when the decoder needs
// more input or is drained. An invalid-data error is counted as a corrupt
// packet and the next frame is tried; other errors are returned. kind names
// the stream type in error messages.
func (sd *streamDecoderState) receiveFrame(kind string) (bool, error) {
	for {
		err := sd.codecContext.ReceiveFrame(sd.frame)
		if err == nil {
			return true, nil
		}

		if errors.Is(err, astiav.ErrEof) || errors.Is(err, astiav.ErrEagain) {
			return false, nil
		}

		if !errors.Is(err, astiav.ErrInvaliddata) {
			return false, fmt.Errorf("ffmpeg: receiving %s frame: %w", kind, err)
		}

		if skipErr := sd.corrupt.skip(-1, err); skipErr != nil {
			return false, skipErr
		}
	}
}

// streamDecoder returns the decoder state of a decoded stream, or nil for
// streams that are copied without decoding.
func streamDecoder(s stream) *streamDecoderState {
	switch typed := s.(type) {
	case *videoStreamState:
		return &typed.decoder.streamDecoderState
	case *audioStreamState:
		return &typed.decoder
	default:
		return nil
	}
}

// decoders returns the decoder state of every decoded stream, including the
// downmix decoder when present.
func decoders(streams map[int]stream, downmix *audioStreamState) []*streamDecoderState {
	result := make([]*streamDecoderState, 0, len(streams)+1)

	for _, s := range streams {
		if decoder := streamDecoder(s); decoder != nil {
			result = append(result, decoder)
		}
	}

	if downmix != nil {
		result = append(result, &downmix.decoder)
	}

	return result
}

// configureCorruptPacketTracking arms the corrupt-packet tracker of every
// decoder with the builder's tolerance.
func (t *Transcoder) configureCorruptPacketTracking(streams map[int]stream, downmix *audioStreamState) {
	for inputIndex, s := range streams {
		if decoder := streamDecoder(s); decoder != nil {
			decoder.corrupt.configure(inputIndex, t.corruptMaxPercent, t.corruptMinCount)
		}
	}

	if downmix != nil {
		downmix.decoder.corrupt.configure(downmix.inStream.Index(), t.corruptMaxPercent, t.corruptMinCount)
	}
}

// checkCorruptPackets re-checks every decoder's tolerance at the end of a run.
func checkCorruptPackets(streams map[int]stream, downmix *audioStreamState) error {
	for _, decoder := range decoders(streams, downmix) {
		if err := decoder.corrupt.check(); err != nil {
			return err
		}
	}

	return nil
}

// collectCorruptPackets records the per-input-stream skipped counts and logs a
// summary when any packet was skipped. The downmix decoder reads the same
// input stream as that stream's own decoder (when it is decoded at all), so
// both see the same corrupt packets; the larger count is kept rather than the
// sum.
func (t *Transcoder) collectCorruptPackets(streams map[int]stream, downmix *audioStreamState) {
	counts := make(map[int]int64)

	for _, decoder := range decoders(streams, downmix) {
		if decoder.corrupt.skipped == 0 {
			continue
		}

		counts[decoder.corrupt.streamIndex] = max(counts[decoder.corrupt.streamIndex], decoder.corrupt.skipped)
	}

	t.corruptPacketsSkipped = counts

	for inputIndex, count := range counts {
		slog.Warn("ffmpeg: skipped corrupt packets on stream",
			slog.Int("stream", inputIndex),
			slog.Int64("skipped", count),
		)
	}
}

// CorruptPacketsSkipped returns the number of corrupt packets skipped during
// the most recent Run, keyed by input stream index. Streams without skipped
// packets are absent; the map is nil when Run failed before decoding
// started. Valid after Run returns, including when it failed.
func (t *Transcoder) CorruptPacketsSkipped() map[int]int64 {
	return t.corruptPacketsSkipped
}
