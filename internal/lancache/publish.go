package lancache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
	return doJSON(hc, req, key, token, out)
}

// GetJSON is PostJSON for a GET request.
func GetJSON(ctx context.Context, hc *http.Client, origin string, key []byte, token, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+path, nil)
	if err != nil {
		return err
	}
	return doJSON(hc, req, key, token, out)
}

func doJSON(hc *http.Client, req *http.Request, key []byte, token string, out any) error {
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

// PendingMu is held while a pending release uploads to S3, while re-signing
// replaces the file of one, and while lost records are queued again, so none
// of these overlap.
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
	// The server takes the upload only while sha256 is the release's file,
	// so a record left with a file the release no longer has cannot make it
	// public. It answers 410 then, and the sync queues the current file.
	err = PostJSON(ctx, hc, origin, key, "", "/internal/lan-cache/uploads/start", map[string]string{"release_id": p.ReleaseID, "sha256": p.SHA256}, &start)
	if gone(err) {
		log.Printf("[lan-cache] %s no longer waits for file %s: %v", p.ReleaseID, p.SHA256, err)
		return RemovePending(dir, p.ReleaseID)
	}
	if err != nil {
		return err
	}
	ref := map[string]any{"release_id": p.ReleaseID, "sha256": p.SHA256, "key": start.Key, "upload_id": start.UploadID}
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

// LANOnlyPath lists the server's LAN-only releases, LANOnlyPageSize at a time
// in ID order: GET LANOnlyPath?after=<last release ID of the previous page>.
const LANOnlyPath = "/internal/lan-cache/lan-only"

const LANOnlyPageSize = 500

// LANOnly is a release published through the cache and not in S3 yet, with
// the digest and size of its current signed file.
type LANOnly struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// errNoLANOnlyList means the server is older than LANOnlyPath.
var errNoLANOnlyList = errors.New("the server cannot list LAN-only releases")

var requeues atomic.Bool

// Requeues reports whether the server answered the last LAN-only list, so
// this cache queues a release whose upload record is missing by itself.
func Requeues() bool { return requeues.Load() }

// queueLANOnly gives an upload record back to each LAN-only release that has
// none, when this cache holds its file with the digest the server has now: the
// server recorded the release but its reply to the cache was lost. It returns
// the digests of all LAN-only releases, whose files must stay.
func queueLANOnly(ctx context.Context, hc *http.Client, dir, origin string, key []byte) (map[string]bool, error) {
	// Held while listing too: re-signing changes the digest of a LAN-only
	// release only while it holds the lock, so the list stays current. While
	// an upload holds it, which can take long, the list only keeps files and
	// a later sync queues the releases.
	locked := PendingMu.TryLock()
	if locked {
		defer PendingMu.Unlock()
	}
	var all []LANOnly
	for after := ""; ; {
		var page struct {
			Releases []LANOnly `json:"releases"`
		}
		pageCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := GetJSON(pageCtx, hc, origin, key, "", LANOnlyPath+"?after="+url.QueryEscape(after), &page)
		cancel()
		var originErr *OriginError
		if errors.As(err, &originErr) && originErr.Status == http.StatusNotFound {
			requeues.Store(false)
			return nil, errNoLANOnlyList
		}
		if err != nil {
			return nil, err
		}
		all = append(all, page.Releases...)
		if len(page.Releases) < LANOnlyPageSize {
			break
		}
		after = page.Releases[len(page.Releases)-1].ID
	}
	requeues.Store(true)
	pending, err := ListPending(dir)
	if err != nil {
		return nil, err
	}
	queued := make(map[string]bool, len(pending))
	for _, p := range pending {
		queued[p.ReleaseID] = true
	}
	keep := make(map[string]bool, len(all))
	for _, r := range all {
		if !ValidDigest(r.SHA256) {
			continue
		}
		keep[r.SHA256] = true
		if !locked || queued[r.ID] || !holdsFile(dir, r) {
			continue
		}
		if err := AddPending(dir, Pending{ReleaseID: r.ID, SHA256: r.SHA256}); err != nil {
			log.Printf("[lan-cache] queue %s for S3: %v", r.ID, err)
			continue
		}
		log.Printf("[lan-cache] queued %s for S3 again", r.ID)
	}
	return keep, nil
}

// holdsFile reports whether the cache has r's file with r's size and digest.
func holdsFile(dir string, r LANOnly) bool {
	f, err := os.Open(filepath.Join(dir, r.SHA256))
	if err != nil {
		return false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() != r.Size {
		return false
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return false
	}
	if hex.EncodeToString(hash.Sum(nil)) != r.SHA256 {
		log.Printf("[lan-cache] file of %s does not match its SHA-256; not queued for S3", r.ID)
		return false
	}
	return true
}
