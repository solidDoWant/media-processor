package media

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"

	"github.com/solidDoWant/media-processor/pkg/avsync"
	"github.com/solidDoWant/media-processor/pkg/ffmpeg"
)

// Defaults for SyncCheckConfig. See docs/configuration.md for the matching
// environment variables.
const (
	DefaultOutputDurationTolerance      = time.Second
	DefaultOutputDurationToleranceRatio = 0.005
	DefaultSubtitleSyncMaxOffset        = 60 * time.Second
	DefaultSubtitleSyncAlignedTolerance = 500 * time.Millisecond
	DefaultSubtitleSyncMinConfidence    = 8.0
	DefaultSubtitleSyncMinCues          = 50
	DefaultSubtitleSyncMinCoverage      = 0.05
	DefaultAudioSyncTolerance           = 100 * time.Millisecond
)

// Fixed analysis parameters that are not worth exposing as configuration.
const (
	// videoDurationTolerance and videoDurationToleranceRatio bound how far an
	// audio stream's span (or a subtitle stream's end) may sit from the
	// video's before a warning is logged. Warnings only, so they are looser
	// than the output check.
	videoDurationTolerance      = 2.0
	videoDurationToleranceRatio = 0.02
	// minSpeechFraction and maxSpeechFraction bound the share of the main
	// audio classified as speech for the detection to be trusted. On dense
	// dialogue the detector marks most of the audio as speech, the
	// cue/speech correlation goes flat, and correct and wrong subtitles can
	// no longer be told apart.
	minSpeechFraction = 0.02
	maxSpeechFraction = 0.80
	// alignedScoreMargin treats a stream as aligned when its as-authored
	// score is within this fraction of the best score found.
	alignedScoreMargin = 0.02
	// minCorrectionGain is how much better, relative to the as-authored
	// score, the best fit must score before a correction is applied.
	minCorrectionGain = 0.05
	// backgroundMarginSpreads is how many background spreads the as-authored
	// score may sit above the background score and still count as "no better
	// than background" (a stream unrelated to the audio).
	backgroundMarginSpreads = 1.0
	// alignedMinBackgroundSpreads is how many background spreads the
	// as-authored score must clear before a stream can count as aligned. An
	// unrelated subtitle stream can score within alignedScoreMargin of its
	// best fit, or have its best fit near zero offset, when every fit is at
	// background level; real in-sync streams clear the background by 7-16
	// spreads, unrelated ones by well under 1.
	alignedMinBackgroundSpreads = 2.0
	// audioSyncMaxLag is the largest audio-vs-audio offset searched for.
	audioSyncMaxLag = 5.0
	// audioWindowSeconds is the length of each audio comparison window.
	audioWindowSeconds = 60.0
)

// errTypeOutputDurationMismatch tags the non-retryable error raised when an
// output stream's duration does not match its source stream's.
const errTypeOutputDurationMismatch = "OutputStreamDurationMismatch"

// Sync outcomes recorded per stream in SyncReport and on metrics.
const (
	SyncOutcomeAligned      = "aligned"
	SyncOutcomeCorrected    = "corrected"
	SyncOutcomeDropped      = "dropped"
	SyncOutcomeFlagged      = "flagged"
	SyncOutcomeInconclusive = "inconclusive"
	// SyncOutcomeUncertain marks a subtitle stream kept unchanged because no
	// fit was confident enough to correct it, yet its as-authored timing
	// still matches the speech better than an unrelated stream would.
	SyncOutcomeUncertain = "uncertain"
	// SyncOutcomeSkipped marks a subtitle stream kept unchanged without being
	// judged because it is forced or too sparse.
	SyncOutcomeSkipped = "skipped"
)

// Reasons a file is flagged for manual review.
const (
	FlagReasonAudioDesync            = "audio_desync"
	FlagReasonSourceDurationMismatch = "source_duration_mismatch"
)

// SyncCheckConfig holds the stream timing check thresholds. Zero values are
// replaced with the Default* constants.
type SyncCheckConfig struct {
	// DisableAnalysis turns off subtitle alignment and the audio-vs-audio
	// comparison. The structural duration checks always run.
	DisableAnalysis bool
	// OutputDurationTolerance is the absolute bound on how far an output
	// stream's duration may differ from its source stream's.
	OutputDurationTolerance time.Duration
	// OutputDurationToleranceRatio is the same bound relative to the source
	// stream's duration. The larger of the two bounds applies.
	OutputDurationToleranceRatio float64
	// SubtitleMaxOffset is the largest subtitle offset searched for (and so
	// the largest that can be corrected).
	SubtitleMaxOffset time.Duration
	// SubtitleAlignedTolerance is the largest offset still treated as
	// aligned; such streams are left untouched.
	SubtitleAlignedTolerance time.Duration
	// SubtitleMinConfidence is the lowest fit confidence (z-score of the best
	// cue/speech overlap) at which a correction is applied. Streams below it
	// are kept unchanged unless their as-authored timing is no better than
	// background, in which case they are dropped.
	SubtitleMinConfidence float64
	// SubtitleMinCues is the fewest cues a subtitle stream needs to be
	// judged. Sparser streams are kept unchanged.
	SubtitleMinCues int
	// SubtitleMinCoverage is the smallest fraction of the runtime a subtitle
	// stream's cues must cover to be judged. Sparser streams are kept
	// unchanged.
	SubtitleMinCoverage float64
	// AudioOffsetTolerance is the largest offset between two audio streams of
	// the same programme still treated as in sync.
	AudioOffsetTolerance time.Duration
}

func (c SyncCheckConfig) withDefaults() SyncCheckConfig {
	if c.OutputDurationTolerance <= 0 {
		c.OutputDurationTolerance = DefaultOutputDurationTolerance
	}

	if c.OutputDurationToleranceRatio <= 0 {
		c.OutputDurationToleranceRatio = DefaultOutputDurationToleranceRatio
	}

	if c.SubtitleMaxOffset <= 0 {
		c.SubtitleMaxOffset = DefaultSubtitleSyncMaxOffset
	}

	if c.SubtitleAlignedTolerance <= 0 {
		c.SubtitleAlignedTolerance = DefaultSubtitleSyncAlignedTolerance
	}

	if c.SubtitleMinConfidence <= 0 {
		c.SubtitleMinConfidence = DefaultSubtitleSyncMinConfidence
	}

	if c.SubtitleMinCues <= 0 {
		c.SubtitleMinCues = DefaultSubtitleSyncMinCues
	}

	if c.SubtitleMinCoverage <= 0 {
		c.SubtitleMinCoverage = DefaultSubtitleSyncMinCoverage
	}

	if c.AudioOffsetTolerance <= 0 {
		c.AudioOffsetTolerance = DefaultAudioSyncTolerance
	}

	return c
}

// SubtitleSyncResult records the alignment decision for one subtitle stream.
type SubtitleSyncResult struct {
	Index      int     `json:"index"`
	Outcome    string  `json:"outcome"`
	Offset     float64 `json:"offset_seconds,omitempty"`
	Scale      float64 `json:"scale,omitempty"`
	Score      float64 `json:"score,omitempty"`
	Confidence float64 `json:"confidence,omitempty"`
	// AuthoredScore and BackgroundScore are the cue/speech overlap of the
	// stream as authored and of a typical unrelated placement.
	AuthoredScore   float64 `json:"authored_score,omitempty"`
	BackgroundScore float64 `json:"background_score,omitempty"`
	// Reason explains skipped and inconclusive outcomes.
	Reason string `json:"reason,omitempty"`
}

// AudioSyncResult records the audio-vs-audio decision for one audio stream.
type AudioSyncResult struct {
	Index   int    `json:"index"`
	Outcome string `json:"outcome"`
	// MaxOffset is the largest confident offset, in seconds, measured against
	// the main audio stream.
	MaxOffset float64 `json:"max_offset_seconds,omitempty"`
}

// SyncReport summarises the stream timing checks of one transcode.
type SyncReport struct {
	Subtitles   []SubtitleSyncResult `json:"subtitles,omitempty"`
	Audio       []AudioSyncResult    `json:"audio,omitempty"`
	FlagReasons []string             `json:"flag_reasons,omitempty"`
	// SpeechUnusable is true when subtitle streams were kept unchanged because
	// the share of the main audio detected as speech was implausible.
	SpeechUnusable bool `json:"speech_unusable,omitempty"`
}

// streamSyncPlan is the outcome of the pre-transcode analysis: which streams
// to drop, which subtitle streams to re-time, and the source extents the
// output is later verified against.
type streamSyncPlan struct {
	cfg           SyncCheckConfig
	sourceExtents map[int]avsync.Extent
	dropped       map[int]bool
	transforms    map[int]ffmpeg.TimestampTransform
	subtitles     map[int]SubtitleSyncResult
	report        SyncReport
}

// mainAudioStream picks the audio stream used as the speech and timing
// reference: the first English non-commentary stream, else the first
// non-commentary stream, else the first stream. nil when there is none.
func mainAudioStream(streams []AudioStreamInfo) *AudioStreamInfo {
	for i := range streams {
		if streams[i].Language == "eng" && !streams[i].IsCommentaryTrack() {
			return &streams[i]
		}
	}

	for i := range streams {
		if !streams[i].IsCommentaryTrack() {
			return &streams[i]
		}
	}

	if len(streams) > 0 {
		return &streams[0]
	}

	return nil
}

// audioWindows returns the timeline windows used for audio-vs-audio
// comparison: three windows spread through the file, or the whole file when
// it is short.
func audioWindows(durationSeconds float64) []avsync.Window {
	if durationSeconds <= 0 {
		return nil
	}

	if durationSeconds <= 3*audioWindowSeconds {
		return []avsync.Window{{Start: 0, End: durationSeconds}}
	}

	windows := make([]avsync.Window, 0, 3)

	for _, fraction := range []float64{0.2, 0.5, 0.8} {
		centre := fraction * durationSeconds
		windows = append(windows, avsync.Window{
			Start: max(0, centre-audioWindowSeconds/2),
			End:   min(durationSeconds, centre+audioWindowSeconds/2),
		})
	}

	return windows
}

// planStreamSync scans the source once and decides, per retained stream,
// what the transcode should do about its timing. retainedAudio and
// retainedSubtitles are the streams that survived language filtering.
func planStreamSync(ctx context.Context, filePath string, durationSeconds float64, cfg SyncCheckConfig, retainedAudio []AudioStreamInfo, retainedSubtitles []StreamInfo) (*streamSyncPlan, error) {
	cfg = cfg.withDefaults()
	plan := &streamSyncPlan{
		cfg:        cfg,
		dropped:    make(map[int]bool),
		transforms: make(map[int]ffmpeg.TimestampTransform),
		subtitles:  make(map[int]SubtitleSyncResult),
	}

	main := mainAudioStream(retainedAudio)

	var group []AudioStreamInfo

	request := avsync.ScanRequest{
		Path:         filePath,
		SpeechStream: -1,
	}

	if !cfg.DisableAnalysis && main != nil {
		request.SpeechStream = main.Index
		request.CollectCues = len(retainedSubtitles) > 0

		for _, stream := range retainedAudio {
			if stream.Index != main.Index && !stream.IsCommentaryTrack() && stream.Language == main.Language {
				group = append(group, stream)
				request.EnvelopeStreams = append(request.EnvelopeStreams, stream.Index)
			}
		}

		if len(group) > 0 {
			request.Windows = audioWindows(durationSeconds)
		}
	}

	scan, err := avsync.Scan(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("scan source stream timing: %w", err)
	}

	plan.sourceExtents = scan.Extents

	suspectAudio := plan.checkSourceDurations(ctx, retainedAudio, retainedSubtitles)

	if cfg.DisableAnalysis || main == nil {
		return plan, nil
	}

	mainDropped := plan.checkAudio(ctx, scan, *main, group, request.Windows, suspectAudio)

	if mainDropped {
		slog.WarnContext(ctx, "stream sync: main audio stream dropped; leaving subtitle streams untouched",
			slog.Int("stream", main.Index))
	}

	runtimeSeconds := durationSeconds
	if video, ok := videoExtent(plan.sourceExtents); ok && video.Span() > 0 {
		runtimeSeconds = video.Span()
	}

	plan.checkSubtitles(ctx, scan, retainedSubtitles, mainDropped, runtimeSeconds)

	return plan, nil
}

// videoExtent returns the extent of the first real video stream.
func videoExtent(extents map[int]avsync.Extent) (avsync.Extent, bool) {
	best, found := -1, false

	for index, extent := range extents {
		if extent.MediaType != avsync.MediaTypeVideo || extent.AttachedPicture || extent.Packets == 0 {
			continue
		}

		if !found || index < best {
			best, found = index, true
		}
	}

	if !found {
		return avsync.Extent{}, false
	}

	return extents[best], true
}

// offVideo reports whether a stream's timing is far from the video's. Audio
// spans are compared in both directions; subtitle streams are sparse, so only
// a stream ending well after the video is suspect.
func offVideo(extent, video avsync.Extent) bool {
	if extent.Packets == 0 {
		return false
	}

	tolerance := max(videoDurationTolerance, videoDurationToleranceRatio*video.Span())

	if extent.MediaType == avsync.MediaTypeSubtitle {
		return extent.End-video.End > tolerance
	}

	return math.Abs(extent.Span()-video.Span()) > tolerance
}

// checkSourceDurations logs a warning for every retained source audio or
// subtitle stream whose duration is far from the video's, flags the file,
// and returns the suspect audio stream indices.
func (p *streamSyncPlan) checkSourceDurations(ctx context.Context, retainedAudio []AudioStreamInfo, retainedSubtitles []StreamInfo) map[int]bool {
	suspect := make(map[int]bool)

	video, ok := videoExtent(p.sourceExtents)
	if !ok {
		return suspect
	}

	indices := make([]int, 0, len(retainedAudio)+len(retainedSubtitles))
	for _, stream := range retainedAudio {
		indices = append(indices, stream.Index)
	}

	for _, stream := range retainedSubtitles {
		indices = append(indices, stream.Index)
	}

	for _, index := range indices {
		extent := p.sourceExtents[index]
		if !offVideo(extent, video) {
			continue
		}

		if extent.MediaType == avsync.MediaTypeAudio {
			suspect[index] = true
		}

		slog.WarnContext(ctx, "stream sync: source stream duration differs from video",
			slog.Int("stream", index),
			slog.String("type", string(extent.MediaType)),
			slog.Float64("stream_start_seconds", extent.Start),
			slog.Float64("stream_end_seconds", extent.End),
			slog.Float64("video_start_seconds", video.Start),
			slog.Float64("video_end_seconds", video.End),
			slog.Float64("span_ratio", safeRatio(extent.Span(), video.Span())),
		)

		p.flag(FlagReasonSourceDurationMismatch)
	}

	return suspect
}

func safeRatio(a, b float64) float64 {
	if b == 0 {
		return 0
	}

	return a / b
}

func (p *streamSyncPlan) flag(reason string) {
	for _, existing := range p.report.FlagReasons {
		if existing == reason {
			return
		}
	}

	p.report.FlagReasons = append(p.report.FlagReasons, reason)
}

// audioMember is one audio stream taking part in the audio-vs-audio check,
// with its per-window offset against the main stream (NaN where the
// comparison was not confident).
type audioMember struct {
	index   int
	offsets []float64
}

func (m audioMember) hasEvidence() bool {
	for _, offset := range m.offsets {
		if !math.IsNaN(offset) {
			return true
		}
	}

	return false
}

func (m audioMember) maxOffset() float64 {
	var largest float64

	for _, offset := range m.offsets {
		if !math.IsNaN(offset) && math.Abs(offset) > math.Abs(largest) {
			largest = offset
		}
	}

	return largest
}

// agrees reports whether two members are in sync in every window where both
// have a confident measurement.
func (m audioMember) agrees(other audioMember, tolerance float64) bool {
	for w := range m.offsets {
		a, b := m.offsets[w], other.offsets[w]
		if math.IsNaN(a) || math.IsNaN(b) {
			continue
		}

		if math.Abs(a-b) > tolerance {
			return false
		}
	}

	return true
}

func agreesWithAll(member audioMember, members []audioMember, tolerance float64) bool {
	for _, other := range members {
		if !member.agrees(other, tolerance) {
			return false
		}
	}

	return true
}

// checkAudio compares the loudness envelopes of the audio streams carrying
// the same programme as main. A stream that disagrees with a majority of the
// others is dropped; when there is no majority, a stream whose source
// duration is suspect is dropped if a non-suspect alternative remains;
// otherwise the file is flagged. Audio is never re-timed. Returns true when
// the main stream itself was dropped.
func (p *streamSyncPlan) checkAudio(ctx context.Context, scan *avsync.ScanResult, main AudioStreamInfo, group []AudioStreamInfo, windows []avsync.Window, suspect map[int]bool) bool {
	if len(group) == 0 {
		return false
	}

	tolerance := p.cfg.AudioOffsetTolerance.Seconds()
	zero := make([]float64, len(windows))
	members := []audioMember{{index: main.Index, offsets: zero}}

	var inconclusive []int

	for _, stream := range group {
		envelope, ok := scan.Envelopes[stream.Index]
		if !ok || scan.Speech == nil {
			inconclusive = append(inconclusive, stream.Index)
			continue
		}

		matches := avsync.CompareEnvelopes(scan.Speech.EnvelopeDB, envelope.EnvelopeDB, windows, audioSyncMaxLag)
		member := audioMember{index: stream.Index, offsets: make([]float64, len(matches))}

		for w, match := range matches {
			member.offsets[w] = math.NaN()
			if match.Confident {
				member.offsets[w] = match.Offset
			}

			slog.DebugContext(ctx, "stream sync: audio envelope comparison",
				slog.Int("stream", stream.Index),
				slog.Int("reference_stream", main.Index),
				slog.Float64("window_start_seconds", match.Window.Start),
				slog.Float64("offset_seconds", match.Offset),
				slog.Float64("correlation", match.Correlation),
			)
		}

		if !member.hasEvidence() {
			inconclusive = append(inconclusive, stream.Index)
			continue
		}

		members = append(members, member)
	}

	for _, index := range inconclusive {
		p.report.Audio = append(p.report.Audio, AudioSyncResult{Index: index, Outcome: SyncOutcomeInconclusive})
		slog.InfoContext(ctx, "stream sync: audio stream comparison inconclusive", slog.Int("stream", index))
	}

	if len(members) < 2 {
		return false
	}

	// Find the member that the most others agree with.
	bestIndex, bestSupport := 0, 0

	for i, member := range members {
		support := 0

		for _, other := range members {
			if member.agrees(other, tolerance) {
				support++
			}
		}

		if support > bestSupport {
			bestIndex, bestSupport = i, support
		}
	}

	bad := make(map[int]bool)

	switch {
	case bestSupport == len(members):
		// Everything agrees.
	case 2*bestSupport > len(members):
		for _, member := range members {
			if !member.agrees(members[bestIndex], tolerance) {
				bad[member.index] = true
			}
		}
	default:
		// No majority: fall back to the structural check to tell the broken
		// stream apart.
		var suspects, healthy int

		for _, member := range members {
			if suspect[member.index] {
				suspects++
			} else {
				healthy++
			}
		}

		if suspects > 0 && healthy > 0 {
			for _, member := range members {
				if suspect[member.index] {
					bad[member.index] = true
				}
			}
		}
	}

	desynced := bestSupport < len(members)
	mainDropped := false

	for _, member := range members {
		result := AudioSyncResult{Index: member.index, Outcome: SyncOutcomeAligned, MaxOffset: member.maxOffset()}

		switch {
		case bad[member.index]:
			result.Outcome = SyncOutcomeDropped
			p.dropped[member.index] = true
			mainDropped = mainDropped || member.index == main.Index
		case len(bad) == 0 && !agreesWithAll(member, members, tolerance):
			result.Outcome = SyncOutcomeFlagged
		}

		p.report.Audio = append(p.report.Audio, result)

		attrs := []any{
			slog.Int("stream", member.index),
			slog.Int("reference_stream", main.Index),
			slog.String("outcome", result.Outcome),
			slog.Float64("max_offset_seconds", result.MaxOffset),
			slog.Any("window_offsets_seconds", member.offsets),
			slog.Float64("tolerance_seconds", tolerance),
		}

		switch result.Outcome {
		case SyncOutcomeAligned:
			slog.InfoContext(ctx, "stream sync: audio stream in sync", attrs...)
		default:
			slog.WarnContext(ctx, "stream sync: audio stream out of sync with the same programme", attrs...)
		}
	}

	if desynced && len(bad) == 0 {
		p.flag(FlagReasonAudioDesync)
	}

	return mainDropped
}

// Reasons recorded on skipped and inconclusive subtitle results.
const (
	subtitleReasonForced         = "forced"
	subtitleReasonTooFewCues     = "too_few_cues"
	subtitleReasonLowCoverage    = "low_coverage"
	subtitleReasonSpeechUnusable = "speech_unusable"
	subtitleReasonMainDropped    = "main_audio_dropped"
	subtitleReasonNoFit          = "no_fit"
)

// isForcedSubtitle reports whether a subtitle stream is a forced-only track,
// by disposition or by title. Forced tracks only cover foreign-language or
// on-screen text, so they are too sparse to judge.
func isForcedSubtitle(stream StreamInfo, extent avsync.Extent) bool {
	return extent.Forced || strings.Contains(strings.ToLower(stream.Title), "forced")
}

// subtitleSkipReason returns why a stream is kept without being judged, or ""
// when it should be judged.
func (p *streamSyncPlan) subtitleSkipReason(stream StreamInfo, cues []avsync.Interval, runtimeSeconds float64) string {
	switch {
	case isForcedSubtitle(stream, p.sourceExtents[stream.Index]):
		return subtitleReasonForced
	case len(cues) < p.cfg.SubtitleMinCues:
		return subtitleReasonTooFewCues
	case runtimeSeconds > 0 && avsync.CueSeconds(cues)/runtimeSeconds < p.cfg.SubtitleMinCoverage:
		return subtitleReasonLowCoverage
	}

	return ""
}

// checkSubtitles fits every retained subtitle stream against the speech
// detected in the main audio stream and records the decision. Anything that
// cannot be judged reliably is kept unchanged.
func (p *streamSyncPlan) checkSubtitles(ctx context.Context, scan *avsync.ScanResult, retainedSubtitles []StreamInfo, mainDropped bool, runtimeSeconds float64) {
	speechFraction := scan.Speech.SpeechFraction()
	speechUsable := !mainDropped && scan.Speech != nil &&
		speechFraction >= minSpeechFraction && speechFraction <= maxSpeechFraction

	if !speechUsable && len(retainedSubtitles) > 0 {
		if !mainDropped {
			p.report.SpeechUnusable = true
		}

		slog.InfoContext(ctx, "stream sync: speech detection unusable; keeping every subtitle stream unchanged",
			slog.Float64("speech_fraction", speechFraction),
			slog.Float64("min_speech_fraction", minSpeechFraction),
			slog.Float64("max_speech_fraction", maxSpeechFraction),
			slog.Bool("main_audio_dropped", mainDropped),
		)
	}

	for _, stream := range retainedSubtitles {
		result := SubtitleSyncResult{Index: stream.Index, Outcome: SyncOutcomeInconclusive}
		cues := scan.Cues[stream.Index]

		switch {
		case mainDropped:
			result.Reason = subtitleReasonMainDropped
		case !speechUsable:
			result.Reason = subtitleReasonSpeechUnusable
		default:
			if reason := p.subtitleSkipReason(stream, cues, runtimeSeconds); reason != "" {
				result.Outcome, result.Reason = SyncOutcomeSkipped, reason
				break
			}

			fit, ok := avsync.FitSubtitle(scan.Speech.Speech, cues, p.cfg.SubtitleMaxOffset.Seconds())
			if !ok {
				result.Reason = subtitleReasonNoFit
				break
			}

			result.Offset, result.Scale = fit.Offset, fit.Scale
			result.Score, result.Confidence = fit.Score, fit.Confidence
			result.AuthoredScore, result.BackgroundScore = fit.AuthoredScore, fit.BackgroundScore
			result.Outcome = p.decideSubtitle(fit)
		}

		attrs := []any{
			slog.Int("stream", stream.Index),
			slog.String("outcome", result.Outcome),
			slog.String("reason", result.Reason),
			slog.Int("cues", len(cues)),
			slog.Float64("cue_coverage", safeRatio(avsync.CueSeconds(cues), runtimeSeconds)),
			slog.Float64("offset_seconds", result.Offset),
			slog.Float64("scale", result.Scale),
			slog.Float64("score", result.Score),
			slog.Float64("authored_score", result.AuthoredScore),
			slog.Float64("background_score", result.BackgroundScore),
			slog.Float64("confidence", result.Confidence),
			slog.Float64("speech_fraction", speechFraction),
			slog.Float64("min_confidence", p.cfg.SubtitleMinConfidence),
			slog.Duration("aligned_tolerance", p.cfg.SubtitleAlignedTolerance),
			slog.Duration("max_offset", p.cfg.SubtitleMaxOffset),
			slog.Int("min_cues", p.cfg.SubtitleMinCues),
			slog.Float64("min_coverage", p.cfg.SubtitleMinCoverage),
		}

		switch result.Outcome {
		case SyncOutcomeCorrected:
			p.transforms[stream.Index] = ffmpeg.TimestampTransform{
				Scale:  result.Scale,
				Offset: time.Duration(result.Offset * float64(time.Second)),
			}

			slog.WarnContext(ctx, "stream sync: correcting misaligned subtitle stream", attrs...)
		case SyncOutcomeDropped:
			p.dropped[stream.Index] = true

			slog.WarnContext(ctx, "stream sync: dropping subtitle stream whose timing is no better than an unrelated stream", attrs...)
		case SyncOutcomeUncertain:
			slog.WarnContext(ctx, "stream sync: keeping subtitle stream unchanged; fit not confident enough to correct", attrs...)
		default:
			slog.InfoContext(ctx, "stream sync: subtitle stream checked", attrs...)
		}

		p.subtitles[stream.Index] = result
		p.report.Subtitles = append(p.report.Subtitles, result)
	}
}

// decideSubtitle maps a fit to an outcome. Keeping the stream unchanged is
// the default; a stream only counts as aligned when its as-authored timing
// is clearly better than background, a correction needs a confident fit that
// clearly beats the stream as authored, and a drop needs the as-authored
// timing to be no better than an unrelated stream's.
func (p *streamSyncPlan) decideSubtitle(fit avsync.SubtitleFit) string {
	if authoredClearsBackground(fit) {
		if fit.Scale == 1 && math.Abs(fit.Offset) <= p.cfg.SubtitleAlignedTolerance.Seconds() {
			return SyncOutcomeAligned
		}

		if fit.AuthoredScore >= fit.Score*(1-alignedScoreMargin) {
			return SyncOutcomeAligned
		}
	}

	if fit.Confidence >= p.cfg.SubtitleMinConfidence && fit.Score >= fit.AuthoredScore*(1+minCorrectionGain) {
		return SyncOutcomeCorrected
	}

	if fit.AuthoredScore <= fit.BackgroundScore+backgroundMarginSpreads*fit.BackgroundSpread {
		return SyncOutcomeDropped
	}

	return SyncOutcomeUncertain
}

// authoredClearsBackground reports whether the as-authored score sits at
// least alignedMinBackgroundSpreads background spreads above the background
// score. With no background spread there is nothing to measure against, so
// the check passes and the other aligned rules decide on their own.
func authoredClearsBackground(fit avsync.SubtitleFit) bool {
	if fit.BackgroundSpread <= 0 {
		return true
	}

	return fit.AuthoredScore >= fit.BackgroundScore+alignedMinBackgroundSpreads*fit.BackgroundSpread
}

// dropIndices returns every stream index the plan removes.
func (p *streamSyncPlan) dropIndices() []int {
	indices := make([]int, 0, len(p.dropped))
	for index := range p.dropped {
		indices = append(indices, index)
	}

	return indices
}

// keepAudio filters out dropped audio streams.
func (p *streamSyncPlan) keepAudio(streams []AudioStreamInfo) []AudioStreamInfo {
	kept := make([]AudioStreamInfo, 0, len(streams))

	for _, stream := range streams {
		if !p.dropped[stream.Index] {
			kept = append(kept, stream)
		}
	}

	return kept
}

// keepStreams filters out dropped streams.
func (p *streamSyncPlan) keepStreams(streams []StreamInfo) []StreamInfo {
	kept := make([]StreamInfo, 0, len(streams))

	for _, stream := range streams {
		if !p.dropped[stream.Index] {
			kept = append(kept, stream)
		}
	}

	return kept
}

// defaultSubtitle returns the subtitle stream to mark as default. When the
// original choice was dropped, an English stream that was found aligned (or,
// failing that, corrected) takes its place; nil when none qualifies.
func (p *streamSyncPlan) defaultSubtitle(original *int, subtitles []StreamInfo) *int {
	if original == nil || !p.dropped[*original] {
		return original
	}

	for _, outcome := range []string{SyncOutcomeAligned, SyncOutcomeCorrected} {
		for _, stream := range subtitles {
			if stream.Language != "eng" || p.dropped[stream.Index] {
				continue
			}

			if result, ok := p.subtitles[stream.Index]; ok && result.Outcome == outcome {
				index := stream.Index
				return &index
			}
		}
	}

	return nil
}

// retainedSubtitleStreams returns the subtitle streams whose index is not in
// exclude.
func retainedSubtitleStreams(streams []StreamInfo, exclude []int) []StreamInfo {
	excluded := make(map[int]bool, len(exclude))
	for _, index := range exclude {
		excluded[index] = true
	}

	var retained []StreamInfo

	for _, stream := range streams {
		if !excluded[stream.Index] {
			retained = append(retained, stream)
		}
	}

	return retained
}

// beforeOutputVerification is a test seam: when non-nil it is called with
// the transcoded temp file before the output check runs, so tests can
// substitute a deliberately broken output.
var beforeOutputVerification func(tempPath string) error

// verifyTranscodedOutput runs the output-vs-source check on the transcoded
// temp file.
func verifyTranscodedOutput(ctx context.Context, plan *streamSyncPlan, tempPath string, sources []ffmpeg.OutputStreamSource) error {
	if beforeOutputVerification != nil {
		if err := beforeOutputVerification(tempPath); err != nil {
			return err
		}
	}

	return plan.verifyOutput(ctx, tempPath, sources)
}

// streamDurationMismatch describes one output stream that failed the
// output-vs-source check.
type streamDurationMismatch struct {
	outputIndex int
	inputIndex  int
	expected    float64
	actual      float64
}

// verifyOutput scans the transcoded file and compares every output stream
// with the source stream it came from. Audio and video spans must match; a
// subtitle stream's end must match its source's end after any re-timing.
// A mismatch beyond the configured tolerance is a media-processor bug, so a
// non-retryable error is returned and the output must not be published.
// Output audio/subtitle streams far from the output video are logged.
func (p *streamSyncPlan) verifyOutput(ctx context.Context, outputPath string, sources []ffmpeg.OutputStreamSource) error {
	scan, err := avsync.Scan(ctx, avsync.ScanRequest{
		Path:         outputPath,
		SpeechStream: -1,
	})
	if err != nil {
		return fmt.Errorf("scan output stream timing: %w", err)
	}

	var mismatches []streamDurationMismatch

	for _, source := range sources {
		sourceExtent, ok := p.sourceExtents[source.InputIndex]
		if !ok || sourceExtent.Packets == 0 {
			continue
		}

		outputExtent := scan.Extents[source.OutputIndex]

		var expected, actual float64

		if sourceExtent.MediaType == avsync.MediaTypeSubtitle && !source.Downmix {
			transform := p.transforms[source.InputIndex]

			scale := transform.Scale
			if scale == 0 {
				scale = 1
			}

			expected = sourceExtent.End*scale + transform.Offset.Seconds()
			actual = outputExtent.End
		} else {
			expected = sourceExtent.Span()
			actual = outputExtent.Span()
		}

		tolerance := max(p.cfg.OutputDurationTolerance.Seconds(), p.cfg.OutputDurationToleranceRatio*math.Abs(expected))
		if math.Abs(actual-expected) <= tolerance {
			continue
		}

		mismatches = append(mismatches, streamDurationMismatch{
			outputIndex: source.OutputIndex,
			inputIndex:  source.InputIndex,
			expected:    expected,
			actual:      actual,
		})
	}

	if len(mismatches) > 0 {
		details := make([]string, 0, len(mismatches))

		for _, mismatch := range mismatches {
			slog.ErrorContext(ctx, "stream sync: output stream duration differs from its source",
				slog.Int("output_stream", mismatch.outputIndex),
				slog.Int("source_stream", mismatch.inputIndex),
				slog.Float64("expected_seconds", mismatch.expected),
				slog.Float64("actual_seconds", mismatch.actual),
				slog.Float64("ratio", safeRatio(mismatch.actual, mismatch.expected)),
			)

			details = append(details, fmt.Sprintf("output stream %d (source stream %d): expected %.3fs, got %.3fs",
				mismatch.outputIndex, mismatch.inputIndex, mismatch.expected, mismatch.actual))
		}

		return temporal.NewNonRetryableApplicationError(
			"output stream duration does not match source: "+strings.Join(details, "; "),
			errTypeOutputDurationMismatch,
			nil,
		)
	}

	if video, ok := videoExtent(scan.Extents); ok {
		for _, source := range sources {
			extent := scan.Extents[source.OutputIndex]
			if extent.MediaType == avsync.MediaTypeVideo || !offVideo(extent, video) {
				continue
			}

			slog.WarnContext(ctx, "stream sync: output stream duration differs from video",
				slog.Int("output_stream", source.OutputIndex),
				slog.String("type", string(extent.MediaType)),
				slog.Float64("stream_end_seconds", extent.End),
				slog.Float64("video_end_seconds", video.End),
				slog.Float64("span_ratio", safeRatio(extent.Span(), video.Span())),
			)
		}
	}

	return nil
}
