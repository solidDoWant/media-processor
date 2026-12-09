// Package avsync measures timing alignment between the streams of a media
// file: subtitle cues against detected speech, and audio streams carrying the
// same programme against each other. It also records each stream's timestamp
// extent so a transcode's output can be checked against its source.
//
// The analysis is built to be cheap enough to run on every file: one
// sequential demux pass over the source, decoding only the audio it needs
// (the main audio stream in full and, optionally, a few short windows of
// other audio streams) to 16 kHz mono. Video is never decoded.
//
// All times are in seconds on the same zero-based timeline the transcoder
// writes (see pkg/ffmpeg's timestamp rebase), so offsets found here can be
// applied to the output directly.
package avsync
