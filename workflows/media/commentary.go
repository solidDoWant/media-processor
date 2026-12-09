package media

import "regexp"

// commentaryTitlePatterns is the single list of case-insensitive patterns that
// identify a commentary stream from its title (e.g. "Commentary", "Director's
// Commentary", "Audio Commentary", "Commentary by ..."). Word boundaries keep
// unrelated words that merely contain the text from matching.
var commentaryTitlePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bcommentar(?:y|ies)\b`),
}

// notCommentaryTitlePatterns lists phrases that mention commentary without
// being a commentary track (e.g. "No Commentary"). A match here vetoes
// commentaryTitlePatterns.
var notCommentaryTitlePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:no|without)\s+commentar(?:y|ies)\b`),
}

// isCommentaryTitle reports whether title looks like a commentary track title.
func isCommentaryTitle(title string) bool {
	for _, re := range notCommentaryTitlePatterns {
		if re.MatchString(title) {
			return false
		}
	}

	for _, re := range commentaryTitlePatterns {
		if re.MatchString(title) {
			return true
		}
	}

	return false
}

// IsCommentaryTrack reports whether the stream is a commentary track, either
// because the container flagged it or because its title says so. The title is
// checked here as well as at probe time so histories recorded before the
// IsCommentary field existed are still handled.
func (s StreamInfo) IsCommentaryTrack() bool {
	return s.IsCommentary || isCommentaryTitle(s.Title)
}

// audioSelection is the result of deciding which audio streams to drop.
type audioSelection struct {
	// Exclude holds the input indices of audio streams to drop (commentary and
	// non-English).
	Exclude []int
	// Retained holds the audio streams kept, in stream order.
	Retained []AudioStreamInfo
	// CommentaryRemoved is the number of commentary audio streams dropped.
	CommentaryRemoved int
	// KeptOnlyCommentary is true when every audio stream was commentary, so
	// none were dropped to avoid producing a file with no audio.
	KeptOnlyCommentary bool
}

// selectAudio drops commentary and non-English audio streams. Commentary is
// removed first so the retained list only contains main-programme tracks. If
// every audio stream is commentary, they are all kept.
func selectAudio(streams []AudioStreamInfo) audioSelection {
	var (
		sel        audioSelection
		candidates []AudioStreamInfo
		commentary []int
	)

	for _, s := range streams {
		if s.IsCommentaryTrack() {
			commentary = append(commentary, s.Index)
		} else {
			candidates = append(candidates, s)
		}
	}

	if len(candidates) == 0 {
		// Never produce a silent file.
		sel.KeptOnlyCommentary = len(streams) > 0
		candidates = streams
		commentary = nil
	}

	sel.CommentaryRemoved = len(commentary)
	sel.Exclude = append(sel.Exclude, commentary...)
	sel.Exclude = append(sel.Exclude, nonEnglishAudioIndices(candidates)...)

	excluded := make(map[int]bool, len(sel.Exclude))
	for _, idx := range sel.Exclude {
		excluded[idx] = true
	}

	sel.Retained = make([]AudioStreamInfo, 0, len(streams))

	for _, s := range streams {
		if !excluded[s.Index] {
			sel.Retained = append(sel.Retained, s)
		}
	}

	return sel
}

// commentarySubtitleIndices returns the input indices of commentary subtitle streams.
func commentarySubtitleIndices(streams []StreamInfo) []int {
	var indices []int

	for _, s := range streams {
		if s.IsCommentaryTrack() {
			indices = append(indices, s.Index)
		}
	}

	return indices
}

// nonCommentary returns the streams that are not commentary tracks.
func nonCommentary(streams []StreamInfo) []StreamInfo {
	kept := make([]StreamInfo, 0, len(streams))

	for _, s := range streams {
		if !s.IsCommentaryTrack() {
			kept = append(kept, s)
		}
	}

	return kept
}

// commentaryRemovedCount returns how many commentary audio and subtitle
// streams the transcode step removes from the probed file.
func commentaryRemovedCount(probe ProbeOutput) int {
	return selectAudio(probe.AudioStreams).CommentaryRemoved + len(commentarySubtitleIndices(probe.SubtitleStreams))
}

// subtitleExcludeIndices returns the input indices of subtitle streams to drop:
// commentary and non-English streams.
func subtitleExcludeIndices(streams []StreamInfo) []int {
	exclude := commentarySubtitleIndices(streams)

	return append(exclude, nonEnglishSubtitleIndices(nonCommentary(streams))...)
}
