package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/solidDoWant/media-processor/pkg/ffmpeg"
	"github.com/solidDoWant/media-processor/pkg/ffprobe"
	"github.com/solidDoWant/media-processor/pkg/medialib"
)

// SelectVideoCodec returns CodecCopy when the video is already H.264 or H.265 in an
// MKV container, and CodecH265 otherwise.
func SelectVideoCodec(videoCodecName, format string) ffmpeg.Codec {
	if strings.Contains(format, string(ffmpeg.ContainerMKV)) {
		if videoCodecName == ffprobe.CodecNameH264 || videoCodecName == ffprobe.CodecNameH265 {
			return ffmpeg.CodecCopy
		}
	}

	return ffmpeg.CodecH265
}

// nonEnglishAudioIndices returns the input stream indices of non-English audio
// streams. If at least one stream carries the "eng" language tag, all streams
// without that tag are returned so they can be excluded from the output.
// If no stream is tagged "eng" (including the case where no streams carry any
// language tag), nil is returned so all streams are preserved as a safe fallback.
func nonEnglishAudioIndices(streams []AudioStreamInfo) []int {
	hasEnglish := false

	for _, s := range streams {
		if s.Language == "eng" {
			hasEnglish = true
			break
		}
	}

	if !hasEnglish {
		return nil
	}

	var exclude []int

	for _, s := range streams {
		if s.Language != "eng" {
			exclude = append(exclude, s.Index)
		}
	}

	return exclude
}

// downmixSourceIndex returns a pointer to the input stream Index of the first
// AudioStreamInfo element with EffectiveChannelCount >= 4, when no retained audio
// stream has EffectiveChannelCount <= 3 (stereo-compatible). Returns nil if any
// stream is stereo-compatible, if no surround stream exists, or if the slice is
// empty. Streams with unknown layouts have EffectiveChannelCount set to a
// conservative surround value by RunProbe, so they are treated as surround
// candidates without blocking or triggering synthesis incorrectly.
func downmixSourceIndex(streams []AudioStreamInfo) *int {
	var firstSurround *int

	for _, s := range streams {
		if s.EffectiveChannelCount > 0 && s.EffectiveChannelCount <= 3 {
			return nil
		}

		if s.EffectiveChannelCount >= 4 && firstSurround == nil {
			idx := s.Index
			firstSurround = &idx
		}
	}

	return firstSurround
}

// nonEnglishSubtitleIndices returns the input stream indices of all subtitle
// streams not tagged "eng", including untagged streams. Unlike audio, there is
// no safe-fallback: subtitles are always excluded unless explicitly tagged "eng".
func nonEnglishSubtitleIndices(streams []StreamInfo) []int {
	var exclude []int

	for _, s := range streams {
		if s.Language != "eng" {
			exclude = append(exclude, s.Index)
		}
	}

	return exclude
}

// firstEnglishIndex returns a pointer to the input stream Index of the first
// StreamInfo element tagged "eng", or nil when no English stream is found.
func firstEnglishIndex(streams []StreamInfo) *int {
	for _, stream := range streams {
		if stream.Language == "eng" {
			return &stream.Index
		}
	}

	return nil
}

// TranscodeOutput is the output of a successful RunTranscode call.
type TranscodeOutput struct {
	// DestCodec is the video codec written to the output file (e.g. "hevc", "copy").
	DestCodec string `json:"dest_codec"`
	// DestContainer is the container format of the output file (always "mkv").
	DestContainer string `json:"dest_container"`
	// DestFilePath is the path of the output file.
	DestFilePath string `json:"dest_file_path"`
	// SourceFileSizeBytes is the size of the input file in bytes, measured before transcoding.
	SourceFileSizeBytes int64 `json:"source_file_size_bytes"`
	// DestFileSizeBytes is the size of the output file in bytes, measured after transcoding.
	DestFileSizeBytes int64 `json:"dest_file_size_bytes"`
	// TranscodeDurationSeconds is the wall-clock time spent in RunTranscode (the ffmpeg call
	// plus surrounding stat/rename operations), in seconds. Zero when the existing output
	// was reused without re-encoding.
	TranscodeDurationSeconds float64 `json:"transcode_duration_seconds"`
	// ArtworkFetchSkipped is true when artwork fetch was attempted but yielded no
	// embeddable image (library unreachable, no poster available, or unsupported type).
	ArtworkFetchSkipped bool `json:"artwork_fetch_skipped,omitempty"`
	// CropApplied is true when a crop filter was applied during transcoding.
	CropApplied bool `json:"crop_applied,omitempty"`
	// HardwareAccelerated is true when at least one video stream was encoded
	// using a hardware encoder (e.g. QSV, VAAPI) at runtime. False when the
	// encoder fell back to software (e.g. libx265) even if
	// MEDIA_HARDWARE_DEVICE_PATH is set.
	HardwareAccelerated bool `json:"hardware_accelerated,omitempty"`
	// CorruptPacketsSkipped is the number of source packets the decoders
	// rejected as corrupt and skipped, summed over all streams. Each skipped
	// packet is a brief glitch in the output. Zero when the existing output
	// was reused.
	CorruptPacketsSkipped int64 `json:"corrupt_packets_skipped,omitempty"`
	// Sync summarises the stream timing checks (see streamsync.go). Nil when
	// the existing output was reused.
	Sync *SyncReport `json:"sync,omitempty"`
}

// codecName returns a human-readable name for a codec, matching the names used
// by ffprobe (e.g. "hevc", "copy").
func codecName(c ffmpeg.Codec) string {
	switch c {
	case ffmpeg.CodecCopy:
		return "copy"
	case ffmpeg.CodecH265:
		return "hevc"
	default:
		return c.String()
	}
}

// TranscodeRequest is the input to RunTranscode.
type TranscodeRequest struct {
	// FilePath is the absolute path of the source media file to transcode.
	FilePath string
	// Probe is the output of RunProbe for FilePath.
	Probe ProbeOutput
	// CropParams is the crop region to apply, or nil for no cropping.
	// When non-nil and the selected video codec would be CodecCopy, the codec
	// is promoted to CodecH265 so the crop filter can be applied.
	CropParams *ffmpeg.CropParams
	// OutputDir is the directory the final .mkv is written into.
	OutputDir string
	// WatcherRoot is the root directory that the watcher monitors. When non-empty,
	// the subdirectory of FilePath relative to WatcherRoot is mirrored under OutputDir,
	// preserving the download client's directory structure. When empty, the output is
	// written flat into OutputDir.
	WatcherRoot string
	// HardwareDevicePath is the device path passed to CreateHardwareDeviceContext;
	// an empty string uses the libav default (auto-select).
	HardwareDevicePath string
	// H265CRF is the constant-quality value for H.265 encoders. 0 means use the
	// encoder's built-in default; valid explicit values are 1–51 (lower = higher
	// quality). For libx265 this is the CRF; for hevc_qsv and hevc_vaapi it is
	// the global_quality (ICQ) value. Values outside 1–51 are silently ignored
	// and the encoder default is used.
	H265CRF int
	// ProgressLogInterval controls how often a progress log line is emitted during
	// transcoding. Zero disables progress logging.
	ProgressLogInterval time.Duration
	// Heartbeat, when non-nil, is invoked from the progress-consumer goroutine on
	// every FFmpeg progress tick AND on every ProgressLogInterval ticker tick (so
	// the copy/remux path, which produces no FFmpeg progress packets, still
	// signals liveness within HeartbeatTimeout). The activity wrapper supplies a
	// callback that forwards to activity.RecordHeartbeat so a stalled worker is
	// detected via the configured Temporal HeartbeatTimeout. Tests pass nil.
	// The heartbeat starts immediately at the top of RunTranscode, before any
	// filesystem or library call, and is only used when ProgressLogInterval > 0.
	// (The goroutine that drives it is gated on that interval.)
	Heartbeat func(ffmpeg.Progress)
	// Library is the arr library used to fetch poster artwork. When nil, no fetch
	// is attempted and transcoding proceeds without an embedded attachment, and
	// ArtworkFetchSkipped is not set. When non-nil and the fetch yields no
	// embeddable image, transcoding proceeds without an embedded attachment and
	// ArtworkFetchSkipped is set to true.
	Library medialib.ArrLibrary
	// SyncCheck configures the stream timing checks (see streamsync.go).
	// Zero-valued fields take their defaults.
	SyncCheck SyncCheckConfig
}

// reuseExistingOutput reports whether finalPath already holds a media file
// whose duration is within 1% of srcDurationSeconds. When it does, the existing
// file's video codec name and on-disk size are returned along with reuse=true,
// indicating the caller can skip transcoding and reuse the file as-is.
//
// Any non-fatal failure (no file present, file unreadable as media, missing
// duration on either side) returns reuse=false with a nil error so the caller
// proceeds with a normal transcode that will overwrite the destination via the
// usual atomic rename. Context cancellation/deadline errors from probing are
// propagated so a cancelled activity fails instead of silently bypassing the
// reuse check and starting a fresh transcode.
func reuseExistingOutput(ctx context.Context, finalPath string, srcDurationSeconds float64) (codec string, size int64, reuse bool, err error) {
	if srcDurationSeconds <= 0 {
		return "", 0, false, nil
	}

	info, statErr := os.Stat(finalPath)
	if statErr != nil || info.IsDir() {
		return "", 0, false, nil
	}

	probeInfo, probeErr := ffprobe.Probe(ctx, finalPath)
	if probeErr != nil {
		if errors.Is(probeErr, context.Canceled) || errors.Is(probeErr, context.DeadlineExceeded) {
			return "", 0, false, probeErr
		}

		return "", 0, false, nil
	}

	existingDuration := probeInfo.Duration.Seconds()
	if existingDuration <= 0 {
		return "", 0, false, nil
	}

	if math.Abs(existingDuration-srcDurationSeconds)/srcDurationSeconds > 0.01 {
		return "", 0, false, nil
	}

	for _, stream := range probeInfo.Streams {
		if stream.CodecType == ffprobe.CodecTypeVideo {
			codec = stream.CodecName
			break
		}
	}

	return codec, info.Size(), true, nil
}

// artworkFetchTimeout bounds the optional cover-art lookup. A timeout is treated
// like any other artwork failure and the transcode proceeds without cover art.
const artworkFetchTimeout = 15 * time.Second

// RunTranscode transcodes req.FilePath into req.OutputDir, writing to a temp file named
// "._<stem>.mkv.tmp" and atomically renaming it to "<stem>.mkv" on success.
// The output always carries a .mkv extension to match the forced MKV container.
// Writing directly to the output directory avoids a cross-filesystem copy and
// guarantees the rename is atomic on Linux (same directory).
func RunTranscode(ctx context.Context, req TranscodeRequest) (TranscodeOutput, error) {
	var (
		filePath            = req.FilePath
		probe               = req.Probe
		cropParams          = req.CropParams
		outputDir           = req.OutputDir
		watcherRoot         = req.WatcherRoot
		hardwareDevicePath  = req.HardwareDevicePath
		h265CRF             = req.H265CRF
		progressLogInterval = req.ProgressLogInterval
		heartbeat           = req.Heartbeat
		library             = req.Library
	)

	transcodeStart := time.Now()

	// Start heartbeating before any filesystem or library call: stat, mkdir, the
	// reuse probe and the artwork fetch can all block on slow storage, and the
	// activity must keep signalling liveness through them.
	var progressCh chan ffmpeg.Progress

	var transcodeSucceeded bool

	if progressLogInterval > 0 {
		progressCh = make(chan ffmpeg.Progress, 64)

		done := make(chan struct{})
		defer close(done)

		go func() {
			ticker := time.NewTicker(progressLogInterval)
			defer ticker.Stop()

			var latest ffmpeg.Progress

			// Signal liveness immediately; the calls that follow can block far
			// longer than one ticker interval.
			if heartbeat != nil {
				heartbeat(latest)
			}

			hasUpdate := false
			lastLogFrames := int64(0)

			var lastLogTime time.Time

			logProgress := func() {
				now := time.Now()

				var fps float64

				if !lastLogTime.IsZero() {
					interval := now.Sub(lastLogTime)

					if interval > 0 {
						fps = float64(latest.FramesProcessed-lastLogFrames) / interval.Seconds()
					}
				}

				lastLogFrames = latest.FramesProcessed
				lastLogTime = now

				slog.InfoContext(ctx, "transcode progress",
					slog.Float64("percent_complete", latest.PercentComplete),
					slog.Duration("elapsed", time.Since(transcodeStart)),
					slog.Int64("frames_processed", latest.FramesProcessed),
					slog.Float64("fps", fps),
				)
			}

			for {
				select {
				case p := <-progressCh:
					if !hasUpdate {
						lastLogTime = time.Now()
					}

					latest = p
					hasUpdate = true

					if heartbeat != nil {
						heartbeat(p)
					}
				case <-ticker.C:
					if hasUpdate {
						logProgress()
					}

					// Heartbeat on every ticker tick even when no progress
					// packet has arrived. The copy/remux path
					// (SelectVideoCodec → CodecCopy) does not produce
					// progress at all, so without this a healthy long-running
					// copy would silently exceed HeartbeatTimeout. latest is
					// either the most recent progress or the zero value
					// before any tick has arrived; either is a valid
					// liveness signal.
					if heartbeat != nil {
						heartbeat(latest)
					}
				case <-done:
					if transcodeSucceeded {
						latest.PercentComplete = 100

						logProgress()

						if heartbeat != nil {
							heartbeat(latest)
						}
					}

					return
				}
			}
		}()
	}

	slog.DebugContext(ctx, "transcode: stat source file", slog.String("path", filePath))

	srcInfo, err := os.Stat(filePath)
	if err != nil {
		return TranscodeOutput{}, fmt.Errorf("stat source file: %w", err)
	}

	srcSize := srcInfo.Size()

	videoCodec := SelectVideoCodec(probe.VideoCodec, probe.Format)

	// Crop requires re-encoding: promote CodecCopy to CodecH265 so the crop
	// filter can be applied.
	if cropParams != nil && videoCodec == ffmpeg.CodecCopy {
		videoCodec = ffmpeg.CodecH265
	}

	slog.DebugContext(ctx, "video codec selected",
		slog.String("video_codec", codecName(videoCodec)),
		slog.Bool("hardware_device_configured", hardwareDevicePath != ""),
	)

	// Commentary streams are dropped before anything else so that only
	// main-programme audio counts towards the downmix decision.
	audioSel := selectAudio(probe.AudioStreams)
	subtitleExclude := subtitleExcludeIndices(probe.SubtitleStreams)
	excludeIndices := append(append([]int{}, audioSel.Exclude...), subtitleExclude...)
	retainedAudio := audioSel.Retained

	if audioSel.KeptOnlyCommentary {
		slog.WarnContext(ctx, "every audio stream is a commentary track; keeping them to avoid producing a file with no audio",
			slog.Int("audio_streams", len(probe.AudioStreams)),
		)
	}

	if removed := audioSel.CommentaryRemoved + len(commentarySubtitleIndices(probe.SubtitleStreams)); removed > 0 {
		slog.InfoContext(ctx, "removing commentary streams",
			slog.Int("audio_removed", audioSel.CommentaryRemoved),
			slog.Int("subtitle_removed", len(commentarySubtitleIndices(probe.SubtitleStreams))),
		)
	}

	// Default-stream selection ignores commentary, unless that is all there is.
	audioBaseStreams := make([]StreamInfo, 0, len(probe.AudioStreams))

	for _, s := range probe.AudioStreams {
		if audioSel.KeptOnlyCommentary || !s.IsCommentaryTrack() {
			audioBaseStreams = append(audioBaseStreams, s.StreamInfo)
		}
	}

	// Compute the effective output directory. When watcherRoot is set, mirror the
	// relative subdirectory of filePath under outputDir so that downloads placed in
	// subdirectories (e.g. /downloads/my-show/ep.mkv) produce output under the
	// equivalent subdirectory (e.g. /processed-output/my-show/ep.mkv).
	effectiveOutputDir := outputDir

	if watcherRoot != "" {
		absWatcherRoot, absErr := filepath.Abs(watcherRoot)
		if absErr != nil {
			return TranscodeOutput{}, fmt.Errorf("compute absolute watcher root: %w", absErr)
		}

		absFileDir, absErr := filepath.Abs(filepath.Dir(filePath))
		if absErr != nil {
			return TranscodeOutput{}, fmt.Errorf("compute absolute file directory: %w", absErr)
		}

		relDir, relErr := filepath.Rel(absWatcherRoot, absFileDir)
		if relErr != nil {
			return TranscodeOutput{}, fmt.Errorf("compute relative output subdir: %w", relErr)
		}

		// Prevent directory traversal: reject any relDir that is absolute or escapes
		// watcherRoot via ".." components (e.g. filePath outside watcherRoot).
		if filepath.IsAbs(relDir) || relDir == ".." || strings.HasPrefix(relDir, ".."+string(os.PathSeparator)) {
			return TranscodeOutput{}, fmt.Errorf(
				"refusing to derive output subdir outside watcher root (filePath=%q, watcherRoot=%q, outputDir=%q, relDir=%q)",
				filePath, watcherRoot, outputDir, relDir,
			)
		}

		absOutputDir, absErr := filepath.Abs(outputDir)
		if absErr != nil {
			return TranscodeOutput{}, fmt.Errorf("compute absolute outputDir: %w", absErr)
		}

		candidateDir := filepath.Clean(filepath.Join(absOutputDir, relDir))

		// Double-check: ensure the resulting directory is still within outputDir.
		relToRoot, relErr := filepath.Rel(absOutputDir, candidateDir)
		if relErr != nil {
			return TranscodeOutput{}, fmt.Errorf("verify effective output subdir: %w", relErr)
		}

		if relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(os.PathSeparator)) || filepath.IsAbs(relToRoot) {
			return TranscodeOutput{}, fmt.Errorf("refusing to write outside outputDir: %q", candidateDir)
		}

		effectiveOutputDir = candidateDir
	}

	slog.DebugContext(ctx, "transcode: create output dir", slog.String("path", effectiveOutputDir))

	if mkErr := os.MkdirAll(effectiveOutputDir, 0o755); mkErr != nil {
		return TranscodeOutput{}, fmt.Errorf("create output dir: %w", mkErr)
	}

	inputBase := filepath.Base(filePath)
	mkvBase := strings.TrimSuffix(inputBase, filepath.Ext(inputBase)) + ".mkv"
	tempPath := filepath.Join(effectiveOutputDir, "._"+mkvBase+".tmp")
	finalPath := filepath.Join(effectiveOutputDir, mkvBase)

	// Skip transcoding if finalPath already holds a media file whose duration
	// is within 1% of the source — assume it is the result of a previous
	// successful run for this input and reuse it.
	slog.DebugContext(ctx, "transcode: check for reusable existing output", slog.String("path", finalPath))

	codec, dstSize, reuse, reuseErr := reuseExistingOutput(ctx, finalPath, probe.DurationSeconds)
	if reuseErr != nil {
		return TranscodeOutput{}, fmt.Errorf("probe existing output: %w", reuseErr)
	}

	if reuse {
		slog.InfoContext(ctx, "reusing existing transcoded output",
			slog.String("path", finalPath),
			slog.Float64("source_duration_seconds", probe.DurationSeconds),
		)

		return TranscodeOutput{
			DestCodec:                codec,
			DestContainer:            "mkv",
			DestFilePath:             finalPath,
			SourceFileSizeBytes:      srcSize,
			DestFileSizeBytes:        dstSize,
			TranscodeDurationSeconds: 0,
		}, nil
	}

	// Check stream timing against the source before transcoding: misaligned
	// streams are dropped or re-timed, and the source extents are kept for
	// verifying the output (see streamsync.go).
	syncPlan, err := planStreamSync(ctx, filePath, probe.DurationSeconds, req.SyncCheck, retainedAudio, retainedSubtitleStreams(probe.SubtitleStreams, subtitleExclude))
	if err != nil {
		return TranscodeOutput{}, err
	}

	excludeIndices = append(excludeIndices, syncPlan.dropIndices()...)
	subtitleExclude = append(subtitleExclude, syncPlan.dropIndices()...)
	retainedAudio = syncPlan.keepAudio(retainedAudio)

	// Build per-stream title map for retained audio streams. Language is only
	// included when streams span multiple distinct languages; it adds no useful
	// information when every track shares the same language (or all are "und").
	needsLang := disambiguateLang(retainedAudio)
	audioTitles := make(map[int]string, len(retainedAudio))

	for _, s := range retainedAudio {
		var langName string
		if needsLang {
			langName = audioLangName(s.Language)
		}

		if s.ReportedChannelCount == 0 {
			if langName != "" {
				audioTitles[s.Index] = langName
			}

			continue
		}

		label := channelConfigLabel(s.ReportedChannelCount, s.HasLFE)
		audioTitles[s.Index] = buildAudioStreamTitle(s.Title, langName, label)
	}

	// Build per-stream title map for retained subtitle streams.
	subtitleExcludeSet := make(map[int]bool, len(subtitleExclude))

	for _, idx := range subtitleExclude {
		subtitleExcludeSet[idx] = true
	}

	subtitleTitles := make(map[int]string, len(probe.SubtitleStreams))
	for _, s := range probe.SubtitleStreams {
		if subtitleExcludeSet[s.Index] {
			continue
		}

		title := buildSubtitleStreamTitle(s.Title, iso639Name(s.Language))
		if title != "" {
			subtitleTitles[s.Index] = title
		}
	}

	// Resolve the language name for the downmix source stream so the downmix
	// title can be prefixed with the human-readable language name.
	downmixSrcIdx := downmixSourceIndex(retainedAudio)

	var downmixLangName string

	if downmixSrcIdx != nil {
		for _, s := range retainedAudio {
			if s.Index == *downmixSrcIdx {
				if needsLang {
					downmixLangName = audioLangName(s.Language)
				}

				break
			}
		}
	}

	var (
		artworkSkipped bool
		artBytes       []byte
		artMime        string
	)

	if library != nil {
		var artErr error

		slog.DebugContext(ctx, "transcode: fetch artwork", slog.Duration("timeout", artworkFetchTimeout))

		artCtx, cancelArt := context.WithTimeout(ctx, artworkFetchTimeout)
		artBytes, artMime, artErr = library.GetPosterImage(artCtx, filePath)

		cancelArt()

		if artErr != nil || len(artBytes) == 0 {
			if artErr != nil {
				slog.WarnContext(ctx, "artwork fetch failed, proceeding without cover art", "error", artErr)
			} else {
				slog.WarnContext(ctx, "no poster image available, proceeding without cover art")
			}

			artworkSkipped = true
		}
	}

	transcoder := ffmpeg.NewTranscode(filePath, tempPath).
		ToVideoCodec(videoCodec).
		ToContainer(ffmpeg.ContainerMKV).
		HardwareAccel(ffmpeg.HWAccelAuto).
		ExcludeStreams(excludeIndices...).
		WithDefaultAudioStream(firstEnglishIndex(syncPlan.keepStreams(audioBaseStreams))).
		WithDefaultSubtitleStream(syncPlan.defaultSubtitle(firstEnglishIndex(nonCommentary(probe.SubtitleStreams)), probe.SubtitleStreams)).
		WithStreamTimestampTransforms(syncPlan.transforms).
		WithDownmix(downmixSrcIdx).
		WithAudioStreamTitles(audioTitles).
		WithSubtitleStreamTitles(subtitleTitles).
		WithDownmixTitle(downmixLangName).
		WithAutoDownmixTitle().
		WithHardwareDevice(hardwareDevicePath).
		WithH265CRF(h265CRF).
		WithCoverArt(artBytes, artMime).
		WithCrop(cropParams).
		WithProgressChan(progressCh).
		Build()

	if err := transcoder.Run(ctx); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return TranscodeOutput{}, errors.Join(
				fmt.Errorf("transcode: %w", err),
				fmt.Errorf("cleanup temp file: %w", removeErr),
			)
		}

		return TranscodeOutput{}, fmt.Errorf("transcode: %w", err)
	}

	// Refuse to publish an output whose streams do not match the source.
	if err := verifyTranscodedOutput(ctx, syncPlan, tempPath, transcoder.OutputStreamSources()); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return TranscodeOutput{}, errors.Join(err, fmt.Errorf("cleanup temp file: %w", removeErr))
		}

		return TranscodeOutput{}, err
	}

	if err := os.Rename(tempPath, finalPath); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return TranscodeOutput{}, errors.Join(
				fmt.Errorf("move output file: %w", err),
				fmt.Errorf("cleanup temp file: %w", removeErr),
			)
		}

		return TranscodeOutput{}, fmt.Errorf("move output file: %w", err)
	}

	dstInfo, err := os.Stat(finalPath)
	if err != nil {
		return TranscodeOutput{}, fmt.Errorf("stat output file: %w", err)
	}

	transcodeSucceeded = true

	return TranscodeOutput{
		DestCodec:                codecName(videoCodec),
		DestContainer:            "mkv",
		DestFilePath:             finalPath,
		SourceFileSizeBytes:      srcSize,
		DestFileSizeBytes:        dstInfo.Size(),
		TranscodeDurationSeconds: time.Since(transcodeStart).Seconds(),
		ArtworkFetchSkipped:      artworkSkipped,
		CropApplied:              cropParams != nil,
		HardwareAccelerated:      transcoder.HardwareAccelerated(),
		CorruptPacketsSkipped:    totalCorruptPackets(transcoder.CorruptPacketsSkipped()),
		Sync:                     &syncPlan.report,
	}, nil
}

// totalCorruptPackets sums the per-stream skipped corrupt packet counts.
func totalCorruptPackets(perStream map[int]int64) int64 {
	var total int64
	for _, count := range perStream {
		total += count
	}

	return total
}
