package media

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/media-processor/pkg/ffprobe"
)

func TestIsCommentaryTitle(t *testing.T) {
	tests := []struct {
		title    string
		expected bool
	}{
		{"Commentary", true},
		{"commentary", true},
		{"COMMENTARY", true},
		{"Director's Commentary", true},
		{"Audio Commentary", true},
		{"Commentary by the cast", true},
		{"English - Commentary 2.0", true},
		{"Cast Commentaries", true},
		{"", false},
		{"English", false},
		{"Surround 7.1", false},
		{"English 5.1", false},
		{"Commentator", false},
		{"Uncommentary", false},
		{"No Commentary", false},
		{"Without commentary", false},
	}

	for _, test := range tests {
		t.Run(test.title, func(t *testing.T) {
			assert.Equal(t, test.expected, isCommentaryTitle(test.title))
		})
	}
}

func commentaryAudio(index int, language string, channels int, flagged bool, title string) AudioStreamInfo {
	stream := audioStreamInfo(index, language, channels)
	stream.IsCommentary = flagged
	stream.Title = title

	return stream
}

func TestSelectAudio(t *testing.T) {
	tests := []struct {
		name                string
		streams             []AudioStreamInfo
		expectedExclude     []int
		expectedRetained    []int
		expectedRemoved     int
		expectedOnlyComment bool
		expectedDownmix     *int
	}{
		{
			name:             "flagged stereo commentary removed so surround main track is downmixed",
			streams:          []AudioStreamInfo{audioStreamInfo(1, "eng", 8), commentaryAudio(2, "eng", 2, true, "")},
			expectedExclude:  []int{2},
			expectedRetained: []int{1},
			expectedRemoved:  1,
			expectedDownmix:  new(1),
		},
		{
			name:             "commentary identified only by title",
			streams:          []AudioStreamInfo{audioStreamInfo(1, "eng", 8), commentaryAudio(2, "eng", 2, false, "Director's Commentary")},
			expectedExclude:  []int{2},
			expectedRetained: []int{1},
			expectedRemoved:  1,
			expectedDownmix:  new(1),
		},
		{
			name:             "non-commentary stereo still blocks downmix",
			streams:          []AudioStreamInfo{audioStreamInfo(1, "eng", 6), commentaryAudio(2, "eng", 2, false, "English")},
			expectedRetained: []int{1, 2},
		},
		{
			name:             "commentary and non-English are both removed",
			streams:          []AudioStreamInfo{audioStreamInfo(1, "eng", 6), audioStreamInfo(2, "jpn", 2), commentaryAudio(3, "eng", 2, true, "")},
			expectedExclude:  []int{3, 2},
			expectedRetained: []int{1},
			expectedRemoved:  1,
			expectedDownmix:  new(1),
		},
		{
			name:                "only audio track is commentary so it is kept",
			streams:             []AudioStreamInfo{commentaryAudio(1, "eng", 2, true, "")},
			expectedRetained:    []int{1},
			expectedOnlyComment: true,
		},
		{
			name:                "all tracks commentary are kept",
			streams:             []AudioStreamInfo{commentaryAudio(1, "eng", 6, true, ""), commentaryAudio(2, "eng", 2, false, "Commentary")},
			expectedRetained:    []int{1, 2},
			expectedOnlyComment: true,
			expectedDownmix:     nil,
		},
		{
			name:             "English commentary alone with a foreign main track keeps the main track",
			streams:          []AudioStreamInfo{audioStreamInfo(1, "jpn", 6), commentaryAudio(2, "eng", 2, true, "")},
			expectedExclude:  []int{2},
			expectedRetained: []int{1},
			expectedRemoved:  1,
			expectedDownmix:  new(1),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			selection := selectAudio(test.streams)

			assert.Equal(t, test.expectedExclude, selection.Exclude)
			assert.Equal(t, test.expectedRemoved, selection.CommentaryRemoved)
			assert.Equal(t, test.expectedOnlyComment, selection.KeptOnlyCommentary)

			var retained []int
			for _, stream := range selection.Retained {
				retained = append(retained, stream.Index)
			}

			assert.Equal(t, test.expectedRetained, retained)
			assert.Equal(t, test.expectedDownmix, downmixSourceIndex(selection.Retained))
		})
	}
}

func TestSubtitleExcludeIndices(t *testing.T) {
	streams := []StreamInfo{
		{Index: 3, Language: "eng"},
		{Index: 4, Language: "eng", IsCommentary: true},
		{Index: 5, Language: "eng", Title: "Commentary"},
		{Index: 6, Language: "fra"},
	}

	assert.ElementsMatch(t, []int{4, 5, 6}, subtitleExcludeIndices(streams))
	assert.Equal(t, 3, *firstEnglishIndex(nonCommentary(streams)))

	commentaryFirst := []StreamInfo{{Index: 3, Language: "eng", IsCommentary: true}, {Index: 4, Language: "eng"}}
	assert.Equal(t, 4, *firstEnglishIndex(nonCommentary(commentaryFirst)))
}

func TestCommentaryRemovedCount(t *testing.T) {
	probe := ProbeOutput{
		AudioStreams:    []AudioStreamInfo{audioStreamInfo(1, "eng", 6), commentaryAudio(2, "eng", 2, true, "")},
		SubtitleStreams: []StreamInfo{{Index: 3, Language: "eng"}, {Index: 4, Language: "eng", Title: "Commentary"}},
	}
	assert.Equal(t, 2, commentaryRemovedCount(probe))

	onlyCommentary := ProbeOutput{AudioStreams: []AudioStreamInfo{commentaryAudio(1, "eng", 2, true, "")}}
	assert.Equal(t, 0, commentaryRemovedCount(onlyCommentary), "a kept sole audio track is not counted as removed")
}

func TestStreamInfoJSONBackwardCompatible(t *testing.T) {
	// A history recorded before IsCommentary existed must still decode.
	var old AudioStreamInfo
	require.NoError(t, json.Unmarshal([]byte(`{"index":1,"language":"eng","reported_channel_count":2,"effective_channel_count":2}`), &old))
	assert.False(t, old.IsCommentary)

	encoded, err := json.Marshal(StreamInfo{Index: 1, Language: "eng"})
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "is_commentary")
}

// buildCommentaryFixture generates a small MKV with: video (0), 5.1 English
// audio (1), flagged stereo English commentary (2), English subtitle (3) and a
// flagged English commentary subtitle (4).
func buildCommentaryFixture(t *testing.T) string {
	t.Helper()

	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg CLI not on PATH; run inside `nix develop` to generate the synthetic fixture")
	}

	dir := t.TempDir()
	srt := filepath.Join(dir, "sub.srt")
	require.NoError(t, os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:00,900\nhello\n"), 0o600))

	path := filepath.Join(dir, "commentary.mkv")
	out, err := exec.CommandContext(t.Context(), ffmpegPath, "-v", "error",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:d=1:r=10",
		"-f", "lavfi", "-i", "sine=d=1,aformat=channel_layouts=5.1",
		"-f", "lavfi", "-i", "sine=d=1,aformat=channel_layouts=stereo",
		"-i", srt, "-i", srt,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-map", "4",
		"-c:v", "libx264", "-c:a", "aac", "-c:s", "srt",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=eng",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=eng",
		"-disposition:a:0", "default", "-disposition:a:1", "comment",
		"-disposition:s:0", "0", "-disposition:s:1", "comment",
		path,
	).CombinedOutput()
	require.NoError(t, err, string(out))

	return path
}

func TestRunTranscode_StripsCommentary(t *testing.T) {
	input := buildCommentaryFixture(t)

	probe, err := RunProbe(t.Context(), input, filepath.Dir(input), true, true)
	require.NoError(t, err)
	require.True(t, probe.IsValidMedia)
	require.Len(t, probe.AudioStreams, 2)
	require.True(t, probe.AudioStreams[1].IsCommentary, "probe should carry the commentary disposition")
	require.Len(t, probe.SubtitleStreams, 2)
	require.True(t, probe.SubtitleStreams[1].IsCommentary)

	outputDir := t.TempDir()
	_, err = RunTranscode(t.Context(), TranscodeRequest{FilePath: input, Probe: probe, OutputDir: outputDir})
	require.NoError(t, err)

	info, err := ffprobe.Probe(t.Context(), filepath.Join(outputDir, mkvOutputName(input)))
	require.NoError(t, err)

	var audioChannels []int

	subtitles := 0

	for _, stream := range info.Streams {
		switch stream.CodecType {
		case ffprobe.CodecTypeAudio:
			audioChannels = append(audioChannels, stream.AudioChannelCount)

			assert.False(t, stream.IsCommentary)
		case ffprobe.CodecTypeSubtitle:
			subtitles++

			assert.False(t, stream.IsCommentary)
		}
	}

	assert.Equal(t, []int{6, 3}, audioChannels, "5.1 main track plus a synthesised 2.1 downmix; commentary dropped")
	assert.Equal(t, 1, subtitles, "only the regular English subtitle remains")
}
