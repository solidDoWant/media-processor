// Package ffprobe wraps the go-astiav CGo bindings to inspect media files.
package ffprobe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/asticode/go-astiav"
)

// CodecType identifies the kind of media carried by a stream.
type CodecType string

const (
	CodecTypeUnknown    CodecType = ""
	CodecTypeVideo      CodecType = "video"
	CodecTypeAudio      CodecType = "audio"
	CodecTypeData       CodecType = "data"
	CodecTypeSubtitle   CodecType = "subtitle"
	CodecTypeAttachment CodecType = "attachment"
)

// Video codec name constants as reported by ffprobe in StreamInfo.CodecName.
const (
	CodecNameH264 = "h264"
	CodecNameH265 = "hevc"
)

// MediaInfo holds top-level metadata for a media container.
type MediaInfo struct {
	Format        string
	Duration      time.Duration
	BitsPerSecond int64
	Tags          map[string]string
	Streams       []StreamInfo
}

// StreamInfo holds per-stream metadata.
type StreamInfo struct {
	Index         int
	CodecName     string
	CodecType     CodecType
	BitsPerSecond int64
	Tags          map[string]string
	// IsCommentary is true when the stream disposition has the commentary flag
	// (AV_DISPOSITION_COMMENT, Matroska FlagCommentary) set.
	IsCommentary bool
	// Video-only fields (zero for non-video streams).
	WidthPixels     int
	HeightPixels    int
	FramesPerSecond float64
	// Audio-only fields (zero for non-audio streams).
	AudioSampleRateHz int
	AudioChannelCount int
	// HasLFE is true when the audio stream's channel layout includes a dedicated
	// Low Frequency Effects (subwoofer) channel. Always false for non-audio streams.
	HasLFE bool
}

// Probe opens the media file at path, reads its container and stream metadata,
// and returns a populated MediaInfo. It returns a non-nil error if the file
// does not exist, is not a recognized media format, or if ctx is cancelled.
func Probe(ctx context.Context, path string) (*MediaInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Allocate format context.
	formatContext := astiav.AllocFormatContext()
	if formatContext == nil {
		return nil, errors.New("ffprobe: failed to allocate format context")
	}

	// Set up IO interrupter so FFmpeg respects context cancellation.
	// Since go-astiav v0.43.0 the interrupt flag lives in C memory owned by the
	// IOInterrupter and is read by FFmpeg's callback and by Interrupted(), so
	// the interrupter is freed only after the watcher goroutine has exited and
	// the format context has been freed (CloseInput is deferred later, so it
	// runs before this).
	interrupter := astiav.NewIOInterrupter()
	formatContext.SetIOInterrupter(interrupter)

	watchDone := make(chan struct{})
	watchExited := make(chan struct{})

	defer func() {
		formatContext.Free()
		close(watchDone)
		<-watchExited
		interrupter.Free()
	}()

	go func() {
		defer close(watchExited)

		select {
		case <-ctx.Done():
			interrupter.Interrupt()
		case <-watchDone:
		}
	}()

	// Open input file.
	if err := formatContext.OpenInput(path, nil, nil); err != nil {
		if interrupter.Interrupted() {
			return nil, ctx.Err()
		}

		return nil, fmt.Errorf("ffprobe: opening %q: %w", path, err)
	}
	defer formatContext.CloseInput()

	// Populate stream info from container headers.
	if err := formatContext.FindStreamInfo(nil); err != nil {
		if interrupter.Interrupted() {
			return nil, ctx.Err()
		}

		return nil, fmt.Errorf("ffprobe: finding stream info for %q: %w", path, err)
	}

	info := &MediaInfo{
		Duration:      time.Duration(formatContext.Duration()) * time.Microsecond,
		BitsPerSecond: formatContext.BitRate(),
		Tags:          dictionaryToMap(formatContext.Metadata()),
	}

	if inputFormat := formatContext.InputFormat(); inputFormat != nil {
		info.Format = inputFormat.Name()
	}

	for _, stream := range formatContext.Streams() {
		codecParams := stream.CodecParameters()
		streamInfo := StreamInfo{
			Index:         stream.Index(),
			CodecName:     codecParams.CodecID().Name(),
			CodecType:     CodecType(codecParams.MediaType().String()),
			BitsPerSecond: codecParams.BitRate(),
			Tags:          dictionaryToMap(stream.Metadata()),
			IsCommentary:  stream.DispositionFlags().Has(astiav.DispositionFlagComment),
		}

		switch codecParams.MediaType() {
		case astiav.MediaTypeVideo:
			streamInfo.WidthPixels = codecParams.Width()
			streamInfo.HeightPixels = codecParams.Height()
			streamInfo.FramesPerSecond = stream.AvgFrameRate().Float64()
		case astiav.MediaTypeAudio:
			streamInfo.AudioSampleRateHz = codecParams.SampleRate()
			layout := codecParams.ChannelLayout()
			streamInfo.AudioChannelCount = layout.Channels()
			streamInfo.HasLFE = hasLFEChannel(layout)
		}

		info.Streams = append(info.Streams, streamInfo)
	}

	return info, nil
}

// hasLFEChannel reports whether the channel layout includes a dedicated Low
// Frequency Effects (subwoofer) channel. FFmpeg describes layouts with an LFE
// channel using a numeric "X.Y" string where Y > 0 (e.g. "5.1", "2.1").
// Named layouts (e.g. "stereo", "mono") and zero-LFE numeric layouts (e.g.
// "5.0") return false.
func hasLFEChannel(layout astiav.ChannelLayout) bool {
	desc := layout.String()

	idx := strings.Index(desc, ".")
	if idx < 0 || idx+1 >= len(desc) {
		return false
	}

	c := desc[idx+1]

	return c >= '1' && c <= '9'
}

// dictionaryToMap converts an astiav Dictionary into a Go map. Returns nil if
// the dictionary is nil.
func dictionaryToMap(dict *astiav.Dictionary) map[string]string {
	if dict == nil {
		return nil
	}

	result := make(map[string]string)

	var prev *astiav.DictionaryEntry
	for {
		entry := dict.Get("", prev, astiav.NewDictionaryFlags(astiav.DictionaryFlagIgnoreSuffix))
		if entry == nil {
			break
		}

		result[entry.Key()] = entry.Value()
		prev = entry
	}

	return result
}
