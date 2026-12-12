package handlers

import (
	"context"
	"crypto/x509"
	"errors"
	"log"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openprx/fenfa/internal/config"
	"github.com/openprx/fenfa/internal/lancache"
	"github.com/openprx/fenfa/internal/store"
)

// Re-signing for new devices with an office cache: the server queues the
// newest iOS builds that lack the devices, and the cache, which already holds
// them, re-signs them with the materials it gets here and uploads the result
// to S3 itself. When the cache does not take a job within lanResignClaimWait,
// or does not finish it within lanResignFinishWait, the server re-signs the
// build itself. A LAN-only build is not in S3 yet, so only the cache can
// re-sign it; its job waits for the cache. The queue is kept in memory.

const (
	lanResignClaimWait  = 3 * time.Minute
	lanResignFinishWait = 30 * time.Minute
)

type lanResignJob struct {
	rel     store.Release
	queued  time.Time
	claimed time.Time
}

var lanResign = struct {
	sync.Mutex
	jobs map[string]*lanResignJob
}{jobs: map[string]*lanResignJob{}}

// queueLANResign hands rel to the office cache, unless it is already queued.
func queueLANResign(db *gorm.DB, cfg *config.Config, rel store.Release) {
	lanResign.Lock()
	defer lanResign.Unlock()
	if _, ok := lanResign.jobs[rel.ID]; ok {
		return
	}
	lanResign.jobs[rel.ID] = &lanResignJob{rel: rel, queued: time.Now()}
	time.AfterFunc(lanResignClaimWait, func() { checkLANResign(db, cfg, rel.ID) })
}

// checkLANResign re-signs a job on the server once the cache is late with it.
func checkLANResign(db *gorm.DB, cfg *config.Config, id string) {
	var cur store.Release
	err := db.Where("id = ?", id).First(&cur).Error
	lanResign.Lock()
	job := lanResign.jobs[id]
	if job == nil {
		lanResign.Unlock()
		return
	}
	if err != nil || cur.SHA256 != job.rel.SHA256 || cur.StoragePath != job.rel.StoragePath {
		// Deleted, or re-signed or replaced meanwhile.
		delete(lanResign.jobs, id)
		lanResign.Unlock()
		return
	}
	wait := lanResignClaimWait - time.Since(job.queued)
	if !job.claimed.IsZero() {
		wait = lanResignFinishWait - time.Since(job.claimed)
	}
	if wait > 0 || cur.LANOnly {
		if wait <= 0 {
			// Offer it to the cache again.
			job.claimed, job.queued, wait = time.Time{}, time.Now(), lanResignClaimWait
		}
		lanResign.Unlock()
		time.AfterFunc(wait, func() { checkLANResign(db, cfg, id) })
		return
	}
	delete(lanResign.jobs, id)
	lanResign.Unlock()
	log.Printf("[resign] office cache did not re-sign %s in time; re-signing on the server", id)
	go resignOnServer(db, cfg, cur)
}

func resignOnServer(db *gorm.DB, cfg *config.Config, rel store.Release) {
	iosResignMu.Lock()
	defer iosResignMu.Unlock()
	recordResign(db, rel, resignIOSRelease(context.Background(), db, cfg, rel))
}

// claimedLANResign returns the job for a release the cache has claimed.
func claimedLANResign(c *gin.Context, id string) (store.Release, bool) {
	lanResign.Lock()
	job := lanResign.jobs[id]
	lanResign.Unlock()
	if job == nil || job.claimed.IsZero() {
		errJSON(c, http.StatusGone, "NOT_PENDING", "the re-signing job is gone")
		return store.Release{}, false
	}
	return job.rel, true
}

// finishLANResign drops the job, records its result and, when the cache
// failed and the build is in S3, re-signs it on the server instead.
func finishLANResign(db *gorm.DB, cfg *config.Config, rel store.Release, err error) {
	lanResign.Lock()
	delete(lanResign.jobs, rel.ID)
	lanResign.Unlock()
	if err == nil {
		recordResign(db, rel, nil)
		return
	}
	var cur store.Release
	if db.Where("id = ? AND sha256 = ? AND NOT lan_only", rel.ID, rel.SHA256).First(&cur).Error == nil {
		log.Printf("[resign] office cache could not re-sign %s (%v); re-signing on the server", rel.ID, err)
		go resignOnServer(db, cfg, cur)
		return
	}
	recordResign(db, rel, errors.New("office cache: "+err.Error()))
}

type lanResignClaim struct {
	ReleaseID string        `json:"release_id"`
	SHA256    string        `json:"sha256"`
	Signing   lanPublishKit `json:"signing"`
}

// LANResignClaim gives the cache the queued jobs with their signing materials.
func LANResignClaim(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		lanResign.Lock()
		var rels []store.Release
		for _, job := range lanResign.jobs {
			if job.claimed.IsZero() {
				job.claimed = time.Now()
				rels = append(rels, job.rel)
			}
		}
		lanResign.Unlock()
		out := make([]lanResignClaim, 0, len(rels))
		for _, rel := range rels {
			src, err := findSigningSource(db, cfg.Server.SigningDir, rel.VariantID, "ios")
			var files map[string][]byte
			if err == nil && (src == nil || !src.fromDB) {
				err = errors.New("the variant no longer has an iOS signing policy")
			}
			if err == nil {
				files, err = signingMaterialFiles(cfg.Server.SecretKey, "ios", src.secrets)
			}
			if err != nil {
				finishLANResign(db, cfg, rel, err)
				continue
			}
			out = append(out, lanResignClaim{ReleaseID: rel.ID, SHA256: rel.SHA256, Signing: lanPublishKit{Policy: src.policy, Files: files}})
		}
		okJSON(c, http.StatusOK, gin.H{"jobs": out})
	}
}

// LANResignProfile renews the iOS Ad Hoc profile of a claimed job.
func LANResignProfile(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ReleaseID   string `json:"release_id"`
			BundleID    string `json:"bundle_id"`
			Certificate []byte `json:"certificate"`
			Current     []byte `json:"current"`
		}
		if c.ShouldBindJSON(&req) != nil || req.BundleID == "" {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "release_id, bundle_id and certificate are required")
			return
		}
		cert, err := x509.ParseCertificate(req.Certificate)
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid certificate")
			return
		}
		rel, ok := claimedLANResign(c, req.ReleaseID)
		if !ok {
			return
		}
		settings, _ := getCachedSettings(db)
		profile, err := adHocProfileFetcher(db, cfg.Server.SecretKey, settings, rel.VariantID)(req.BundleID, cert, req.Current)
		if err != nil {
			errJSON(c, http.StatusUnprocessableEntity, "SIGNING_FAILED", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"profile": profile})
	}
}

// LANResignStart prepares the upload of a re-signed build. A LAN-only build
// keeps its S3 key and needs no upload here: the cache replaces the file it
// is going to upload. Other builds get a new S3 key.
func LANResignStart(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ReleaseID string `json:"release_id"`
			Size      int64  `json:"size"`
		}
		if c.ShouldBindJSON(&req) != nil || req.Size <= 0 {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "release_id and size are required")
			return
		}
		rel, ok := claimedLANResign(c, req.ReleaseID)
		if !ok {
			return
		}
		var cur store.Release
		if err := db.Where("id = ? AND sha256 = ? AND storage_path = ?", rel.ID, rel.SHA256, rel.StoragePath).First(&cur).Error; err != nil {
			errJSON(c, http.StatusGone, "NOT_PENDING", "the release was changed or deleted")
			return
		}
		if cur.LANOnly {
			okJSON(c, http.StatusOK, gin.H{"lan_only": true})
			return
		}
		settings, _ := getCachedSettings(db)
		cloud, err := privateS3Client(settings)
		if err != nil {
			errJSON(c, http.StatusServiceUnavailable, "S3", err.Error())
			return
		}
		ctx, key := c.Request.Context(), path.Join("uploads", "resigned", rel.ID, randHexN(16)+".ipa")
		uploadID, err := cloud.CreateMultipartUpload(ctx, key, contentTypeForExt(".ipa"))
		if err != nil {
			errJSON(c, http.StatusBadGateway, "S3", err.Error())
			return
		}
		partSize := multipartPartSize(req.Size)
		parts, err := presignParts(ctx, cloud, key, uploadID, int((req.Size+partSize-1)/partSize))
		if err != nil {
			_ = cloud.AbortMultipartUpload(ctx, key, uploadID)
			errJSON(c, http.StatusInternalServerError, "S3", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"key": key, "upload_id": uploadID, "part_size": partSize, "parts": parts})
	}
}

// LANResignFinish records the cache's result. On success it completes the
// upload started by LANResignStart, if any, and swaps the build in.
func LANResignFinish(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ReleaseID string   `json:"release_id"`
			Error     string   `json:"error"`
			SHA256    string   `json:"sha256"`
			Size      int64    `json:"size"`
			Profile   []byte   `json:"profile"`
			Key       string   `json:"key"`
			UploadID  string   `json:"upload_id"`
			ETags     []string `json:"etags"`
		}
		if c.ShouldBindJSON(&req) != nil || (req.Error == "" && (!lancache.ValidDigest(req.SHA256) || req.Size <= 0)) {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "release_id with an error, or sha256 and size, are required")
			return
		}
		rel, ok := claimedLANResign(c, req.ReleaseID)
		if !ok {
			return
		}
		if req.Key != "" && !strings.HasPrefix(req.Key, "uploads/resigned/"+rel.ID+"/") {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "invalid key")
			return
		}
		ctx := c.Request.Context()
		settings, _ := getCachedSettings(db)
		cloud, cloudErr := privateS3Client(settings)
		abort := func() {
			if req.Key != "" && cloudErr == nil {
				_ = cloud.AbortMultipartUpload(ctx, req.Key, req.UploadID)
			}
		}
		if req.Error != "" {
			abort()
			finishLANResign(db, cfg, rel, errors.New(req.Error))
			okJSON(c, http.StatusOK, gin.H{})
			return
		}
		var err error
		updates := map[string]any{"sha256": req.SHA256, "size_bytes": req.Size}
		if req.Key != "" {
			if err = cloudErr; err == nil {
				err = cloud.CompleteMultipartUpload(ctx, req.Key, req.UploadID, req.ETags)
			}
			if err == nil {
				if size, sizeErr := cloud.Size(ctx, req.Key); sizeErr != nil || size != req.Size {
					err = errors.New("the uploaded file does not match the re-signed size")
				}
			}
			updates["storage_path"] = "s3://" + req.Key
		}
		// Without a key the build was LAN-only at start; if it is public by
		// now, S3 has the old file, the update below fails and the server
		// re-signs from S3 (see finishLANResign).
		rel.LANOnly = req.Key == ""
		if err == nil {
			err = saveResignedRelease(db, rel, updates, parseProvisioningProfileToStore(rel.ID, req.Profile), func() error { return nil })
		}
		if req.Key != "" && cloudErr == nil {
			// Remove the object that is no longer used.
			removeKey := strings.TrimPrefix(rel.StoragePath, "s3://")
			if err != nil {
				removeKey = req.Key
			}
			if delErr := cloud.Delete(context.Background(), removeKey); delErr != nil {
				log.Printf("[resign] release %s: delete superseded S3 object: %v", rel.ID, delErr)
			}
		}
		finishLANResign(db, cfg, rel, err)
		if err != nil {
			errJSON(c, http.StatusConflict, "RESIGN_FAILED", err.Error())
			return
		}
		okJSON(c, http.StatusOK, gin.H{"release_id": rel.ID})
	}
}
