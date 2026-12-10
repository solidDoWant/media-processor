package ffmpeg_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/asticode/go-astiav"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/media-processor/pkg/ffmpeg"
)

// Stream indices of testVideoPath: H.264 video then AAC audio.
const (
	corruptTestVideoStream = 0
	corruptTestAudioStream = 1
)

// corruptPacket identifies a packet's payload in the source file.
type corruptPacket struct {
	pos  int64
	size int
}

// writeCorruptCopy copies src to a temporary file and overwrites the start of
// the payload of count packets of each listed stream with fill. Packets are
// picked from the middle of the stream (keyframes are left alone) so the
// container stays valid and only the codec data is damaged, as in a damaged
// release. Returns the path of the copy.
func writeCorruptCopy(t *testing.T, src string, counts map[int]int, fills map[int]byte) string {
	t.Helper()

	data, err := os.ReadFile(src)
	require.NoError(t, err)

	fmtCtx := astiav.AllocFormatContext()
	require.NotNil(t, fmtCtx)

	defer fmtCtx.Free()

	require.NoError(t, fmtCtx.OpenInput(src, nil, nil))
	defer fmtCtx.CloseInput()

	packet := astiav.AllocPacket()
	defer packet.Free()

	candidates := make(map[int][]corruptPacket)

	for {
		if err := fmtCtx.ReadFrame(packet); err != nil {
			require.ErrorIs(t, err, astiav.ErrEof)
			break
		}

		if !packet.Flags().Has(astiav.PacketFlagKey) || packet.StreamIndex() == corruptTestAudioStream {
			candidates[packet.StreamIndex()] = append(candidates[packet.StreamIndex()], corruptPacket{pos: packet.Pos(), size: packet.Size()})
		}

		packet.Unref()
	}

	for streamIndex, count := range counts {
		// Skip the first packets so the decoders are initialised before the
		// damage starts.
		const offset = 10

		require.GreaterOrEqual(t, len(candidates[streamIndex]), offset+count, "stream %d has too few packets", streamIndex)

		for _, candidate := range candidates[streamIndex][offset : offset+count] {
			length := min(16, candidate.size)
			copy(data[candidate.pos:candidate.pos+int64(length)], bytes.Repeat([]byte{fills[streamIndex]}, length))
		}
	}

	dst := filepath.Join(t.TempDir(), "corrupt.mp4")
	require.NoError(t, os.WriteFile(dst, data, 0o600))

	return dst
}

// TestTranscode_CorruptPackets verifies that packets a decoder rejects as
// invalid data are skipped and counted, and that the transcode fails with
// ErrTooManyCorruptPackets once a stream exceeds the tolerance.
func TestTranscode_CorruptPackets(t *testing.T) {
	tests := []struct {
		name string
		// corruptVideo and corruptAudio are the number of damaged packets.
		corruptVideo         int
		corruptAudio         int
		maxPercent           float64
		minCount             int
		errFunc              require.ErrorAssertionFunc
		expectedAudioSkipped int64
		expectVideoSkipped   bool
	}{
		{
			name:       "clean file reports no skipped packets",
			maxPercent: ffmpeg.DefaultCorruptPacketMaxPercent,
			minCount:   ffmpeg.DefaultCorruptPacketMinCount,
		},
		{
			name:                 "a few corrupt packets are skipped within the default tolerance",
			corruptVideo:         3,
			corruptAudio:         3,
			maxPercent:           ffmpeg.DefaultCorruptPacketMaxPercent,
			minCount:             ffmpeg.DefaultCorruptPacketMinCount,
			expectedAudioSkipped: 3,
			expectVideoSkipped:   true,
		},
		{
			name:         "corrupt packets beyond the tolerance fail the transcode",
			corruptAudio: 10,
			maxPercent:   1,
			minCount:     5,
			errFunc: func(t require.TestingT, err error, _ ...any) {
				require.ErrorIs(t, err, ffmpeg.ErrTooManyCorruptPackets)
				assert.Contains(t, err.Error(), "input stream 1")
			},
			expectedAudioSkipped: 6,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			errFunc := test.errFunc
			if errFunc == nil {
				errFunc = require.NoError
			}

			src := writeCorruptCopy(t, testVideoPath,
				map[int]int{corruptTestVideoStream: test.corruptVideo, corruptTestAudioStream: test.corruptAudio},
				// 0xFF in an H.264 NAL length prefix gives "Invalid NAL unit
				// size"; zeros in an AAC frame give "channel element
				// duplicate". Both are AVERROR_INVALIDDATA.
				map[int]byte{corruptTestVideoStream: 0xFF, corruptTestAudioStream: 0x00},
			)

			// The downmix decodes the audio stream; it is otherwise copied.
			audioIndex := corruptTestAudioStream
			transcoder := ffmpeg.NewTranscode(src, filepath.Join(t.TempDir(), "out.mkv")).
				ToVideoCodec(ffmpeg.CodecH265).
				ToContainer(ffmpeg.ContainerMKV).
				HardwareAccel(ffmpeg.HWAccelNone).
				WithDownmix(&audioIndex).
				WithCorruptPacketTolerance(test.maxPercent, test.minCount).
				Build()
			errFunc(t, transcoder.Run(t.Context()))

			skipped := transcoder.CorruptPacketsSkipped()
			assert.Equal(t, test.expectedAudioSkipped, skipped[corruptTestAudioStream])

			if test.expectVideoSkipped {
				assert.Positive(t, skipped[corruptTestVideoStream])
			} else {
				assert.Zero(t, skipped[corruptTestVideoStream])
			}
		})
	}
}
