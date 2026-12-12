package handlers

import (
	"crypto/hmac"
	"crypto/x509"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openprx/fenfa/internal/config"
	"github.com/openprx/fenfa/internal/lancache"
	"github.com/openprx/fenfa/internal/server/middleware"
	"github.com/openprx/fenfa/internal/store"
)

// LAN-first publishing: the CLI uploads a package to the office cache, which
// parses and signs it with materials from this server and records it here as
// a LAN-only release. The office can install it at once; the cache then
// uploads it to S3 in the background, and only then can the public get it.

const lanPublishUnavailable = "LAN_PUBLISH_UNAVAILABLE"

// RequireLANCache admits only the office cache, which sends its feed token.
func RequireLANCache(cfg *config.Config) gin.HandlerFunc {
	auth := []byte("Bearer " + lancache.FeedToken(cfg.Server.LANCache.Key))
	return func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
		if !hmac.Equal([]byte(c.GetHeader("Authorization")), auth) {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		c.Next()
	}
}

// lanPublishKit is what the cache needs to sign a package like this server would.
type lanPublishKit struct {
	Policy releaseSigningPolicy `json:"policy"`
	Files  map[string][]byte    `json:"files"`
}

type lanPublishPrepared struct {
	Target  uploadTarget   `json:"target"`
	Signing *lanPublishKit `json:"signing,omitempty"`
}

// lanPublishCommit describes a package the cache has processed and stored.
type lanPublishCommit struct {
	VariantID    string `json:"variant_id"`
	FileName     string `json:"file_name"`
	Identifier   string `json:"identifier"`
	Version      string `json:"version"`
	Build        int64  `json:"build"`
	Channel      string `json:"channel"`
	MinOS        string `json:"min_os"`
	Changelog    string `json:"changelog"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	Notarized    bool   `json:"notarized"`
	DeviceFamily string `json:"device_family"`
	Profile      []byte `json:"profile,omitempty"`
	Icon         []byte `json:"icon,omitempty"`
	ClientIP     string `json:"client_ip"`
	UserAgent    string `json:"user_agent"`
	// Request is what the uploader sent the cache, when it sent a request key.
	Request *uploadRequest `json:"request,omitempty"`
}

// lanPublishReceipt is the receipt to record for a LAN publish, or nil when
// the uploader sent no request key.
func lanPublishReceipt(c *gin.Context, req *uploadRequest, variantID string) (*store.UploadReceipt, bool) {
	if req == nil {
		return nil, true
	}
	r, err := req.receipt(variantID)
	if err != nil {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return nil, false
	}
	return r, true
}

// lanPublishTarget loads the variant of a LAN publish and checks that the
// caller may upload to it.
func lanPublishTarget(c *gin.Context, db *gorm.DB, variantID, fileName string) (uploadTarget, bool) {
	target, err := loadUploadTarget(db, strings.TrimSpace(variantID))
	if err == nil && !middleware.PrincipalFrom(c).CanAccessProduct(target.Product.ID) {
		err = errors.New("variant not found")
	}
	if err != nil {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return target, false
	}
	if !isAllowedVariantFileExt(target.Variant.Platform, detectFileExt(fileName)) {
		errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "file extension mismatch")
		return target, false
	}
	return target, true
}

// lanPublishStorage checks that new releases can be stored in private S3.
// A retry answered from its receipt needs no storage, so it is checked after.
func lanPublishStorage(c *gin.Context, db *gorm.DB) bool {
	if settings, _ := getCachedSettings(db); settings.StorageType != "s3" {
		errJSON(c, http.StatusConflict, lanPublishUnavailable, "LAN publishing needs S3 storage")
		return false
	} else if _, err := privateS3Client(settings); err != nil {
		errJSON(c, http.StatusConflict, lanPublishUnavailable, err.Error())
		return false
	}
	return true
}

// LANPublishPrepare returns the variant and the decrypted signing materials.
// Variants signed from FENFA_SIGNING_DIR, and macOS variants, which need the
// App Store Connect key to notarize, are left to the normal upload paths.
// When the request key already has a release, it answers with that release
// instead ("replayed": true), and the cache passes it on to the uploader.
func LANPublishPrepare(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			VariantID string         `json:"variant_id"`
			FileName  string         `json:"file_name"`
			Request   *uploadRequest `json:"request,omitempty"`
		}
		if c.ShouldBindJSON(&req) != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "variant_id and file_name are required")
			return
		}
		target, ok := lanPublishTarget(c, db, req.VariantID, req.FileName)
		if !ok {
			return
		}
		p := plainUploadParams(target, uploadFields{})
		if p.Receipt, ok = lanPublishReceipt(c, req.Request, target.Variant.ID); !ok || answerReplay(c, db, cfg, p) || !lanPublishStorage(c, db) {
			return
		}
		platform := target.Variant.Platform
		src, err := findSigningSource(db, cfg.Server.SigningDir, target.Variant.ID, platform)
		if err != nil {
			errJSON(c, http.StatusUnprocessableEntity, "SIGNING_FAILED", err.Error())
			return
		}
		out := lanPublishPrepared{Target: target}
		if src != nil {
			if !src.fromDB || platform == "macos" {
				errJSON(c, http.StatusConflict, lanPublishUnavailable, "this variant is signed on the server")
				return
			}
			files, err := signingMaterialFiles(cfg.Server.SecretKey, platform, src.secrets)
			if err != nil {
				errJSON(c, http.StatusUnprocessableEntity, "SIGNING_FAILED", err.Error())
				return
			}
			out.Signing = &lanPublishKit{Policy: src.policy, Files: files}
		}
		okJSON(c, http.StatusOK, out)
	}
}

// LANPublishProfile renews an iOS Ad Hoc profile while the cache signs, as
// signing on this server would.
func LANPublishProfile(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			VariantID   string `json:"variant_id"`
			BundleID    string `json:"bundle_id"`
			Certificate []byte `json:"certificate"`
			Current     []byte `json:"current"`
		}
		if c.ShouldBindJSON(&req) != nil || req.BundleID == "" {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "variant_id, bundle_id and certificate are required")
			return
		}
		cert, err := x509.ParseCertificate(req.Certificate)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid certificate")
			return
		}
		target, ok := lanPublishTarget(c, db, req.VariantID, ".ipa")
		if !ok || !lanPublishStorage(c, db) {
			return
		}
		src, err := findSigningSource(db, cfg.Server.SigningDir, target.Variant.ID, "ios")
		if err != nil || src == nil || !src.fromDB {
			errJSON(c, http.StatusConflict, lanPublishUnavailable, "the variant has no iOS signing policy")
			return
		}
		settings, _ := getCachedSettings(db)
		profile, err := adHocProfileFetcher(db, cfg.Server.SecretKey, settings, target.Variant.ID)(req.BundleID, cert, req.Current)
		if err != nil {
			errJSON(c, http.StatusUnprocessableEntity, "SIGNING_FAILED", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"profile": profile})
	}
}

// LANPublishCommit records a package the cache has stored as a LAN-only
// release. When another upload with the same request key was recorded first,
// it answers with that release ("replayed": true) and records nothing; the
// cache must then not queue its own file.
func LANPublishCommit(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in lanPublishCommit
		if c.ShouldBindJSON(&in) != nil || !lancache.ValidDigest(in.SHA256) || in.Size <= 0 {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid release")
			return
		}
		target, ok := lanPublishTarget(c, db, in.VariantID, in.FileName)
		if !ok {
			return
		}
		ext := detectFileExt(in.FileName)
		p := plainUploadParams(target, uploadFields{Version: in.Version, Channel: in.Channel, MinOS: in.MinOS, Changelog: in.Changelog})
		p.Build, p.Identifier = in.Build, coalesceFirstNonEmpty(in.Identifier, p.Identifier)
		p.BackfillIdentifier = target.Variant.Identifier == "" && p.Identifier != ""
		if p.Receipt, ok = lanPublishReceipt(c, in.Request, target.Variant.ID); !ok || answerReplay(c, db, cfg, p) || !lanPublishStorage(c, db) {
			return
		}
		release := newUploadRelease(p, "rel_"+randHexN(8), ext)
		release.FileName = safeUploadFilename(in.FileName, ext)
		release.SHA256, release.SizeBytes, release.Notarized, release.LANOnly = in.SHA256, in.Size, in.Notarized, true
		release.StoragePath = "s3://" + releaseS3Key(p.ProductID, p.VariantID, release.ID, release.FileName)
		var profile *store.ProvisioningProfile
		if p.Platform == "ios" {
			release.DeviceFamily = in.DeviceFamily
			profile = parseProvisioningProfileToStore(release.ID, in.Profile)
		}
		icon := in.Icon
		if !validateRasterIcon(icon) {
			icon = nil
		}
		if err := recordRelease(db, p, &release, profile, icon, in.ClientIP, in.UserAgent, nil); err != nil {
			if errors.Is(err, errReceiptTaken) && answerReplay(c, db, cfg, p) {
				return
			}
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		okJSON(c, http.StatusCreated, uploadResponse(c, db, cfg, p, release))
	}
}

// fileChanged answers a cache uploading a file the release no longer has,
// as re-signing replaced it. The cache drops its record and queues the
// release's current file.
func fileChanged(c *gin.Context) {
	errJSON(c, http.StatusGone, "FILE_CHANGED", "the release has another file now")
}

// LANCacheUploadStart starts the S3 upload of a LAN-only release and returns
// one presigned URL per part. 410 means there is nothing left to upload, or,
// when the cache names the file it uploads (sha256), that the release has
// another file now. Older caches name none.
func LANCacheUploadStart(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ReleaseID string `json:"release_id"`
			SHA256    string `json:"sha256"`
		}
		if c.ShouldBindJSON(&req) != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "release_id is required")
			return
		}
		var rel store.Release
		err := db.Where("id = ? AND lan_only", req.ReleaseID).First(&rel).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errJSON(c, http.StatusGone, "NOT_PENDING", "the release was deleted or is already in S3")
			return
		}
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		if req.SHA256 != "" && req.SHA256 != rel.SHA256 {
			fileChanged(c)
			return
		}
		settings, _ := getCachedSettings(db)
		cloud, err := privateS3Client(settings)
		if err != nil {
			errJSON(c, http.StatusServiceUnavailable, "S3", err.Error())
			return
		}
		ctx, key := c.Request.Context(), strings.TrimPrefix(rel.StoragePath, "s3://")
		uploadID, err := cloud.CreateMultipartUpload(ctx, key, rel.MimeType)
		if err != nil {
			errJSON(c, http.StatusBadGateway, "S3", err.Error())
			return
		}
		partSize := multipartPartSize(rel.SizeBytes)
		parts, err := presignParts(ctx, cloud, key, uploadID, int((rel.SizeBytes+partSize-1)/partSize))
		if err != nil {
			_ = cloud.AbortMultipartUpload(ctx, key, uploadID)
			errJSON(c, http.StatusInternalServerError, "S3", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"key": key, "upload_id": uploadID, "part_size": partSize, "parts": parts})
	}
}

// LANCacheUploadAbort drops the parts of an S3 upload the cache gave up on.
func LANCacheUploadAbort(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Key      string `json:"key"`
			UploadID string `json:"upload_id"`
		}
		if c.ShouldBindJSON(&req) != nil || req.Key == "" || req.UploadID == "" {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "key and upload_id are required")
			return
		}
		settings, _ := getCachedSettings(db)
		cloud, err := privateS3Client(settings)
		if err == nil {
			err = cloud.AbortMultipartUpload(c.Request.Context(), req.Key, req.UploadID)
		}
		if err != nil {
			errJSON(c, http.StatusBadGateway, "S3", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{})
	}
}

// LANCacheUploadComplete joins the uploaded parts and makes the release
// public, only while it still has the file the cache uploaded (sha256, when
// the cache names it).
func LANCacheUploadComplete(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ReleaseID string   `json:"release_id"`
			SHA256    string   `json:"sha256"`
			Key       string   `json:"key"`
			UploadID  string   `json:"upload_id"`
			ETags     []string `json:"etags"`
		}
		if c.ShouldBindJSON(&req) != nil || req.UploadID == "" || len(req.ETags) == 0 {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "release_id, key, upload_id and etags are required")
			return
		}
		settings, _ := getCachedSettings(db)
		cloud, err := privateS3Client(settings)
		if err != nil {
			errJSON(c, http.StatusServiceUnavailable, "S3", err.Error())
			return
		}
		ctx := c.Request.Context()
		var rel store.Release
		err = db.Where("id = ?", req.ReleaseID).First(&rel).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// The release was deleted while it uploaded.
			_ = cloud.AbortMultipartUpload(ctx, req.Key, req.UploadID)
			errJSON(c, http.StatusGone, "NOT_PENDING", "the release was deleted")
			return
		}
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "DB", err.Error())
			return
		}
		if !rel.LANOnly {
			okJSON(c, http.StatusOK, gin.H{"release_id": rel.ID})
			return
		}
		key := strings.TrimPrefix(rel.StoragePath, "s3://")
		if req.SHA256 != "" && req.SHA256 != rel.SHA256 {
			_ = cloud.AbortMultipartUpload(ctx, req.Key, req.UploadID)
			fileChanged(c)
			return
		}
		if err := cloud.CompleteMultipartUpload(ctx, key, req.UploadID, req.ETags); err != nil {
			errJSON(c, http.StatusBadGateway, "S3", err.Error())
			return
		}
		if size, err := cloud.Size(ctx, key); err != nil || size != rel.SizeBytes {
			_ = cloud.Delete(ctx, key)
			errJSON(c, http.StatusUnprocessableEntity, "SIZE_MISMATCH", "the uploaded file does not match the release size")
			return
		}
		q := db.Model(&store.Release{}).Where("id = ? AND lan_only", rel.ID)
		if req.SHA256 != "" {
			// Re-signing may have replaced the file since it was checked above.
			q = q.Where("sha256 = ?", req.SHA256)
		}
		res := q.Update("lan_only", false)
		if res.Error != nil {
			errJSON(c, http.StatusInternalServerError, "DB", res.Error.Error())
			return
		}
		if res.RowsAffected == 0 && db.Where("id = ? AND lan_only", rel.ID).First(&store.Release{}).Error == nil {
			// Still LAN-only with another file: the object holds the old one.
			if err := cloud.Delete(ctx, key); err != nil {
				log.Printf("[lan-cache] delete superseded object of %s: %v", rel.ID, err)
			}
			fileChanged(c)
			return
		}
		if res.RowsAffected == 0 && errors.Is(db.Select("id").Where("id = ?", rel.ID).First(&store.Release{}).Error, gorm.ErrRecordNotFound) {
			// Retention deleted the release meanwhile; its object would be orphaned.
			if err := cloud.Delete(ctx, key); err != nil {
				log.Printf("[lan-cache] delete object of deleted release %s: %v", rel.ID, err)
			}
			errJSON(c, http.StatusGone, "NOT_PENDING", "the release was deleted")
			return
		}
		okJSON(c, http.StatusOK, gin.H{"release_id": rel.ID})
	}
}
