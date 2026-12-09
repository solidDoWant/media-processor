package media

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/solidDoWant/media-processor/pkg/medialib"
)

// deadlineRecordingLibrary records whether GetPosterImage received a context
// with a deadline.
type deadlineRecordingLibrary struct {
	stubLibraryClient

	mu          sync.Mutex
	hasDeadline bool
	remaining   time.Duration
}

func (l *deadlineRecordingLibrary) GetPosterImage(ctx context.Context, _ string) ([]byte, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var deadline time.Time

	deadline, l.hasDeadline = ctx.Deadline()
	l.remaining = time.Until(deadline)

	return nil, "", context.DeadlineExceeded
}

func TestRunTranscode_ArtworkFetchHasTimeoutAndFailureIsTolerated(t *testing.T) {
	library := &deadlineRecordingLibrary{}

	out, err := RunTranscode(t.Context(), TranscodeRequest{
		FilePath:  copyTestVideo(t),
		Probe:     progressProbe(),
		OutputDir: t.TempDir(),
		Library:   library,
	})
	require.NoError(t, err)

	library.mu.Lock()
	defer library.mu.Unlock()

	assert.True(t, library.hasDeadline, "artwork fetch must run under a deadline")
	assert.LessOrEqual(t, library.remaining, artworkFetchTimeout)
	assert.True(t, out.ArtworkFetchSkipped, "a timed-out artwork fetch counts as an artwork failure")
}

// TestTranscodeActivity_SurvivesBlockedPreFfmpegStep blocks the existing-output
// reuse probe (a FIFO sits at the final output path, so opening it for reading
// stalls) for several multiples of the activity's HeartbeatTimeout. The
// activity must keep heartbeating while stuck, long before ffmpeg starts, so
// the Temporal test server does not time it out.
func TestTranscodeActivity_SurvivesBlockedPreFfmpegStep(t *testing.T) {
	const (
		progressInterval = 40 * time.Millisecond
		heartbeatTimeout = 300 * time.Millisecond
		blockFor         = 4 * heartbeatTimeout
	)

	src := copyTestVideo(t)
	outDir := t.TempDir()
	fifoPath := filepath.Join(outDir, "video.mkv")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

	activities, err := NewActivities(MediaWorkflowConfig{ProgressLogInterval: progressInterval}, &stubLibraryClient{}, &stubLibraryClient{}, nil)
	require.NoError(t, err)

	suite := &testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(activities.Transcode)

	probe := progressProbe()
	probe.DurationSeconds = 1

	input := MediaInput{FilePath: src, OutputPath: outDir, MediaType: medialib.MovieType}

	var heartbeats atomic.Int32

	env.SetOnActivityHeartbeatListener(func(_ *activity.Info, _ converter.EncodedValues) {
		heartbeats.Add(1)
	})

	// Unblock the probe after the stall: opening O_RDWR never blocks, and
	// closing it gives the reader EOF so the probe fails and the transcode
	// proceeds normally.
	unblocked := time.AfterFunc(blockFor, func() {
		unblock, openErr := os.OpenFile(fifoPath, os.O_RDWR, 0)
		if openErr == nil {
			_ = unblock.Close()
		}
	})

	t.Cleanup(func() { unblocked.Stop() })

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: time.Minute,
			HeartbeatTimeout:    heartbeatTimeout,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
		})

		return workflow.ExecuteActivity(ctx, activities.Transcode, input, probe, DetectCropOutput{}).Get(ctx, nil)
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError(), "activity must not hit a heartbeat timeout while a pre-ffmpeg step is blocked")
	assert.GreaterOrEqual(t, heartbeats.Load(), int32(2))
}
