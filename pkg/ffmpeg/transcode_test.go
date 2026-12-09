package ffmpeg_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/asticode/go-astiav"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/media-processor/pkg/ffmpeg"
	"github.com/solidDoWant/media-processor/pkg/ffprobe"
)

// probeStreamDispositions opens a media file and returns a map of stream index
// to DispositionFlags by reading stream metadata via go-astiav directly.
// This is used in tests because ffprobe.StreamInfo does not expose disposition.
func probeStreamDispositions(t *testing.T, path string) map[int]astiav.DispositionFlags {
	t.Helper()

	fmtCtx := astiav.AllocFormatContext()

	require.NotNil(t, fmtCtx, "failed to allocate format context")
	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(path, nil, nil))
	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	result := make(map[int]astiav.DispositionFlags)
	for _, s := range fmtCtx.Streams() {
		result[s.Index()] = s.DispositionFlags()
	}

	return result
}

// testVideoPath is the shared input file for all transcode tests.
const testVideoPath = "../../pkg/ffprobe/testdata/video.mp4"

// testMpeg4AVISourcePath is an mpeg4-ASP (DivX) clip in an AVI container.
// mpeg4-ASP has no Intel hardware decoder, so it deterministically forces the
// software-decode + hardware-encode pipeline exercised by the QSV/VAAPI
// regression tests. See testdata/README.md for the regeneration procedure.
const testMpeg4AVISourcePath = "testdata/video_mpeg4.avi"

// TestTranscode_H265_MKV verifies that transcoding to H.265/MKV produces a
// valid output file containing an H.265 video stream.
func TestTranscode_H265_MKV(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	// Verify output exists and is a valid MKV with H.265 video.
	_, statErr := os.Stat(output)
	require.NoError(t, statErr, "output file must exist")

	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)
	assert.Equal(t, "matroska,webm", info.Format)

	var foundH265 bool

	for _, s := range info.Streams {
		if s.CodecType == ffprobe.CodecTypeVideo && s.CodecName == "hevc" {
			foundH265 = true
			break
		}
	}

	assert.True(t, foundH265, "output must contain an H.265 video stream")
}

// TestWithHardwareDevice_EmptyString verifies that passing an empty string to
// WithHardwareDevice is a no-op: the transcode completes successfully and
// produces valid MKV output.
func TestWithHardwareDevice_EmptyString(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		WithHardwareDevice("").
		Build().
		Run(t.Context())
	require.NoError(t, err)

	_, statErr := os.Stat(output)
	require.NoError(t, statErr, "output file must exist")

	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)
	assert.Equal(t, "matroska,webm", info.Format)
}

// TestTranscode_DefaultSettings verifies that calling NewTranscode with no
// additional options (copy-all defaults) produces a valid output whose codec,
// resolution, frame rate, sample rate, channel count, and bitrate all match
// the input file.
func TestTranscode_DefaultSettings(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mp4")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	_, statErr := os.Stat(output)
	require.NoError(t, statErr, "output file must exist")

	inputInfo, err := ffprobe.Probe(t.Context(), testVideoPath)
	require.NoError(t, err)

	outputInfo, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	require.Equal(t, len(inputInfo.Streams), len(outputInfo.Streams), "stream count must match")

	for i, inStream := range inputInfo.Streams {
		outStream := outputInfo.Streams[i]

		assert.Equal(t, inStream.CodecName, outStream.CodecName,
			"stream %d: codec name must match", i)
		assert.Equal(t, inStream.CodecType, outStream.CodecType,
			"stream %d: codec type must match", i)
		assert.Equal(t, inStream.BitsPerSecond, outStream.BitsPerSecond,
			"stream %d: bitrate must match", i)

		if inStream.CodecType == ffprobe.CodecTypeVideo {
			assert.Equal(t, inStream.WidthPixels, outStream.WidthPixels,
				"stream %d: width must match", i)
			assert.Equal(t, inStream.HeightPixels, outStream.HeightPixels,
				"stream %d: height must match", i)
			assert.InDelta(t, inStream.FramesPerSecond, outStream.FramesPerSecond, 0.01,
				"stream %d: frame rate must match", i)
		}

		if inStream.CodecType == ffprobe.CodecTypeAudio {
			assert.Equal(t, inStream.AudioSampleRateHz, outStream.AudioSampleRateHz,
				"stream %d: audio sample rate must match", i)
			assert.Equal(t, inStream.AudioChannelCount, outStream.AudioChannelCount,
				"stream %d: audio channel count must match", i)
		}
	}
}

// TestTranscode_HWAccelAuto runs with HWAccelAuto and expects either hardware
// or software encoding to succeed without error.
func TestTranscode_HWAccelAuto(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		HardwareAccel(ffmpeg.HWAccelAuto).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	// Output must be a valid MKV with H.265.
	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	var foundH265 bool

	for _, s := range info.Streams {
		if s.CodecType == ffprobe.CodecTypeVideo && s.CodecName == "hevc" {
			foundH265 = true
			break
		}
	}

	assert.True(t, foundH265, "output must contain an H.265 video stream regardless of HW path")
}

// TestTranscode_ProgressChannel verifies that at least one progress update is
// received on the provided channel.
func TestTranscode_ProgressChannel(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")
	progressCh := make(chan ffmpeg.Progress, 4096)

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		WithProgressChan(progressCh).
		Build().
		Run(t.Context())
	require.NoError(t, err)
	close(progressCh)

	var updates []ffmpeg.Progress
	for p := range progressCh {
		updates = append(updates, p)
	}

	assert.NotEmpty(t, updates, "must receive at least one progress update")

	for _, p := range updates {
		assert.GreaterOrEqual(t, p.FramesProcessed, int64(1))
		assert.GreaterOrEqual(t, p.PercentComplete, float64(0))
		assert.LessOrEqual(t, p.PercentComplete, float64(100))
	}

	// After progress has reached a substantial fraction of the file, no
	// subsequent update should report 0% — that indicates the sender read
	// pts from a packet whose data had already been consumed (e.g. by
	// av_interleaved_write_frame, which takes ownership of the packet).
	maxSeen := 0.0
	for _, update := range updates {
		if update.PercentComplete > maxSeen {
			maxSeen = update.PercentComplete
		}

		if maxSeen >= 50 {
			assert.NotEqual(t, float64(0), update.PercentComplete,
				"progress dropped back to 0%% after reaching %.2f%% (frames=%d) — likely reading pts from a consumed packet",
				maxSeen, update.FramesProcessed)
		}
	}
}

// TestTranscode_CancelledContext verifies that a cancelled context causes Run
// to return promptly with ctx.Err().
func TestTranscode_CancelledContext(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // cancel before calling Run

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestTranscode_CancelDuringRun verifies that cancellation mid-transcode
// returns promptly (within a generous deadline). A WithStartHook is used to
// cancel the context at a deterministic point — after setup is complete but
// before the first packet is read — avoiding a flaky time.Sleep.
func TestTranscode_CancelDuringRun(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")
	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)

	go func() {
		done <- ffmpeg.NewTranscode(testVideoPath, output).
			ToVideoCodec(ffmpeg.CodecH265).
			ToContainer(ffmpeg.ContainerMKV).
			WithStartHook(cancel).
			Build().
			Run(ctx)
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return promptly after context cancellation")
	}
}

// TestTranscode_ExcludeStreams verifies that a stream index passed to
// ExcludeStreams is absent from the output file.
func TestTranscode_ExcludeStreams(t *testing.T) {
	inputInfo, err := ffprobe.Probe(t.Context(), testVideoPath)
	require.NoError(t, err)

	// Locate the first audio stream index to exclude.
	audioIndex := -1

	for _, s := range inputInfo.Streams {
		if s.CodecType == ffprobe.CodecTypeAudio {
			audioIndex = s.Index
			break
		}
	}

	require.NotEqual(t, -1, audioIndex, "test fixture must have at least one audio stream")

	output := filepath.Join(t.TempDir(), "out.mkv")
	err = ffmpeg.NewTranscode(testVideoPath, output).
		ToContainer(ffmpeg.ContainerMKV).
		ExcludeStreams(audioIndex).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	outputInfo, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	for _, s := range outputInfo.Streams {
		assert.NotEqual(t, ffprobe.CodecTypeAudio, s.CodecType,
			"excluded audio stream must not appear in the output")
	}

	assert.Equal(t, len(inputInfo.Streams)-1, len(outputInfo.Streams),
		"output must have one fewer stream than the input")
}

// TestTranscode_DispositionPreserved verifies that input stream dispositions
// are copied to output streams unchanged when no WithDefault* setter is called.
func TestTranscode_DispositionPreserved(t *testing.T) {
	inputDisps := probeStreamDispositions(t, testVideoPath)
	output := filepath.Join(t.TempDir(), "out.mkv")
	require.NoError(t, ffmpeg.NewTranscode(testVideoPath, output).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context()))

	outputDisps := probeStreamDispositions(t, output)
	require.Len(t, outputDisps, len(inputDisps), "stream count must match")

	for idx, inputDisp := range inputDisps {
		assert.Equal(t, inputDisp, outputDisps[idx],
			"stream %d: disposition must be preserved from input", idx)
	}
}

// TestTranscode_WithDefaultAudioStream verifies that WithDefaultAudioStream
// marks the specified audio stream as default and clears the flag from all
// other audio streams.
func TestTranscode_WithDefaultAudioStream(t *testing.T) {
	// Test fixture (video.mp4): stream 0 = video, stream 1 = audio (both default=1 in input).
	tests := []struct {
		name        string
		audioIdx    int
		wantDefault bool
	}{
		{
			name:        "specified audio stream index is marked default",
			audioIdx:    1, // audio stream index in test fixture
			wantDefault: true,
		},
		{
			name:        "audio stream loses default when a different index is designated",
			audioIdx:    999, // nonexistent; stream 1 is the only audio and loses its default
			wantDefault: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "out.mkv")
			require.NoError(t, ffmpeg.NewTranscode(testVideoPath, output).
				ToContainer(ffmpeg.ContainerMKV).
				WithDefaultAudioStream(&tt.audioIdx).
				Build().
				Run(t.Context()))

			outInfo, err := ffprobe.Probe(t.Context(), output)
			require.NoError(t, err)
			disps := probeStreamDispositions(t, output)

			for _, s := range outInfo.Streams {
				if s.CodecType == ffprobe.CodecTypeAudio {
					assert.Equal(t, tt.wantDefault,
						disps[s.Index].Has(astiav.DispositionFlagDefault),
						"audio stream %d: default disposition mismatch", s.Index)
				}
			}
		})
	}
}

// TestTranscode_WithDownmix verifies that WithDownmix appends an additional
// AC-3 encoded audio stream derived from the nominated source stream, inherits
// the source stream's language tag, and only receives the default disposition
// when no other audio stream is already marked default.
func TestTranscode_WithDownmix(t *testing.T) {
	inputInfo, err := ffprobe.Probe(t.Context(), testVideoPath)
	require.NoError(t, err)

	audioIndex := -1

	for _, s := range inputInfo.Streams {
		if s.CodecType == ffprobe.CodecTypeAudio {
			audioIndex = s.Index
			break
		}
	}

	require.NotEqual(t, -1, audioIndex, "test fixture must have at least one audio stream")

	output := filepath.Join(t.TempDir(), "out.mkv")
	err = ffmpeg.NewTranscode(testVideoPath, output).
		ToContainer(ffmpeg.ContainerMKV).
		WithDownmix(&audioIndex).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	outputInfo, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	// Expect one more stream than the input (the downmix).
	assert.Equal(t, len(inputInfo.Streams)+1, len(outputInfo.Streams),
		"output must contain one additional stream from the downmix")

	// Locate the AC-3 downmix stream and verify its properties.
	var (
		ac3Stream          *ffprobe.StreamInfo
		regularAudioStream *ffprobe.StreamInfo
	)

	for i, s := range outputInfo.Streams {
		if s.CodecType != ffprobe.CodecTypeAudio {
			continue
		}

		if s.CodecName == "ac3" {
			ac3Stream = &outputInfo.Streams[i]
		} else if regularAudioStream == nil {
			regularAudioStream = &outputInfo.Streams[i]
		}
	}

	require.NotNil(t, ac3Stream, "output must contain an AC-3 audio stream from the downmix")

	// Language tag must match the regular output audio stream. Both are derived
	// from the same source, so the MKV muxer produces the same tag for both
	// (e.g. both empty when the source is "und", both "eng" when tagged "eng").
	if regularAudioStream != nil {
		assert.Equal(t, regularAudioStream.Tags["language"], ac3Stream.Tags["language"],
			"downmix stream language must match the regular output audio stream")
	}

	// Determine whether any non-downmix audio stream is already default so we
	// can assert the correct default disposition on the downmix.
	outputDisps := probeStreamDispositions(t, output)

	var existingDefault bool

	for _, s := range outputInfo.Streams {
		if s.CodecType == ffprobe.CodecTypeAudio && s.CodecName != "ac3" {
			if outputDisps[s.Index].Has(astiav.DispositionFlagDefault) {
				existingDefault = true
				break
			}
		}
	}
	// Downmix should be default only when no other audio stream is default.
	assert.Equal(t, !existingDefault,
		outputDisps[ac3Stream.Index].Has(astiav.DispositionFlagDefault),
		"downmix default disposition must be set iff no other audio stream is already default")
}

// attachmentInfo describes an attachment stream found in a media file.
type attachmentInfo struct {
	data     []byte
	mimeType string
	filename string
}

// probeAttachments opens path and returns attachment stream info.
// The matroska demuxer reads MKV attachment elements as video streams with
// AV_DISPOSITION_ATTACHED_PIC; they are identified by a "mimetype" metadata
// key. Image data is returned from the first packet on each such stream.
func probeAttachments(t *testing.T, path string) []attachmentInfo {
	t.Helper()

	fmtCtx := astiav.AllocFormatContext()

	require.NotNil(t, fmtCtx)

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(path, nil, nil))

	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	// Build a map of stream index → attachmentInfo for streams that carry a
	// "mimetype" metadata tag (the signature of an MKV attachment stream).
	attachStreams := make(map[int]*attachmentInfo)

	for _, s := range fmtCtx.Streams() {
		meta := s.Metadata()
		if meta == nil {
			continue
		}

		mt := meta.Get("mimetype", nil, astiav.NewDictionaryFlags())
		if mt == nil {
			continue
		}

		info := &attachmentInfo{mimeType: mt.Value()}

		if fn := meta.Get("filename", nil, astiav.NewDictionaryFlags()); fn != nil {
			info.filename = fn.Value()
		}

		attachStreams[s.Index()] = info
	}

	// Read packets to collect image bytes for each attachment stream.
	pkt := astiav.AllocPacket()

	require.NotNil(t, pkt)

	defer pkt.Free()

	for {
		if err := fmtCtx.ReadFrame(pkt); err != nil {
			break
		}

		if info, ok := attachStreams[pkt.StreamIndex()]; ok && info.data == nil {
			d := pkt.Data()
			copied := make([]byte, len(d))
			copy(copied, d)
			info.data = copied
		}

		pkt.Unref()
	}

	result := make([]attachmentInfo, 0, len(attachStreams))
	for _, info := range attachStreams {
		result = append(result, *info)
	}

	return result
}

// TestTranscode_WithCoverArt_JPEG verifies that a JPEG cover art attachment is
// embedded in the output MKV with the correct bytes and metadata.
func TestTranscode_WithCoverArt_JPEG(t *testing.T) {
	jpegBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46, 0x49, 0x46, 0x00, 0x01}
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToContainer(ffmpeg.ContainerMKV).
		WithCoverArt(jpegBytes, "image/jpeg").
		Build().
		Run(t.Context())
	require.NoError(t, err)

	attachments := probeAttachments(t, output)
	require.Len(t, attachments, 1, "output must contain exactly one attachment stream")
	assert.Equal(t, jpegBytes, attachments[0].data)
	assert.Equal(t, "image/jpeg", attachments[0].mimeType)
	assert.Equal(t, "cover.jpg", attachments[0].filename)
}

// TestTranscode_WithCoverArt_PNG verifies that a PNG cover art attachment is
// embedded in the output MKV with the correct bytes and metadata.
func TestTranscode_WithCoverArt_PNG(t *testing.T) {
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToContainer(ffmpeg.ContainerMKV).
		WithCoverArt(pngBytes, "image/png").
		Build().
		Run(t.Context())
	require.NoError(t, err)

	attachments := probeAttachments(t, output)
	require.Len(t, attachments, 1, "output must contain exactly one attachment stream")
	assert.Equal(t, pngBytes, attachments[0].data)
	assert.Equal(t, "image/png", attachments[0].mimeType)
	assert.Equal(t, "cover.png", attachments[0].filename)
}

// TestTranscode_WithCoverArt_ExistingAttachmentsStripped verifies that when
// cover art is provided, any existing attachment streams in the source file are
// excluded from the output — only the new poster is embedded.
func TestTranscode_WithCoverArt_ExistingAttachmentsStripped(t *testing.T) {
	oldArt := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46, 0x49, 0x46, 0x00, 0x01}
	newArt := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}

	dir := t.TempDir()

	// Step 1: create an MKV with an existing JPEG attachment.
	withOld := filepath.Join(dir, "with_old.mkv")
	err := ffmpeg.NewTranscode(testVideoPath, withOld).
		ToContainer(ffmpeg.ContainerMKV).
		WithCoverArt(oldArt, "image/jpeg").
		Build().
		Run(t.Context())
	require.NoError(t, err)

	// Sanity check: the intermediate file has exactly one attachment.
	require.Len(t, probeAttachments(t, withOld), 1, "intermediate file must have one attachment")

	// Step 2: transcode the MKV again with new PNG artwork. The old attachment
	// must be stripped and only the new one embedded.
	withNew := filepath.Join(dir, "with_new.mkv")
	err = ffmpeg.NewTranscode(withOld, withNew).
		ToContainer(ffmpeg.ContainerMKV).
		WithCoverArt(newArt, "image/png").
		Build().
		Run(t.Context())
	require.NoError(t, err)

	attachments := probeAttachments(t, withNew)
	require.Len(t, attachments, 1, "output must contain exactly one attachment (old one stripped)")
	assert.Equal(t, newArt, attachments[0].data)
	assert.Equal(t, "image/png", attachments[0].mimeType)
}

// TestTranscode_WithCoverArt_NilBytesIsNoop verifies that calling WithCoverArt
// with nil bytes is a no-op: the output contains no attachment streams.
func TestTranscode_WithCoverArt_NilBytesIsNoop(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToContainer(ffmpeg.ContainerMKV).
		WithCoverArt(nil, "image/jpeg").
		Build().
		Run(t.Context())
	require.NoError(t, err)

	assert.Empty(t, probeAttachments(t, output), "no attachment expected when cover art bytes are nil")
}

// testAttachedPicSourcePath is a synthetic mp4 with two video streams: a
// 160x120 H.264 main video (stream 0) and a 200x300 mjpeg cover image with
// disposition:attached_pic (stream 1). It mirrors the embedded-cover-art
// layout that mp4 files carry in the wild.
const testAttachedPicSourcePath = "testdata/video_with_attached_pic.mp4"

// testCoverJPEGPath is a small solid-colour JPEG used as a cover-art payload.
const testCoverJPEGPath = "testdata/cover.jpg"

// testMovTextSubtitleSourcePath is a synthetic mp4 carrying a mov_text
// (3GPP timed text) subtitle stream. The matroska muxer has no codec mapping
// for mov_text, so writing this stream to MKV via copy fails the muxer's
// header-write call with "Function not implemented".
const testMovTextSubtitleSourcePath = "testdata/video_with_movtext_subtitle.mp4"

// testSubripSubtitleSourcePath is a synthetic MKV carrying a SubRip subtitle
// stream. matroska handles SubRip natively (S_TEXT/UTF8), so the transcoder
// must pass it through by copy — it must not get re-routed into the
// libavcodec subtitle pipeline that mov_text uses.
const testSubripSubtitleSourcePath = "testdata/video_with_subrip_subtitle.mkv"

// testImageVideoStreamSourcePath is a synthetic mp4 carrying a real H.264
// video plus a still-image mjpeg "video" stream that lacks the
// disposition:attached_pic flag — the same shape iTunes/Plex-derived mp4
// files commonly use for a preview thumbnail. The transcoder must drop
// the still-image stream alongside any matroska output instead of
// re-encoding it as a useless single-frame HEVC track.
const testImageVideoStreamSourcePath = "testdata/video_with_image_stream.mp4"

// testDataStreamSourcePath is a synthetic mp4 carrying a QuickTime timecode
// (tmcd) track that ffmpeg surfaces as a data stream. matroska's track muxer
// rejects anything other than audio/video/subtitle, so any source whose data
// streams reach WriteHeader fails with "Only audio, video, and subtitles are
// supported for Matroska" / "Invalid argument". Equivalent in shape to the
// bin_data tracks (chapters, metadata, indices) that mp4 sources commonly
// carry in the wild.
const testDataStreamSourcePath = "testdata/video_with_data_stream.mp4"

// countVideoStreams returns the number of streams in path whose codec type is
// video, by reading stream metadata via go-astiav directly. The matroska
// demuxer surfaces MKV attachment elements as video streams with
// AV_DISPOSITION_ATTACHED_PIC; those are excluded from the count so this helper
// reflects only encoded video tracks.
func countVideoStreams(t *testing.T, path string) int {
	t.Helper()

	fmtCtx := astiav.AllocFormatContext()
	require.NotNil(t, fmtCtx)

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(path, nil, nil))

	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	count := 0

	for _, s := range fmtCtx.Streams() {
		if s.CodecParameters().MediaType() != astiav.MediaTypeVideo {
			continue
		}

		if s.DispositionFlags().Has(astiav.DispositionFlagAttachedPic) {
			continue
		}

		count++
	}

	return count
}

// TestTranscode_SourceWithAttachedPic_NoCoverArt verifies that a source mp4
// carrying an embedded mjpeg cover-art stream (disposition:attached_pic) does
// not have that still image re-encoded into the output as a second HEVC video
// stream. The output must contain exactly one video track — the main video —
// regardless of whether WithCoverArt is supplied.
func TestTranscode_SourceWithAttachedPic_NoCoverArt(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testAttachedPicSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	assert.Equal(t, 1, countVideoStreams(t, output),
		"output must contain exactly one video track; an extra track means the source's attached_pic stream was re-encoded as HEVC")
}

// TestTranscode_SourceWithAttachedPic_WithCoverArt verifies that supplying
// fresh cover art via WithCoverArt also drops the source's existing
// attached_pic stream. The output must contain exactly one video track plus
// one attachment carrying the supplied artwork.
func TestTranscode_SourceWithAttachedPic_WithCoverArt(t *testing.T) {
	coverBytes, err := os.ReadFile(testCoverJPEGPath)
	require.NoError(t, err)

	output := filepath.Join(t.TempDir(), "out.mkv")

	err = ffmpeg.NewTranscode(testAttachedPicSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		WithCoverArt(coverBytes, "image/jpeg").
		Build().
		Run(t.Context())
	require.NoError(t, err)

	assert.Equal(t, 1, countVideoStreams(t, output),
		"output must contain exactly one video track; the source's attached_pic stream must be excluded")

	attachments := probeAttachments(t, output)
	require.Len(t, attachments, 1, "output must contain exactly one attachment (the supplied cover art)")
	assert.Equal(t, coverBytes, attachments[0].data)
}

// subtitlePacketInfo holds one subtitle packet's payload and timing,
// captured from a media file via go-astiav directly. ffprobe.Probe reports
// stream-level metadata but not per-packet content; tests that need to
// assert subtitle text or per-event timing read packets through this helper.
type subtitlePacketInfo struct {
	data     []byte
	pts      int64
	duration int64
	timeBase astiav.Rational
}

// subtitlePackets returns every packet on path's subtitle streams in stream
// order. For matroska's S_TEXT/ASS the payload is the muxer-reformatted
// dialogue line (ReadOrder,Layer,Style,Name,...,Text); for S_TEXT/UTF8 it
// is the raw SubRip text. Tests assert against substring matches so they
// do not have to encode the matroska reformatter's exact output shape.
func subtitlePackets(t *testing.T, path string) []subtitlePacketInfo {
	t.Helper()

	fmtCtx := astiav.AllocFormatContext()
	require.NotNil(t, fmtCtx)

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(path, nil, nil))

	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	subtitleTimeBases := make(map[int]astiav.Rational)

	for _, stream := range fmtCtx.Streams() {
		if stream.CodecParameters().MediaType() == astiav.MediaTypeSubtitle {
			subtitleTimeBases[stream.Index()] = stream.TimeBase()
		}
	}

	pkt := astiav.AllocPacket()
	require.NotNil(t, pkt)

	defer pkt.Free()

	var packets []subtitlePacketInfo

	for {
		if err := fmtCtx.ReadFrame(pkt); err != nil {
			require.ErrorIs(t, err, astiav.ErrEof, "ReadFrame failed before EOF — possibly a truncated or corrupt file")
			break
		}

		if tb, ok := subtitleTimeBases[pkt.StreamIndex()]; ok {
			data := pkt.Data()
			copied := make([]byte, len(data))
			copy(copied, data)

			packets = append(packets, subtitlePacketInfo{
				data:     copied,
				pts:      pkt.Pts(),
				duration: pkt.Duration(),
				timeBase: tb,
			})
		}

		pkt.Unref()
	}

	return packets
}

// TestTranscode_SourceWithMovTextSubtitle verifies that a source carrying a
// mov_text (3GPP timed text) subtitle stream transcodes successfully to MKV,
// that the output stream is ASS (the matroska-compatible codec the
// transcoder targets to preserve as much source styling as the libavcodec
// subtitle pipeline can carry across), and that the source's text and
// per-event timing survive the conversion. Pre-fix the matroska muxer
// rejected mov_text and aborted the transcode at WriteHeader with "Function
// not implemented".
func TestTranscode_SourceWithMovTextSubtitle(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testMovTextSubtitleSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	var subtitleStreams []ffprobe.StreamInfo

	for _, stream := range info.Streams {
		if stream.CodecType == ffprobe.CodecTypeSubtitle {
			subtitleStreams = append(subtitleStreams, stream)
		}
	}

	require.Len(t, subtitleStreams, 1, "output must contain exactly one subtitle stream")
	require.Equal(t, "ass", subtitleStreams[0].CodecName,
		"subtitle codec must be transcoded from mov_text to ASS for matroska compatibility")

	// Fidelity: the source carries one mov_text event ("Hello world", 0–500ms);
	// the converted ASS event must carry the same text and a duration that
	// round-trips within timebase rounding.
	packets := subtitlePackets(t, output)
	require.Len(t, packets, 1, "exactly one subtitle event expected from the single-event source")

	assert.Contains(t, string(packets[0].data), "Hello world",
		"converted ASS dialogue must preserve the source text verbatim")

	durationMs := astiav.RescaleQ(packets[0].duration, packets[0].timeBase, astiav.NewRational(1, 1000))
	assert.InDelta(t, 500, durationMs, 50,
		"subtitle event duration must round-trip from the 0.5s source within timebase tolerance")
}

// TestTranscode_SourceWithSubripSubtitle_IsCopied verifies the negative case
// of the subtitle-routing policy: a source carrying a SubRip subtitle stream
// — which matroska supports natively as S_TEXT/UTF8 — must be passed through
// by copy, not silently re-routed into the libavcodec subtitle pipeline used
// for mov_text. A regression here would burn CGO subtitle decode/encode work
// on every standard subrip-carrying source for no benefit.
func TestTranscode_SourceWithSubripSubtitle_IsCopied(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testSubripSubtitleSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	var subtitleStreams []ffprobe.StreamInfo

	for _, stream := range info.Streams {
		if stream.CodecType == ffprobe.CodecTypeSubtitle {
			subtitleStreams = append(subtitleStreams, stream)
		}
	}

	require.Len(t, subtitleStreams, 1, "output must contain exactly one subtitle stream")
	require.Equal(t, "subrip", subtitleStreams[0].CodecName,
		"subrip is matroska-native; the transcoder must copy it through, not transcode to ASS")

	packets := subtitlePackets(t, output)
	require.Len(t, packets, 1, "exactly one subtitle event expected")
	assert.Contains(t, string(packets[0].data), "Hello world",
		"subrip text must round-trip unchanged on the copy path")
}

// TestTranscode_SourceWithImageVideoStream verifies that a still-image
// "video" stream alongside a real video stream — common in iTunes / Plex
// mp4 files where a preview thumbnail is muxed as a second video track
// without the disposition:attached_pic flag — is dropped from the output
// instead of being re-encoded as a single-frame HEVC track. Without the
// drop the output mkv ends up with two hevc tracks (the real movie plus a
// nonsense one-frame still), which players can pick wrong as the default
// video and which silently bloats the output.
func TestTranscode_SourceWithImageVideoStream(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testImageVideoStreamSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	assert.Equal(t, 1, countVideoStreams(t, output),
		"output must contain exactly one video stream; the source's still-image mjpeg track must be dropped, not re-encoded as a second hevc track")
}

// TestTranscode_StillImageDropRespectsExcludeStreams guards against the
// pre-scan ignoring the caller's ExcludeStreams set. If the only "real"
// video stream in the source is excluded by the caller, the still-image
// codecs that remain are by elimination the only video the caller wants
// kept — they must NOT be dropped by the still-image guard. Without
// honouring ExcludeStreams in the pre-scan, the source's only output
// video would silently disappear.
func TestTranscode_StillImageDropRespectsExcludeStreams(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	// The fixture has stream 0 = H.264 160x120 (real video) and stream 1 =
	// mjpeg 200x300 (still-image, no attached_pic). Excluding stream 0
	// leaves only the still-image stream — which the transcoder must keep,
	// not drop, since it is now the only video the caller wants in the
	// output.
	const realVideoStreamIdx = 0

	err := ffmpeg.NewTranscode(testImageVideoStreamSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		ExcludeStreams(realVideoStreamIdx).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	var videoStreams []ffprobe.StreamInfo

	for _, stream := range info.Streams {
		if stream.CodecType == ffprobe.CodecTypeVideo {
			videoStreams = append(videoStreams, stream)
		}
	}

	require.Len(t, videoStreams, 1, "output must contain exactly one video stream")

	// Identify which source stream the surviving HEVC came from by its
	// dimensions: source stream 0 is 160x120, source stream 1 is 200x300.
	// A dimension-based check rather than a count-based one prevents the
	// test from silently passing if ExcludeStreams ever stops dropping
	// stream 0 (in which case the mjpeg would be the one dropped, and the
	// test would still see "one video stream" without exercising the
	// pre-scan fix at all).
	assert.Equal(t, 200, videoStreams[0].WidthPixels,
		"surviving video stream must derive from the source's mjpeg (200x300), not the excluded H.264 (160x120)")
	assert.Equal(t, 300, videoStreams[0].HeightPixels,
		"surviving video stream must derive from the source's mjpeg (200x300), not the excluded H.264 (160x120)")
}

// TestTranscode_SourceWithDataStream verifies that data-typed streams in the
// source (here a QuickTime timecode track surfaced as `codec_type=data`) are
// dropped from a matroska output instead of being copied through. matroska's
// track muxer rejects anything other than audio/video/subtitle at WriteHeader
// with "Only audio, video, and subtitles are supported for Matroska" /
// "Invalid argument" — the same failure prod hits on mp4 sources carrying
// bin_data chapter/metadata/index tracks. Output must contain the video and
// audio (no surviving data stream) and must succeed.
func TestTranscode_SourceWithDataStream(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testDataStreamSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	for _, stream := range info.Streams {
		assert.NotEqual(t, "data", string(stream.CodecType),
			"data-typed source streams must not be carried through to a matroska output")
	}

	// Sanity: the video and audio that the source did carry must still be
	// present, so we know the drop policy didn't accidentally take them too.
	var hasVideo, hasAudio bool

	for _, stream := range info.Streams {
		switch stream.CodecType {
		case ffprobe.CodecTypeVideo:
			hasVideo = true
		case ffprobe.CodecTypeAudio:
			hasAudio = true
		}
	}

	assert.True(t, hasVideo, "output must retain the source's video stream")
	assert.True(t, hasAudio, "output must retain the source's audio stream")
}

// testBlackBarsVideoPath is a 320x220 H.264 video with 22-pixel black bars on the
// top and bottom, producing a 320x176 active picture area (crop=320:176:0:22).
const testBlackBarsVideoPath = "testdata/video_black_bars.mp4"

// TestWithCrop_NarrowsOutputDimensions verifies that WithCrop reduces the output
// video dimensions to the crop region (320x176 from the 320x220 source).
func TestWithCrop_NarrowsOutputDimensions(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	crop := &ffmpeg.CropParams{W: 320, H: 176, X: 0, Y: 22}

	err := ffmpeg.NewTranscode(testBlackBarsVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		WithCrop(crop).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	var videoStream *ffprobe.StreamInfo

	for i := range info.Streams {
		if info.Streams[i].CodecType == ffprobe.CodecTypeVideo {
			videoStream = &info.Streams[i]
			break
		}
	}

	require.NotNil(t, videoStream, "output file should contain a video stream")
	assert.Equal(t, 320, videoStream.WidthPixels, "output width should match crop width")
	assert.Equal(t, 176, videoStream.HeightPixels, "output height should match crop height")
}

// TestWithoutCrop_DimensionsUnchanged verifies that omitting WithCrop preserves
// the source video dimensions (320x220).
func TestWithoutCrop_DimensionsUnchanged(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testBlackBarsVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	info, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	var videoStream *ffprobe.StreamInfo

	for i := range info.Streams {
		if info.Streams[i].CodecType == ffprobe.CodecTypeVideo {
			videoStream = &info.Streams[i]
			break
		}
	}

	require.NotNil(t, videoStream, "output file should contain a video stream")
	assert.Equal(t, 320, videoStream.WidthPixels, "width should be unchanged without crop")
	assert.Equal(t, 220, videoStream.HeightPixels, "height should be unchanged without crop")
}

// TestTranscode_H265_VideoTimestampsValid verifies that transcoding to H.265
// produces output with correct video timestamps: every video packet must have a
// valid PTS (not AV_NOPTS_VALUE), packet PTS values must not be duplicated,
// and the output frame rate must match the input.
//
// This test guards against a regression where enabling multi-threaded decoding
// caused the H.264 decoder to emit frames with AV_NOPTS_VALUE after the first
// few frames, producing output with corrupted timestamps.
func TestTranscode_H265_VideoTimestampsValid(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	// Verify frame rate is preserved in the output container metadata.
	outputInfo, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	var videoStream *ffprobe.StreamInfo

	for i, stream := range outputInfo.Streams {
		if stream.CodecType == ffprobe.CodecTypeVideo {
			videoStream = &outputInfo.Streams[i]
			break
		}
	}

	require.NotNil(t, videoStream, "output must contain a video stream")

	inputInfo, err := ffprobe.Probe(t.Context(), testVideoPath)
	require.NoError(t, err)

	var inputVideoStream *ffprobe.StreamInfo

	for i, stream := range inputInfo.Streams {
		if stream.CodecType == ffprobe.CodecTypeVideo {
			inputVideoStream = &inputInfo.Streams[i]
			break
		}
	}

	require.NotNil(t, inputVideoStream)
	assert.InDelta(t, inputVideoStream.FramesPerSecond, videoStream.FramesPerSecond, 0.5,
		"output frame rate must match input")

	// Open the output file with go-astiav and verify all video packet PTS values.
	fmtCtx := astiav.AllocFormatContext()
	require.NotNil(t, fmtCtx)

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(output, nil, nil))
	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	videoStreamIndex := -1

	for _, stream := range fmtCtx.Streams() {
		if stream.CodecParameters().MediaType() == astiav.MediaTypeVideo {
			videoStreamIndex = stream.Index()
			break
		}
	}

	require.NotEqual(t, -1, videoStreamIndex)

	pkt := astiav.AllocPacket()
	require.NotNil(t, pkt)

	defer pkt.Free()

	var packetCount int

	// Collect PTS values to verify they form a valid, monotonic display order.
	var ptsValues []int64

	for {
		if err := fmtCtx.ReadFrame(pkt); err != nil {
			require.True(t, errors.Is(err, astiav.ErrEof), "unexpected ReadFrame error: %v", err)

			break
		}

		if pkt.StreamIndex() != videoStreamIndex {
			pkt.Unref()
			continue
		}

		packetCount++
		pts := pkt.Pts()
		require.NotEqual(t, astiav.NoPtsValue, pts,
			"video packet %d must have a valid PTS", packetCount)
		ptsValues = append(ptsValues, pts)

		pkt.Unref()
	}

	assert.Greater(t, packetCount, 0, "output must contain video packets")

	// Verify that no two video packets share a PTS value.
	seen := make(map[int64]bool, len(ptsValues))

	for i, pts := range ptsValues {
		assert.False(t, seen[pts],
			"duplicate PTS value %d at packet %d", pts, i)
		seen[pts] = true
	}
}

// testShiftedTSSourcePath is a 2 s MPEG-TS clip whose container start time is
// 10001.4 s, with its audio stream starting 0.3 s after its video stream. It
// stands in for an off-air recording, which routinely opens at an arbitrary
// PTS. See testdata/README.md for the regeneration procedure.
const testShiftedTSSourcePath = "testdata/video_shifted_ts.ts"

// timelineInfo captures the container-level timing a rebased output has to get
// right: where the file starts, how long it runs, and where each stream starts
// relative to the others. ffprobe.MediaInfo exposes none of the start times, so
// these come from go-astiav directly.
type timelineInfo struct {
	startTime time.Duration
	duration  time.Duration
	// streamStarts holds each stream's start time keyed by media type. Both
	// fixtures used here carry exactly one video and one audio stream.
	streamStarts map[astiav.MediaType]time.Duration
}

// avOffset returns how far the audio stream starts after the video stream.
func (ti timelineInfo) avOffset() time.Duration {
	return ti.streamStarts[astiav.MediaTypeAudio] - ti.streamStarts[astiav.MediaTypeVideo]
}

// probeTimeline reads the container and per-stream timing of the media file at
// path. Stream start times are rescaled from their own timebase into
// microseconds so that sources and outputs with different timebases compare
// directly.
func probeTimeline(t *testing.T, path string) timelineInfo {
	t.Helper()

	fmtCtx := astiav.AllocFormatContext()
	require.NotNil(t, fmtCtx, "failed to allocate format context")

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(path, nil, nil))
	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	info := timelineInfo{
		startTime:    time.Duration(fmtCtx.StartTime()) * time.Microsecond,
		duration:     time.Duration(fmtCtx.Duration()) * time.Microsecond,
		streamStarts: make(map[astiav.MediaType]time.Duration),
	}

	for _, stream := range fmtCtx.Streams() {
		require.NotEqual(t, astiav.NoPtsValue, stream.StartTime(),
			"stream %d in %s has no start time", stream.Index(), path)

		micros := astiav.RescaleQ(stream.StartTime(), stream.TimeBase(), astiav.TimeBaseQ)
		info.streamStarts[stream.CodecParameters().MediaType()] = time.Duration(micros) * time.Microsecond
	}

	return info
}

// TestTranscode_ShiftedSource_TimestampsRebasedToZero verifies that a source
// whose container start time is well above zero produces an output on a
// zero-based timeline whose duration reflects the real runtime, and that the
// spacing between its streams survives the shift.
//
// Without the rebase the output inherits the source's start time, so a 2 s clip
// starting at 10001.4 s reports a duration of 10003.4 s: players show hours of
// nothing before the content and media servers index the bogus runtime.
func TestTranscode_ShiftedSource_TimestampsRebasedToZero(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testShiftedTSSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	source := probeTimeline(t, testShiftedTSSourcePath)
	transcoded := probeTimeline(t, output)

	require.Greater(t, source.startTime, time.Hour,
		"fixture must start well above zero for this test to mean anything")

	assert.InDelta(t, 0, transcoded.startTime.Seconds(), 0.05,
		"output must start at or near zero, got %s", transcoded.startTime)
	assert.InEpsilon(t, source.duration.Seconds(), transcoded.duration.Seconds(), 0.01,
		"output duration %s must be within 1%% of the source's %s", transcoded.duration, source.duration)

	// A single shared offset preserves the gap between streams; a per-stream
	// offset would collapse both onto zero and destroy A/V sync.
	assert.InDelta(t, source.avOffset().Seconds(), transcoded.avOffset().Seconds(), 0.01,
		"audio-to-video offset must be preserved: source %s, output %s",
		source.avOffset(), transcoded.avOffset())
}

// TestTranscode_ZeroStartSource_TimestampsUnchanged verifies that a source
// already on a zero-based timeline is left exactly as it was: the rebase offset
// is zero for such a source, so no timestamp is touched.
func TestTranscode_ZeroStartSource_TimestampsUnchanged(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testVideoPath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	source := probeTimeline(t, testVideoPath)
	transcoded := probeTimeline(t, output)

	require.Zero(t, source.startTime, "fixture must already start at zero for this test to mean anything")

	assert.Zero(t, transcoded.startTime, "output start time must be unchanged")

	for _, mediaType := range []astiav.MediaType{astiav.MediaTypeVideo, astiav.MediaTypeAudio} {
		assert.Equal(t, source.streamStarts[mediaType], transcoded.streamStarts[mediaType],
			"%s stream start time must be unchanged", mediaType)
	}
}

// TestTranscode_ShiftedSource_ProgressIsNotPinnedAt100 verifies that progress
// reporting tracks a shifted source's real position in the file.
//
// sendProgress divides a packet's PTS by the input's duration, so before the
// rebase the very first packet of a source starting at 10001.4 s already
// exceeded the duration and every update was clamped to 100%, making the
// operator-facing progress signal useless for this class of source.
func TestTranscode_ShiftedSource_ProgressIsNotPinnedAt100(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")
	progressCh := make(chan ffmpeg.Progress, 4096)

	err := ffmpeg.NewTranscode(testShiftedTSSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		WithProgressChan(progressCh).
		Build().
		Run(t.Context())
	require.NoError(t, err)
	close(progressCh)

	var updates []ffmpeg.Progress
	for update := range progressCh {
		updates = append(updates, update)
	}

	require.NotEmpty(t, updates, "must receive at least one progress update")

	// The fixture's audio stream starts 0.3 s into a 2 s clip, so its first
	// packet legitimately reports 15%. What matters is that the first update
	// reflects where that packet actually sits rather than the 100% clamp.
	assert.Less(t, updates[0].PercentComplete, float64(25),
		"first progress update must report its packet's real position, got %.2f%%", updates[0].PercentComplete)

	minSeen, maxSeen, nearComplete := 100.0, 0.0, 0

	for _, update := range updates {
		assert.GreaterOrEqual(t, update.PercentComplete, float64(0))
		assert.LessOrEqual(t, update.PercentComplete, float64(100))

		minSeen = min(minSeen, update.PercentComplete)
		maxSeen = max(maxSeen, update.PercentComplete)

		if update.PercentComplete >= 90 {
			nearComplete++
		}
	}

	assert.Less(t, minSeen, float64(5),
		"progress must start at the beginning of the timeline, lowest reading was %.2f%%", minSeen)
	assert.GreaterOrEqual(t, maxSeen, float64(90),
		"progress must climb to near completion, peaked at %.2f%%", maxSeen)

	// Only the tail of the run should be reporting the file as good as
	// finished. Before the rebase every single update read 100%.
	assert.Less(t, nearComplete, len(updates)/4,
		"%d of %d updates reported at least 90%% — progress is sitting at the clamp rather than climbing",
		nearComplete, len(updates))
}

// TestGetHardwareEncoder_ValidResult verifies that GetHardwareEncoder returns
// only valid HWAccel constants for each supported codec. The test is
// self-adapting: it passes whether or not hardware is present (HWAccelNone is
// also a valid result).
func TestGetHardwareEncoder_ValidResult(t *testing.T) {
	validValues := []ffmpeg.HWAccel{
		ffmpeg.HWAccelNone,
		ffmpeg.HWAccelVAAPI,
		ffmpeg.HWAccelQSV,
	}

	for _, codec := range []ffmpeg.Codec{astiav.CodecIDH264, ffmpeg.CodecH265} {
		hw := ffmpeg.GetHardwareEncoder(codec, ffmpeg.HWAccelAuto)
		assert.Contains(t, validValues, hw, "GetHardwareEncoder(%v, HWAccelAuto) returned invalid HWAccel %v", codec, hw)
	}
}

// testTrueHDSourcePath is a 2 s matroska clip with an H.264 video track and a
// 48 kHz stereo TrueHD audio track. TrueHD access units last 1/1200 s, shorter
// than matroska's 1 ms timestamp tick, so about one audio packet in six carries
// the same DTS as the one before it. See testdata/README.md.
const testTrueHDSourcePath = "testdata/video_truehd.mkv"

// streamEndTimes returns, for each media type in the file at path, the latest
// point any packet of that type reaches (PTS plus duration), measured from the
// file's zero point. Reading the packets rather than the container's duration
// fields catches a track whose packets are spread over more time than the
// source, which is exactly what a DTS-repair cascade produces.
func streamEndTimes(t *testing.T, path string) map[astiav.MediaType]time.Duration {
	t.Helper()

	fmtCtx := astiav.AllocFormatContext()
	require.NotNil(t, fmtCtx, "failed to allocate format context")

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(path, nil, nil))
	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	pkt := astiav.AllocPacket()
	defer pkt.Free()

	ends := make(map[astiav.MediaType]time.Duration)

	for {
		if err := fmtCtx.ReadFrame(pkt); err != nil {
			require.ErrorIs(t, err, astiav.ErrEof, "reading packets from %s", path)
			break
		}

		stream := fmtCtx.Streams()[pkt.StreamIndex()]

		if pkt.Pts() != astiav.NoPtsValue {
			micros := astiav.RescaleQ(pkt.Pts()+pkt.Duration(), stream.TimeBase(), astiav.TimeBaseQ)
			end := time.Duration(micros) * time.Microsecond
			mediaType := stream.CodecParameters().MediaType()

			if end > ends[mediaType] {
				ends[mediaType] = end
			}
		}

		pkt.Unref()
	}

	return ends
}

// TestTranscode_TrueHDCopy_DurationPreserved verifies that a stream-copied
// TrueHD track keeps its duration in matroska output. matroska accepts equal
// consecutive DTS, and the TrueHD source legitimately repeats DTS values
// because its packets are shorter than one timestamp tick. Clamping those
// repeats to strictly increasing DTS bumps every later packet one tick past
// its predecessor, so the output track runs 1.2x longer than the source and
// drifts out of sync with the video.
func TestTranscode_TrueHDCopy_DurationPreserved(t *testing.T) {
	output := filepath.Join(t.TempDir(), "out.mkv")

	err := ffmpeg.NewTranscode(testTrueHDSourcePath, output).
		ToVideoCodec(ffmpeg.CodecH265).
		ToContainer(ffmpeg.ContainerMKV).
		Build().
		Run(t.Context())
	require.NoError(t, err)

	outputInfo, err := ffprobe.Probe(t.Context(), output)
	require.NoError(t, err)

	var audioCodecs []string

	for _, stream := range outputInfo.Streams {
		if stream.CodecType == ffprobe.CodecTypeAudio {
			audioCodecs = append(audioCodecs, stream.CodecName)
		}
	}

	require.Equal(t, []string{"truehd"}, audioCodecs, "the TrueHD track must be stream-copied for this test to mean anything")

	source := streamEndTimes(t, testTrueHDSourcePath)
	transcoded := streamEndTimes(t, output)

	// Timestamps are stored in whole milliseconds, so one tick is the finest
	// difference that can be measured; it also exceeds one 1/1200 s packet.
	const oneTick = time.Millisecond

	assert.InDelta(t, source[astiav.MediaTypeAudio].Seconds(), transcoded[astiav.MediaTypeAudio].Seconds(), oneTick.Seconds(),
		"output audio must end where the source audio ends: source %s, output %s",
		source[astiav.MediaTypeAudio], transcoded[astiav.MediaTypeAudio])

	// One video frame at the fixture's 24 fps.
	const oneVideoFrame = time.Second / 24

	assert.InDelta(t, transcoded[astiav.MediaTypeVideo].Seconds(), transcoded[astiav.MediaTypeAudio].Seconds(), oneVideoFrame.Seconds(),
		"output audio must end with the output video: video %s, audio %s",
		transcoded[astiav.MediaTypeVideo], transcoded[astiav.MediaTypeAudio])
}
