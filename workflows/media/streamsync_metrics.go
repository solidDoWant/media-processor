package media

import (
	"context"
	"errors"
	"math"
	"strconv"

	"github.com/uber-go/tally/v4"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

// Stream timing check metric names. See docs/metrics.md.
const (
	// metricSyncStreamsChecked counts streams that went through a timing
	// check, tagged with stream_type (audio/subtitle) and outcome.
	metricSyncStreamsChecked = "media_workflow_sync_streams_checked"
	// metricSubtitleSyncCorrection records the absolute offset applied to
	// corrected subtitle streams, tagged with the scale factor applied.
	metricSubtitleSyncCorrection = "media_workflow_subtitle_sync_correction_seconds"
	// metricSyncFlaggedFiles counts files flagged for manual review, tagged
	// with the reason.
	metricSyncFlaggedFiles = "media_workflow_sync_flagged_files"
	// metricOutputDurationMismatch counts transcodes failed because an output
	// stream's duration did not match its source stream's.
	metricOutputDurationMismatch = "media_workflow_output_duration_mismatch"
	// metricSubtitleSyncSpeechUnusable counts files whose subtitle streams
	// were all kept unchanged because speech detection was unusable.
	metricSubtitleSyncSpeechUnusable = "media_workflow_subtitle_sync_speech_unusable_files"
)

// syncCorrectionBuckets: 0.25 s → 64 s, doubling each step (9 buckets),
// covering the default ±60 s search range.
var syncCorrectionBuckets = tally.MustMakeExponentialValueBuckets(0.25, 2, 9)

// emitSyncMetrics reports the stream timing check results of one transcode.
func emitSyncMetrics(ctx context.Context, input MediaInput, report *SyncReport) {
	if report == nil {
		return
	}

	handler := activity.GetMetricsHandler(ctx)

	count := func(streamType, outcome string) {
		tags := baseTags(input)
		tags["stream_type"] = streamType
		tags["outcome"] = outcome
		handler.WithTags(tags).Counter(metricSyncStreamsChecked).Inc(1)
	}

	for _, result := range report.Subtitles {
		count("subtitle", result.Outcome)

		if result.Outcome != SyncOutcomeCorrected {
			continue
		}

		tags := baseTags(input)
		tags["scale"] = strconv.FormatFloat(result.Scale, 'f', 4, 64)
		scopedHistograms(handler, tags).
			Histogram(metricSubtitleSyncCorrection, syncCorrectionBuckets).
			RecordValue(math.Abs(result.Offset))
	}

	for _, result := range report.Audio {
		count("audio", result.Outcome)
	}

	if report.SpeechUnusable {
		handler.WithTags(baseTags(input)).Counter(metricSubtitleSyncSpeechUnusable).Inc(1)
	}

	for _, reason := range report.FlagReasons {
		tags := baseTags(input)
		tags["reason"] = reason
		handler.WithTags(tags).Counter(metricSyncFlaggedFiles).Inc(1)
	}
}

// emitOutputCheckFailure counts a transcode failed by the output-vs-source
// duration check. Other errors are ignored.
func emitOutputCheckFailure(ctx context.Context, input MediaInput, err error) {
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != errTypeOutputDurationMismatch {
		return
	}

	activity.GetMetricsHandler(ctx).WithTags(baseTags(input)).Counter(metricOutputDurationMismatch).Inc(1)
}
