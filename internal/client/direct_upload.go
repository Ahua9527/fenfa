package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// errDirectUnavailable means the server cannot take direct uploads: it is an
// older version or does not store packages in S3.
var errDirectUnavailable = errors.New("direct upload unavailable")

const (
	directPartWorkers  = 4
	directPartAttempts = 3
	directPollInterval = 3 * time.Second
	// directPollRetries rides out about two minutes of failed status checks,
	// such as a server restart while it processes the package.
	directPollRetries = 40
)

type directUploadStart struct {
	Upload struct {
		ID       string `json:"id"`
		PartSize int64  `json:"part_size"`
		Parts    []struct {
			Number int    `json:"number"`
			URL    string `json:"url"`
		} `json:"parts"`
	} `json:"upload"`
}

type directUploadStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Status  int    `json:"status"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result *UploadResult `json:"result"`
}

// directUpload sends the package straight to the server's S3 bucket, then
// waits while the server processes it.
func (c *Client) directUpload(ctx context.Context, req UploadRequest) (*UploadResult, error) {
	if c.BaseURL == "" {
		return nil, errDirectUnavailable
	}
	f, err := os.Open(req.FilePath)
	if err != nil {
		return nil, fmt.Errorf("open file %s: %w", req.FilePath, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat file %s: %w", req.FilePath, err)
	}
	body := map[string]any{
		"variant_id": req.VariantID, "file_name": filepath.Base(req.FilePath), "size": st.Size(), "smart": req.Smart,
		"version": req.Version, "build": req.Build, "channel": req.Channel, "min_os": req.MinOS, "changelog": req.Changelog,
	}
	if req.RequestKey != "" {
		body["request_key"], body["source_sha256"] = req.RequestKey, req.SourceSHA256
	}
	// A request key that already has a release gets that release back instead
	// of an upload to start.
	var start struct {
		directUploadStart
		UploadResult
	}
	err = c.doJSON(ctx, http.MethodPost, "/admin/api/uploads", nil, body, &start)
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.Code == "DIRECT_UPLOAD_UNAVAILABLE") {
		return nil, errDirectUnavailable
	}
	if err != nil {
		return nil, err
	}
	if start.Replayed {
		return &start.UploadResult, nil
	}
	up := start.Upload
	etags, err := c.UploadParts(ctx, f, st.Size(), up.PartSize, len(up.Parts), func(i int) string { return up.Parts[i].URL }, req.OnProgress)
	if err != nil {
		return nil, err
	}
	parts := make([]map[string]any, len(etags))
	for i, etag := range etags {
		parts[i] = map[string]any{"number": i + 1, "etag": etag}
	}
	var status directUploadStatus
	if err := c.doJSON(ctx, http.MethodPost, "/admin/api/uploads/"+url.PathEscape(up.ID)+"/complete", nil, map[string]any{"parts": parts}, &status); err != nil {
		return nil, err
	}
	return c.waitDirectUpload(ctx, status)
}

// UploadParts PUTs each part to its presigned URL, a few at a time, and
// returns the ETags in part order.
func (c *Client) UploadParts(ctx context.Context, f *os.File, size, partSize int64, count int, partURL func(int) string, onProgress func(sent, total int64)) ([]string, error) {
	var mu sync.Mutex
	var sent int64
	report := func(delta int64) {
		if onProgress != nil {
			mu.Lock()
			sent += delta
			onProgress(sent, size)
			mu.Unlock()
		}
	}
	etags := make([]string, count)
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(directPartWorkers)
	for i := range count {
		g.Go(func() error {
			offset := int64(i) * partSize
			etag, err := c.putPart(ctx, io.NewSectionReader(f, offset, min(partSize, size-offset)), partURL(i), report)
			if err != nil {
				return &APIError{Code: "S3_UPLOAD_FAILED", Message: fmt.Sprintf("upload part %d of %d: %v", i+1, count, err)}
			}
			etags[i] = etag
			return nil
		})
	}
	return etags, g.Wait()
}

// putPart uploads one part, retrying a failed attempt twice.
func (c *Client) putPart(ctx context.Context, part *io.SectionReader, partURL string, report func(int64)) (string, error) {
	hc := c.UploadHTTP
	if hc == nil {
		hc = c.HTTP
	}
	var lastErr error
	for attempt := range directPartAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		body := &countingReader{r: io.NewSectionReader(part, 0, part.Size()), report: report}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, body)
		if err != nil {
			return "", err
		}
		req.ContentLength = part.Size()
		resp, err := hc.Do(req)
		if err == nil {
			detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if etag := resp.Header.Get("ETag"); resp.StatusCode == http.StatusOK && etag != "" {
				return etag, nil
			}
			err = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
		}
		report(-body.n)
		lastErr = err
	}
	return "", lastErr
}

// waitDirectUpload polls until the server has processed the package.
func (c *Client) waitDirectUpload(ctx context.Context, s directUploadStatus) (*UploadResult, error) {
	retries := 0
	for {
		switch s.Status {
		case "done":
			if s.Result == nil {
				return nil, &APIError{StatusCode: http.StatusNotFound, Code: "RELEASE_NOT_FOUND", Message: "the release was deleted after it was processed"}
			}
			return s.Result, nil
		case "failed":
			return nil, &APIError{StatusCode: s.Error.Status, Code: s.Error.Code, Message: s.Error.Message}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(directPollInterval):
		}
		var next directUploadStatus
		err := c.doJSON(ctx, http.MethodGet, "/admin/api/uploads/"+url.PathEscape(s.ID), nil, nil, &next)
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == 0 || apiErr.StatusCode >= 500) && retries < directPollRetries {
			retries++
			continue
		}
		if err != nil {
			return nil, err
		}
		retries, s = 0, next
	}
}

type countingReader struct {
	r      io.Reader
	n      int64
	report func(int64)
}

func (r *countingReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	if n > 0 {
		r.n += int64(n)
		r.report(int64(n))
	}
	return n, err
}
