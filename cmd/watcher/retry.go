package main

import (
	"context"
	"fmt"
	"time"

	"go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"

	"github.com/solidDoWant/media-processor/internal/watcherconfig"
)

// Memo keys the watcher attaches to every dispatch so the next scan can tell how many
// consecutive runs have failed for the same version of the source file.
//
//   - DispatchAttempt: 1-based count of consecutive dispatches for the current source
//     file state. Resets to 1 when the file changes or the previous run completed.
//   - SourceSize: size of the source file in bytes when it was dispatched.
//   - SourceModTime: modification time of the source file when it was dispatched, as an
//     RFC 3339 timestamp with nanoseconds in UTC (time.RFC3339Nano).
const (
	memoKeyDispatchAttempt = "DispatchAttempt"
	memoKeySourceSize      = "SourceSize"
	memoKeySourceModTime   = "SourceModTime"
)

// sourceFileState identifies one on-disk version of a source file. A change to either
// field means the file was replaced or rewritten, so earlier failures no longer apply.
type sourceFileState struct {
	Size    int64
	ModTime time.Time
}

// equal reports whether two states describe the same version of a file.
func (s sourceFileState) equal(other sourceFileState) bool {
	return s.Size == other.Size && s.ModTime.Equal(other.ModTime)
}

// skipReason explains why the watcher did not dispatch a file. The backoff and
// quarantined values are used as the reason label of watcher_dispatches_skipped_total.
type skipReason string

const (
	skipReasonNone        skipReason = ""
	skipReasonRunning     skipReason = "running"
	skipReasonBackoff     skipReason = "backoff"
	skipReasonQuarantined skipReason = "quarantined"
)

// dispatchSkippedError is returned by dispatch when the previous run of the file's
// workflow failed and the file is either waiting out its backoff or quarantined.
type dispatchSkippedError struct {
	reason skipReason
}

func (e *dispatchSkippedError) Error() string {
	return "dispatch skipped: " + string(e.reason)
}

// priorRun is the subset of the latest run of a workflow ID that the dispatch decision
// needs.
type priorRun struct {
	runID     string
	status    enums.WorkflowExecutionStatus
	closeTime time.Time
	// attempt is the DispatchAttempt memo value of the run, or 0 when the memo lacks it.
	attempt int
	// source is the source file state recorded in the run's memo, or nil when the memo
	// lacks it (runs dispatched by watchers that predate failure tracking).
	source *sourceFileState
	// nonRetryable is true when the run failed with a non-retryable application error.
	nonRetryable bool
}

// sourceChanged reports whether the source file differs from the version the prior run
// processed. A prior run without a recorded source state is never treated as changed,
// so runs from older watchers still go through backoff instead of an immediate redispatch.
func (p *priorRun) sourceChanged(source sourceFileState) bool {
	return p.source != nil && !p.source.equal(source)
}

// failedStatus reports whether status is a closed status that counts as a failed run.
func failedStatus(status enums.WorkflowExecutionStatus) bool {
	switch status {
	case enums.WORKFLOW_EXECUTION_STATUS_FAILED,
		enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT,
		enums.WORKFLOW_EXECUTION_STATUS_TERMINATED,
		enums.WORKFLOW_EXECUTION_STATUS_CANCELED:
		return true
	default:
		return false
	}
}

// decideDispatch decides whether to dispatch a file given the latest run of its workflow
// ID (nil when none exists). When dispatching it returns the DispatchAttempt value for the
// new run; when skipping it returns attempt 0 and the reason.
//
//   - No prior run, or a prior run that completed (or closed in any non-failure way):
//     dispatch as attempt 1.
//   - Prior run still running or paused: skip (running).
//
// When the prior run failed, timed out, was terminated or was cancelled, the first
// matching rule applies:
//
//   - The source file changed since that run: dispatch as attempt 1.
//   - The run failed with a non-retryable error: skip (quarantined).
//   - The run was attempt MaxAttempts or later: skip (quarantined).
//   - Less than Backoff(attempt) has passed since the run closed: skip (backoff).
//   - Otherwise: dispatch as attempt+1.
//
// A failed prior run whose memo has no attempt or source state (dispatched by an older
// watcher) is treated as attempt 1 for an unchanged file, so it waits out the first
// backoff and is then dispatched as attempt 2.
func decideDispatch(prior *priorRun, source sourceFileState, now time.Time, policy watcherconfig.FailureRetry) (bool, int, skipReason) {
	if prior == nil {
		return true, 1, skipReasonNone
	}

	switch {
	case prior.status == enums.WORKFLOW_EXECUTION_STATUS_RUNNING,
		prior.status == enums.WORKFLOW_EXECUTION_STATUS_PAUSED:
		return false, 0, skipReasonRunning
	case !failedStatus(prior.status):
		return true, 1, skipReasonNone
	case prior.sourceChanged(source):
		return true, 1, skipReasonNone
	}

	priorAttempt := max(prior.attempt, 1)

	switch {
	case prior.nonRetryable, priorAttempt >= policy.MaxAttempts:
		return false, 0, skipReasonQuarantined
	case now.Before(prior.closeTime.Add(policy.Backoff(priorAttempt))):
		return false, 0, skipReasonBackoff
	default:
		return true, priorAttempt + 1, skipReasonNone
	}
}

// buildRetryMemo returns the memo fields that record the dispatch attempt and the source
// file state the run is processing.
func buildRetryMemo(source sourceFileState, attempt int) map[string]any {
	return map[string]any{
		memoKeyDispatchAttempt: attempt,
		memoKeySourceSize:      source.Size,
		memoKeySourceModTime:   source.ModTime.UTC().Format(time.RFC3339Nano),
	}
}

// priorRunFromDescribe extracts a priorRun from a DescribeWorkflowExecution response.
// Memo fields that are missing or cannot be decoded are left unset, which
// decideDispatch treats like a run from an older watcher.
func priorRunFromDescribe(resp *workflowservice.DescribeWorkflowExecutionResponse) *priorRun {
	info := resp.GetWorkflowExecutionInfo()

	run := &priorRun{
		runID:  info.GetExecution().GetRunId(),
		status: info.GetStatus(),
	}

	if closeTime := info.GetCloseTime(); closeTime != nil {
		run.closeTime = closeTime.AsTime()
	}

	fields := info.GetMemo().GetFields()
	dataConverter := converter.GetDefaultDataConverter()

	decode := func(key string, value any) bool {
		payload, ok := fields[key]
		if !ok {
			return false
		}

		return dataConverter.FromPayload(payload, value) == nil
	}

	var attempt int
	if decode(memoKeyDispatchAttempt, &attempt) {
		run.attempt = attempt
	}

	var (
		size       int64
		rawModTime string
	)

	if decode(memoKeySourceSize, &size) && decode(memoKeySourceModTime, &rawModTime) {
		if modTime, err := time.Parse(time.RFC3339Nano, rawModTime); err == nil {
			run.source = &sourceFileState{Size: size, ModTime: modTime}
		}
	}

	return run
}

// isNonRetryableFailure reports whether any failure in the cause chain starting at
// failure is an application failure marked non-retryable.
func isNonRetryableFailure(failure *failurepb.Failure) bool {
	for ; failure != nil; failure = failure.GetCause() {
		if failure.GetApplicationFailureInfo().GetNonRetryable() {
			return true
		}
	}

	return false
}

// closedWithNonRetryableFailure reads the close event of a failed run and reports whether
// its failure is non-retryable.
func closedWithNonRetryableFailure(ctx context.Context, c workflowClient, workflowID, runID string) (bool, error) {
	iter := c.GetWorkflowHistory(ctx, workflowID, runID, false, enums.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT)

	for iter.HasNext() {
		event, err := iter.Next()
		if err != nil {
			return false, fmt.Errorf("read close event of workflow %q run %q: %w", workflowID, runID, err)
		}

		if attributes := event.GetWorkflowExecutionFailedEventAttributes(); attributes != nil {
			return isNonRetryableFailure(attributes.GetFailure()), nil
		}
	}

	return false, nil
}

// workflowClient is the subset of client.Client the dispatcher uses. client.Client
// satisfies it; tests substitute a fake.
type workflowClient interface {
	ExecuteWorkflow(ctx context.Context, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error)
	DescribeWorkflow(ctx context.Context, workflowID, runID string) (*client.WorkflowExecutionDescription, error)
	GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enums.HistoryEventFilterType) client.HistoryEventIterator
}
