package ffmpeg

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/asticode/go-astiav"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const hwDecodeFallbackTestVideo = "testdata/video_black_bars.mp4"

// countVideoPackets returns the number of packets in path's video streams.
func countVideoPackets(t *testing.T, path string) int {
	t.Helper()

	fmtCtx := astiav.AllocFormatContext()
	require.NotNil(t, fmtCtx)

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(path, nil, nil))
	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	packet := astiav.AllocPacket()
	defer packet.Free()

	count := 0

	for {
		if err := fmtCtx.ReadFrame(packet); err != nil {
			require.ErrorIs(t, err, astiav.ErrEof)

			return count
		}

		if fmtCtx.Streams()[packet.StreamIndex()].CodecParameters().MediaType() == astiav.MediaTypeVideo {
			count++
		}

		packet.Unref()
	}
}

// TestTranscode_HardwareDecoderRejectsStream covers a GPU that has no decoder
// for the source codec: the hardware decoder opens, then fails on the first
// packet. Draining a real decoder before its first packet makes libavcodec
// reject that packet, so the failure can be reproduced without a GPU.
func TestTranscode_HardwareDecoderRejectsStream(t *testing.T) {
	tests := []struct {
		name            string
		hardwareDecoder bool
		// softwareAttempts holds, per expected attempt, whether hardware
		// decoding was disabled for it.
		softwareAttempts []bool
		errFunc          require.ErrorAssertionFunc
	}{
		{
			name:             "hardware decoder is retried with software decoding",
			hardwareDecoder:  true,
			softwareAttempts: []bool{false, true},
		},
		{
			name:             "software decoder failure is not retried",
			hardwareDecoder:  false,
			softwareAttempts: []bool{false},
			errFunc:          require.Error,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.errFunc == nil {
				test.errFunc = require.NoError
			}

			outputPath := filepath.Join(t.TempDir(), "out.mkv")

			var softwareAttempts []bool

			builder := NewTranscode(hwDecodeFallbackTestVideo, outputPath).
				ToVideoCodec(CodecH265).
				ToContainer(ContainerMKV).
				HardwareAccel(HWAccelNone)
			builder.videoDecoderHook = func(videoState *videoStreamState) {
				softwareAttempts = append(softwareAttempts, videoState.softwareDecodeOnly)

				if len(softwareAttempts) > 1 {
					return
				}

				videoState.decoder.usesHardwareDecoder = test.hardwareDecoder

				require.NoError(t, videoState.decoder.codecContext.SendPacket(nil))
			}

			test.errFunc(t, builder.Build().Run(t.Context()))
			assert.Equal(t, test.softwareAttempts, softwareAttempts)

			if test.hardwareDecoder {
				assert.Equal(t, countVideoPackets(t, hwDecodeFallbackTestVideo), countVideoPackets(t, outputPath),
					"the retried transcode must contain every source frame")
			}
		})
	}
}

// TestClassifyDecodeError checks that only a hardware decoder that has not
// produced a frame yet counts as having rejected the stream. Later errors are
// real failures, and corrupt-packet errors have their own handling.
func TestClassifyDecodeError(t *testing.T) {
	tests := []struct {
		name          string
		hardware      bool
		framesDecoded bool
		err           error
		rejected      bool
	}{
		{name: "hardware decoder before the first frame", hardware: true, err: syscall.ENOSYS, rejected: true},
		{name: "hardware decoder after the first frame", hardware: true, framesDecoded: true, err: syscall.ENOSYS},
		{name: "software decoder", err: syscall.ENOSYS},
		{name: "too many corrupt packets", hardware: true, err: ErrTooManyCorruptPackets},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoder := videoDecoderState{usesHardwareDecoder: test.hardware, framesDecoded: test.framesDecoded}

			err := decoder.classifyDecodeError(test.err)
			require.ErrorIs(t, err, test.err)
			assert.Equal(t, test.rejected, errors.Is(err, errHardwareDecodeRejected))
		})
	}
}

// TestHWProfiles_NoVC1HardwareDecoder guards against sending VC-1 to the GPU:
// Intel dropped the VC-1 decoder in Arc and later GPUs, while FFmpeg still
// registers vc1_qsv whatever the hardware supports.
func TestHWProfiles_NoVC1HardwareDecoder(t *testing.T) {
	for accelerator, profile := range hwProfiles {
		assert.Empty(t, hwDecoderNameForCodec(astiav.CodecIDVc1, profile), "accelerator %v", accelerator)
	}
}
