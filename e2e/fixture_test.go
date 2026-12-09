//go:build e2e

package e2e_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// ---- BBB fixture --------------------------------------------------------

func ensureBBBFixture(ctx context.Context) (string, error) {
	// testdata/cache/ is relative to the e2e package directory.
	cacheDir := "testdata/cache"

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir cache: %w", err)
	}

	mp4Path := filepath.Join(cacheDir, bbbMP4Name)

	if _, err := os.Stat(mp4Path); err == nil {
		// Re-verify the cached copy so a fixture left over from an older
		// source or a damaged cache is replaced rather than silently used.
		verifyErr := verifyFile(mp4Path, bbbMP4Size, bbbMP4SHA256)
		if verifyErr == nil {
			log.Info("BBB fixture already cached", "path", mp4Path)

			return mp4Path, nil
		}

		log.Info("cached BBB fixture is invalid; downloading again", "path", mp4Path, "error", verifyErr)

		if err := os.Remove(mp4Path); err != nil {
			return "", fmt.Errorf("remove invalid cached fixture: %w", err)
		}
	}

	log.Info("downloading BBB fixture", "url", bbbMP4URL)

	// Download to a temporary file and rename only after verification so the
	// cached file is always complete and correct.
	tmpPath := mp4Path + ".tmp"

	if err := downloadFile(ctx, bbbMP4URL, tmpPath); err != nil {
		_ = os.Remove(tmpPath)

		return "", fmt.Errorf("download BBB mp4: %w", err)
	}

	if err := verifyFile(tmpPath, bbbMP4Size, bbbMP4SHA256); err != nil {
		_ = os.Remove(tmpPath)

		return "", fmt.Errorf("verify BBB mp4: %w", err)
	}

	if err := os.Rename(tmpPath, mp4Path); err != nil {
		_ = os.Remove(tmpPath)

		return "", fmt.Errorf("rename BBB mp4: %w", err)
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

// verifyFile checks that the file at path has exactly wantSize bytes and the
// hex-encoded SHA-256 digest wantSHA256.
func verifyFile(path string, wantSize int64, wantSHA256 string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}

	defer func() { _ = f.Close() }()

	hash := sha256.New()

	size, err := io.Copy(hash, f)
	if err != nil {
		return fmt.Errorf("hash %s: %w", path, err)
	}

	if size != wantSize {
		return fmt.Errorf("size mismatch for %s: got %d bytes, want %d", path, size, wantSize)
	}

	if got := hex.EncodeToString(hash.Sum(nil)); got != wantSHA256 {
		return fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", path, got, wantSHA256)
	}

	return nil
}
