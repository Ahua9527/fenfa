package handlers

import (
	"errors"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openprx/fenfa/internal/config"
	"github.com/openprx/fenfa/internal/lancache"
	s3client "github.com/openprx/fenfa/internal/s3"
	"github.com/openprx/fenfa/internal/store"
)

const s3DownloadTTL = 15 * time.Minute
const lanTicketTTL = 5 * time.Minute

// privateS3Client is a variable so tests can use a local S3 without HTTPS.
var privateS3Client = func(settings store.SystemSettings) (*s3client.Client, error) {
	u, err := url.Parse(settings.S3Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		settings.S3Bucket == "" || settings.S3AccessKey == "" || settings.S3SecretKey == "" {
		return nil, errors.New("private S3 requires an HTTPS endpoint, bucket and credentials")
	}
	return s3client.NewClient(settings.S3Endpoint, settings.S3Bucket, settings.S3AccessKey, settings.S3SecretKey), nil
}

func isOfficeClient(networks []string, clientIP string) bool {
	ip, err := netip.ParseAddr(clientIP)
	if err != nil {
		return false
	}
	for _, network := range networks {
		if p, err := netip.ParsePrefix(network); err == nil && p.Contains(ip.Unmap()) {
			return true
		}
	}
	return false
}

func downloadPrivateS3(c *gin.Context, cfg *config.Config, rel store.Release, settings store.SystemSettings, filename string, record func()) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("Referrer-Policy", "no-referrer")
	cache := cfg.Server.LANCache
	route := c.Query("lan")
	name := filepath.Base(filename)
	eligible := cache.Origin != "" && lancache.ValidDigest(rel.SHA256)
	if cache.Origin != "" && route == "probe" {
		if !eligible || !isOfficeClient(cache.OfficeNetworks, c.ClientIP()) {
			c.Status(http.StatusNoContent)
			return
		}
		ticket := lancache.Ticket(cache.Key, rel.SHA256, name, time.Now().Add(lanTicketTTL))
		okJSON(c, http.StatusOK, gin.H{
			"url": lancache.FileURL(cache.Origin, rel.SHA256, name, ticket), "ticket": ticket, "sha256": rel.SHA256,
		})
		return
	}
	if eligible && lancache.ValidTicket(cache.Key, rel.SHA256, name, route, time.Now()) {
		record()
		c.Redirect(http.StatusFound, lancache.FileURL(cache.Origin, rel.SHA256, name, route))
		return
	}
	if rel.LANOnly {
		errJSON(c, http.StatusConflict, "UPLOADING", "this version is still uploading and can only be installed in the office for now")
		return
	}

	client, err := privateS3Client(settings)
	if err == nil {
		var address string
		address, err = client.PresignDownload(c.Request.Context(), strings.TrimPrefix(rel.StoragePath, "s3://"), safeContentDisposition(filename), s3DownloadTTL)
		if err == nil {
			record()
			c.Redirect(http.StatusFound, address)
			return
		}
	}
	log.Printf("[download] could not sign S3 download for release %s: %v", rel.ID, err)
	errJSON(c, http.StatusServiceUnavailable, "S3", "could not prepare S3 download")
}

// LANCacheReleases lists the files the cache should hold. LAN-only releases
// have no URL: the cache already has them and they are not in S3 yet.
func LANCacheReleases(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit := lancache.DefaultKeep
		if raw := c.Query("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > lancache.MaxKeep {
				c.Status(http.StatusBadRequest)
				return
			}
			limit = n
		}
		var releases []store.Release
		if err := db.Select("releases.storage_path, releases.sha256, releases.size_bytes, releases.lan_only").
			Joins("JOIN variants ON variants.id = releases.variant_id").
			Joins("JOIN products ON products.id = variants.product_id").
			Where("products.published AND variants.published AND releases.storage_path LIKE 's3://%' AND length(releases.sha256) = 64 AND releases.size_bytes > 0").
			Order("releases.created_at DESC, releases.id DESC").Limit(limit).Find(&releases).Error; err != nil {
			log.Printf("[lan-cache] find releases: %v", err)
			c.Status(http.StatusServiceUnavailable)
			return
		}
		files := make([]lancache.File, 0, len(releases))
		if len(releases) > 0 {
			settings, _ := getCachedSettings(db)
			client, err := privateS3Client(settings)
			if err != nil {
				c.Status(http.StatusServiceUnavailable)
				return
			}
			for _, rel := range releases {
				if !lancache.ValidDigest(rel.SHA256) {
					continue
				}
				if rel.LANOnly {
					files = append(files, lancache.File{SHA256: rel.SHA256, Size: rel.SizeBytes})
					continue
				}
				address, err := client.PresignDownload(c.Request.Context(), strings.TrimPrefix(rel.StoragePath, "s3://"), "", time.Hour)
				if err != nil {
					log.Printf("[lan-cache] presign %s: %v", rel.SHA256, err)
					c.Status(http.StatusServiceUnavailable)
					return
				}
				files = append(files, lancache.File{SHA256: rel.SHA256, Size: rel.SizeBytes, URL: address})
			}
		}
		okJSON(c, http.StatusOK, gin.H{"files": files})
	}
}

// LANCacheLANOnly lists every LAN-only release with the digest and size of its
// current file, a page at a time (lancache.LANOnlyPath). The cache queues the
// S3 upload of one whose publish reply it lost, and keeps its file.
func LANCacheLANOnly(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var rels []store.Release
		if err := db.Select("id, sha256, size_bytes").Where("lan_only AND id > ?", c.Query("after")).
			Order("id").Limit(lancache.LANOnlyPageSize).Find(&rels).Error; err != nil {
			log.Printf("[lan-cache] find LAN-only releases: %v", err)
			c.Status(http.StatusServiceUnavailable)
			return
		}
		out := make([]lancache.LANOnly, 0, len(rels))
		for _, rel := range rels {
			out = append(out, lancache.LANOnly{ID: rel.ID, SHA256: rel.SHA256, Size: rel.SizeBytes})
		}
		okJSON(c, http.StatusOK, gin.H{"releases": out})
	}
}
