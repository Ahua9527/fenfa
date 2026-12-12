package handlers

import (
	"context"
	"crypto/x509"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openprx/fenfa/internal/client"
	"github.com/openprx/fenfa/internal/lancache"
	"github.com/openprx/fenfa/internal/store"
)

// RunLANResigns runs on the office cache. Every 30 seconds it takes the
// server's re-signing jobs for new devices, re-signs the builds it holds and
// uploads them to S3 (see lan_resign.go).
func RunLANResigns(ctx context.Context, dir, origin string, key []byte) {
	hc := &http.Client{Timeout: 2 * time.Minute}
	for {
		var claim struct {
			Jobs []lanResignClaim `json:"jobs"`
		}
		if err := lancache.PostJSON(ctx, hc, origin, key, "", "/internal/lan-cache/resign/claim", gin.H{}, &claim); err != nil {
			log.Printf("[lan-cache] take re-signing jobs: %v", err)
		}
		for _, job := range claim.Jobs {
			if err := resignOnCache(ctx, hc, dir, origin, key, job); err != nil {
				log.Printf("[lan-cache] re-sign %s: %v", job.ReleaseID, err)
			} else {
				log.Printf("[lan-cache] re-signed %s", job.ReleaseID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

// resignOnCache re-signs one build. On failure it tells the server, which
// then re-signs the build itself when it can.
func resignOnCache(ctx context.Context, hc *http.Client, dir, origin string, key []byte, job lanResignClaim) error {
	post := func(path string, body, out any) error {
		return lancache.PostJSON(ctx, hc, origin, key, "", "/internal/lan-cache/resign/"+path, body, out)
	}
	finish := gin.H{"release_id": job.ReleaseID}
	fail := func(err error) error {
		finish["error"] = err.Error()
		if postErr := post("finish", finish, nil); postErr != nil {
			log.Printf("[lan-cache] report re-signing failure of %s: %v", job.ReleaseID, postErr)
		}
		return err
	}
	work, err := os.MkdirTemp(dir, ".resign-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(work)
	file := filepath.Join(work, "release.ipa")
	if !lancache.ValidDigest(job.SHA256) || copyFile(filepath.Join(dir, job.SHA256), file) != nil {
		return fail(errors.New("the build is not in the office cache"))
	}
	fetch := func(id string, cert *x509.Certificate, current []byte) ([]byte, error) {
		var out struct {
			Profile []byte `json:"profile"`
		}
		err := post("profile", gin.H{"release_id": job.ReleaseID, "bundle_id": id, "certificate": cert.Raw, "current": current}, &out)
		return out.Profile, err
	}
	stage := func(d string) error { return writeMaterialFiles(d, job.Signing.Files) }
	if _, _, err := signPackage(ctx, "ios", file, job.Signing.Policy, "", stage, fetch, store.SystemSettings{}); err != nil {
		return fail(err)
	}
	sha, size, err := hashReleaseFile(file)
	if err != nil {
		return fail(err)
	}
	if sha == job.SHA256 {
		return fail(errors.New("the build is not an Ad Hoc build Fenfa can re-sign; upload a new build"))
	}
	profile := readEmbeddedProfile(file)
	dst, now := filepath.Join(dir, sha), time.Now()
	if err := os.Rename(file, dst); err != nil || os.Chtimes(dst, now, now) != nil {
		return fail(errors.New("could not store the re-signed build in the office cache"))
	}

	// A LAN-only build's pending upload switches to the new file below.
	lancache.PendingMu.Lock()
	defer lancache.PendingMu.Unlock()
	var start struct {
		LANOnly  bool   `json:"lan_only"`
		Key      string `json:"key"`
		UploadID string `json:"upload_id"`
		PartSize int64  `json:"part_size"`
		Parts    []struct {
			URL string `json:"url"`
		} `json:"parts"`
	}
	if err := post("start", gin.H{"release_id": job.ReleaseID, "size": size}, &start); err != nil {
		return fail(err)
	}
	finish["sha256"], finish["size"], finish["profile"] = sha, size, profile
	if !start.LANOnly {
		finish["key"], finish["upload_id"] = start.Key, start.UploadID
		f, err := os.Open(dst)
		if err != nil {
			return fail(err)
		}
		etags, err := (&client.Client{UploadHTTP: &http.Client{}}).UploadParts(ctx, f, size, start.PartSize, len(start.Parts), func(i int) string { return start.Parts[i].URL }, nil)
		f.Close()
		if err != nil {
			return fail(err)
		}
		finish["etags"] = etags
	}
	if err := post("finish", finish, nil); err != nil {
		return err
	}
	if start.LANOnly {
		return lancache.AddPending(dir, lancache.Pending{ReleaseID: job.ReleaseID, SHA256: sha})
	}
	return nil
}
