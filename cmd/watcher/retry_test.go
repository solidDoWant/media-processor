package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/solidDoWant/media-processor/internal/watcherconfig"
	"github.com/solidDoWant/media-processor/pkg/medialib"
	mediatypes "github.com/solidDoWant/media-processor/workflows/media/types"
)

// defaultFailureRetry returns the failureRetry policy a config without a failureRetry
// block loads with.
func defaultFailureRetry() watcherconfig.FailureRetry {
	var policy watcherconfig.FailureRetry
	policy.SetDefaults()

	return policy
}

// testPolicy is a small retry policy that keeps the backoff arithmetic in tests readable:
// 1m, 2m, 4m, 5m (capped), with quarantine after 4 failed runs.
var testPolicy = watcherconfig.FailureRetry{
	MaxAttempts:    4,
	InitialBackoff: watcherconfig.Interval(time.Minute),
	MaxBackoff:     watcherconfig.Interval(5 * time.Minute),
}

func TestDecideDispatch(t *testing.T) {
	t.Parallel()

	closeTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	source := sourceFileState{Size: 1000, ModTime: time.Date(2026, 1, 1, 0, 0, 0, 123, time.UTC)}
	sameSource := &sourceFileState{Size: source.Size, ModTime: source.ModTime.In(time.FixedZone("elsewhere", 3600))}

	failed := func(attempt int) *priorRun {
		return &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime, attempt: attempt, source: sameSource}
	}

	tests := []struct {
		name             string
		prior            *priorRun
		now              time.Time
		expectedDispatch bool
		expectedAttempt  int
		expectedReason   skipReason
	}{
		{
			name:             "no prior run dispatches the first attempt",
			now:              closeTime,
			expectedDispatch: true,
			expectedAttempt:  1,
		},
		{
			name:           "running prior run is skipped",
			prior:          &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING, attempt: 2, source: sameSource},
			now:            closeTime,
			expectedReason: skipReasonRunning,
		},
		{
			name:           "paused prior run is skipped",
			prior:          &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_PAUSED},
			now:            closeTime,
			expectedReason: skipReasonRunning,
		},
		{
			name:             "completed prior run dispatches the first attempt",
			prior:            &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, closeTime: closeTime, attempt: 3, source: sameSource},
			now:              closeTime,
			expectedDispatch: true,
			expectedAttempt:  1,
		},
		{
			name:           "failed run within the first backoff is skipped",
			prior:          failed(1),
			now:            closeTime.Add(time.Minute - time.Nanosecond),
			expectedReason: skipReasonBackoff,
		},
		{
			name:             "failed run is re-dispatched exactly when its backoff ends",
			prior:            failed(1),
			now:              closeTime.Add(time.Minute),
			expectedDispatch: true,
			expectedAttempt:  2,
		},
		{
			name:           "backoff doubles with each consecutive failed run",
			prior:          failed(3),
			now:            closeTime.Add(4*time.Minute - time.Nanosecond),
			expectedReason: skipReasonBackoff,
		},
		{
			name:             "doubled backoff elapsed dispatches the next attempt",
			prior:            failed(3),
			now:              closeTime.Add(4 * time.Minute),
			expectedDispatch: true,
			expectedAttempt:  4,
		},
		{
			name:           "failed run at the attempt limit is quarantined",
			prior:          failed(4),
			now:            closeTime.Add(24 * time.Hour),
			expectedReason: skipReasonQuarantined,
		},
		{
			name:           "failed run beyond the attempt limit is quarantined",
			prior:          failed(9),
			now:            closeTime.Add(24 * time.Hour),
			expectedReason: skipReasonQuarantined,
		},
		{
			name:           "non-retryable failure is quarantined on the first attempt",
			prior:          &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime, attempt: 1, source: sameSource, nonRetryable: true},
			now:            closeTime.Add(24 * time.Hour),
			expectedReason: skipReasonQuarantined,
		},
		{
			name:             "changed size resets a quarantined file to the first attempt",
			prior:            &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime, attempt: 4, source: &sourceFileState{Size: 999, ModTime: source.ModTime}, nonRetryable: true},
			now:              closeTime,
			expectedDispatch: true,
			expectedAttempt:  1,
		},
		{
			name:             "changed modification time resets a file in backoff to the first attempt",
			prior:            &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime, attempt: 2, source: &sourceFileState{Size: source.Size, ModTime: source.ModTime.Add(time.Second)}},
			now:              closeTime,
			expectedDispatch: true,
			expectedAttempt:  1,
		},
		{
			name:           "legacy failed run without memo waits out the first backoff",
			prior:          &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime},
			now:            closeTime.Add(30 * time.Second),
			expectedReason: skipReasonBackoff,
		},
		{
			name:             "legacy failed run without memo is then dispatched as the second attempt",
			prior:            &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime},
			now:              closeTime.Add(time.Minute),
			expectedDispatch: true,
			expectedAttempt:  2,
		},
		{
			name:           "legacy non-retryable failed run is quarantined",
			prior:          &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime, nonRetryable: true},
			now:            closeTime.Add(time.Hour),
			expectedReason: skipReasonQuarantined,
		},
		{
			name:           "timed out run is treated as a failed run",
			prior:          &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT, closeTime: closeTime, attempt: 1, source: sameSource},
			now:            closeTime.Add(time.Second),
			expectedReason: skipReasonBackoff,
		},
		{
			name:           "terminated run is treated as a failed run",
			prior:          &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_TERMINATED, closeTime: closeTime, attempt: 4, source: sameSource},
			now:            closeTime.Add(time.Hour),
			expectedReason: skipReasonQuarantined,
		},
		{
			name:             "canceled run past its backoff dispatches the next attempt",
			prior:            &priorRun{status: enums.WORKFLOW_EXECUTION_STATUS_CANCELED, closeTime: closeTime, attempt: 2, source: sameSource},
			now:              closeTime.Add(2 * time.Minute),
			expectedDispatch: true,
			expectedAttempt:  3,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dispatch, attempt, reason := decideDispatch(test.prior, source, test.now, testPolicy)

			assert.Equal(t, test.expectedDispatch, dispatch)
			assert.Equal(t, test.expectedAttempt, attempt)
			assert.Equal(t, test.expectedReason, reason)
		})
	}
}

// applicationFailure builds an application failure with the given non-retryable flag and cause.
func applicationFailure(nonRetryable bool, cause *failurepb.Failure) *failurepb.Failure {
	return &failurepb.Failure{
		Message: "application failure",
		Cause:   cause,
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{
			ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: "MediaInputError", NonRetryable: nonRetryable},
		},
	}
}

// activityFailure builds an activity failure wrapping cause.
func activityFailure(cause *failurepb.Failure) *failurepb.Failure {
	return &failurepb.Failure{
		Message: "activity error",
		Cause:   cause,
		FailureInfo: &failurepb.Failure_ActivityFailureInfo{
			ActivityFailureInfo: &failurepb.ActivityFailureInfo{ActivityType: &commonpb.ActivityType{Name: "Transcode"}},
		},
	}
}

func TestIsNonRetryableFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		failure  *failurepb.Failure
		expected bool
	}{
		{
			name: "nil failure is retryable",
		},
		{
			name:    "retryable application failure",
			failure: applicationFailure(false, nil),
		},
		{
			name:     "non-retryable application failure at the top of the chain",
			failure:  applicationFailure(true, nil),
			expected: true,
		},
		{
			name:     "non-retryable application failure wrapped by an activity failure",
			failure:  activityFailure(applicationFailure(true, nil)),
			expected: true,
		},
		{
			name:     "non-retryable application failure deep in the cause chain",
			failure:  applicationFailure(false, activityFailure(applicationFailure(true, nil))),
			expected: true,
		},
		{
			name:    "retryable failures throughout the chain",
			failure: applicationFailure(false, activityFailure(applicationFailure(false, nil))),
		},
		{
			name:    "chain without application failure info",
			failure: activityFailure(&failurepb.Failure{Message: "timeout"}),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.expected, isNonRetryableFailure(test.failure))
		})
	}
}

// encodeMemo encodes memo values with the default data converter, as the Temporal SDK
// does when starting a workflow.
func encodeMemo(t *testing.T, values map[string]any) *commonpb.Memo {
	t.Helper()

	fields := make(map[string]*commonpb.Payload, len(values))

	for key, value := range values {
		payload, err := converter.GetDefaultDataConverter().ToPayload(value)
		require.NoError(t, err)

		fields[key] = payload
	}

	return &commonpb.Memo{Fields: fields}
}

// describeResponse builds a DescribeWorkflowExecution response for a run with the
// given status, close time and memo.
func describeResponse(t *testing.T, status enums.WorkflowExecutionStatus, closeTime time.Time, memo map[string]any) *workflowservice.DescribeWorkflowExecutionResponse {
	t.Helper()

	info := &workflowpb.WorkflowExecutionInfo{
		Execution: &commonpb.WorkflowExecution{WorkflowId: "workflow", RunId: "run-1"},
		Status:    status,
		Memo:      encodeMemo(t, memo),
	}

	if !closeTime.IsZero() {
		info.CloseTime = timestamppb.New(closeTime)
	}

	return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: info}
}

func TestPriorRunFromDescribe(t *testing.T) {
	t.Parallel()

	closeTime := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	source := sourceFileState{Size: 1 << 40, ModTime: time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)}

	tests := []struct {
		name     string
		memo     map[string]any
		expected *priorRun
	}{
		{
			name: "memo written by this watcher is decoded",
			memo: map[string]any{
				"MediaFilePath":        "/watch/movie.mkv",
				memoKeyDispatchAttempt: 3,
				memoKeySourceSize:      source.Size,
				memoKeySourceModTime:   source.ModTime.Format(time.RFC3339Nano),
			},
			expected: &priorRun{runID: "run-1", status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime, attempt: 3, source: &source},
		},
		{
			name:     "memo from an older watcher leaves attempt and source unset",
			memo:     map[string]any{"MediaFilePath": "/watch/movie.mkv"},
			expected: &priorRun{runID: "run-1", status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime},
		},
		{
			name: "unparseable modification time leaves source unset",
			memo: map[string]any{
				memoKeyDispatchAttempt: 2,
				memoKeySourceSize:      source.Size,
				memoKeySourceModTime:   "yesterday",
			},
			expected: &priorRun{runID: "run-1", status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime, attempt: 2},
		},
		{
			name: "attempt with the wrong type is ignored",
			memo: map[string]any{
				memoKeyDispatchAttempt: "three",
				memoKeySourceSize:      source.Size,
				memoKeySourceModTime:   source.ModTime.Format(time.RFC3339Nano),
			},
			expected: &priorRun{runID: "run-1", status: enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime: closeTime, source: &source},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			prior := priorRunFromDescribe(describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, closeTime, test.memo))

			require.NotNil(t, prior)
			assert.Equal(t, test.expected.runID, prior.runID)
			assert.Equal(t, test.expected.status, prior.status)
			assert.True(t, test.expected.closeTime.Equal(prior.closeTime), "close time %v, expected %v", prior.closeTime, test.expected.closeTime)
			assert.Equal(t, test.expected.attempt, prior.attempt)

			if test.expected.source == nil {
				assert.Nil(t, prior.source)
			} else {
				require.NotNil(t, prior.source)
				assert.True(t, test.expected.source.equal(*prior.source), "source %+v, expected %+v", *prior.source, *test.expected.source)
			}
		})
	}
}

// fakeHistoryIterator replays a fixed list of history events, then an optional error.
type fakeHistoryIterator struct {
	events []*historypb.HistoryEvent
	err    error
}

func (i *fakeHistoryIterator) HasNext() bool {
	return len(i.events) > 0 || i.err != nil
}

func (i *fakeHistoryIterator) Next() (*historypb.HistoryEvent, error) {
	if len(i.events) > 0 {
		event := i.events[0]
		i.events = i.events[1:]

		return event, nil
	}

	err := i.err
	i.err = nil

	return nil, err
}

// fakeWorkflowClient is a workflowClient whose describe, history and start results are
// fixed per test. It records every started workflow.
type fakeWorkflowClient struct {
	describeResponse *workflowservice.DescribeWorkflowExecutionResponse
	describeErr      error
	closeFailure     *failurepb.Failure
	historyErr       error
	executeErr       error

	historyCalls int
	started      []client.StartWorkflowOptions
}

func (c *fakeWorkflowClient) ExecuteWorkflow(_ context.Context, options client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	if c.executeErr != nil {
		return nil, c.executeErr
	}

	c.started = append(c.started, options)

	return nil, nil
}

func (c *fakeWorkflowClient) DescribeWorkflow(_ context.Context, _, _ string) (*client.WorkflowExecutionDescription, error) {
	if c.describeErr != nil {
		return nil, c.describeErr
	}

	return &client.WorkflowExecutionDescription{RawResponse: c.describeResponse}, nil
}

func (c *fakeWorkflowClient) GetWorkflowHistory(_ context.Context, _, _ string, _ bool, _ enums.HistoryEventFilterType) client.HistoryEventIterator {
	c.historyCalls++

	iter := &fakeHistoryIterator{err: c.historyErr}
	if c.historyErr == nil {
		iter.events = []*historypb.HistoryEvent{{
			EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED,
			Attributes: &historypb.HistoryEvent_WorkflowExecutionFailedEventAttributes{
				WorkflowExecutionFailedEventAttributes: &historypb.WorkflowExecutionFailedEventAttributes{Failure: c.closeFailure},
			},
		}}
	}

	return iter
}

// decodeMemoValue decodes one memo field of a started workflow into value.
func decodeMemoValue(t *testing.T, options client.StartWorkflowOptions, key string, value any) {
	t.Helper()

	raw, ok := options.Memo[key]
	require.True(t, ok, "memo should contain %q", key)

	payload, err := converter.GetDefaultDataConverter().ToPayload(raw)
	require.NoError(t, err)
	require.NoError(t, converter.GetDefaultDataConverter().FromPayload(payload, value))
}

func TestTemporalDispatcher_Dispatch(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	source := sourceFileState{Size: 4096, ModTime: time.Date(2026, 5, 1, 0, 0, 0, 42, time.UTC)}
	sourceMemo := func(attempt int, size int64) map[string]any {
		return map[string]any{
			memoKeyDispatchAttempt: attempt,
			memoKeySourceSize:      size,
			memoKeySourceModTime:   source.ModTime.Format(time.RFC3339Nano),
		}
	}

	tests := []struct {
		name                 string
		client               *fakeWorkflowClient
		errFunc              require.ErrorAssertionFunc // defaults to require.NoError
		expectedAttempt      int                        // 0 when no workflow should start
		expectedHistoryCalls int
	}{
		{
			name:            "unknown workflow ID starts the first attempt",
			client:          &fakeWorkflowClient{describeErr: serviceerror.NewNotFound("workflow not found")},
			expectedAttempt: 1,
		},
		{
			name:   "transient describe error is a dispatch error",
			client: &fakeWorkflowClient{describeErr: serviceerror.NewUnavailable("frontend down")},
			errFunc: func(t require.TestingT, err error, msgAndArgs ...any) {
				var unavailable *serviceerror.Unavailable
				require.ErrorAs(t, err, &unavailable, msgAndArgs...)
			},
		},
		{
			name: "running workflow reports already started",
			client: &fakeWorkflowClient{
				describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_RUNNING, time.Time{}, sourceMemo(1, source.Size)),
			},
			errFunc: func(t require.TestingT, err error, msgAndArgs ...any) {
				require.ErrorIs(t, err, errWorkflowAlreadyStarted, msgAndArgs...)
			},
		},
		{
			name: "completed workflow starts the first attempt",
			client: &fakeWorkflowClient{
				describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, now.Add(-time.Second), sourceMemo(3, source.Size)),
			},
			expectedAttempt: 1,
		},
		{
			name: "retryable failure past its backoff starts the next attempt",
			client: &fakeWorkflowClient{
				describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, now.Add(-2*time.Minute), sourceMemo(2, source.Size)),
				closeFailure:     activityFailure(applicationFailure(false, nil)),
			},
			expectedAttempt:      3,
			expectedHistoryCalls: 1,
		},
		{
			name: "retryable failure within its backoff is skipped",
			client: &fakeWorkflowClient{
				describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, now.Add(-time.Minute), sourceMemo(2, source.Size)),
				closeFailure:     applicationFailure(false, nil),
			},
			errFunc: func(t require.TestingT, err error, msgAndArgs ...any) {
				var skipped *dispatchSkippedError
				require.ErrorAs(t, err, &skipped, msgAndArgs...)
				assert.Equal(t, skipReasonBackoff, skipped.reason)
			},
			expectedHistoryCalls: 1,
		},
		{
			name: "non-retryable failure is quarantined",
			client: &fakeWorkflowClient{
				describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, now.Add(-24*time.Hour), sourceMemo(1, source.Size)),
				closeFailure:     activityFailure(applicationFailure(true, nil)),
			},
			errFunc: func(t require.TestingT, err error, msgAndArgs ...any) {
				var skipped *dispatchSkippedError
				require.ErrorAs(t, err, &skipped, msgAndArgs...)
				assert.Equal(t, skipReasonQuarantined, skipped.reason)
			},
			expectedHistoryCalls: 1,
		},
		{
			name: "non-retryable failure of a changed file starts the first attempt without reading history",
			client: &fakeWorkflowClient{
				describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, now.Add(-time.Second), sourceMemo(4, source.Size+1)),
				closeFailure:     applicationFailure(true, nil),
			},
			expectedAttempt: 1,
		},
		{
			name: "timed out workflow does not read history",
			client: &fakeWorkflowClient{
				describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT, now.Add(-time.Hour), sourceMemo(1, source.Size)),
			},
			expectedAttempt: 2,
		},
		{
			name: "transient history error is a dispatch error",
			client: &fakeWorkflowClient{
				describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, now.Add(-time.Hour), sourceMemo(1, source.Size)),
				historyErr:       serviceerror.NewUnavailable("history down"),
			},
			errFunc: func(t require.TestingT, err error, msgAndArgs ...any) {
				var unavailable *serviceerror.Unavailable
				require.ErrorAs(t, err, &unavailable, msgAndArgs...)
			},
			expectedHistoryCalls: 1,
		},
		{
			name: "start rejected by a concurrent run reports already started",
			client: &fakeWorkflowClient{
				describeErr: serviceerror.NewNotFound("workflow not found"),
				executeErr:  serviceerror.NewWorkflowExecutionAlreadyStarted("already started", "", ""),
			},
			errFunc: func(t require.TestingT, err error, msgAndArgs ...any) {
				require.ErrorIs(t, err, errWorkflowAlreadyStarted, msgAndArgs...)
			},
		},
		{
			name: "other start errors are returned",
			client: &fakeWorkflowClient{
				describeErr: serviceerror.NewNotFound("workflow not found"),
				executeErr:  errors.New("boom"),
			},
			errFunc: require.Error,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			errFunc := test.errFunc
			if errFunc == nil {
				errFunc = require.NoError
			}

			dispatcher := newTemporalDispatcher(test.client, "queue", false, testPolicy)
			dispatcher.now = func() time.Time { return now }

			input := mediatypes.MediaInput{FilePath: "/watch/movie.mkv", MediaType: medialib.MovieType, MappingName: "movies", WatchRoot: "/watch"}
			errFunc(t, dispatcher.dispatch(t.Context(), input, source))

			assert.Equal(t, test.expectedHistoryCalls, test.client.historyCalls)

			if test.expectedAttempt == 0 {
				assert.Empty(t, test.client.started, "no workflow should start")

				return
			}

			require.Len(t, test.client.started, 1)
			options := test.client.started[0]
			assert.Equal(t, workflowID(input), options.ID)

			var (
				attempt int
				size    int64
				modTime string
				title   string
			)

			decodeMemoValue(t, options, memoKeyDispatchAttempt, &attempt)
			decodeMemoValue(t, options, memoKeySourceSize, &size)
			decodeMemoValue(t, options, memoKeySourceModTime, &modTime)
			decodeMemoValue(t, options, "MediaTitle", &title)

			assert.Equal(t, test.expectedAttempt, attempt)
			assert.Equal(t, source.Size, size)
			assert.Equal(t, source.ModTime.Format(time.RFC3339Nano), modTime)
			assert.Equal(t, "movie.mkv", title, "existing memo fields must be kept")
		})
	}
}

// TestTemporalDispatcher_QuarantinedFileReadsHistoryOnce verifies that repeated scans of
// a quarantined file reuse the cached non-retryable verdict for the same run instead of
// reading its history on every tick, and that a new failed run is read again.
func TestTemporalDispatcher_QuarantinedFileReadsHistoryOnce(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	source := sourceFileState{Size: 4096, ModTime: now.Add(-time.Hour)}
	memo := map[string]any{
		memoKeyDispatchAttempt: 1,
		memoKeySourceSize:      source.Size,
		memoKeySourceModTime:   source.ModTime.Format(time.RFC3339Nano),
	}

	fake := &fakeWorkflowClient{
		describeResponse: describeResponse(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, now.Add(-time.Hour), memo),
		closeFailure:     applicationFailure(true, nil),
	}

	dispatcher := newTemporalDispatcher(fake, "queue", false, testPolicy)
	dispatcher.now = func() time.Time { return now }

	input := mediatypes.MediaInput{FilePath: "/watch/movie.mkv", MediaType: medialib.MovieType, MappingName: "movies"}

	for range 3 {
		var skipped *dispatchSkippedError
		require.ErrorAs(t, dispatcher.dispatch(t.Context(), input, source), &skipped)
		assert.Equal(t, skipReasonQuarantined, skipped.reason)
	}

	assert.Equal(t, 1, fake.historyCalls, "history should be read once per failed run")
	assert.True(t, dispatcher.failedRuns[workflowID(input)].quarantineLogged, "quarantine should be recorded as logged")

	fake.describeResponse.WorkflowExecutionInfo.Execution.RunId = "run-2"

	var skipped *dispatchSkippedError
	require.ErrorAs(t, dispatcher.dispatch(t.Context(), input, source), &skipped)
	assert.Equal(t, 2, fake.historyCalls, "a new failed run should be read again")
}

// TestScan_SkippedDispatchCounter verifies that a dispatch skipped for backoff or
// quarantine increments watcher_dispatches_skipped_total with the reason, is not counted
// as a dispatch or a dispatch error, and leaves the scan successful.
func TestScan_SkippedDispatchCounter(t *testing.T) {
	t.Parallel()

	reasons := []skipReason{skipReasonBackoff, skipReasonQuarantined}

	for _, reason := range reasons {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte{}, 0o600))

			cfg := &Config{
				Watches: []WatchEntry{
					{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
				},
			}

			instruments, reg := newTestInstruments(t)
			require.NoError(t, scan(t.Context(), cfg, instruments, func(_ context.Context, _ mediatypes.MediaInput, _ sourceFileState) error {
				return &dispatchSkippedError{reason: reason}
			}))

			skipped := findCounter(findMetricFamily(t, reg, "watcher_dispatches_skipped_total"), map[string]string{
				"mapping_name": "movies",
				"media_type":   string(medialib.MovieType),
				"reason":       string(reason),
			})
			require.NotNil(t, skipped, "expected a skipped data point for reason %q", reason)
			assert.EqualValues(t, 1, skipped.GetCounter().GetValue())

			assert.Nil(t, findMetricFamily(t, reg, "watcher_dispatches_total"))
			assert.Nil(t, findMetricFamily(t, reg, "watcher_dispatch_errors_total"))
			assert.NotNil(t, findCounter(findMetricFamily(t, reg, "watcher_scans_total"), map[string]string{"mapping_name": "movies", "status": "success"}))
		})
	}
}

// TestScan_SourceFileStateForwardedToDispatch verifies that scan passes the size and
// modification time of each discovered file to the dispatch callback.
func TestScan_SourceFileStateForwardedToDispatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "movie.mkv")
	require.NoError(t, os.WriteFile(filePath, []byte("twelve bytes"), 0o600))

	modTime := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	require.NoError(t, os.Chtimes(filePath, modTime, modTime))

	cfg := &Config{
		Watches: []WatchEntry{
			{Name: "movies", Input: watcherconfig.WatchEntryInput{Path: dir}, MediaType: medialib.MovieType, Output: watcherconfig.WatchEntryOutput{Path: t.TempDir()}},
		},
	}

	var sources []sourceFileState

	require.NoError(t, scan(t.Context(), cfg, noopInstruments(t), func(_ context.Context, _ mediatypes.MediaInput, source sourceFileState) error {
		sources = append(sources, source)
		return nil
	}))

	require.Len(t, sources, 1)
	assert.EqualValues(t, 12, sources[0].Size)
	assert.True(t, modTime.Equal(sources[0].ModTime), "mod time %v, expected %v", sources[0].ModTime, modTime)
}
