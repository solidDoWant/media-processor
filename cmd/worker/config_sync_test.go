package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/media-processor/workflows/media"
)

var syncCheckEnvVars = []string{
	"MEDIA_SYNC_ANALYSIS_ENABLED",
	"MEDIA_OUTPUT_DURATION_TOLERANCE",
	"MEDIA_OUTPUT_DURATION_TOLERANCE_RATIO",
	"MEDIA_SUBTITLE_SYNC_MAX_OFFSET",
	"MEDIA_SUBTITLE_SYNC_ALIGNED_TOLERANCE",
	"MEDIA_SUBTITLE_SYNC_MIN_CONFIDENCE",
	"MEDIA_SUBTITLE_SYNC_MIN_CUES",
	"MEDIA_SUBTITLE_SYNC_MIN_COVERAGE",
	"MEDIA_AUDIO_SYNC_TOLERANCE",
}

func TestLoadWorkflowConfigSyncCheck(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		expected media.SyncCheckConfig
		errFunc  require.ErrorAssertionFunc
	}{
		{
			name: "defaults",
			env:  map[string]string{},
			expected: media.SyncCheckConfig{
				OutputDurationTolerance:      media.DefaultOutputDurationTolerance,
				OutputDurationToleranceRatio: media.DefaultOutputDurationToleranceRatio,
				SubtitleMaxOffset:            media.DefaultSubtitleSyncMaxOffset,
				SubtitleAlignedTolerance:     media.DefaultSubtitleSyncAlignedTolerance,
				SubtitleMinConfidence:        media.DefaultSubtitleSyncMinConfidence,
				SubtitleMinCues:              media.DefaultSubtitleSyncMinCues,
				SubtitleMinCoverage:          media.DefaultSubtitleSyncMinCoverage,
				AudioOffsetTolerance:         media.DefaultAudioSyncTolerance,
			},
		},
		{
			name: "overrides",
			env: map[string]string{
				"MEDIA_SYNC_ANALYSIS_ENABLED":           "false",
				"MEDIA_OUTPUT_DURATION_TOLERANCE":       "3s",
				"MEDIA_OUTPUT_DURATION_TOLERANCE_RATIO": "0.01",
				"MEDIA_SUBTITLE_SYNC_MAX_OFFSET":        "90s",
				"MEDIA_SUBTITLE_SYNC_ALIGNED_TOLERANCE": "250ms",
				"MEDIA_SUBTITLE_SYNC_MIN_CONFIDENCE":    "12.5",
				"MEDIA_SUBTITLE_SYNC_MIN_CUES":          "80",
				"MEDIA_SUBTITLE_SYNC_MIN_COVERAGE":      "0.1",
				"MEDIA_AUDIO_SYNC_TOLERANCE":            "40ms",
			},
			expected: media.SyncCheckConfig{
				DisableAnalysis:              true,
				OutputDurationTolerance:      3 * time.Second,
				OutputDurationToleranceRatio: 0.01,
				SubtitleMaxOffset:            90 * time.Second,
				SubtitleAlignedTolerance:     250 * time.Millisecond,
				SubtitleMinConfidence:        12.5,
				SubtitleMinCues:              80,
				SubtitleMinCoverage:          0.1,
				AudioOffsetTolerance:         40 * time.Millisecond,
			},
		},
		{
			name:    "invalid boolean",
			env:     map[string]string{"MEDIA_SYNC_ANALYSIS_ENABLED": "maybe"},
			errFunc: require.Error,
		},
		{
			name:    "zero tolerance",
			env:     map[string]string{"MEDIA_OUTPUT_DURATION_TOLERANCE": "0s"},
			errFunc: require.Error,
		},
		{
			name:    "ratio above one",
			env:     map[string]string{"MEDIA_OUTPUT_DURATION_TOLERANCE_RATIO": "1.5"},
			errFunc: require.Error,
		},
		{
			name:    "negative confidence",
			env:     map[string]string{"MEDIA_SUBTITLE_SYNC_MIN_CONFIDENCE": "-1"},
			errFunc: require.Error,
		},
		{
			name:    "non-numeric confidence",
			env:     map[string]string{"MEDIA_SUBTITLE_SYNC_MIN_CONFIDENCE": "high"},
			errFunc: require.Error,
		},
		{
			name:    "zero minimum cues",
			env:     map[string]string{"MEDIA_SUBTITLE_SYNC_MIN_CUES": "0"},
			errFunc: require.Error,
		},
		{
			name:    "coverage above one",
			env:     map[string]string{"MEDIA_SUBTITLE_SYNC_MIN_COVERAGE": "2"},
			errFunc: require.Error,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, key := range syncCheckEnvVars {
				t.Setenv(key, test.env[key])
			}

			errFunc := test.errFunc
			if errFunc == nil {
				errFunc = require.NoError
			}

			cfg, err := loadWorkflowConfig()
			errFunc(t, err)

			if err == nil {
				assert.Equal(t, test.expected, cfg.SyncCheck)
			}
		})
	}
}
