package avsync

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScan_MovTextGapFillersAreNotCues checks that the empty samples mp4
// mov_text streams carry between cues count neither as cues nor towards the
// stream's extent.
func TestScan_MovTextGapFillersAreNotCues(t *testing.T) {
	_, err := exec.LookPath("ffmpeg")
	require.NoError(t, err, "the ffmpeg CLI is required to generate the fixture; run the tests inside `nix develop`")

	dir := t.TempDir()
	srt := filepath.Join(dir, "cues.srt")
	require.NoError(t, os.WriteFile(srt, []byte("1\n00:00:01,000 --> 00:00:02,000\nA\n\n2\n00:00:05,000 --> 00:00:06,500\nB\n\n"), 0o600))

	fixture := filepath.Join(dir, "fixture.mp4")
	output, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=gray:s=32x32:r=5:d=10",
		"-i", srt,
		"-c:v", "libx264", "-preset", "ultrafast", "-c:s", "mov_text", "-t", "10", fixture,
	).CombinedOutput()
	require.NoError(t, err, "ffmpeg: %s", output)

	result, err := Scan(t.Context(), ScanRequest{Path: fixture, SpeechStream: -1, CollectCues: true})
	require.NoError(t, err)

	assert.Equal(t, []Interval{{Start: 1, End: 2}, {Start: 5, End: 6.5}}, result.Cues[1])

	extent := result.Extents[1]
	assert.Equal(t, MediaTypeSubtitle, extent.MediaType)
	assert.Equal(t, 2, extent.Packets)
	assert.InDelta(t, 1.0, extent.Start, 1e-9)
	assert.InDelta(t, 6.5, extent.End, 1e-9)
}
