package archive

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"

	"github.com/zapier/kubechecks/pkg/vcs"
)

// HTTPError is returned when the archive server responds with a non-200 status code.
// It carries the status code so callers can make retry decisions without string parsing.
// Note: Body contains the raw response snippet and may include sensitive server data —
// it is intentionally kept out of user-facing PR comments and used only in internal logs.
type HTTPError struct {
	StatusCode int
	URL        string
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d %s - URL: %s - Response: %s",
		e.StatusCode, http.StatusText(e.StatusCode), e.URL, e.Body)
}

// staleLinkError marks a 403 or 404 from a pre-signed download link. The
// link may just have expired, and the next attempt asks for a fresh one, so
// it is retried.
type staleLinkError struct{ err error }

func (e *staleLinkError) Error() string { return e.err.Error() }
func (e *staleLinkError) Unwrap() error { return e.err }

// httpStatus returns the HTTP status behind a failed download: the download
// itself (HTTPError) or the VCS API call that asked for the link
// (vcs.StatusError).
func httpStatus(err error) (int, bool) {
	if httpErr, ok := errors.AsType[*HTTPError](err); ok {
		return httpErr.StatusCode, true
	}
	if statusErr, ok := errors.AsType[*vcs.StatusError](err); ok {
		return statusErr.StatusCode, true
	}
	return 0, false
}

// extractError wraps failures that occur during local zip extraction.
// These are never retriable — retrying the download won't fix zip corruption,
// path traversal violations, permission errors, or out-of-disk-space conditions.
type extractError struct{ err error }

func (e *extractError) Error() string { return e.err.Error() }
func (e *extractError) Unwrap() error { return e.err }

// Downloader handles downloading and extracting archives
type Downloader struct {
	httpClient *http.Client
}

// NewDownloader creates a new archive downloader
func NewDownloader() *Downloader {
	return &Downloader{
		httpClient: &http.Client{
			Timeout: 0, // No timeout, let context handle it
		},
	}
}

// DownloadAndExtract downloads an archive from URL and extracts it to targetDir
// Returns the path to the extracted directory
func (d *Downloader) DownloadAndExtract(ctx context.Context, archiveURL, targetDir string, authHeaders map[string]string) (string, error) {
	log.Debug().
		Caller().
		Str("url", redactURL(archiveURL)).
		Str("target_dir", targetDir).
		Msg("downloading and extracting archive")

	// Download archive
	zipData, err := d.download(ctx, archiveURL, authHeaders)
	if err != nil {
		return "", fmt.Errorf("failed to download archive: %w", err)
	}

	// Extract archive.
	// Note: extract() does not take a context — cancellation during extraction (a local
	// disk operation) is not supported and will run to completion regardless of ctx state.
	// Extraction failures are wrapped in extractError so isRetriableDownloadError can
	// distinguish them from transient download failures and skip retries.
	extractedPath, err := d.extract(zipData, targetDir)
	if err != nil {
		return "", &extractError{err: fmt.Errorf("failed to extract archive: %w", err)}
	}

	log.Info().
		Str("url", redactURL(archiveURL)).
		Str("extracted_path", extractedPath).
		Msg("archive downloaded and extracted successfully")

	return extractedPath, nil
}

// download downloads archive from URL
func (d *Downloader) download(ctx context.Context, archiveURL string, authHeaders map[string]string) ([]byte, error) {
	archiveDownloadTotal.Inc()
	timer := prometheus.NewTimer(archiveDownloadDuration)
	defer timer.ObserveDuration()

	// Create request
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
	if err != nil {
		archiveDownloadFailed.Inc()
		return nil, fmt.Errorf("failed to create request for %s", redactURL(archiveURL))
	}

	// Add authentication headers
	for key, value := range authHeaders {
		req.Header.Set(key, value)
	}

	// Execute request. The credentials are for the host the link names: a
	// redirect elsewhere (a pre-signed storage link, say) goes without them.
	// net/http drops only a few well-known headers, and only across domains.
	client := *d.httpClient
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if !sameOrigin(via[0].URL, next.URL) {
			for key := range authHeaders {
				next.Header.Del(key)
			}
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		archiveDownloadFailed.Inc()
		// The *url.Error carries the URL; keep a signed link's query out of logs.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			urlErr.URL = redactURL(urlErr.URL)
		}
		return nil, fmt.Errorf("failed to download archive: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Warn().Err(closeErr).Msg("failed to close response body")
		}
	}()

	// Log response details for debugging
	log.Debug().
		Caller().
		Str("url", redactURL(archiveURL)).
		Int("status_code", resp.StatusCode).
		Str("content_type", resp.Header.Get("Content-Type")).
		Int64("content_length", resp.ContentLength).
		Msg("received HTTP response")

	// Read response body first (needed for both success and error cases)
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		archiveDownloadFailed.Inc()
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	// Log actual data received (first 16 bytes as hex for debugging)
	previewLen := min(len(data), 16)
	log.Debug().
		Caller().
		Str("url", redactURL(archiveURL)).
		Int("bytes_read", len(data)).
		Str("first_bytes_hex", fmt.Sprintf("%x", data[:previewLen])).
		Msg("read response body")

	// Check status code
	if resp.StatusCode != http.StatusOK {
		archiveDownloadFailed.Inc()
		bodySnippet := string(data)
		if len(bodySnippet) > 500 {
			bodySnippet = bodySnippet[:500] + "..."
		}
		return nil, &HTTPError{StatusCode: resp.StatusCode, URL: redactURL(archiveURL), Body: bodySnippet}
	}

	archiveDownloadSuccess.Inc()
	archiveDownloadSizeBytes.Observe(float64(len(data)))

	log.Debug().
		Caller().
		Str("url", redactURL(archiveURL)).
		Int("size_bytes", len(data)).
		Msg("archive downloaded")

	return data, nil
}

// sameOrigin reports whether a redirect from "from" to "to" keeps the scheme,
// host and port.
func sameOrigin(from, to *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "http") {
			return "80"
		}
		return "443"
	}
	return strings.EqualFold(from.Scheme, to.Scheme) &&
		strings.EqualFold(from.Hostname(), to.Hostname()) &&
		port(from) == port(to)
}

// extract extracts zip archive to target directory
// Returns the path to the extracted content (strips top-level directory if present)
func (d *Downloader) extract(zipData []byte, targetDir string) (string, error) {
	archiveExtractTotal.Inc()
	timer := prometheus.NewTimer(archiveExtractDuration)
	defer timer.ObserveDuration()

	// Create temp file for zip data
	tmpFile, err := os.CreateTemp("", "kubechecks-archive-*.zip")
	if err != nil {
		archiveExtractFailed.Inc()
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	defer func() {
		if removeErr := os.Remove(tmpFile.Name()); removeErr != nil {
			log.Warn().Err(removeErr).Str("file", tmpFile.Name()).Msg("failed to remove temp file")
		}
	}()
	// Note: We explicitly close tmpFile below (before opening zip reader), so no defer close needed

	// Write zip data to temp file
	if _, err := tmpFile.Write(zipData); err != nil {
		archiveExtractFailed.Inc()
		return "", fmt.Errorf("failed to write zip data: %w", err)
	}

	// Close temp file so we can read it
	if err := tmpFile.Close(); err != nil {
		archiveExtractFailed.Inc()
		return "", fmt.Errorf("failed to close temp file: %w", err)
	}

	// Open zip file for reading
	zipReader, err := zip.OpenReader(tmpFile.Name())
	if err != nil {
		archiveExtractFailed.Inc()
		return "", fmt.Errorf("failed to open zip file: %w", err)
	}
	defer func() {
		if closeErr := zipReader.Close(); closeErr != nil {
			log.Warn().Err(closeErr).Msg("failed to close zip reader")
		}
	}()

	// Create target directory
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		archiveExtractFailed.Inc()
		return "", fmt.Errorf("failed to create target directory: %w", err)
	}

	// All writes go through an os.Root so no entry can escape targetDir,
	// whether via "..", an absolute path, or a symlink planted by an earlier entry.
	root, err := os.OpenRoot(targetDir)
	if err != nil {
		archiveExtractFailed.Inc()
		return "", fmt.Errorf("failed to open target directory: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			log.Warn().Err(closeErr).Msg("failed to close target directory")
		}
	}()

	// Track top-level directory (GitHub/GitLab archives have a top-level folder)
	var topLevelDir string
	fileCount := 0

	// Extract all files
	for _, file := range zipReader.File {
		fileCount++

		// Track top-level directory
		if topLevelDir == "" {
			parts := strings.SplitN(file.Name, "/", 2)
			if len(parts) > 0 && file.FileInfo().IsDir() {
				topLevelDir = parts[0]
			}
		}

		// Extract file
		if err := d.extractFile(file, root); err != nil {
			archiveExtractFailed.Inc()
			return "", fmt.Errorf("failed to extract file: %s: %w", file.Name, err)
		}
	}

	archiveExtractSuccess.Inc()

	log.Debug().
		Caller().
		Str("target_dir", targetDir).
		Int("file_count", fileCount).
		Str("top_level_dir", topLevelDir).
		Msg("archive extracted")

	// Return path to actual content (strip top-level directory)
	if topLevelDir != "" {
		return filepath.Join(targetDir, topLevelDir), nil
	}
	return targetDir, nil
}

// isRetriableDownloadError returns true if the error is transient and the download should be retried.
// Returns false for context cancellation, permanent HTTP errors (4xx except 404/429), or nil.
func isRetriableDownloadError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	// Local extraction failures (zip corruption, path traversal, disk full, permissions) are
	// never transient — the same archive would produce the same failure on retry.
	if _, ok := errors.AsType[*extractError](err); ok {
		return false
	}
	if errors.Is(err, vcs.ErrNoArchiveLink) {
		return false
	}
	if _, ok := errors.AsType[*staleLinkError](err); ok {
		return true
	}
	if sc, ok := httpStatus(err); ok {
		// 404: archive may not be ready on CDN yet; 429: rate limited; 5xx: transient server errors
		return sc == http.StatusNotFound ||
			sc == http.StatusTooManyRequests ||
			sc >= http.StatusInternalServerError
	}
	// Non-HTTP errors are network-level failures (connection refused, timeouts) — transient
	return true
}

// extractFile extracts a single file from zip archive
func (d *Downloader) extractFile(file *zip.File, root *os.Root) error {
	// Reject absolute paths and ".." components up front; root enforces the same
	// containment for every operation below.
	name := filepath.FromSlash(file.Name)
	if !filepath.IsLocal(name) {
		return fmt.Errorf("invalid file path (path traversal detected): %s", file.Name)
	}

	mode := file.Mode()

	// Create directory for file
	if mode.IsDir() {
		return root.MkdirAll(name, mode.Perm())
	}

	// Repository archives only need regular files; skip symlinks and other
	// special entries rather than materializing them.
	if !mode.IsRegular() {
		log.Debug().Caller().Str("file", file.Name).Str("mode", mode.String()).Msg("skipping non-regular archive entry")
		return nil
	}

	// Create parent directories
	if dir := filepath.Dir(name); dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}

	// Open file in zip
	srcFile, err := file.Open()
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := srcFile.Close(); closeErr != nil {
			log.Warn().Err(closeErr).Str("file", file.Name).Msg("failed to close source file")
		}
	}()

	// Create destination file
	dstFile, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := dstFile.Close(); closeErr != nil {
			log.Warn().Err(closeErr).Str("path", name).Msg("failed to close destination file")
		}
	}()

	// Copy contents
	if _, err := io.Copy(dstFile, srcFile); err != nil {
		return err
	}

	return nil
}

// redactURL is a download URL fit for logs and error messages: a pre-signed
// link carries its credential in the query string, so the query is left out.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable URL)"
	}
	if u.RawQuery != "" {
		u.RawQuery = "REDACTED"
	}
	u.User = nil
	return u.String()
}
