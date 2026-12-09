package media

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/asticode/go-astiav"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/media-processor/pkg/avsync"
)

// syncFixtureSeconds is the length of every synthetic sync fixture. Long
// enough for a few dozen "speech" bursts, short enough to build in a second.
const syncFixtureSeconds = 240.0

// ntscFilmScale is the playback-speed ratio between 25 fps and 23.976 fps.
const ntscFilmScale = 25 / (24000.0 / 1001)

// requireFFmpegCLI fails the test when the ffmpeg CLI (provided by the Nix
// dev shell) is not on PATH; the sync fixtures are generated with it.
func requireFFmpegCLI(t *testing.T) {
	t.Helper()

	_, err := exec.LookPath("ffmpeg")
	require.NoError(t, err, "the ffmpeg CLI is required to generate sync fixtures; run the tests inside `nix develop`")
}

// randomIntervals returns non-overlapping intervals that start at 2 s with
// lengths in [minLen, maxLen) and gaps in [minGap, maxGap), ending before end.
func randomIntervals(seed uint64, end, minLen, maxLen, minGap, maxGap float64) []avsync.Interval {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	var intervals []avsync.Interval

	for t := 2.0; ; {
		length := minLen + rng.Float64()*(maxLen-minLen)
		if t+length > end {
			break
		}

		intervals = append(intervals, avsync.Interval{Start: t, End: t + length})
		t += length + minGap + rng.Float64()*(maxGap-minGap)
	}

	return intervals
}

// speechBursts is the "dialogue" of every sync fixture.
func speechBursts() []avsync.Interval {
	return randomIntervals(1, syncFixtureSeconds-5, 0.8, 3.0, 0.6, 4.0)
}

// transformIntervals maps every interval through t*scale + offset.
func transformIntervals(intervals []avsync.Interval, scale, offset float64) []avsync.Interval {
	out := make([]avsync.Interval, len(intervals))
	for i, interval := range intervals {
		out[i] = avsync.Interval{Start: interval.Start*scale + offset, End: interval.End*scale + offset}
	}

	return out
}

// writeSpeechWAV writes a 16 kHz mono 16-bit WAV of the given length that is
// silent except for a voiced tone (two harmonics, 10 ms fades) during each
// burst.
func writeSpeechWAV(t *testing.T, path string, bursts []avsync.Interval, seconds float64) {
	t.Helper()

	const sampleRate = 16000

	n := int(seconds * sampleRate)
	pcm := make([]byte, 44+2*n)

	copy(pcm[0:], "RIFF")
	binary.LittleEndian.PutUint32(pcm[4:], uint32(36+2*n))
	copy(pcm[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(pcm[16:], 16)
	binary.LittleEndian.PutUint16(pcm[20:], 1)
	binary.LittleEndian.PutUint16(pcm[22:], 1)
	binary.LittleEndian.PutUint32(pcm[24:], sampleRate)
	binary.LittleEndian.PutUint32(pcm[28:], 2*sampleRate)
	binary.LittleEndian.PutUint16(pcm[32:], 2)
	binary.LittleEndian.PutUint16(pcm[34:], 16)
	copy(pcm[36:], "data")
	binary.LittleEndian.PutUint32(pcm[40:], uint32(2*n))

	for _, burst := range bursts {
		first, last := max(0, int(burst.Start*sampleRate)), min(n, int(burst.End*sampleRate))

		for i := first; i < last; i++ {
			ts := float64(i) / sampleRate
			fade := min(1, (ts-burst.Start)/0.01, (burst.End-ts)/0.01)
			value := fade * (0.25*math.Sin(2*math.Pi*400*ts) + 0.15*math.Sin(2*math.Pi*900*ts))
			binary.LittleEndian.PutUint16(pcm[44+2*i:], uint16(int16(value*math.MaxInt16)))
		}
	}

	require.NoError(t, os.WriteFile(path, pcm, 0o600))
}

// writeSRT writes cues as a SubRip file.
func writeSRT(t *testing.T, path string, cues []avsync.Interval) {
	t.Helper()

	stamp := func(seconds float64) string {
		ms := int64(math.Round(seconds * 1000))
		return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
	}

	var b strings.Builder
	for i, cue := range cues {
		fmt.Fprintf(&b, "%d\n%s --> %s\nLine %d\n\n", i+1, stamp(cue.Start), stamp(cue.End), i+1)
	}

	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o600))
}

// syncFixtureAudio describes one audio stream of a sync fixture: the shared
// speech track, delayed by Offset seconds.
type syncFixtureAudio struct {
	Offset float64
	Title  string
}

// syncFixtureSubtitle describes one English SubRip stream of a sync fixture.
type syncFixtureSubtitle struct {
	Cues   []avsync.Interval
	Title  string
	Forced bool
}

// buildSyncFixture muxes a tiny H.264 video, the given audio streams (all
// carrying the speech bursts) and SubRip streams into an MKV with the ffmpeg
// CLI, and returns its path. Every stream is tagged English.
func buildSyncFixture(t *testing.T, audio []syncFixtureAudio, subtitles []syncFixtureSubtitle) string {
	t.Helper()

	return buildSyncFixtureWithSpeech(t, speechBursts(), audio, subtitles)
}

// buildSyncFixtureWithSpeech is buildSyncFixture with caller-chosen speech
// bursts.
func buildSyncFixtureWithSpeech(t *testing.T, speech []avsync.Interval, audio []syncFixtureAudio, subtitles []syncFixtureSubtitle) string {
	t.Helper()
	requireFFmpegCLI(t)

	dir := t.TempDir()

	duration := strconv.FormatFloat(syncFixtureSeconds, 'f', -1, 64)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=gray:s=64x64:r=5:d=" + duration}

	// Each audio stream's delay is baked into its own WAV by shifting the
	// speech bursts, rather than with -itsoffset: the ffmpeg CLI from 8.1 on
	// intermittently deadlocks when an -itsoffset input is combined with an
	// output -t limit.
	for i, stream := range audio {
		shifted := make([]avsync.Interval, 0, len(speech))
		for _, burst := range speech {
			shifted = append(shifted, avsync.Interval{Start: burst.Start + stream.Offset, End: burst.End + stream.Offset})
		}

		wav := filepath.Join(dir, fmt.Sprintf("speech%d.wav", i))
		writeSpeechWAV(t, wav, shifted, syncFixtureSeconds)
		args = append(args, "-i", wav)
	}

	for i, subtitle := range subtitles {
		srt := filepath.Join(dir, fmt.Sprintf("sub%d.srt", i))
		writeSRT(t, srt, subtitle.Cues)
		args = append(args, "-i", srt)
	}

	args = append(args, "-map", "0:v")
	for i := range audio {
		args = append(args, "-map", strconv.Itoa(1+i)+":a")
	}

	for i := range subtitles {
		args = append(args, "-map", strconv.Itoa(1+len(audio)+i)+":s")
	}

	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-g", "25",
		"-c:a", "flac", "-c:s", "srt")

	for i, stream := range audio {
		args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "language=eng")
		if stream.Title != "" {
			args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "title="+stream.Title)
		}
	}

	for i, subtitle := range subtitles {
		args = append(args, fmt.Sprintf("-metadata:s:s:%d", i), "language=eng")
		if subtitle.Title != "" {
			args = append(args, fmt.Sprintf("-metadata:s:s:%d", i), "title="+subtitle.Title)
		}
	}

	for i, subtitle := range subtitles {
		var flags []string
		if i == 0 {
			flags = append(flags, "default")
		}

		if subtitle.Forced {
			flags = append(flags, "forced")
		}

		if len(flags) > 0 {
			args = append(args, fmt.Sprintf("-disposition:s:%d", i), strings.Join(flags, "+"))
		}
	}

	out := filepath.Join(dir, "fixture.mkv")
	args = append(args, "-t", duration, out)

	output, err := exec.CommandContext(t.Context(), "ffmpeg", args...).CombinedOutput()
	require.NoError(t, err, "ffmpeg: %s", output)

	return out
}

// remuxWithStretchedAudio copies src to a new MKV whose audio stream's
// timestamps are scaled by factor, simulating a timestamp bug in the
// transcoder.
func remuxWithStretchedAudio(t *testing.T, src string, factor float64) string {
	t.Helper()
	requireFFmpegCLI(t)

	out := filepath.Join(t.TempDir(), "stretched.mkv")
	output, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-i", src,
		"-itsscale", strconv.FormatFloat(factor, 'f', -1, 64), "-i", src,
		"-map", "0:v", "-map", "1:a", "-c", "copy", out,
	).CombinedOutput()
	require.NoError(t, err, "ffmpeg: %s", output)

	return out
}

// testPacket is one demuxed packet, with timestamps in seconds.
type testPacket struct {
	Pts      float64
	Duration float64
	Data     []byte
}

// readStreamPackets returns every packet of the given stream index in path,
// read directly with libavformat.
func readStreamPackets(t *testing.T, path string, streamIndex int) []testPacket {
	t.Helper()

	formatContext := astiav.AllocFormatContext()
	require.NotNil(t, formatContext)

	defer formatContext.Free()

	require.NoError(t, formatContext.OpenInput(path, nil, nil))

	defer formatContext.CloseInput()

	require.NoError(t, formatContext.FindStreamInfo(nil))

	timeBase := formatContext.Streams()[streamIndex].TimeBase().Float64()

	packet := astiav.AllocPacket()
	defer packet.Free()

	var packets []testPacket

	for formatContext.ReadFrame(packet) == nil {
		if packet.StreamIndex() == streamIndex {
			packets = append(packets, testPacket{
				Pts:      float64(packet.Pts()) * timeBase,
				Duration: float64(packet.Duration()) * timeBase,
				Data:     append([]byte(nil), packet.Data()...),
			})
		}

		packet.Unref()
	}

	return packets
}

// streamsOfType returns the input indices of the streams with the given
// media type in path, in order, along with their default-disposition flags.
func streamsOfType(t *testing.T, path string, mediaType astiav.MediaType) (indices []int, defaults []bool) {
	t.Helper()

	formatContext := astiav.AllocFormatContext()
	require.NotNil(t, formatContext)

	defer formatContext.Free()

	require.NoError(t, formatContext.OpenInput(path, nil, nil))

	defer formatContext.CloseInput()

	require.NoError(t, formatContext.FindStreamInfo(nil))

	for _, stream := range formatContext.Streams() {
		if stream.CodecParameters().MediaType() == mediaType {
			indices = append(indices, stream.Index())
			defaults = append(defaults, stream.DispositionFlags().Has(astiav.DispositionFlagDefault))
		}
	}

	return indices, defaults
}
