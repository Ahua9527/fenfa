package lancache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/openprx/fenfa/internal/client"
)

// Pending is a release published through this cache that is not in S3 yet.
// Its record stays until the upload succeeds or the server drops the release.
type Pending struct {
	ReleaseID string `json:"release_id"`
	SHA256    string `json:"sha256"`
}

func pendingPath(dir, releaseID string) (string, error) {
	if !strings.HasPrefix(releaseID, "rel_") || filepath.Base(releaseID) != releaseID {
		return "", fmt.Errorf("invalid release ID %q", releaseID)
	}
	return filepath.Join(dir, ".pending", releaseID+".json"), nil
}

func AddPending(dir string, p Pending) error {
	path, err := pendingPath(dir, p.ReleaseID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(p)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func RemovePending(dir, releaseID string) error {
	path, err := pendingPath(dir, releaseID)
	if err == nil {
		err = os.Remove(path)
	}
	return err
}

func ListPending(dir string) ([]Pending, error) {
	paths, err := filepath.Glob(filepath.Join(dir, ".pending", "rel_*.json"))
	if err != nil {
		return nil, err
	}
	out := make([]Pending, 0, len(paths))
	for _, path := range paths {
		p, err := readPending(path)
		if err != nil {
			log.Printf("[lan-cache] skip unreadable upload record %s", filepath.Base(path))
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func readPending(path string) (Pending, error) {
	var p Pending
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &p)
	}
	if err == nil && !ValidDigest(p.SHA256) {
		err = errors.New("invalid digest")
	}
	return p, err
}

// OriginError is an error response from the Fenfa server.
type OriginError struct {
	Status int
	Body   []byte
}

func (e *OriginError) Error() string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(e.Body, &env) == nil && env.Error.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, env.Error.Message)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

// PostJSON calls a cache endpoint of the Fenfa server and decodes the data of
// a successful response into out. token, when set, is the uploader's own
// Fenfa token. Errors from the server are *OriginError.
func PostJSON(ctx context.Context, hc *http.Client, origin string, key []byte, token, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+FeedToken(key))
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &OriginError{Status: resp.StatusCode, Body: raw}
	}
	if out == nil {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	return json.Unmarshal(env.Data, out)
}

// PendingMu is held while a pending release uploads to S3, and while
// re-signing replaces the file of one, so the two do not overlap.
var PendingMu sync.Mutex

// RunUploads uploads pending releases to S3 one at a time, on wake and every
// minute, until each succeeds or the server no longer needs it.
func RunUploads(ctx context.Context, dir, origin string, key []byte, wake <-chan struct{}) {
	hc := &http.Client{Timeout: 2 * time.Minute}
	parts := &client.Client{UploadHTTP: &http.Client{}}
	for {
		pending, err := ListPending(dir)
		if err != nil {
			log.Printf("[lan-cache] list uploads: %v", err)
		}
		for _, p := range pending {
			PendingMu.Lock()
			err := uploadPending(ctx, hc, parts, dir, origin, key, p)
			PendingMu.Unlock()
			if err != nil {
				log.Printf("[lan-cache] upload %s to S3: %v", p.ReleaseID, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(time.Minute):
		}
	}
}

func uploadPending(ctx context.Context, hc *http.Client, parts *client.Client, dir, origin string, key []byte, p Pending) error {
	// Read the record again: re-signing may have replaced the file since it was listed.
	path, err := pendingPath(dir, p.ReleaseID)
	if err == nil {
		p, err = readPending(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var start struct {
		Key      string `json:"key"`
		UploadID string `json:"upload_id"`
		PartSize int64  `json:"part_size"`
		Parts    []struct {
			URL string `json:"url"`
		} `json:"parts"`
	}
	err = PostJSON(ctx, hc, origin, key, "", "/internal/lan-cache/uploads/start", map[string]string{"release_id": p.ReleaseID}, &start)
	if gone(err) {
		return RemovePending(dir, p.ReleaseID)
	}
	if err != nil {
		return err
	}
	ref := map[string]any{"release_id": p.ReleaseID, "key": start.Key, "upload_id": start.UploadID}
	f, err := os.Open(filepath.Join(dir, p.SHA256))
	var etags []string
	if err == nil {
		var st os.FileInfo
		if st, err = f.Stat(); err == nil {
			etags, err = parts.UploadParts(ctx, f, st.Size(), start.PartSize, len(start.Parts), func(i int) string { return start.Parts[i].URL }, nil)
		}
		f.Close()
	}
	if err != nil {
		if abortErr := PostJSON(context.Background(), hc, origin, key, "", "/internal/lan-cache/uploads/abort", ref, nil); abortErr != nil {
			log.Printf("[lan-cache] abort upload of %s: %v", p.ReleaseID, abortErr)
		}
		return err
	}
	ref["etags"] = etags
	err = PostJSON(ctx, hc, origin, key, "", "/internal/lan-cache/uploads/complete", ref, nil)
	if err != nil && !gone(err) {
		return err
	}
	if err == nil {
		log.Printf("[lan-cache] %s is in S3", p.ReleaseID)
	}
	return RemovePending(dir, p.ReleaseID)
}

func gone(err error) bool {
	var origin *OriginError
	return errors.As(err, &origin) && origin.Status == http.StatusGone
}
