package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openprx/fenfa/internal/config"
	s3client "github.com/openprx/fenfa/internal/s3"
	"github.com/openprx/fenfa/internal/store"
)

// multipartS3 is enough of S3 for a cache upload and a server re-signing:
// completing an upload stores parts under its key, and onComplete runs first.
type multipartS3 struct {
	mu         sync.Mutex
	objects    map[string][]byte
	gets       []string
	parts      []byte
	onComplete func()
}

func newMultipartS3(t *testing.T) *multipartS3 {
	t.Helper()
	f := &multipartS3{objects: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		if r.Method == http.MethodPost && r.URL.Query().Has("uploadId") {
			f.mu.Lock()
			hook := f.onComplete
			f.mu.Unlock()
			if hook != nil {
				hook()
			}
			f.mu.Lock()
			f.objects[key] = f.parts
			f.mu.Unlock()
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>`+key+`</Key><ETag>"e"</ETag></CompleteMultipartUploadResult>`)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		b, ok := f.objects[key]
		switch r.Method {
		case http.MethodHead, http.MethodGet:
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			if r.Method == http.MethodGet {
				f.gets = append(f.gets, key)
				_, _ = w.Write(b)
			}
		case http.MethodDelete:
			delete(f.objects, key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	orig := privateS3Client
	privateS3Client = func(store.SystemSettings) (*s3client.Client, error) {
		return s3client.NewClient(srv.URL, "bucket", "ak", "sk"), nil
	}
	t.Cleanup(func() { privateS3Client = orig })
	return f
}

func (f *multipartS3) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[key]
	return b, ok
}

// A LAN-only build re-signed on the cache while the cache uploads its old
// file: whichever is recorded first wins, and the record matches S3.
func TestLANResignRacesWithPublish(t *testing.T) {
	gin.SetMode(gin.TestMode)
	old, resigned := []byte("signed for old devices"), []byte("signed for the new devices too")
	setup := func(t *testing.T) (*gorm.DB, *multipartS3, store.Release, func() *httptest.ResponseRecorder, func() *httptest.ResponseRecorder) {
		db := openHandlerTestDB(t)
		cfg := config.Default()
		cfg.Server.PrivateS3 = true
		v := seedVariant(t, db, "ios", "com.example.ios")
		s3 := newMultipartS3(t)
		s3.parts = old
		rel := store.Release{ID: "rel_lan", VariantID: v.ID, Version: "1.0", SHA256: receiptSHA(old), SizeBytes: int64(len(old)), LANOnly: true, StoragePath: "s3://uploads/rel_lan/app.ipa"}
		if err := db.Create(&rel).Error; err != nil {
			t.Fatal(err)
		}
		// The cache has claimed the re-signing job.
		lanResign.Lock()
		lanResign.jobs[rel.ID] = &lanResignJob{rel: rel, queued: time.Now(), claimed: time.Now()}
		lanResign.Unlock()
		t.Cleanup(func() {
			lanResign.Lock()
			delete(lanResign.jobs, rel.ID)
			lanResign.Unlock()
		})
		finish := func() *httptest.ResponseRecorder {
			return postReceiptJSON(t, LANResignFinish(db, cfg), gin.H{"release_id": rel.ID, "sha256": receiptSHA(resigned), "size": len(resigned)})
		}
		complete := func() *httptest.ResponseRecorder {
			return postReceiptJSON(t, LANCacheUploadComplete(db), gin.H{"release_id": rel.ID, "sha256": receiptSHA(old), "key": "k", "upload_id": "u", "etags": []string{`"e"`}})
		}
		return db, s3, rel, finish, complete
	}

	t.Run("re-signing recorded first", func(t *testing.T) {
		db, s3, rel, finish, complete := setup(t)
		var fin *httptest.ResponseRecorder
		// The re-signing is recorded after the upload was checked, before it is made public.
		s3.onComplete = func() { fin = finish() }
		rr := complete()
		if fin == nil || fin.Code != http.StatusOK {
			t.Fatalf("finish: %v", fin)
		}
		if rr.Code != http.StatusGone || errorCode(t, rr) != "FILE_CHANGED" {
			t.Fatalf("complete: %d %s", rr.Code, rr.Body)
		}
		var got store.Release
		db.First(&got, "id = ?", rel.ID)
		if !got.LANOnly || got.SHA256 != receiptSHA(resigned) {
			t.Fatalf("release = lan_only %v sha %s, want LAN-only with the re-signed file", got.LANOnly, got.SHA256)
		}
		if _, ok := s3.object("uploads/rel_lan/app.ipa"); ok {
			t.Fatal("the old file was left in S3")
		}
	})

	t.Run("publish recorded first", func(t *testing.T) {
		db, s3, rel, finish, complete := setup(t)
		// Hold the re-signing at its write, after it has seen the build LAN-only.
		dc := cacheFor(db)
		dc.writeMu.Lock()
		done := make(chan *httptest.ResponseRecorder)
		go func() { done <- finish() }()
		time.Sleep(200 * time.Millisecond)
		rr := complete()
		dc.writeMu.Unlock()
		fin := <-done
		if rr.Code != http.StatusOK {
			t.Fatalf("complete: %d %s", rr.Code, rr.Body)
		}
		if fin.Code != http.StatusConflict {
			t.Fatalf("finish: %d %s", fin.Code, fin.Body)
		}
		var got store.Release
		db.First(&got, "id = ?", rel.ID)
		obj, _ := s3.object("uploads/rel_lan/app.ipa")
		if got.LANOnly || got.SHA256 != receiptSHA(obj) || got.StoragePath != rel.StoragePath {
			t.Fatalf("release = lan_only %v sha %s path %s, want public with the file in S3 (%s)", got.LANOnly, got.SHA256, got.StoragePath, receiptSHA(obj))
		}
		// The server re-signs from S3 instead; this build cannot be re-signed, which is recorded.
		deadline := time.Now().Add(10 * time.Second)
		for countRows(t, db, &store.Event{}, "type = ? AND release_id = ?", "resign_failed", rel.ID) == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if countRows(t, db, &store.Event{}, "type = ? AND release_id = ?", "resign_failed", rel.ID) != 1 {
			t.Fatal("the server did not take over the re-signing")
		}
		s3.mu.Lock()
		gets := s3.gets
		s3.mu.Unlock()
		if len(gets) != 1 || gets[0] != "uploads/rel_lan/app.ipa" {
			t.Fatalf("S3 downloads = %v, want the public build's file", gets)
		}
		// A server re-signing of the public build still saves.
		if err := saveResignedRelease(db, got, map[string]any{"sha256": receiptSHA(resigned)}, nil, func() error { return nil }); err != nil {
			t.Fatalf("server re-signing: %v", err)
		}
	})
}
