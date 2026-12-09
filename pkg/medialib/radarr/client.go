// Package radarr provides a Radarr client implementing medialib.ArrLibrary.
package radarr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golift.io/starr"
	radarrlib "golift.io/starr/radarr"

	"github.com/solidDoWant/media-processor/pkg/medialib"
	"github.com/solidDoWant/media-processor/pkg/medialib/internal/arrcommand"
	"github.com/solidDoWant/media-processor/pkg/medialib/internal/artwork"
	"github.com/solidDoWant/media-processor/pkg/medialib/internal/trackeddownload"
)

// Compile-time assertion that *Client implements medialib.ArrLibrary.
var _ medialib.ArrLibrary = (*Client)(nil)

// Config holds the configuration for a Radarr client.
type Config struct {
	URL    string
	APIKey string
	// CommandPollInterval overrides the default poll interval for waiting on
	// command completion. Zero uses arrcommand.DefaultPollInterval.
	CommandPollInterval time.Duration
	// HTTPTimeout is the per-request HTTP timeout. Zero uses medialib.HTTPTimeout.
	HTTPTimeout time.Duration
}

// Client is a Radarr client implementing medialib.ArrLibrary.
type Client struct {
	cfg    Config
	radarr *radarrlib.Radarr
}

// New creates a new Radarr client.
func New(cfg Config) *Client {
	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = medialib.HTTPTimeout
	}

	s := starr.New(cfg.APIKey, cfg.URL, timeout)

	return &Client{cfg: cfg, radarr: radarrlib.New(s)}
}

// getMovieByTitle resolves a movie from a release title string — a file-name
// stem or a release folder name — via Radarr's /parse endpoint, which parses
// the string as a release name and matches it to a movie in the library. This
// works for files that have not been imported yet. Radarr's /parse accepts only
// a title (it has no path variant, unlike Sonarr's).
//
// The error wraps medialib.ErrNotFound when no movie is identified. It also
// wraps trackeddownload.ErrUnparseable when Radarr couldn't parse the title as
// a release at all (e.g. an obfuscated name), as opposed to parsing it but
// finding no matching movie in the library.
func (c *Client) getMovieByTitle(ctx context.Context, title string) (*medialib.Movie, error) {
	var output struct {
		ParsedMovieInfo *struct{}        `json:"parsedMovieInfo"`
		Movie           *radarrlib.Movie `json:"movie"`
	}

	q := make(url.Values)
	q.Set("title", title)

	req := starr.Request{URI: radarrlib.APIver + "/parse", Query: q}
	if err := c.radarr.GetInto(ctx, req, &output); err != nil {
		return nil, fmt.Errorf("get movie by title %q: %w", title, err)
	}

	if output.Movie == nil {
		if output.ParsedMovieInfo == nil {
			return nil, fmt.Errorf("parse %q: %w: %w", title, medialib.ErrNotFound, trackeddownload.ErrUnparseable)
		}

		return nil, fmt.Errorf("parse %q: %w", title, medialib.ErrNotFound)
	}

	return medialib.NewMovie(output.Movie.ID, output.Movie.Title, output.Movie.Year), nil
}

// getMovieByFilePath identifies the movie for a file path. It tries the file
// name first, then falls back to the containing folder name — release titles
// usually live in the folder while the file itself is often an unparseable
// hash. Works for pre-import files.
//
// The error wraps medialib.ErrNotFound when neither identifies a movie. It
// also wraps trackeddownload.ErrUnparseable when neither name could be parsed
// as a release, so callers can tell "unknown file" apart from "not in the
// library".
func (c *Client) getMovieByFilePath(ctx context.Context, filePath string) (*medialib.Movie, error) {
	base := filepath.Base(filePath)

	movie, err := c.getMovieByTitle(ctx, strings.TrimSuffix(base, filepath.Ext(base)))
	if !errors.Is(err, medialib.ErrNotFound) {
		return movie, err
	}

	// The file name didn't identify the movie (e.g. a release hash); fall back
	// to the release folder name, left intact (no extension stripping).
	movie, folderErr := c.getMovieByTitle(ctx, filepath.Base(filepath.Dir(filePath)))
	if !errors.Is(folderErr, medialib.ErrNotFound) {
		return movie, folderErr
	}

	// Neither name identified a movie. If the file name parsed as a release,
	// report its "not in the library" result rather than the folder's, which
	// may only be unparseable.
	if !errors.Is(err, trackeddownload.ErrUnparseable) {
		return nil, err
	}

	return nil, folderErr
}

// GetPosterImage implements medialib.ArrLibrary. It returns the raw poster
// image bytes and MIME type for the movie at path. Returns nil bytes (no error)
// when no JPEG or PNG poster is available. Returns medialib.ErrNotFound if the
// path cannot be matched to a movie. Returns other errors if the library is
// unreachable or a Radarr API call fails.
func (c *Client) GetPosterImage(ctx context.Context, filePath string) ([]byte, string, error) {
	movie, err := c.getMovieByFilePath(ctx, filePath)
	if err != nil {
		return nil, "", fmt.Errorf("get movie for poster: %w", err)
	}

	full, err := c.radarr.GetMovieByIDContext(ctx, movie.GetID())
	if err != nil {
		return nil, "", fmt.Errorf("get movie details for poster: %w", err)
	}

	return artwork.FetchPosterImage(ctx, full.Images, c.cfg.URL, c.cfg.APIKey)
}

// GetInfo implements medialib.ArrLibrary. It returns structured metadata for
// the movie at path.
func (c *Client) GetInfo(ctx context.Context, filePath string) (medialib.MediaInfo, error) {
	return c.getMovieByFilePath(ctx, filePath)
}

// findTrackedDownload returns the queue entry for the download that filePath
// came from. It matches on the queue entry's output folder first (see package
// trackeddownload), then falls back to the movie identified by parsing the
// file and folder names. API errors are treated as "no match".
func (c *Client) findTrackedDownload(ctx context.Context, filePath string) (trackeddownload.Download, bool) {
	const pageSize = 100

	var records []trackeddownload.Record

	for page, fetched := 1, 0; ; page++ {
		curr, err := c.radarr.GetQueuePageContext(ctx, &starr.PageReq{PageSize: pageSize, Page: page})
		if err != nil {
			return trackeddownload.Download{}, false
		}

		for _, record := range curr.Records {
			records = append(records, trackeddownload.Record{
				QueueID:    record.ID,
				ItemID:     record.MovieID,
				DownloadID: record.DownloadID,
				OutputPath: record.OutputPath,
				State:      record.TrackedDownloadState,
			})
		}

		fetched += len(curr.Records)
		if fetched >= curr.TotalRecords || len(curr.Records) == 0 {
			break
		}
	}

	if download, ok := trackeddownload.MatchPath(records, filePath); ok {
		return download, true
	}

	movie, err := c.getMovieByFilePath(ctx, filePath)
	if err != nil {
		return trackeddownload.Download{}, false
	}

	return trackeddownload.MatchItem(records, movie.GetID())
}

// removeFromQueue removes a tracked download from Radarr's queue after we
// decided not to import it. Without this the queue entry stays forever: its
// files are deleted by cleanup, so Radarr keeps reporting "No files found are
// eligible for import". The download client's copy is left alone (torrents
// keep seeding) and the release is not blocklisted.
// Errors are logged, not returned: the import decision is already made.
func (c *Client) removeFromQueue(ctx context.Context, download trackeddownload.Download, filePath string) {
	if download.Records != 1 {
		slog.InfoContext(ctx, "not removing skipped download from the radarr queue because it covers several movies",
			"file_path", filePath, "download_id", download.DownloadID, "queue_records", download.Records)

		return
	}

	opts := &starr.QueueDeleteOpts{RemoveFromClient: starr.False(), SkipRedownload: true}
	if err := c.radarr.DeleteQueueContext(ctx, download.QueueID, opts); err != nil {
		slog.WarnContext(ctx, "failed to remove skipped download from the radarr queue",
			"file_path", filePath, "download_id", download.DownloadID, "error", err)

		return
	}

	slog.InfoContext(ctx, "removed skipped download from the radarr queue",
		"file_path", filePath, "download_id", download.DownloadID)
}

// ImportByFilePath implements medialib.ArrLibrary. It sends a DownloadedMoviesScan command
// for filePath, causing Radarr to import the file at filePath into the library, and blocks
// until Radarr reports the command has reached a terminal status.
// Blocking is required so the caller can safely operate on filePath (e.g. prune the
// containing directory) once Radarr has finished moving the file into its library.
// When the queue entry for the download is found (see findTrackedDownload), its
// download client ID is included so Radarr associates the import with the tracked
// download — letting it identify the movie even when the file name is an unparseable
// hash — and calls VerifyImport to clear the download from the queue.
// expectedSize, when positive, is the size of the local source file in bytes
// and enables a post-check that distinguishes a benign race (Radarr's own
// completed-download handler imported the file first) from a real failure
// (Radarr kept a different pre-existing file) — see movieFileSize.
func (c *Client) ImportByFilePath(ctx context.Context, filePath string, expectedSize int64) error {
	download, tracked := c.findTrackedDownload(ctx, filePath)
	downloadClientID := download.DownloadID

	requestPayload := struct {
		Name             string `json:"name"`
		Path             string `json:"path"`
		DownloadClientId string `json:"downloadClientId,omitempty"`
	}{
		Name:             "DownloadedMoviesScan",
		Path:             filePath,
		DownloadClientId: downloadClientID,
	}

	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(requestPayload); err != nil {
		return fmt.Errorf("encode command: %w", err)
	}

	var resp radarrlib.CommandResponse
	if err := c.radarr.PostInto(ctx, starr.Request{URI: radarrlib.APIver + "/command", Body: &body}, &resp); err != nil {
		return fmt.Errorf("scan downloaded movies at %q: %w", filePath, err)
	}

	if err := arrcommand.Wait(ctx, c.fetchCommandStatus, resp.ID, c.cfg.CommandPollInterval, "radarr"); err != nil {
		if errors.Is(err, arrcommand.ErrNoSuccessfulImports) {
			// The scan imported nothing. Check whether the import can never
			// succeed, so the caller skips it instead of retrying.
			//
			// "Not in the library" is only possible when Radarr has no queue
			// entry for the download (a queue entry always points at a library
			// movie), and only when Radarr parsed the release name but found no
			// matching movie. A name it couldn't parse at all says nothing about
			// the library, so that case is retried and eventually fails loudly
			// with the output left in place.
			if !tracked {
				if _, lookupErr := c.getMovieByFilePath(ctx, filePath); errors.Is(lookupErr, medialib.ErrNotFound) &&
					!errors.Is(lookupErr, trackeddownload.ErrUnparseable) {
					slog.InfoContext(ctx, "radarr scan reported no imports and the release matches no movie in the library; skipping import",
						"file_path", filePath)

					return fmt.Errorf("import %q: %w", filePath, medialib.ErrNotFound)
				}
			}

			// If Radarr rejected the import because its existing file is
			// already as good or better ("not an upgrade"), the scan can never
			// succeed.
			if c.rejectedAsNotUpgrade(ctx, filePath, downloadClientID) {
				slog.InfoContext(ctx, "radarr scan reported no imports because the existing movie file is already an equal or better version; skipping import",
					"file_path", filePath)

				if tracked {
					c.removeFromQueue(ctx, download, filePath)
				}

				return fmt.Errorf("import %q: %w", filePath, medialib.ErrNotUpgrade)
			}

			// Otherwise fall through to the benign-race size post-check
			// documented on expectedSize above.
			if expectedSize > 0 {
				if size, ok := c.movieFileSize(ctx, filePath); ok && size == expectedSize {
					slog.InfoContext(ctx, "radarr scan reported no imports but movie file size matches local output; treating as success",
						"file_path", filePath, "size", size)

					return nil
				}
			}
		}

		return fmt.Errorf("wait for command for %q: %w", filePath, err)
	}

	return nil
}

// movieFileSize returns the size in bytes of the file Radarr currently has
// for the movie identified by filePath. The second return is false when
// the movie cannot be parsed, has no file, or any lookup fails — callers
// should treat that as "do not recover" so the original scan error remains
// in force.
func (c *Client) movieFileSize(ctx context.Context, filePath string) (int64, bool) {
	// getMovieByFilePath falls back to the containing folder name when the file
	// name is an unparseable hash; without that the race post-check could not
	// identify the movie and a benign race (Radarr imported our transcode
	// first) would surface as a spurious failure.
	movie, err := c.getMovieByFilePath(ctx, filePath)
	if err != nil {
		return 0, false
	}

	full, err := c.radarr.GetMovieByIDContext(ctx, movie.GetID())
	if err != nil || full == nil || !full.HasFile || full.MovieFile == nil {
		return 0, false
	}

	return full.MovieFile.Size, true
}

// rejectedAsNotUpgrade reports whether importing filePath is permanently
// rejected because the library already holds an equal or better file ("not an
// upgrade" / "not a Custom Format upgrade"). It asks Radarr's manual-import
// endpoint to evaluate the file fresh, so the rejection is detected whether or
// not a tracked download still exists in the queue — the queue record is gone
// once Radarr has finished processing a competing release for the same movie.
//
// downloadClientID, when set, is forwarded so Radarr can associate the file
// with its tracked download. API errors and an output that does not contain a
// matching, rejected entry return false so the caller falls back to its normal
// failure handling.
func (c *Client) rejectedAsNotUpgrade(ctx context.Context, filePath, downloadClientID string) bool {
	query := make(url.Values)
	query.Set("folder", filepath.Dir(filePath))
	query.Set("filterExistingFiles", "false")

	if downloadClientID != "" {
		query.Set("downloadId", downloadClientID)
	}

	// Radarr's GET /manualimport returns an array; starr's typed helper decodes
	// it into a single value, so request it raw into a slice instead.
	var items []struct {
		Path       string `json:"path"`
		Rejections []struct {
			Reason string `json:"reason"`
		} `json:"rejections"`
	}

	req := starr.Request{URI: radarrlib.APIver + "/manualimport", Query: query}
	if err := c.radarr.GetInto(ctx, req, &items); err != nil {
		return false
	}

	base := filepath.Base(filePath)

	for _, item := range items {
		if filepath.Base(item.Path) != base {
			continue
		}

		for _, rejection := range item.Rejections {
			if arrcommand.IsNotUpgradeRejection(rejection.Reason) {
				return true
			}
		}
	}

	return false
}

// fetchCommandStatus implements arrcommand.Fetcher. It hits Radarr's
// /command/{id} endpoint with a custom struct so the Result field
// (not exposed by starr's typed response) is decoded too.
func (c *Client) fetchCommandStatus(ctx context.Context, id int64) (arrcommand.Status, error) {
	var resp struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Result  string `json:"result"`
	}

	uri := path.Join(radarrlib.APIver, "command", strconv.FormatInt(id, 10))
	if err := c.radarr.GetInto(ctx, starr.Request{URI: uri}, &resp); err != nil {
		return arrcommand.Status{}, err
	}

	return arrcommand.Status{Status: resp.Status, Message: resp.Message, Result: resp.Result}, nil
}
