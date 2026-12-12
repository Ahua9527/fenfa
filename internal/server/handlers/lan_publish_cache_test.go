package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openprx/fenfa/internal/config"
	"github.com/openprx/fenfa/internal/lancache"
	"github.com/openprx/fenfa/internal/store"
)

// fakeLANOrigin is the server as the cache's publish handler sees it.
type fakeLANOrigin struct {
	mu            sync.Mutex
	receipts      bool // upload-config says upload_receipts
	prepareReplay bool
	commitReplay  bool
	paths         []string
	bodies        map[string]map[string]any // last JSON body by path
}

func (f *fakeLANOrigin) start(t *testing.T) *httptest.Server {
	t.Helper()
	product := store.Product{ID: "prd_linux", Slug: "linux"}
	variant := store.Variant{ID: "var_linux", ProductID: product.ID, Platform: "linux"}
	replayed := `{"ok":true,"data":{"release":{"id":"rel_first","lan_only":true},"replayed":true}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.paths = append(f.paths, r.URL.Path)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.bodies[r.URL.Path] = body
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/admin/api/upload-config" && f.receipts:
			_, _ = io.WriteString(w, `{"ok":true,"data":{"storage_type":"s3","upload_receipts":true}}`)
		case r.URL.Path == "/admin/api/upload-config":
			_, _ = io.WriteString(w, `{"ok":true,"data":{"storage_type":"s3"}}`)
		case r.URL.Path == "/admin/api/lan-publish/prepare" && f.prepareReplay,
			r.URL.Path == "/admin/api/lan-publish/commit" && f.commitReplay:
			_, _ = io.WriteString(w, replayed)
		case r.URL.Path == "/admin/api/lan-publish/prepare":
			_ = json.NewEncoder(w).Encode(gin.H{"ok": true, "data": lanPublishPrepared{Target: uploadTarget{Product: product, Variant: variant}}})
		case r.URL.Path == "/admin/api/lan-publish/commit":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"ok":true,"data":{"release":{"id":"rel_new","lan_only":true}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// reset forgets the calls so far.
func (f *fakeLANOrigin) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths, f.bodies = nil, map[string]map[string]any{}
}

func (f *fakeLANOrigin) called(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paths {
		if p == path {
			return true
		}
	}
	return false
}

func (f *fakeLANOrigin) request(path string) (map[string]any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := f.bodies[path]["request"].(map[string]any)
	return req, ok
}

func cacheUpload(t *testing.T, h http.Handler, path string, fields map[string]string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := makeMultipartRequest(t, path, fields, "app.tar.gz", content)
	req.Header.Set("X-Auth-Token", "token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func pendingIDs(t *testing.T, dir string) []string {
	t.Helper()
	pending, err := lancache.ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, p := range pending {
		ids = append(ids, p.ReleaseID)
	}
	return ids
}

// The cache passes the uploader's request key and fields on to the server as
// the uploader sent them, after checking the package against source_sha256,
// and only when the server keeps upload receipts.
func TestLANPublishCachePassesOnRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := &fakeLANOrigin{receipts: true}
	f.reset()
	origin := f.start(t)
	dir := t.TempDir()
	h := LANPublishHandler(dir, origin.URL, []byte("key"), make(chan struct{}, 1), http.NotFoundHandler())
	sha := receiptSHA(receiptPackage)
	keyed := func(extra map[string]string) map[string]string {
		fields := map[string]string{"variant_id": "var_linux", "version": "1.0", "channel": "beta", "changelog": "notes", "request_key": "op-1", "source_sha256": sha}
		for k, v := range extra {
			fields[k] = v
		}
		return fields
	}

	// No build sent: the request has none, so the server takes the package's.
	rr := cacheUpload(t, h, "/smart-upload", keyed(nil), receiptPackage)
	if rr.Code != http.StatusCreated {
		t.Fatalf("smart upload: %d %s", rr.Code, rr.Body)
	}
	want := map[string]any{"request_key": "op-1", "source_sha256": sha, "smart": true, "version": "1.0", "channel": "beta", "min_os": "", "changelog": "notes"}
	for _, path := range []string{"/admin/api/lan-publish/prepare", "/admin/api/lan-publish/commit"} {
		got, ok := f.request(path)
		if !ok || len(got) != len(want) {
			t.Fatalf("%s request = %v, want %v", path, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("%s request = %v, want %v", path, got, want)
			}
		}
	}
	// A sent build is passed on, even 0.
	f.reset()
	if rr := cacheUpload(t, h, "/upload", keyed(map[string]string{"build": "0"}), receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload with build 0: %d %s", rr.Code, rr.Body)
	}
	for _, path := range []string{"/admin/api/lan-publish/prepare", "/admin/api/lan-publish/commit"} {
		if got, _ := f.request(path); got["build"] != float64(0) || got["smart"] != false {
			t.Fatalf("%s request = %v, want build 0 and smart false", path, got)
		}
	}

	// A package that is not the one source_sha256 names is refused before anything is asked of the server.
	f.reset()
	rr = cacheUpload(t, h, "/upload", keyed(map[string]string{"source_sha256": receiptSHA([]byte("other"))}), receiptPackage)
	if rr.Code != http.StatusBadRequest || errorCode(t, rr) != "SOURCE_SHA256_MISMATCH" || f.called("/admin/api/lan-publish/prepare") {
		t.Fatalf("wrong package: %d %s", rr.Code, rr.Body)
	}
	rr = cacheUpload(t, h, "/upload", keyed(map[string]string{"request_key": "not a key"}), receiptPackage)
	if rr.Code != http.StatusBadRequest || f.called("/admin/api/lan-publish/prepare") {
		t.Fatalf("invalid request key: %d %s", rr.Code, rr.Body)
	}

	// Without a request key, as an older CLI uploads: as before.
	f.reset()
	if rr := cacheUpload(t, h, "/upload", map[string]string{"variant_id": "var_linux"}, receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload without key: %d %s", rr.Code, rr.Body)
	}
	if _, ok := f.request("/admin/api/lan-publish/commit"); ok || f.called("/admin/api/upload-config") {
		t.Fatal("upload without key passed on a request or asked for the upload config")
	}

	// A server without receipts gets no request and the package is not checked.
	f.reset()
	f.receipts = false
	if rr := cacheUpload(t, h, "/upload", keyed(map[string]string{"source_sha256": receiptSHA([]byte("other"))}), receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("upload to a server without receipts: %d %s", rr.Code, rr.Body)
	}
	_, inPrepare := f.request("/admin/api/lan-publish/prepare")
	_, inCommit := f.request("/admin/api/lan-publish/commit")
	if inPrepare || inCommit {
		t.Fatal("request passed on to a server without receipts")
	}

	// The uploader's probe learns that this cache passes request keys on.
	probe := httptest.NewRecorder()
	h.ServeHTTP(probe, httptest.NewRequest(http.MethodHead, "/", nil))
	if probe.Header().Get("X-Fenfa-Upload-Receipts") != "1" {
		t.Fatalf("probe headers: %v", probe.Header())
	}
}

// When the server answers with the release an earlier upload of the same
// request recorded, the uploader gets that release and this cache queues
// nothing: its own signed file is not the one that release was recorded with.
func TestLANPublishCacheReplayQueuesNothing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fields := map[string]string{"variant_id": "var_linux", "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}
	for _, tc := range []struct {
		name string
		f    *fakeLANOrigin
	}{
		{"commit", &fakeLANOrigin{receipts: true, commitReplay: true}},
		{"prepare", &fakeLANOrigin{receipts: true, prepareReplay: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.f.reset()
			origin := tc.f.start(t)
			dir := t.TempDir()
			wake := make(chan struct{}, 1)
			rr := cacheUpload(t, LANPublishHandler(dir, origin.URL, []byte("key"), wake, http.NotFoundHandler()), "/upload", fields, receiptPackage)
			if id, replayed := responseRelease(t, rr); rr.Code != http.StatusOK || id != "rel_first" || !replayed {
				t.Fatalf("got %d %s, want the replayed release", rr.Code, rr.Body)
			}
			if ids := pendingIDs(t, dir); len(ids) != 0 || len(wake) != 0 {
				t.Fatalf("queued %v after a replay", ids)
			}
			if tc.name == "prepare" && tc.f.called("/admin/api/lan-publish/commit") {
				t.Fatal("committed after prepare answered with the earlier release")
			}
		})
	}
}

// The server records a release published through the cache, but the cache
// never gets the reply. Retrying with the same request key gets that release
// and records no second one; the cache's sync then queues the recorded file,
// with the digest the server has, for S3. A LAN-only release whose file here
// does not match is not queued.
func TestLANPublishLostReplyIsQueuedAgain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	cfg.Server.LANCache.Key = []byte("key")
	v := seedVariant(t, db, "linux", "com.example.linux")
	// LAN publishing needs private S3 settings; these calls do not reach S3.
	db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type": "s3", "s3_endpoint": "https://s3.example.invalid", "s3_bucket": "bucket", "s3_access_key": "ak", "s3_secret_key": "sk",
	})
	server := gin.New()
	member := server.Group("/admin/api")
	member.GET("/upload-config", GetUploadConfig(db, cfg))
	lan := member.Group("/lan-publish", RequireLANCache(cfg))
	lan.POST("/prepare", LANPublishPrepare(db, cfg))
	lan.POST("/commit", LANPublishCommit(db, cfg))
	internal := server.Group("/internal/lan-cache", RequireLANCache(cfg))
	internal.GET(strings.TrimPrefix(lancache.FeedPath, "/internal/lan-cache"), LANCacheReleases(db))
	internal.GET(strings.TrimPrefix(lancache.LANOnlyPath, "/internal/lan-cache"), LANCacheLANOnly(db))
	var dropped atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/api/lan-publish/commit" && dropped.CompareAndSwap(false, true) {
			server.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler) // the reply is lost
		}
		server.ServeHTTP(w, r)
	}))
	defer origin.Close()
	dir := t.TempDir()
	cache := LANPublishHandler(dir, origin.URL, cfg.Server.LANCache.Key, make(chan struct{}, 1), http.NotFoundHandler())
	fields := map[string]string{"variant_id": v.ID, "version": "1.0", "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}

	if rr := cacheUpload(t, cache, "/upload", fields, receiptPackage); rr.Code != http.StatusBadGateway {
		t.Fatalf("upload whose reply is lost: %d %s", rr.Code, rr.Body)
	}
	var rel store.Release
	if err := db.Where("variant_id = ?", v.ID).First(&rel).Error; err != nil || !rel.LANOnly {
		t.Fatalf("recorded release: %+v %v", rel, err)
	}
	retry := cacheUpload(t, cache, "/upload", fields, receiptPackage)
	if id, replayed := responseRelease(t, retry); retry.Code != http.StatusOK || id != rel.ID || !replayed {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body)
	}
	if n := countRows(t, db, &store.Release{}, "variant_id = ?", v.ID); n != 1 {
		t.Fatalf("releases = %d, want 1", n)
	}
	if n := countRows(t, db, &store.Event{}, "type = ?", "upload"); n != 1 {
		t.Fatalf("upload events = %d, want 1", n)
	}
	if ids := pendingIDs(t, dir); len(ids) != 0 {
		t.Fatalf("queued %v before the sync", ids)
	}
	// Another LAN-only release, whose file here holds other bytes than it should.
	other := store.Release{ID: "rel_other", VariantID: v.ID, Version: "0.9", SHA256: receiptSHA([]byte("what the server has")), SizeBytes: 5, LANOnly: true, StoragePath: "s3://other", CreatedAt: time.Now().Add(-time.Hour)}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, other.SHA256), []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		lancache.RunSync(ctx, dir, origin.URL, cfg.Server.LANCache.Key, 10)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for len(pendingIDs(t, dir)) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	pending, err := lancache.ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ReleaseID != rel.ID || pending[0].SHA256 != rel.SHA256 {
		t.Fatalf("pending = %+v, want %s with its digest %s", pending, rel.ID, rel.SHA256)
	}
	if got, _, err := hashReleaseFile(filepath.Join(dir, rel.SHA256)); err != nil || got != rel.SHA256 {
		t.Fatalf("queued file digest %s, %v", got, err)
	}
}

// R1-1: the cache queued a release's file, then re-signing replaced the file
// on the server (its reply to the cache lost, so its commit came late). The
// server refuses the upload of the old file, of the same size, and the
// release stays LAN-only until the cache queues its current file.
func TestLANCacheUploadOfReplacedFileIsRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	cfg.Server.LANCache.Key = []byte("key")
	v := seedVariant(t, db, "linux", "com.example.linux")
	db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type": "s3", "s3_endpoint": "https://s3.example.invalid", "s3_bucket": "bucket", "s3_access_key": "ak", "s3_secret_key": "sk",
	})
	old, cur := []byte("signed for old devices"), []byte("signed for new devices")
	rel := store.Release{ID: "rel_resigned", VariantID: v.ID, Version: "1.0", SHA256: receiptSHA(old), SizeBytes: int64(len(old)), LANOnly: true, StoragePath: "s3://uploads/rel_resigned/app.tar.gz"}
	if err := db.Create(&rel).Error; err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, b := range [][]byte{old, cur} {
		if err := os.WriteFile(filepath.Join(dir, receiptSHA(b)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	server := gin.New()
	internal := server.Group("/internal/lan-cache", RequireLANCache(cfg))
	internal.GET(strings.TrimPrefix(lancache.FeedPath, "/internal/lan-cache"), LANCacheReleases(db))
	internal.GET(strings.TrimPrefix(lancache.LANOnlyPath, "/internal/lan-cache"), LANCacheLANOnly(db))
	internal.POST("/uploads/start", LANCacheUploadStart(db))
	origin := httptest.NewServer(server)
	defer origin.Close()
	sync := func(want string) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { lancache.RunSync(ctx, dir, origin.URL, cfg.Server.LANCache.Key, 10); close(done) }()
		deadline := time.Now().Add(10 * time.Second)
		for !hasPending(t, dir, rel.ID, want) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		<-done
		if !hasPending(t, dir, rel.ID, want) {
			t.Fatalf("pending = %+v, want %s with %s", pendingIDs(t, dir), rel.ID, want)
		}
	}

	// The record is written while the server still has the old file ...
	sync(receiptSHA(old))
	// ... and the re-signed file is recorded after.
	db.Model(&store.Release{}).Where("id = ?", rel.ID).Updates(map[string]any{"sha256": receiptSHA(cur), "size_bytes": len(cur)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { lancache.RunUploads(ctx, dir, origin.URL, cfg.Server.LANCache.Key, nil); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(pendingIDs(t, dir)) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if ids := pendingIDs(t, dir); len(ids) != 0 {
		t.Fatalf("record of the old file kept: %v", ids)
	}
	if db.First(&rel, "id = ?", rel.ID); !rel.LANOnly {
		t.Fatal("release left LAN-only with the old file")
	}
	// The next sync queues the current file.
	sync(receiptSHA(cur))

	// The file can also change between start and complete.
	rr := postReceiptJSON(t, LANCacheUploadComplete(db), gin.H{"release_id": rel.ID, "sha256": receiptSHA(old), "key": "k", "upload_id": "u", "etags": []string{`"e"`}})
	if rr.Code != http.StatusGone || errorCode(t, rr) != "FILE_CHANGED" {
		t.Fatalf("complete with the old file: %d %s", rr.Code, rr.Body)
	}
	if db.First(&rel, "id = ?", rel.ID); !rel.LANOnly {
		t.Fatal("complete with the old file made the release public")
	}
}

func hasPending(t *testing.T, dir, id, sha string) bool {
	t.Helper()
	pending, err := lancache.ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(pending) == 1 && pending[0].ReleaseID == id && pending[0].SHA256 == sha
}
