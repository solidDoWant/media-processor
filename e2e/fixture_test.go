//go:build e2e

package e2e_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// ---- BBB fixture --------------------------------------------------------

// ensureBBBFixture returns the path of the cached e2e fixture: the first
// bbbTrimSeconds of the BBB mp4, stream-copied out of the verified download.
//
// The cache holds only the trimmed file plus a sidecar with its SHA-256. A
// cached file is reused only if the sidecar exists, the hash matches and the
// duration is the trimmed length; anything else (an older untrimmed or
// corrupt fixture, a truncated file, a missing sidecar) is replaced.
func ensureBBBFixture(ctx context.Context) (string, error) {
	// testdata/cache/ is relative to the e2e package directory.
	cacheDir := "testdata/cache"

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir cache: %w", err)
	}

	mp4Path := filepath.Join(cacheDir, bbbMP4Name)
	sumPath := mp4Path + ".sha256"

	if _, err := os.Stat(mp4Path); err == nil {
		verifyErr := verifyTrimmedFixture(ctx, mp4Path, sumPath)
		if verifyErr == nil {
			log.Info("BBB fixture already cached", "path", mp4Path)

			return mp4Path, nil
		}

		log.Info("cached BBB fixture is invalid; rebuilding it", "path", mp4Path, "error", verifyErr)
	}

	// Never leave a stale fixture or sidecar behind if the rebuild fails.
	for _, path := range []string{mp4Path, sumPath} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("remove stale fixture file: %w", err)
		}
	}

	log.Info("downloading BBB fixture", "url", bbbMP4URL)

	// Download and verify the full file first; only the trimmed copy is kept.
	fullPath := mp4Path + ".full.tmp"

	defer func() { _ = os.Remove(fullPath) }()

	if err := downloadFile(ctx, bbbMP4URL, fullPath); err != nil {
		return "", fmt.Errorf("download BBB mp4: %w", err)
	}

	if err := verifyFile(fullPath, bbbMP4Size, bbbMP4SHA256); err != nil {
		return "", fmt.Errorf("verify BBB mp4: %w", err)
	}

	log.Info("trimming BBB fixture", "seconds", bbbTrimSeconds)

	trimmedPath := mp4Path + ".trim.tmp"

	defer func() { _ = os.Remove(trimmedPath) }()

	if err := trimFixture(ctx, fullPath, trimmedPath, bbbTrimSeconds); err != nil {
		return "", fmt.Errorf("trim BBB mp4: %w", err)
	}

	if err := checkDuration(ctx, trimmedPath, bbbTrimSeconds); err != nil {
		return "", fmt.Errorf("verify trimmed BBB mp4: %w", err)
	}

	_, sum, err := fileSHA256(trimmedPath)
	if err != nil {
		return "", err
	}

	if err := os.Rename(trimmedPath, mp4Path); err != nil {
		return "", fmt.Errorf("rename trimmed BBB mp4: %w", err)
	}

	// Write the sidecar last: its presence marks the cached fixture complete.
	if err := os.WriteFile(sumPath, []byte(sum+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("write fixture checksum: %w", err)
	}

	log.Info("BBB fixture cached", "path", mp4Path)

	return mp4Path, nil
}

func downloadFile(ctx context.Context, rawURL, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	f, err := os.Create(dest)
	if err != nil {
		return err
	}

	if _, err := io.Copy(f, resp.Body); err != nil {
		_ = f.Close()

		return err
	}

	return f.Close()
}

// trimFixture stream-copies the first seconds of every stream of src into an
// MP4 at dest using the ffmpeg CLI from the dev shell.
func trimFixture(ctx context.Context, src, dest string, seconds float64) error {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-i", src,
		"-map", "0",
		"-c", "copy",
		"-t", strconv.FormatFloat(seconds, 'f', -1, 64),
		"-f", "mp4",
		dest,
	)

	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, out)
	}

	return nil
}

// verifyTrimmedFixture checks a cached trimmed fixture against the SHA-256 in
// its sidecar file and checks that its duration is the trimmed length.
func verifyTrimmedFixture(ctx context.Context, path, sumPath string) error {
	want, err := os.ReadFile(sumPath)
	if err != nil {
		return fmt.Errorf("read checksum sidecar: %w", err)
	}

	_, got, err := fileSHA256(path)
	if err != nil {
		return err
	}

	if got != strings.TrimSpace(string(want)) {
		return fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", path, got, strings.TrimSpace(string(want)))
	}

	return checkDuration(ctx, path, bbbTrimSeconds)
}

// checkDuration fails unless ffprobe reports a container duration within one
// second of wantSeconds.
func checkDuration(ctx context.Context, path string, wantSeconds float64) error {
	out, err := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	).Output()
	if err != nil {
		return fmt.Errorf("ffprobe %s: %w", path, err)
	}

	got, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return fmt.Errorf("parse duration of %s: %w", path, err)
	}

	if math.Abs(got-wantSeconds) > 1 {
		return fmt.Errorf("duration of %s is %.3fs, want %.0fs", path, got, wantSeconds)
	}

	return nil
}

// fileSHA256 returns the size and hex-encoded SHA-256 digest of the file at
// path.
func fileSHA256(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}

	defer func() { _ = f.Close() }()

	hash := sha256.New()

	size, err := io.Copy(hash, f)
	if err != nil {
		return 0, "", fmt.Errorf("hash %s: %w", path, err)
	}

	return size, hex.EncodeToString(hash.Sum(nil)), nil
}

// verifyFile checks that the file at path has exactly wantSize bytes and the
// hex-encoded SHA-256 digest wantSHA256.
func verifyFile(path string, wantSize int64, wantSHA256 string) error {
	size, got, err := fileSHA256(path)
	if err != nil {
		return err
	}

	if size != wantSize {
		return fmt.Errorf("size mismatch for %s: got %d bytes, want %d", path, size, wantSize)
	}

	if got != wantSHA256 {
		return fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", path, got, wantSHA256)
	}

	return nil
}
