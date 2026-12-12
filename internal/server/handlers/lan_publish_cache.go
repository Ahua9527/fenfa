package handlers

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openprx/fenfa/internal/lancache"
	"github.com/openprx/fenfa/internal/store"
)

// LANPublishHandler runs on the office cache. It takes the same /upload and
// /smart-upload requests as the server, processes the package here with the
// server's signing materials, stores it in dir and records it on the server
// as a LAN-only release; the upload to S3 follows in the background (wake).
// Other requests go to files.
func LANPublishHandler(dir, origin string, key []byte, wake chan<- struct{}, files http.Handler) http.Handler {
	pub := &lanPublisher{dir: dir, origin: origin, key: key, wake: wake, hc: &http.Client{Timeout: 2 * time.Minute}}
	r := gin.New()
	r.Use(gin.Recovery(), func(c *gin.Context) {
		// Answers the uploader's probe (HEAD /) too: this cache passes on
		// request_key and source_sha256 when the server keeps upload receipts.
		c.Header("X-Fenfa-Upload-Receipts", "1")
	})
	r.POST("/upload", pub.upload(false))
	r.POST("/smart-upload", pub.upload(true))
	r.NoRoute(gin.WrapH(files))
	return r
}

type lanPublisher struct {
	dir, origin string
	key         []byte
	wake        chan<- struct{}
	hc          *http.Client
}

// call posts to the server for the uploader (a GET when body is nil). On
// failure it answers the uploader with the server's error, or with failStatus
// and failCode when the server could not be reached.
func (p *lanPublisher) call(c *gin.Context, path string, body, out any, failStatus int, failCode string) bool {
	ctx, token := c.Request.Context(), c.GetHeader("X-Auth-Token")
	var err error
	if body == nil {
		err = lancache.GetJSON(ctx, p.hc, p.origin, p.key, token, path, out)
	} else {
		err = lancache.PostJSON(ctx, p.hc, p.origin, p.key, token, path, body, out)
	}
	var origin *lancache.OriginError
	switch {
	case err == nil:
		return true
	case errors.As(err, &origin):
		c.Data(origin.Status, "application/json", origin.Body)
	default:
		log.Printf("[lan-publish] %s: %v", path, err)
		errJSON(c, failStatus, failCode, "could not reach the Fenfa server")
	}
	return false
}

func (p *lanPublisher) upload(smart bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader("X-Auth-Token") == "" {
			errJSON(c, http.StatusUnauthorized, "UNAUTHORIZED", "missing token")
			return
		}
		file, err := c.FormFile("app_file")
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing app_file")
			return
		}
		ctx := c.Request.Context()
		request, ok := p.request(c, smart, file)
		if !ok {
			return
		}
		body := gin.H{"variant_id": c.PostForm("variant_id"), "file_name": file.Filename}
		if request != nil {
			body["request"] = request
		}
		var answer json.RawMessage
		var prep lanPublishPrepared
		// Nothing is recorded yet, so the uploader can still upload another way.
		if !p.call(c, "/admin/api/lan-publish/prepare", body, &answer, http.StatusConflict, lanPublishUnavailable) {
			return
		}
		if replayed(answer) {
			okJSON(c, http.StatusOK, answer)
			return
		}
		if err := json.Unmarshal(answer, &prep); err != nil {
			errJSON(c, http.StatusConflict, lanPublishUnavailable, "invalid answer from the Fenfa server")
			return
		}
		work, err := os.MkdirTemp(p.dir, ".publish-")
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "IO", err.Error())
			return
		}
		defer os.RemoveAll(work)
		ext := detectFileExt(file.Filename)
		name := safeUploadFilename(file.Filename, ext)
		path := filepath.Join(work, name)
		if err := c.SaveUploadedFile(file, path); err != nil {
			errJSON(c, http.StatusInternalServerError, "IO", err.Error())
			return
		}
		if requiresZipMagic(ext) && !hasZipMagicFile(path) {
			errJSON(c, http.StatusBadRequest, "BAD_FILE", "invalid archive")
			return
		}
		params := plainUploadParams(prep.Target, formUploadFields(c))
		if smart {
			parsed, err := parsePackage(ext, path, file.Filename, file.Size)
			if err != nil {
				errJSON(c, http.StatusBadRequest, "PARSE_ERROR", err.Error())
				return
			}
			params = smartUploadParams(prep.Target, formUploadFields(c), parsed)
			name = smartUploadFilename(file.Filename, params.Version, ext)
		}

		notarized, err := p.sign(c, prep, params, path)
		if errors.Is(err, errNotNotarized) {
			errJSON(c, http.StatusUnprocessableEntity, "NOT_NOTARIZED", err.Error())
			return
		}
		if err != nil {
			errJSON(c, http.StatusUnprocessableEntity, "SIGNING_FAILED", err.Error())
			return
		}
		sha, size, err := hashReleaseFile(path)
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "IO", err.Error())
			return
		}
		commit := lanPublishCommit{
			VariantID: params.VariantID, FileName: name, Identifier: params.Identifier, Version: params.Version,
			Build: params.Build, Channel: params.Channel, MinOS: params.MinOS, Changelog: params.Changelog,
			SHA256: sha, Size: size, Notarized: notarized, Icon: extractUploadIcon(ctx, params, path, ext),
			ClientIP: c.ClientIP(), UserAgent: c.Request.UserAgent(), Request: request,
		}
		if params.Platform == "ios" {
			commit.Profile, commit.DeviceFamily = readEmbeddedProfile(path), readIPADeviceFamily(path)
		}
		// Keep the file before recording the release, so a recorded release is
		// always here. A file no release uses is removed by the next sync.
		dst := filepath.Join(p.dir, sha)
		now := time.Now()
		if err := os.Rename(path, dst); err != nil || os.Chtimes(dst, now, now) != nil {
			errJSON(c, http.StatusInternalServerError, "IO", "could not store the package in the cache")
			return
		}
		var result json.RawMessage
		// The release may have been recorded even if the reply was lost, so
		// the uploader must not upload it again another way.
		if !p.call(c, "/admin/api/lan-publish/commit", commit, &result, http.StatusBadGateway, "ORIGIN_UNREACHABLE") {
			return
		}
		if replayed(result) {
			// The release is an earlier upload of this request, recorded with
			// its own signed file; queueing this one would make S3 get other
			// bytes. A lost record of that upload is queued again by the sync.
			okJSON(c, http.StatusOK, result)
			return
		}
		var created struct {
			Release struct {
				ID string `json:"id"`
			} `json:"release"`
		}
		err = json.Unmarshal(result, &created)
		if err == nil {
			err = lancache.AddPending(p.dir, lancache.Pending{ReleaseID: created.Release.ID, SHA256: sha})
		}
		if err != nil {
			// The release is recorded but will not reach S3, so it stays
			// office-only. Not an answer the uploader falls back on, as
			// uploading again would record a second release.
			log.Printf("[lan-publish] could not queue %s for S3: %v", created.Release.ID, err)
			msg := "release %[1]s was recorded and can be installed in the office, but the office cache could not queue its upload to S3 (%[2]v), so it will not become public. Do not upload it again: fix the cache's storage, then delete the release and upload it again"
			if lancache.Requeues() {
				msg = "release %[1]s was recorded and can be installed in the office, but the office cache could not queue its upload to S3 (%[2]v), so it is not public yet. Do not upload it again or delete it: once the cache's storage works, the cache queues it by itself on its next sync, and its log shows \"queued %[1]s for S3 again\""
			}
			errJSON(c, http.StatusInternalServerError, "LAN_QUEUE_FAILED", fmt.Sprintf(msg, created.Release.ID, err))
			return
		}
		select {
		case p.wake <- struct{}{}:
		default:
		}
		okJSON(c, http.StatusCreated, result)
	}
}

// request returns what the uploader asked for when it sent a request key and
// the server keeps upload receipts, after checking that the package is the one
// it names. It is nil otherwise, and the upload works as before.
func (p *lanPublisher) request(c *gin.Context, smart bool, file *multipart.FileHeader) (*uploadRequest, bool) {
	req := formUploadRequest(c, smart)
	if req.RequestKey == "" {
		return nil, true
	}
	var cfg struct {
		UploadReceipts bool `json:"upload_receipts"`
	}
	if !p.call(c, "/admin/api/upload-config", nil, &cfg, http.StatusConflict, lanPublishUnavailable) {
		return nil, false
	}
	if !cfg.UploadReceipts {
		return nil, true
	}
	if _, err := req.receipt(""); err != nil {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return nil, false
	}
	f, err := file.Open()
	if err != nil {
		errJSON(c, http.StatusInternalServerError, "IO", err.Error())
		return nil, false
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		errJSON(c, http.StatusInternalServerError, "IO", err.Error())
		return nil, false
	}
	if hex.EncodeToString(hash.Sum(nil)) != req.SourceSHA256 {
		errJSON(c, http.StatusBadRequest, "SOURCE_SHA256_MISMATCH", "the uploaded file does not match source_sha256")
		return nil, false
	}
	return &req, true
}

// replayed reports whether the server answered with the release already
// recorded for the request key, which goes to the uploader as it is.
func replayed(answer json.RawMessage) bool {
	var out struct {
		Replayed bool `json:"replayed"`
	}
	return json.Unmarshal(answer, &out) == nil && out.Replayed
}

// sign processes the package as the server would. A macOS package without a
// signing policy must already be notarized; the server keeps macOS variants
// with a policy, as notarizing needs its App Store Connect key.
func (p *lanPublisher) sign(c *gin.Context, prep lanPublishPrepared, params uploadParams, path string) (bool, error) {
	kit := prep.Signing
	if kit == nil {
		if params.Platform == "macos" {
			return true, requireNotarizedMac(c.Request.Context(), path)
		}
		return false, nil
	}
	var fetch func(string, *x509.Certificate, []byte) ([]byte, error)
	if params.Platform == "ios" {
		fetch = func(id string, cert *x509.Certificate, current []byte) ([]byte, error) {
			var out struct {
				Profile []byte `json:"profile"`
			}
			err := lancache.PostJSON(c.Request.Context(), p.hc, p.origin, p.key, c.GetHeader("X-Auth-Token"), "/admin/api/lan-publish/profile",
				gin.H{"variant_id": params.VariantID, "bundle_id": id, "certificate": cert.Raw, "current": current}, &out)
			return out.Profile, err
		}
	}
	stage := func(dir string) error { return writeMaterialFiles(dir, kit.Files) }
	_, notarized, err := signPackage(c.Request.Context(), params.Platform, path, kit.Policy, "", stage, fetch, store.SystemSettings{})
	return notarized, err
}
