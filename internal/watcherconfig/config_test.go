package watcherconfig

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFailureRetry_Backoff(t *testing.T) {
	t.Parallel()

	policy := FailureRetry{
		MaxAttempts:    10,
		InitialBackoff: Interval(time.Minute),
		MaxBackoff:     Interval(10 * time.Minute),
	}

	tests := []struct {
		name       string
		policy     FailureRetry
		failedRuns int
		expected   time.Duration
	}{
		{name: "first failed run waits the initial backoff", policy: policy, failedRuns: 1, expected: time.Minute},
		{name: "second failed run doubles the backoff", policy: policy, failedRuns: 2, expected: 2 * time.Minute},
		{name: "fourth failed run is below the cap", policy: policy, failedRuns: 4, expected: 8 * time.Minute},
		{name: "fifth failed run is capped", policy: policy, failedRuns: 5, expected: 10 * time.Minute},
		{name: "huge failed run count stays capped without overflowing", policy: policy, failedRuns: 500, expected: 10 * time.Minute},
		{name: "zero failed runs waits the initial backoff", policy: policy, failedRuns: 0, expected: time.Minute},
		{
			name:       "initial backoff equal to the cap stays at the cap",
			policy:     FailureRetry{InitialBackoff: Interval(time.Hour), MaxBackoff: Interval(time.Hour)},
			failedRuns: 3,
			expected:   time.Hour,
		},
		{
			name:       "defaults double from one minute to one hour",
			policy:     FailureRetry{InitialBackoff: DefaultFailureRetryInitialBackoff, MaxBackoff: DefaultFailureRetryMaxBackoff},
			failedRuns: 7,
			expected:   time.Hour,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.expected, test.policy.Backoff(test.failedRuns))
		})
	}
}

func TestFailureRetry_SetDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		policy   FailureRetry
		expected FailureRetry
	}{
		{
			name:   "empty block gets every default",
			policy: FailureRetry{},
			expected: FailureRetry{
				MaxAttempts:    DefaultFailureRetryMaxAttempts,
				InitialBackoff: DefaultFailureRetryInitialBackoff,
				MaxBackoff:     DefaultFailureRetryMaxBackoff,
			},
		},
		{
			name:   "set fields are kept",
			policy: FailureRetry{MaxAttempts: 2, MaxBackoff: Interval(time.Minute)},
			expected: FailureRetry{
				MaxAttempts:    2,
				InitialBackoff: DefaultFailureRetryInitialBackoff,
				MaxBackoff:     Interval(time.Minute),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			policy := test.policy
			policy.SetDefaults()
			assert.Equal(t, test.expected, policy)
		})
	}
}
