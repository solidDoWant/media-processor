package main

import (
	"fmt"
	"math"
	"os"
	"strconv"

	"github.com/solidDoWant/media-processor/internal/envvar"
	"github.com/solidDoWant/media-processor/workflows/media"
)

// loadSyncCheckConfig reads the stream timing check env vars. See the
// "Stream timing checks" section of docs/configuration.md.
func loadSyncCheckConfig() (media.SyncCheckConfig, error) {
	enabled, err := envvar.ParseBool("MEDIA_SYNC_ANALYSIS_ENABLED", true)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	outputTolerance, err := parsePositiveTimeout("MEDIA_OUTPUT_DURATION_TOLERANCE", media.DefaultOutputDurationTolerance)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	outputToleranceRatio, err := parseUnitFloat("MEDIA_OUTPUT_DURATION_TOLERANCE_RATIO", media.DefaultOutputDurationToleranceRatio)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	maxOffset, err := parsePositiveTimeout("MEDIA_SUBTITLE_SYNC_MAX_OFFSET", media.DefaultSubtitleSyncMaxOffset)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	alignedTolerance, err := parsePositiveTimeout("MEDIA_SUBTITLE_SYNC_ALIGNED_TOLERANCE", media.DefaultSubtitleSyncAlignedTolerance)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	minConfidence, err := parsePositiveFloat("MEDIA_SUBTITLE_SYNC_MIN_CONFIDENCE", media.DefaultSubtitleSyncMinConfidence)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	minCues, err := parsePositiveInt("MEDIA_SUBTITLE_SYNC_MIN_CUES", media.DefaultSubtitleSyncMinCues)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	minCoverage, err := parseUnitFloat("MEDIA_SUBTITLE_SYNC_MIN_COVERAGE", media.DefaultSubtitleSyncMinCoverage)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	audioTolerance, err := parsePositiveTimeout("MEDIA_AUDIO_SYNC_TOLERANCE", media.DefaultAudioSyncTolerance)
	if err != nil {
		return media.SyncCheckConfig{}, err
	}

	return media.SyncCheckConfig{
		DisableAnalysis:              !enabled,
		OutputDurationTolerance:      outputTolerance,
		OutputDurationToleranceRatio: outputToleranceRatio,
		SubtitleMaxOffset:            maxOffset,
		SubtitleAlignedTolerance:     alignedTolerance,
		SubtitleMinConfidence:        minConfidence,
		SubtitleMinCues:              minCues,
		SubtitleMinCoverage:          minCoverage,
		AudioOffsetTolerance:         audioTolerance,
	}, nil
}

// parsePositiveFloat reads a finite float greater than zero from the named
// env var. Empty input returns defaultVal; anything else is a fatal error
// naming the var and the offending value.
func parsePositiveFloat(envVar string, defaultVal float64) (float64, error) {
	raw := os.Getenv(envVar)
	if raw == "" {
		return defaultVal, nil
	}

	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be a positive number (got %q): %w", envVar, raw, err)
	}

	if v <= 0 || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, fmt.Errorf("%s must be a positive number (got %q)", envVar, raw)
	}

	return v, nil
}
