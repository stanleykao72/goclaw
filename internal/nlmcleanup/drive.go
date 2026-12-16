package nlmcleanup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const driveFilesURL = "https://www.googleapis.com/drive/v3/files"

const (
	mimeFolder = "application/vnd.google-apps.folder"
	mimeText   = "text/plain"

	httpTimeout  = 60 * time.Second
	listPageSize = 1000
	maxRetries   = 6
	retryMax     = 20 * time.Second
)

// TokenSource yields a valid Google access token. nlmdoc.TokenSource satisfies
// it, so the service's own rclone-brokered credentials are reused (this
// package never reads credential files itself).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate()
}

type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// DriveClient is the Drive-API-backed Drive. It can read, list, export and
// move to trash. It has NO permanent-delete or create method.
type DriveClient struct {
	tokens    TokenSource
	http      httpDoer
	retryBase time.Duration
}

// NewDriveClient builds a client. A nil http client uses http.DefaultClient.
func NewDriveClient(tokens TokenSource, client httpDoer) *DriveClient {
	if client == nil {
		// Never http.DefaultClient: it has no timeout, so a stalled connection
		// would block the run forever.
		client = &http.Client{Timeout: httpTimeout}
	}
	return &DriveClient{tokens: tokens, http: client, retryBase: 2 * time.Second}
}

func driveQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}

type driveErrBody struct {
	Error struct {
		Status string `json:"status"`
		Errors []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

// ErrQuotaExhausted marks a Drive quota that retrying cannot fix (daily limit,
// project quota). Callers must stop the run on it.
var ErrQuotaExhausted = errors.New("drive quota exhausted")

// isQuotaExhausted detects the non-retriable quota 403s (distinct from the
// per-minute rate limit handled by isRateLimited).
func isQuotaExhausted(status int, body []byte) bool {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return false
	}
	var e driveErrBody
	if json.Unmarshal(body, &e) != nil {
		return false
	}
	for _, s := range e.Error.Errors {
		switch s.Reason {
		case "dailyLimitExceeded", "dailyLimitExceededUnreg", "quotaExceeded", "teamDriveFileLimitExceeded":
			return true
		}
	}
	return false
}

func isRateLimited(status int, body []byte) bool {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return false
	}
	var e driveErrBody
	if json.Unmarshal(body, &e) != nil {
		return false
	}
	if strings.Contains(strings.ToUpper(e.Error.Status), "RATE_LIMIT_EXCEEDED") {
		return true
	}
	for _, s := range e.Error.Errors {
		if s.Reason == "rateLimitExceeded" || s.Reason == "userRateLimitExceeded" {
			return true
		}
	}
	return false
}

// do sends an authenticated request, retrying rate limits with backoff and
// re-brokering the token once on 401. bodyFn builds a fresh body per attempt.
func (c *DriveClient) do(ctx context.Context, method, rawURL string, body []byte, contentType string) ([]byte, error) {
	var lastErr error
	reauthed := false
	for attempt := 0; attempt <= maxRetries; attempt++ {
		tok, err := c.tokens.Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("acquire token: %w", err)
		}
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = err
			if !c.sleep(ctx, attempt) {
				return nil, lastErr
			}
			continue
		}
		b, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			// A body read that fails (connection reset mid-stream) or comes up
			// short must never look like a successful, possibly-empty export.
			if readErr != nil {
				return nil, fmt.Errorf("drive %s: read body: %w", method, readErr)
			}
			if resp.ContentLength >= 0 && int64(len(b)) != resp.ContentLength {
				return nil, fmt.Errorf("drive %s: body length %d != Content-Length %d", method, len(b), resp.ContentLength)
			}
			return b, nil
		}
		if isQuotaExhausted(resp.StatusCode, b) {
			return nil, fmt.Errorf("drive %s: status %d: %w", method, resp.StatusCode, ErrQuotaExhausted)
		}
		if resp.StatusCode == http.StatusUnauthorized && !reauthed {
			reauthed = true
			c.tokens.Invalidate()
			continue
		}
		if isRateLimited(resp.StatusCode, b) {
			lastErr = fmt.Errorf("drive rate limited (%d)", resp.StatusCode)
			if !c.sleep(ctx, attempt) {
				return nil, lastErr
			}
			continue
		}
		// Do not echo the response body into the error: it may carry request echo.
		return nil, &StatusError{Method: method, Status: resp.StatusCode}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("drive request exhausted retries")
	}
	return nil, lastErr
}

// StatusError is a non-retryable HTTP failure from Drive. It carries only the
// method and status (never the response body).
type StatusError struct {
	Method string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("drive %s: status %d", e.Method, e.Status) }

// IsNotFound reports whether err is a Drive 404.
func IsNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == http.StatusNotFound
}

func (c *DriveClient) sleep(ctx context.Context, attempt int) bool {
	if attempt >= maxRetries {
		return false
	}
	d := c.retryBase * (1 << attempt)
	if d > retryMax {
		d = retryMax
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type fileList struct {
	NextPageToken string `json:"nextPageToken"`
	Files         []struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		MimeType     string `json:"mimeType"`
		CreatedTime  string `json:"createdTime"`
		ModifiedTime string `json:"modifiedTime"`
	} `json:"files"`
}

// FindFolderPath resolves a nested folder path under My Drive WITHOUT creating
// anything. found=false when any level is missing.
func (c *DriveClient) FindFolderPath(ctx context.Context, path []string) (string, bool, error) {
	parent := "root"
	for _, name := range path {
		q := fmt.Sprintf("name = %s and mimeType = %s and trashed = false and %s in parents",
			driveQuote(name), driveQuote(mimeFolder), driveQuote(parent))
		u := driveFilesURL + "?" + url.Values{"q": {q}, "fields": {"files(id,name)"}}.Encode()
		b, err := c.do(ctx, http.MethodGet, u, nil, "")
		if err != nil {
			return "", false, err
		}
		var list fileList
		if err := json.Unmarshal(b, &list); err != nil {
			return "", false, fmt.Errorf("decode folder lookup: %w", err)
		}
		if len(list.Files) == 0 {
			return "", false, nil
		}
		parent = list.Files[0].ID
	}
	return parent, parent != "root", nil
}

// ListFolder lists one page of non-trashed direct children of folderID.
func (c *DriveClient) ListFolder(ctx context.Context, folderID, pageToken string) ([]File, string, error) {
	q := fmt.Sprintf("%s in parents and trashed = false", driveQuote(folderID))
	v := url.Values{
		"q":        {q},
		"fields":   {"nextPageToken,files(id,name,mimeType,createdTime,modifiedTime)"},
		"pageSize": {fmt.Sprint(listPageSize)},
		"orderBy":  {"createdTime"},
	}
	if pageToken != "" {
		v.Set("pageToken", pageToken)
	}
	b, err := c.do(ctx, http.MethodGet, driveFilesURL+"?"+v.Encode(), nil, "")
	if err != nil {
		return nil, "", err
	}
	var list fileList
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, "", fmt.Errorf("decode file list: %w", err)
	}
	out := make([]File, 0, len(list.Files))
	for _, f := range list.Files {
		created, _ := time.Parse(time.RFC3339, f.CreatedTime)
		modified, _ := time.Parse(time.RFC3339, f.ModifiedTime)
		out = append(out, File{ID: f.ID, Name: f.Name, MimeType: f.MimeType, Created: created, Modified: modified})
	}
	return out, list.NextPageToken, nil
}

// GetMeta fetches live metadata for one file, including trashed state.
func (c *DriveClient) GetMeta(ctx context.Context, fileID string) (File, error) {
	u := driveFilesURL + "/" + url.PathEscape(fileID) + "?" + url.Values{"fields": {"id,name,mimeType,createdTime,modifiedTime,trashed"}}.Encode()
	b, err := c.do(ctx, http.MethodGet, u, nil, "")
	if err != nil {
		return File{}, err
	}
	var f struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		MimeType     string `json:"mimeType"`
		CreatedTime  string `json:"createdTime"`
		ModifiedTime string `json:"modifiedTime"`
		Trashed      bool   `json:"trashed"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return File{}, fmt.Errorf("decode file metadata: %w", err)
	}
	created, _ := time.Parse(time.RFC3339, f.CreatedTime)
	modified, _ := time.Parse(time.RFC3339, f.ModifiedTime)
	return File{ID: f.ID, Name: f.Name, MimeType: f.MimeType, Created: created, Modified: modified, Trashed: f.Trashed}, nil
}

// ExportText exports a Google Doc as text/plain (the BOM, if any, is left for
// the caller; isBlank ignores it).
func (c *DriveClient) ExportText(ctx context.Context, fileID string) (string, error) {
	u := driveFilesURL + "/" + url.PathEscape(fileID) + "/export?" + url.Values{"mimeType": {mimeText}}.Encode()
	b, err := c.do(ctx, http.MethodGet, u, nil, "")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Untrash moves a file back out of the Drive trash. It sends exactly
// {"trashed":false} and nothing else.
func (c *DriveClient) Untrash(ctx context.Context, fileID string) error {
	u := driveFilesURL + "/" + url.PathEscape(fileID) + "?" + url.Values{"fields": {"id"}}.Encode()
	_, err := c.do(ctx, http.MethodPatch, u, []byte(`{"trashed":false}`), "application/json")
	return err
}

// Trash moves a file to the Drive trash (recoverable). It sends exactly
// {"trashed":true} and nothing else.
func (c *DriveClient) Trash(ctx context.Context, fileID string) error {
	u := driveFilesURL + "/" + url.PathEscape(fileID) + "?" + url.Values{"fields": {"id"}}.Encode()
	_, err := c.do(ctx, http.MethodPatch, u, []byte(`{"trashed":true}`), "application/json")
	return err
}
