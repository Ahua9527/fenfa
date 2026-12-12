package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/openprx/fenfa/internal/client"
)

// When the server keeps upload receipts, every upload carries a request key,
// and the server records one release per key however often and by whichever
// path the upload is retried. So that running the same command again after a
// lost reply reuses the key, the key is saved on this machine before the
// upload starts and removed only once the upload is confirmed. A rerun first
// asks the server whether the key was recorded and uploads only if it was not.

var requestKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// publishKeySuffixLen is the length of what publishKey appends.
const publishKeySuffixLen = 13

// validRequestKey checks an --idempotency-key as the server does; one given
// empty, as an unset CI variable gives it, is refused too. maxLen leaves room
// for what publishKey appends.
func validRequestKey(f optionalStringFlag, maxLen int) error {
	if f.set && (!requestKeyPattern.MatchString(f.value) || len(f.value) > maxLen) {
		return &UsageError{Code: "INVALID_IDEMPOTENCY_KEY", Message: fmt.Sprintf("--idempotency-key must be 1-%d letters, digits or ._:-", maxLen)}
	}
	return nil
}

// publishKey is the request key of one artifact of a batch published with
// --idempotency-key key: several artifacts may go to one variant, and the
// server keeps one release per variant and key. It follows the file name, so
// a rerun gets the same key and another package under that name a 409.
func publishKey(key, filePath string) string {
	sum := sha256.Sum256([]byte(filepath.Base(filePath)))
	return key + ":" + hex.EncodeToString(sum[:])[:publishKeySuffixLen-1]
}

// pendingUpload is the saved request key of an upload that is not confirmed
// yet. path is "" for a key given with --idempotency-key, which is not saved.
type pendingUpload struct {
	path string
	Key  string `json:"request_key"`
	// The rest only helps a person reading the file.
	Server    string    `json:"server"`
	VariantID string    `json:"variant_id"`
	FileName  string    `json:"file_name"`
	StartedAt time.Time `json:"started_at"`
}

// done forgets the saved key once its upload is confirmed, so that uploading
// the same package again records a new release.
func (p *pendingUpload) done() error {
	if p == nil || p.path == "" {
		return nil
	}
	if err := os.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove saved upload request key: %w", err)
	}
	return nil
}

// uploadKeys gives the uploads of one command their request keys.
type uploadKeys struct {
	c        *client.Client
	receipts bool // the server keeps upload receipts
	server   string
	dir      string // where request keys are saved
}

// newUploadKeys asks the server whether it keeps upload receipts. A server
// that does not cannot take --idempotency-key.
func newUploadKeys(ctx context.Context, c *client.Client, conf *client.ResolvedConfig, explicit optionalStringFlag) (*uploadKeys, error) {
	cfg, err := c.UploadConfig(ctx)
	if err != nil {
		return nil, err
	}
	if explicit.set && !cfg.UploadReceipts {
		return nil, &UsageError{Code: "IDEMPOTENCY_UNSUPPORTED", Message: "this server does not keep upload receipts, so --idempotency-key cannot keep a retry from recording a second release; upgrade the server or drop the flag"}
	}
	return &uploadKeys{c: c, receipts: cfg.UploadReceipts, server: conf.Server, dir: filepath.Join(filepath.Dir(conf.ConfigPath), "pending-uploads")}, nil
}

// pendingPath is where the request key of req is saved. It names the same
// upload: same server, variant, package, file name and release fields.
func (k *uploadKeys) pendingPath(req *client.UploadRequest, sum string) string {
	id, _ := json.Marshal([]any{k.server, req.VariantID, sum, filepath.Base(req.FilePath), req.Smart, req.Version, req.Build, req.Channel, req.MinOS, req.Changelog})
	idSum := sha256.Sum256(id)
	return filepath.Join(k.dir, hex.EncodeToString(idSum[:16])+".json")
}

// prepare gives req a request key: explicitKey if set, else the one saved
// for this upload by an earlier run, else a new one, saved now. When a saved
// key was already used, it asks the server first and returns the release it
// recorded, in which case nothing is to be uploaded. An explicit key is not
// looked up, since it may have been used for another package: the upload is
// sent, and the server replays the release recorded for the same request or
// refuses a different one (409). It returns the pending upload to confirm
// with done once the upload succeeds.
//
// Without receipts req gets no key, but an upload whose key an earlier run
// saved is refused: that run may have recorded it, and nothing can tell.
func (k *uploadKeys) prepare(ctx context.Context, req *client.UploadRequest, explicitKey string) (*client.UploadResult, *pendingUpload, error) {
	if !k.receipts {
		if entries, _ := os.ReadDir(k.dir); len(entries) == 0 {
			return nil, nil, nil
		}
		sum, err := fileSHA256(req.FilePath)
		if err != nil {
			return nil, nil, err
		}
		if path := k.pendingPath(req, sum); fileExists(path) {
			return nil, nil, &client.APIError{StatusCode: http.StatusConflict, Code: "UNCONFIRMED_UPLOAD", Message: fmt.Sprintf(
				"an earlier run of this upload ended with an unknown result and its request key is saved in %s, but this server no longer keeps upload receipts, so it cannot tell whether that run recorded a release. Check `fenfa release list <product>`; only if the release is not there, delete that file and run the command again", path)}
		}
		return nil, nil, nil
	}
	sum, err := fileSHA256(req.FilePath)
	if err != nil {
		return nil, nil, err
	}
	req.SourceSHA256 = sum
	if explicitKey != "" {
		req.RequestKey = explicitKey
		return nil, &pendingUpload{Key: explicitKey}, nil
	}

	p := &pendingUpload{path: k.pendingPath(req, sum)}
	raw, err := os.ReadFile(p.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, p); err != nil || !requestKeyPattern.MatchString(p.Key) {
			return nil, nil, fmt.Errorf("read saved upload request key %s: unreadable; delete the file only if no earlier run of this upload may have recorded a release", p.path)
		}
		req.RequestKey = p.Key
		res, err := recordedUpload(ctx, k.c, req)
		if isAPIStatus(err, 410, nil) {
			// That release was deleted: this upload is over, and running it again records a new one.
			if dErr := p.done(); dErr != nil {
				return nil, nil, dErr
			}
		}
		return res, p, err
	case !errors.Is(err, os.ErrNotExist):
		return nil, nil, fmt.Errorf("read saved upload request key: %w", err)
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, nil, err
	}
	p.Key, p.Server, p.VariantID, p.FileName, p.StartedAt = "cli-"+hex.EncodeToString(b), k.server, req.VariantID, filepath.Base(req.FilePath), time.Now().UTC()
	if err := savePendingUpload(p); err != nil {
		return nil, nil, err
	}
	req.RequestKey = p.Key
	return nil, p, nil
}

// recordedUpload returns the release the server recorded for req's request
// key, or nil when it recorded none and the upload should be sent. The key
// was saved for exactly this upload, so a release recorded for it is this
// upload's. When that release was deleted, it fails with 410.
func recordedUpload(ctx context.Context, c *client.Client, req *client.UploadRequest) (*client.UploadResult, error) {
	res, err := c.UploadReceipt(ctx, req.VariantID, req.RequestKey)
	var apiErr *client.APIError
	switch {
	case isAPIStatus(err, 404, nil):
		return nil, nil
	case isAPIStatus(err, 410, &apiErr):
		return nil, &client.APIError{StatusCode: 410, Code: apiErr.Code, Message: apiErr.Message + "; an earlier run of this upload recorded it. Run the command again to upload the package as a new release"}
	}
	return res, err
}

// savePendingUpload writes p like the CLI config: private, replaced atomically.
func savePendingUpload(p *pendingUpload) error {
	if err := os.MkdirAll(filepath.Dir(p.path), 0o700); err != nil {
		return fmt.Errorf("save upload request key: %w", err)
	}
	data, _ := json.MarshalIndent(p, "", "  ")
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("save upload request key: %w", err)
	}
	if err := os.Rename(tmp, p.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save upload request key: %w", err)
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// uploadFailed explains an upload error. A server or cache that took the file
// may have recorded the release before the reply was lost, so unless the
// server rejected the upload (4xx) or the cache says it recorded it
// (LAN_QUEUE_FAILED, which says what to do), say how to retry without a
// second release.
func uploadFailed(err error, p *pendingUpload) error {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 || apiErr.Code == "LAN_QUEUE_FAILED") {
		return err
	}
	hint := "the result is unknown: the release may have been recorded. This server does not keep upload receipts, so running the command again may record a second release; check `fenfa release list <product>` first"
	switch {
	case p != nil && p.path == "":
		hint = "the result is unknown: the release may have been recorded. Run the command again with the same --idempotency-key: the server then answers with that release instead of recording a second one"
	case p != nil:
		hint = "the result is unknown: the release may have been recorded. Its request key is saved: run the same command again; it reports that release if it was recorded and uploads otherwise"
	}
	if apiErr != nil {
		return &client.APIError{StatusCode: apiErr.StatusCode, Code: apiErr.Code, Message: apiErr.Message + "; " + hint}
	}
	return fmt.Errorf("%w; %s", err, hint)
}
