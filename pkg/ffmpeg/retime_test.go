package ffmpeg_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/asticode/go-astiav"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/media-processor/pkg/ffmpeg"
)

// The SubRip fixture carries one cue at 0.023 s lasting 0.5 s on stream 2.
func TestTranscode_WithStreamTimestampTransforms(t *testing.T) {
	tests := []struct {
		name               string
		transforms         map[int]ffmpeg.TimestampTransform
		expectedPtsMs      []int64
		expectedDurationMs []int64
	}{
		{
			name:               "no transform leaves the cue untouched",
			transforms:         nil,
			expectedPtsMs:      []int64{23},
			expectedDurationMs: []int64{500},
		},
		{
			name:               "offset shifts the cue",
			transforms:         map[int]ffmpeg.TimestampTransform{2: {Offset: 1500 * time.Millisecond}},
			expectedPtsMs:      []int64{1523},
			expectedDurationMs: []int64{500},
		},
		{
			name:               "scale stretches start and duration before the offset",
			transforms:         map[int]ffmpeg.TimestampTransform{2: {Scale: 2, Offset: time.Second}},
			expectedPtsMs:      []int64{1046},
			expectedDurationMs: []int64{1000},
		},
		{
			name:               "cue moved before zero is dropped",
			transforms:         map[int]ffmpeg.TimestampTransform{2: {Offset: -time.Second}},
			expectedPtsMs:      nil,
			expectedDurationMs: nil,
		},
		{
			name:               "transform on another stream leaves the cue untouched",
			transforms:         map[int]ffmpeg.TimestampTransform{5: {Offset: time.Second}},
			expectedPtsMs:      []int64{23},
			expectedDurationMs: []int64{500},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "out.mkv")

			err := ffmpeg.NewTranscode(testSubripSubtitleSourcePath, output).
				ToContainer(ffmpeg.ContainerMKV).
				WithStreamTimestampTransforms(test.transforms).
				Build().
				Run(t.Context())
			require.NoError(t, err)

			var ptsMs, durationMs []int64

			millis := astiav.NewRational(1, 1000)

			for _, packet := range subtitlePackets(t, output) {
				ptsMs = append(ptsMs, astiav.RescaleQ(packet.pts, packet.timeBase, millis))
				durationMs = append(durationMs, astiav.RescaleQ(packet.duration, packet.timeBase, millis))
			}

			assert.Equal(t, test.expectedPtsMs, ptsMs)
			assert.Equal(t, test.expectedDurationMs, durationMs)
		})
	}
}

func TestTranscode_OutputStreamSources(t *testing.T) {
	downmixSource := 1

	tests := []struct {
		name     string
		exclude  []int
		downmix  *int
		expected []ffmpeg.OutputStreamSource
	}{
		{
			name: "every stream kept",
			expected: []ffmpeg.OutputStreamSource{
				{OutputIndex: 0, InputIndex: 0},
				{OutputIndex: 1, InputIndex: 1},
				{OutputIndex: 2, InputIndex: 2},
			},
		},
		{
			name:    "excluded stream shifts later output indices",
			exclude: []int{1},
			expected: []ffmpeg.OutputStreamSource{
				{OutputIndex: 0, InputIndex: 0},
				{OutputIndex: 1, InputIndex: 2},
			},
		},
		{
			name:    "downmix maps to its source stream",
			downmix: &downmixSource,
			expected: []ffmpeg.OutputStreamSource{
				{OutputIndex: 0, InputIndex: 0},
				{OutputIndex: 1, InputIndex: 1},
				{OutputIndex: 2, InputIndex: 2},
				{OutputIndex: 3, InputIndex: 1, Downmix: true},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transcoder := ffmpeg.NewTranscode(testSubripSubtitleSourcePath, filepath.Join(t.TempDir(), "out.mkv")).
				ToContainer(ffmpeg.ContainerMKV).
				ExcludeStreams(test.exclude...).
				WithDownmix(test.downmix).
				Build()

			require.NoError(t, transcoder.Run(t.Context()))
			assert.Equal(t, test.expected, transcoder.OutputStreamSources())
		})
	}
}
