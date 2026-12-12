package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openprx/fenfa/internal/config"
	"github.com/openprx/fenfa/internal/lancache"
	"github.com/openprx/fenfa/internal/server/middleware"
	"github.com/openprx/fenfa/internal/store"
)

// A client may name an upload with a request key, so that retrying it after a
// lost reply, by any upload path, does not record a second release. The
// release recorded for a key is stored in an UploadReceipt in the same
// transaction as the release; a retry with the same key and request gets that
// release back (200, "replayed": true), a retry asking for something else gets
// 409, and one whose release was deleted gets 410. Requests without a key work
// as before.

// uploadRequest is what a client asked for, as it sent it: the key, the
// SHA-256 of the package before signing, and the release fields. The
// fingerprint hashes its JSON without the key, so renaming or reordering a
// field changes every stored fingerprint; add new fields with omitempty.
type uploadRequest struct {
	RequestKey   string `json:"request_key"`
	SourceSHA256 string `json:"source_sha256"`
	Smart        bool   `json:"smart"`
	Version      string `json:"version"`
	// Build is nil when the client sent none, so a smart upload takes the
	// package's build; a sent build, even 0, replaces it.
	Build     *int64 `json:"build,omitempty"`
	Channel   string `json:"channel"`
	MinOS     string `json:"min_os"`
	Changelog string `json:"changelog"`
}

var requestKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// errReceiptTaken means another upload with the same request key recorded its
// release first.
var errReceiptTaken = errors.New("another upload with this request key was recorded first")

// receiptTaken is the uploadFailure code for errReceiptTaken. Callers answer
// it with replayUploadReceipt; it never reaches a client.
const receiptTaken = "RECEIPT_TAKEN"

// formUploadRequest reads the request of a form upload.
func formUploadRequest(c *gin.Context, smart bool) uploadRequest {
	f := formUploadFields(c)
	r := uploadRequest{
		RequestKey: c.PostForm("request_key"), SourceSHA256: c.PostForm("source_sha256"), Smart: smart,
		Version: f.Version, Channel: f.Channel, MinOS: f.MinOS, Changelog: f.Changelog,
	}
	// As the upload reads it: any sent value replaces the package's build.
	if f.Build != "" {
		build, _ := strconv.ParseInt(f.Build, 10, 64)
		r.Build = &build
	}
	return r
}

// receipt returns the receipt to record for the request, or nil when it has
// no request key.
func (r uploadRequest) receipt(variantID string) (*store.UploadReceipt, error) {
	if r.RequestKey == "" {
		return nil, nil
	}
	if !requestKeyPattern.MatchString(r.RequestKey) || !lancache.ValidDigest(r.SourceSHA256) {
		return nil, errors.New("request_key must be 1-128 letters, digits or ._:- and source_sha256 a lowercase hex SHA-256")
	}
	fields := r
	fields.RequestKey = ""
	data, _ := json.Marshal(fields)
	sum := sha256.Sum256(data)
	return &store.UploadReceipt{
		VariantID: variantID, RequestKey: r.RequestKey, SourceSHA256: r.SourceSHA256, Fingerprint: hex.EncodeToString(sum[:]),
	}, nil
}

// replayUploadReceipt returns the release already recorded for want's request
// key, or nil when there is none yet. It fails when the key was used for
// another request (409) or its release was deleted (410).
func replayUploadReceipt(db *gorm.DB, want *store.UploadReceipt) (*store.Release, *uploadFailure) {
	if want == nil {
		return nil, nil
	}
	var got store.UploadReceipt
	err := db.Where("variant_id = ? AND request_key = ?", want.VariantID, want.RequestKey).First(&got).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, &uploadFailure{http.StatusInternalServerError, "DB", err.Error()}
	}
	if got.Fingerprint != want.Fingerprint {
		return nil, &uploadFailure{http.StatusConflict, "REQUEST_KEY_REUSED", "this request key was already used for a different package or release fields"}
	}
	return receiptRelease(db, got)
}

func receiptRelease(db *gorm.DB, r store.UploadReceipt) (*store.Release, *uploadFailure) {
	var rel store.Release
	err := db.Where("id = ?", r.ReleaseID).First(&rel).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, &uploadFailure{http.StatusGone, "RELEASE_DELETED", "release " + r.ReleaseID + " recorded for this request key was deleted"}
	}
	if err != nil {
		return nil, &uploadFailure{http.StatusInternalServerError, "DB", err.Error()}
	}
	return &rel, nil
}

// answerReplay answers with the release already recorded for p's request key,
// or with why it cannot. It returns false, having answered nothing, when the
// key has no receipt yet.
func answerReplay(c *gin.Context, db *gorm.DB, cfg *config.Config, p uploadParams) bool {
	rel, fail := replayUploadReceipt(db, p.Receipt)
	if fail != nil {
		errJSON(c, fail.Status, fail.Code, fail.Message)
		return true
	}
	if rel == nil {
		return false
	}
	out := uploadResponse(c, db, cfg, p, *rel)
	out["replayed"] = true
	okJSON(c, http.StatusOK, out)
	return true
}

// GetUploadReceipt tells a client that lost the reply to an upload whether
// it was recorded: 200 with the release, 410 when that release was deleted
// since, and 404 when nothing was recorded for the key (or the caller may not
// see the variant). GET /admin/api/upload-receipts?variant_id=&request_key=
func GetUploadReceipt(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		target, err := loadUploadTarget(db, strings.TrimSpace(c.Query("variant_id")))
		if err == nil && !middleware.PrincipalFrom(c).CanAccessProduct(target.Product.ID) {
			err = gorm.ErrRecordNotFound
		}
		var r store.UploadReceipt
		if err == nil {
			err = db.Where("variant_id = ? AND request_key = ?", target.Variant.ID, c.Query("request_key")).First(&r).Error
		}
		if err != nil {
			// A retry carries the same key, so a missed receipt cannot record a second release.
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "no upload was recorded for this request key")
			return
		}
		rel, fail := receiptRelease(db, r)
		if fail != nil {
			errJSON(c, fail.Status, fail.Code, fail.Message)
			return
		}
		p := plainUploadParams(target, uploadFields{})
		okJSON(c, http.StatusOK, gin.H{
			"receipt": gin.H{
				"variant_id": r.VariantID, "request_key": r.RequestKey, "source_sha256": r.SourceSHA256,
				"fingerprint": r.Fingerprint, "release_id": r.ReleaseID, "created_at": r.CreatedAt,
			},
			"result": uploadResponse(c, db, cfg, p, *rel),
		})
	}
}
