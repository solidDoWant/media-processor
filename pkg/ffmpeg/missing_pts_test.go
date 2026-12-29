package ffmpeg

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/asticode/go-astiav"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// videoPacketSeconds returns the presentation times of path's video packets,
// in seconds and in ascending order.
func videoPacketSeconds(t *testing.T, path string) []float64 {
	t.Helper()

	fmtCtx := astiav.AllocFormatContext()
	require.NotNil(t, fmtCtx)

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(path, nil, nil))
	defer fmtCtx.CloseInput()

	require.NoError(t, fmtCtx.FindStreamInfo(nil))

	packet := astiav.AllocPacket()
	defer packet.Free()

	var seconds []float64

	for {
		if err := fmtCtx.ReadFrame(packet); err != nil {
			require.ErrorIs(t, err, astiav.ErrEof)
			slices.Sort(seconds)

			return seconds
		}

		stream := fmtCtx.Streams()[packet.StreamIndex()]
		if stream.CodecParameters().MediaType() == astiav.MediaTypeVideo {
			require.NotEqual(t, astiav.NoPtsValue, packet.Pts())

			seconds = append(seconds, float64(packet.Pts())*stream.TimeBase().Float64())
		}

		packet.Unref()
	}
}

// TestTranscode_VideoWithoutPresentationTimestamps covers sources whose video
// packets mostly carry decode timestamps only, as in Matroska files that store
// the video in VfW compatibility mode (common for VC-1). Decoded frames then
// have no PTS, and the frames drained at the end of the stream have no DTS
// either.
func TestTranscode_VideoWithoutPresentationTimestamps(t *testing.T) {
	// 12 frames at 24 fps, encoded with B-frames so that the decoder still
	// holds frames when the input ends.
	const (
		sourcePath = "testdata/video_short_bars.mp4"
		frameCount = 12
		frameRate  = 24.0
	)

	tests := []struct {
		name string
		// bFramePts sets the PTS of B-frames to their DTS instead of removing it.
		bFramePts bool
	}{
		{name: "no packet has a PTS"},
		{
			// libavformat does this for VC-1. The B-frame timestamps must not
			// be mixed with the DTS-based timestamps of the other frames,
			// which are on a later timeline because of the decoder's delay.
			name:      "only B-frames have a PTS",
			bFramePts: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outputPath := filepath.Join(t.TempDir(), "out.mkv")
			highestPts := int64(astiav.NoPtsValue)
			bFrames := 0

			builder := NewTranscode(sourcePath, outputPath).
				ToVideoCodec(CodecH265).
				ToContainer(ContainerMKV).
				HardwareAccel(HWAccelNone)
			builder.packetHook = func(packet *astiav.Packet) {
				pts := packet.Pts()
				packet.SetPts(astiav.NoPtsValue)

				// A packet shown before one that was already read is a B-frame.
				if pts < highestPts {
					bFrames++

					if test.bFramePts {
						packet.SetPts(packet.Dts())
					}
				}

				highestPts = max(highestPts, pts)
			}

			require.NoError(t, builder.Build().Run(t.Context()))
			require.Positive(t, bFrames, "the source must contain B-frames")

			seconds := videoPacketSeconds(t, outputPath)
			require.Len(t, seconds, frameCount)

			for i := 1; i < len(seconds); i++ {
				// Matroska rounds timestamps to 1 ms.
				assert.InDelta(t, 1/frameRate, seconds[i]-seconds[i-1], 0.0021, "gap before frame %d", i)
			}
		})
	}
}
