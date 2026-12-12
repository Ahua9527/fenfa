package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openprx/fenfa/internal/config"
	"github.com/openprx/fenfa/internal/server/middleware"
	"github.com/openprx/fenfa/internal/store"
)

var receiptPackage = []byte("linux package bytes")

func receiptSHA(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// serveTest runs handler on a request, as the caller given by principal
// (nil: an admin token).
func serveTest(handler gin.HandlerFunc, req *http.Request, principal *middleware.Principal) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	c.Request = req
	if principal != nil {
		c.Set("principal", principal)
	}
	handler(c)
	return rr
}

func postReceiptForm(t *testing.T, db *gorm.DB, cfg *config.Config, smart bool, fields map[string]string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	handler := Upload(db, cfg)
	if smart {
		handler = SmartUpload(db, cfg)
	}
	return serveTest(handler, makeMultipartRequest(t, "/upload", fields, "app.tar.gz", content), nil)
}

func postReceiptJSON(t *testing.T, handler gin.HandlerFunc, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	return serveTest(handler, req, nil)
}

// responseRelease returns the release ID of an upload answer and whether it
// was a replay.
func responseRelease(t *testing.T, rr *httptest.ResponseRecorder) (string, bool) {
	t.Helper()
	data, _ := decodeJSON(t, rr)["data"].(map[string]any)
	rel, _ := data["release"].(map[string]any)
	id, _ := rel["id"].(string)
	replayed, _ := data["replayed"].(bool)
	return id, replayed
}

func errorCode(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	e, _ := decodeJSON(t, rr)["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

func countRows(t *testing.T, db *gorm.DB, model any, where string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.Model(model).Where(where, args...).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFormUploadReceiptReplays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	db.Model(&store.Product{}).Where("id = ?", v.ProductID).Update("retain_releases", 2)
	for i, id := range []string{"rel_old1", "rel_old2"} {
		old := store.Release{ID: id, VariantID: v.ID, Build: int64(i + 1), CreatedAt: time.Now().Add(-time.Hour)}
		if err := db.Create(&old).Error; err != nil {
			t.Fatal(err)
		}
	}
	fields := map[string]string{"variant_id": v.ID, "version": "1.0", "build": "3", "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}

	first := postReceiptForm(t, db, cfg, false, fields, receiptPackage)
	if first.Code != http.StatusCreated {
		t.Fatalf("first upload: %d %s", first.Code, first.Body)
	}
	relID, replayed := responseRelease(t, first)
	if replayed {
		t.Fatal("first upload reported a replay")
	}
	// Retention kept two: rel_old2 and the new release.
	if n := countRows(t, db, &store.Release{}, "variant_id = ?", v.ID); n != 2 {
		t.Fatalf("releases after first upload = %d, want 2", n)
	}

	again := postReceiptForm(t, db, cfg, false, fields, receiptPackage)
	if id, replayed := responseRelease(t, again); again.Code != http.StatusOK || id != relID || !replayed {
		t.Fatalf("retry: %d %s, want 200 replay of %s", again.Code, again.Body, relID)
	}
	if n := countRows(t, db, &store.Release{}, "variant_id = ?", v.ID); n != 2 {
		t.Fatalf("retry changed releases: %d", n)
	}
	if n := countRows(t, db, &store.Release{}, "id = ?", "rel_old2"); n != 1 {
		t.Fatal("retry pruned another old release")
	}
	if n := countRows(t, db, &store.Event{}, "type = ? AND variant_id = ?", "upload", v.ID); n != 1 {
		t.Fatalf("upload events = %d, want 1", n)
	}

	// The same key asking for anything else is refused.
	other := []byte("another package")
	for name, rr := range map[string]*httptest.ResponseRecorder{
		"other package": postReceiptForm(t, db, cfg, false, map[string]string{"variant_id": v.ID, "version": "1.0", "build": "3", "request_key": "op-1", "source_sha256": receiptSHA(other)}, other),
		"other version": postReceiptForm(t, db, cfg, false, map[string]string{"variant_id": v.ID, "version": "1.1", "build": "3", "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}, receiptPackage),
		"smart":         postReceiptForm(t, db, cfg, true, fields, receiptPackage),
	} {
		if rr.Code != http.StatusConflict || errorCode(t, rr) != "REQUEST_KEY_REUSED" {
			t.Errorf("%s: %d %s, want 409", name, rr.Code, rr.Body)
		}
	}
	// A retry whose file changed since is refused, not answered with the release.
	for _, smart := range []bool{false, true} {
		changed := postReceiptForm(t, db, cfg, smart, fields, other)
		if changed.Code != http.StatusBadRequest || errorCode(t, changed) != "SOURCE_SHA256_MISMATCH" {
			t.Errorf("changed file, smart=%v: %d %s, want 400", smart, changed.Code, changed.Body)
		}
	}
	// No build (the package's) and build 0 (a replacement) are different requests.
	noBuild := map[string]string{"variant_id": v.ID, "request_key": "op-b", "source_sha256": receiptSHA(receiptPackage)}
	if rr := postReceiptForm(t, db, cfg, true, noBuild, receiptPackage); rr.Code != http.StatusCreated {
		t.Fatalf("smart upload without build: %d %s", rr.Code, rr.Body)
	}
	noBuild["build"] = "0"
	if rr := postReceiptForm(t, db, cfg, true, noBuild, receiptPackage); rr.Code != http.StatusConflict {
		t.Fatalf("same key with build 0: %d %s, want 409", rr.Code, rr.Body)
	}
	// A file that does not match source_sha256 is not recorded.
	bad := postReceiptForm(t, db, cfg, false, map[string]string{"variant_id": v.ID, "request_key": "op-2", "source_sha256": receiptSHA(other)}, receiptPackage)
	if bad.Code != http.StatusBadRequest || errorCode(t, bad) != "SOURCE_SHA256_MISMATCH" {
		t.Fatalf("mismatched file: %d %s", bad.Code, bad.Body)
	}
	// Publishing the same package again under a new key records a new release.
	fresh := postReceiptForm(t, db, cfg, false, map[string]string{"variant_id": v.ID, "request_key": "op-3", "source_sha256": receiptSHA(receiptPackage)}, receiptPackage)
	if id, _ := responseRelease(t, fresh); fresh.Code != http.StatusCreated || id == relID {
		t.Fatalf("new key: %d %s", fresh.Code, fresh.Body)
	}

	if err := db.Delete(&store.Release{}, "id = ?", relID).Error; err != nil {
		t.Fatal(err)
	}
	gone := postReceiptForm(t, db, cfg, false, fields, receiptPackage)
	if gone.Code != http.StatusGone || errorCode(t, gone) != "RELEASE_DELETED" {
		t.Fatalf("retry after delete: %d %s, want 410", gone.Code, gone.Body)
	}
}

func TestUploadsWithoutRequestKeyRecordNoReceipt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	fields := map[string]string{"variant_id": v.ID, "version": "1.0"}
	a := postReceiptForm(t, db, cfg, false, fields, receiptPackage)
	b := postReceiptForm(t, db, cfg, false, fields, receiptPackage)
	idA, _ := responseRelease(t, a)
	idB, _ := responseRelease(t, b)
	if a.Code != http.StatusCreated || b.Code != http.StatusCreated || idA == idB {
		t.Fatalf("uploads without key: %d %d, %s %s", a.Code, b.Code, idA, idB)
	}
	if n := countRows(t, db, &store.UploadReceipt{}, "1 = 1"); n != 0 {
		t.Fatalf("receipts = %d, want 0", n)
	}
	bad := postReceiptForm(t, db, cfg, false, map[string]string{"variant_id": v.ID, "request_key": "bad key", "source_sha256": receiptSHA(receiptPackage)}, receiptPackage)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid key: %d", bad.Code)
	}
}

func TestConcurrentFormUploadsWithOneKeyRecordOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	fields := map[string]string{"variant_id": v.ID, "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}
	const n = 5
	ids := make([]string, n)
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := postReceiptForm(t, db, cfg, false, fields, receiptPackage)
			codes[i] = rr.Code
			ids[i], _ = responseRelease(t, rr)
		}()
	}
	wg.Wait()
	created := 0
	for i := range n {
		if codes[i] == http.StatusCreated {
			created++
		}
		if ids[i] == "" || ids[i] != ids[0] {
			t.Fatalf("answers %v %v, want one release", codes, ids)
		}
	}
	if created != 1 {
		t.Fatalf("answers %v, want one 201", codes)
	}
	if c := countRows(t, db, &store.Release{}, "variant_id = ?", v.ID); c != 1 {
		t.Fatalf("releases = %d, want 1", c)
	}
	if c := countRows(t, db, &store.Event{}, "type = ?", "upload"); c != 1 {
		t.Fatalf("upload events = %d, want 1", c)
	}
	// Each attempt staged its package under its own release ID; only the winner's is left.
	dirs, _ := os.ReadDir(filepath.Join("uploads", v.ProductID, v.ID))
	if len(dirs) != 1 || dirs[0].Name() != ids[0] {
		t.Fatalf("local release dirs = %v, want only %s", dirs, ids[0])
	}
}

// fakeS3 is enough of S3 for direct uploads: objects by key, without the bucket.
type fakeS3 struct {
	mu         sync.Mutex
	objects    map[string][]byte
	denyDelete bool
}

func newFakeS3(t *testing.T, db *gorm.DB) *fakeS3 {
	t.Helper()
	f := &fakeS3{objects: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>`+key+`</Key><UploadId>up1</UploadId></InitiateMultipartUploadResult>`)
		case http.MethodPut:
			f.objects[key], _ = io.ReadAll(r.Body)
		case http.MethodGet:
			if b, ok := f.objects[key]; ok {
				_, _ = w.Write(b)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodDelete:
			if f.denyDelete {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			delete(f.objects, key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	err := db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type": "s3", "s3_endpoint": srv.URL, "s3_bucket": "bucket", "s3_access_key": "ak", "s3_secret_key": "sk",
	}).Error
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeS3) has(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[key]
	return ok
}

// seedDirectUpload stands for a direct upload the client has completed.
func seedDirectUpload(t *testing.T, db *gorm.DB, s3 *fakeS3, v store.Variant, id, requestKey string) store.UploadSession {
	t.Helper()
	s := store.UploadSession{
		ID: id, ProductID: v.ProductID, VariantID: v.ID, ReleaseID: "rel_" + strings.TrimPrefix(id, "upl_"), FileName: "app.tar.gz",
		SizeBytes: int64(len(receiptPackage)), PartSize: directPartSize, Status: directProcessing, RequestKey: requestKey,
	}
	if requestKey != "" {
		s.SourceSHA256 = receiptSHA(receiptPackage)
	}
	s.ObjectKey = releaseS3Key(s.ProductID, s.VariantID, s.ReleaseID, s.FileName)
	s3.mu.Lock()
	s3.objects[s.ObjectKey] = receiptPackage
	s3.mu.Unlock()
	if err := db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

// A direct upload completed while a form upload with the same key was
// recorded: the direct upload reports that release and deletes only its own object.
func TestDirectUploadLosingToFormUploadKeepsWinnersObject(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3 := newFakeS3(t, db)
	s := seedDirectUpload(t, db, s3, v, "upl_direct1", "op-1")

	form := postReceiptForm(t, db, cfg, false, map[string]string{"variant_id": v.ID, "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}, receiptPackage)
	winner, _ := responseRelease(t, form)
	if form.Code != http.StatusCreated {
		t.Fatalf("form upload: %d %s", form.Code, form.Body)
	}
	processDirectUpload(db, cfg, s.ID)

	var got store.UploadSession
	db.First(&got, "id = ?", s.ID)
	if got.Status != directDone || got.ReleaseID != winner {
		t.Fatalf("direct upload = %s %s, want done %s", got.Status, got.ReleaseID, winner)
	}
	if n := countRows(t, db, &store.Release{}, "variant_id = ?", v.ID); n != 1 {
		t.Fatalf("releases = %d, want 1", n)
	}
	if n := countRows(t, db, &store.Event{}, "type = ?", "upload"); n != 1 {
		t.Fatalf("upload events = %d, want 1", n)
	}
	if !s3.has(releaseS3Key(v.ProductID, v.ID, winner, "app.tar.gz")) {
		t.Fatal("the winner's object was deleted")
	}
	if s3.has(s.ObjectKey) {
		t.Fatal("the direct upload's own object was left behind")
	}
	// The direct upload answers with the winner's release.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rr := serveTest(func(c *gin.Context) {
		c.Params = gin.Params{{Key: "uploadID", Value: s.ID}}
		GetDirectUpload(db, cfg)(c)
	}, req, nil)
	data := decodeJSON(t, rr)["data"].(map[string]any)
	if rel := data["result"].(map[string]any)["release"].(map[string]any); rel["id"] != winner {
		t.Fatalf("direct upload result = %v, want %s", rel["id"], winner)
	}

	// Starting it again with the key gets the release, not a new upload.
	start := postReceiptJSON(t, StartDirectUpload(db, cfg), gin.H{
		"variant_id": v.ID, "file_name": "app.tar.gz", "size": len(receiptPackage), "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage),
	})
	if id, replayed := responseRelease(t, start); start.Code != http.StatusOK || id != winner || !replayed {
		t.Fatalf("restart: %d %s", start.Code, start.Body)
	}
}

func TestDirectUploadReceipts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3 := newFakeS3(t, db)

	// Without a key: recorded as before, no receipt.
	plain := seedDirectUpload(t, db, s3, v, "upl_plain", "")
	processDirectUpload(db, cfg, plain.ID)
	if n := countRows(t, db, &store.Release{}, "id = ?", plain.ReleaseID); n != 1 {
		t.Fatal("direct upload without key was not recorded")
	}
	start := postReceiptJSON(t, StartDirectUpload(db, cfg), gin.H{"variant_id": v.ID, "file_name": "app.tar.gz", "size": 10})
	if start.Code != http.StatusCreated {
		t.Fatalf("start without key: %d %s", start.Code, start.Body)
	}

	// With a key: the receipt is recorded.
	keyed := seedDirectUpload(t, db, s3, v, "upl_keyed", "op-1")
	processDirectUpload(db, cfg, keyed.ID)
	var r store.UploadReceipt
	if err := db.First(&r, "variant_id = ? AND request_key = ?", v.ID, "op-1").Error; err != nil || r.ReleaseID != keyed.ReleaseID {
		t.Fatalf("receipt = %+v, %v", r, err)
	}
	if n := countRows(t, db, &store.UploadReceipt{}, "1 = 1"); n != 1 {
		t.Fatalf("receipts = %d, want 1", n)
	}

	// A file that does not match source_sha256 fails and is not recorded.
	wrong := seedDirectUpload(t, db, s3, v, "upl_wrong", "op-2")
	db.Model(&store.UploadSession{}).Where("id = ?", wrong.ID).Update("source_sha256", receiptSHA([]byte("other")))
	processDirectUpload(db, cfg, wrong.ID)
	var got store.UploadSession
	db.First(&got, "id = ?", wrong.ID)
	if got.Status != directFailed || got.ErrorCode != "SOURCE_SHA256_MISMATCH" {
		t.Fatalf("mismatched upload = %s %s", got.Status, got.ErrorCode)
	}
	if n := countRows(t, db, &store.Release{}, "id = ?", wrong.ReleaseID); n != 0 {
		t.Fatal("mismatched upload was recorded")
	}

	// Receipts outlive the week finished direct uploads are kept.
	db.Model(&store.UploadSession{}).Where("1 = 1").Update("updated_at", time.Now().Add(-8*24*time.Hour))
	expireDirectUploads(db, cfg)
	if n := countRows(t, db, &store.UploadSession{}, "status IN ?", []string{directDone, directFailed}); n != 0 {
		t.Fatalf("finished uploads left: %d", n)
	}
	if n := countRows(t, db, &store.UploadReceipt{}, "1 = 1"); n != 1 {
		t.Fatal("expiring direct uploads deleted the receipt")
	}
}

func TestLANPublishReceipts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	// LAN publishing needs private S3 settings; these calls do not reach S3.
	db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type": "s3", "s3_endpoint": "https://s3.example.invalid", "s3_bucket": "bucket", "s3_access_key": "ak", "s3_secret_key": "sk",
	})
	request := gin.H{"request_key": "op-1", "source_sha256": receiptSHA(receiptPackage), "smart": true, "version": "1.0"}
	commit := func(signedSHA string, req any) *httptest.ResponseRecorder {
		body := gin.H{"variant_id": v.ID, "file_name": "app.tar.gz", "version": "1.0", "build": 7, "sha256": signedSHA, "size": 100}
		if req != nil {
			body["request"] = req
		}
		return postReceiptJSON(t, LANPublishCommit(db, cfg), body)
	}

	first := commit(strings.Repeat("a", 64), request)
	relID, _ := responseRelease(t, first)
	if first.Code != http.StatusCreated {
		t.Fatalf("commit: %d %s", first.Code, first.Body)
	}
	// A retry signs the package again, so its output differs; it still gets the first release.
	again := commit(strings.Repeat("b", 64), request)
	if id, replayed := responseRelease(t, again); again.Code != http.StatusOK || id != relID || !replayed {
		t.Fatalf("retry: %d %s", again.Code, again.Body)
	}
	// Retries are answered from the receipt even when S3 is not set up now.
	db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("storage_type", "local")
	if rr := commit(strings.Repeat("d", 64), request); rr.Code != http.StatusOK {
		t.Fatalf("commit retry on local storage: %d %s", rr.Code, rr.Body)
	}
	if rr := postReceiptJSON(t, LANPublishPrepare(db, cfg), gin.H{"variant_id": v.ID, "file_name": "app.tar.gz", "request": request}); rr.Code != http.StatusOK {
		t.Fatalf("prepare retry on local storage: %d %s", rr.Code, rr.Body)
	}
	if rr := commit(strings.Repeat("d", 64), gin.H{"request_key": "op-new", "source_sha256": receiptSHA(receiptPackage)}); rr.Code != http.StatusConflict || errorCode(t, rr) != lanPublishUnavailable {
		t.Fatalf("new release on local storage: %d %s", rr.Code, rr.Body)
	}
	db.Model(&store.SystemSettings{}).Where("id = ?", "default").Update("storage_type", "s3")
	data := decodeJSON(t, again)["data"].(map[string]any)
	if data["release"].(map[string]any)["lan_only"] != true {
		t.Fatal("replay did not report lan_only")
	}
	prep := postReceiptJSON(t, LANPublishPrepare(db, cfg), gin.H{"variant_id": v.ID, "file_name": "app.tar.gz", "request": request})
	if id, replayed := responseRelease(t, prep); prep.Code != http.StatusOK || id != relID || !replayed {
		t.Fatalf("prepare retry: %d %s", prep.Code, prep.Body)
	}
	// The same key by another path gets the same release.
	form := postReceiptForm(t, db, cfg, true, map[string]string{"variant_id": v.ID, "version": "1.0", "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}, receiptPackage)
	if id, replayed := responseRelease(t, form); form.Code != http.StatusOK || id != relID || !replayed {
		t.Fatalf("form retry: %d %s", form.Code, form.Body)
	}
	if n := countRows(t, db, &store.Release{}, "variant_id = ?", v.ID); n != 1 {
		t.Fatalf("releases = %d, want 1", n)
	}
	if n := countRows(t, db, &store.Event{}, "type = ?", "upload"); n != 1 {
		t.Fatalf("upload events = %d, want 1", n)
	}
	conflict := commit(strings.Repeat("c", 64), gin.H{"request_key": "op-1", "source_sha256": receiptSHA([]byte("other")), "smart": true, "version": "1.0"})
	if conflict.Code != http.StatusConflict {
		t.Fatalf("other request: %d %s", conflict.Code, conflict.Body)
	}
	// Without a request, as an older cache sends: a new release every time.
	old := commit(strings.Repeat("a", 64), nil)
	if id, _ := responseRelease(t, old); old.Code != http.StatusCreated || id == relID {
		t.Fatalf("commit without request: %d %s", old.Code, old.Body)
	}
}

func TestGetUploadReceiptOnlyForGrantedProducts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	up := postReceiptForm(t, db, cfg, false, map[string]string{"variant_id": v.ID, "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}, receiptPackage)
	relID, _ := responseRelease(t, up)

	get := func(key string, p *middleware.Principal) *httptest.ResponseRecorder {
		return serveTest(GetUploadReceipt(db, cfg), httptest.NewRequest(http.MethodGet, "/?variant_id="+v.ID+"&request_key="+key, nil), p)
	}
	ok := get("op-1", &middleware.Principal{Products: map[string]bool{v.ProductID: true}})
	data := decodeJSON(t, ok)["data"].(map[string]any)
	if ok.Code != http.StatusOK || data["receipt"].(map[string]any)["release_id"] != relID {
		t.Fatalf("granted: %d %s", ok.Code, ok.Body)
	}
	if rr := get("op-1", &middleware.Principal{Products: map[string]bool{"prd_other": true}}); rr.Code != http.StatusNotFound {
		t.Fatalf("other product's token: %d %s", rr.Code, rr.Body)
	}
	if rr := get("op-2", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown key: %d", rr.Code)
	}
	db.Delete(&store.Release{}, "id = ?", relID)
	if rr := get("op-1", nil); rr.Code != http.StatusGone {
		t.Fatalf("deleted release: %d", rr.Code)
	}
}

// Regression: when the cache could not queue a recorded release for S3 it
// still answered 201, so nobody learned the release would stay office-only.
func TestLANPublishFailsWhenPendingCannotBeQueued(t *testing.T) {
	gin.SetMode(gin.TestMode)
	product := store.Product{ID: "prd_linux", Slug: "linux"}
	variant := store.Variant{ID: "var_linux", ProductID: product.ID, Platform: "linux"}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/api/lan-publish/prepare":
			_ = json.NewEncoder(w).Encode(gin.H{"ok": true, "data": lanPublishPrepared{Target: uploadTarget{Product: product, Variant: variant}}})
		case "/admin/api/lan-publish/commit":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"ok":true,"data":{"release":{"id":"rel_cafe0001"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()
	dir := t.TempDir()
	// The pending queue cannot be created.
	if err := os.WriteFile(filepath.Join(dir, ".pending"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h := LANPublishHandler(dir, origin.URL, []byte("key"), make(chan struct{}, 1), http.NotFoundHandler())
	req := makeMultipartRequest(t, "/upload", map[string]string{"variant_id": variant.ID}, "app.tar.gz", receiptPackage)
	req.Header.Set("X-Auth-Token", "token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code == http.StatusCreated || errorCode(t, rr) != "LAN_QUEUE_FAILED" || !strings.Contains(rr.Body.String(), "rel_cafe0001") {
		t.Fatalf("got %d %s, want LAN_QUEUE_FAILED naming the release", rr.Code, rr.Body)
	}
}

// A form upload and a direct upload read build the same way.
func TestRequestFingerprintBuild(t *testing.T) {
	seven := int64(7)
	fp := func(r uploadRequest) string {
		r.RequestKey, r.SourceSHA256 = "op-1", receiptSHA(receiptPackage)
		rec, err := r.receipt("var_x")
		if err != nil {
			t.Fatal(err)
		}
		return rec.Fingerprint
	}
	direct := func(build int64) string {
		rec, err := directUploadReceipt(store.UploadSession{VariantID: "var_x", RequestKey: "op-1", SourceSHA256: receiptSHA(receiptPackage), Build: build})
		if err != nil {
			t.Fatal(err)
		}
		return rec.Fingerprint
	}
	if direct(0) != fp(uploadRequest{}) || direct(7) != fp(uploadRequest{Build: &seven}) {
		t.Fatal("direct and form uploads fingerprint the same build differently")
	}
	zero := int64(0)
	if fp(uploadRequest{}) == fp(uploadRequest{Build: &zero}) {
		t.Fatal("no build and build 0 share a fingerprint")
	}
}

// An attempt that lost to another with the same key, and whose object S3
// would not delete then, leaves the object to be deleted later.
func TestLosingAttemptObjectIsDeletedLater(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()
	v := seedVariant(t, db, "linux", "com.example.linux")
	s3 := newFakeS3(t, db)
	s := seedDirectUpload(t, db, s3, v, "upl_direct1", "op-1")
	form := postReceiptForm(t, db, cfg, false, map[string]string{"variant_id": v.ID, "request_key": "op-1", "source_sha256": receiptSHA(receiptPackage)}, receiptPackage)
	winner, _ := responseRelease(t, form)

	s3.mu.Lock()
	s3.denyDelete = true
	s3.mu.Unlock()
	processDirectUpload(db, cfg, s.ID)
	var got store.UploadSession
	db.First(&got, "id = ?", s.ID)
	if got.Status != directDone || got.ReleaseID != winner {
		t.Fatalf("direct upload = %s %s, want done %s", got.Status, got.ReleaseID, winner)
	}

	// The form path's losing branch: its release is not recorded, its object stays for later.
	target, err := loadUploadTarget(db, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	p := plainUploadParams(target, uploadFields{})
	if p.Receipt, err = (uploadRequest{RequestKey: "op-1", SourceSHA256: receiptSHA(receiptPackage)}).receipt(v.ID); err != nil {
		t.Fatal(err)
	}
	release := newUploadRelease(p, "rel_formloser", ".tar.gz")
	release.FileName = "app.tar.gz"
	staged := filepath.Join(t.TempDir(), "app.tar.gz")
	if err := os.WriteFile(staged, receiptPackage, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, fail := finishUpload(t.Context(), db, cfg, p, &release, staged, "", 0, false, "", "", nil); fail == nil || fail.Code != receiptTaken {
		t.Fatalf("losing form attempt: %+v", fail)
	}
	formKey := releaseS3Key(v.ProductID, v.ID, "rel_formloser", "app.tar.gz")
	for _, key := range []string{s.ObjectKey, formKey} {
		if !s3.has(key) || countRows(t, db, &store.ObjectCleanup{}, "object_key = ?", key) != 1 {
			t.Fatalf("%s: object kept=%v, want kept and queued for deletion", key, s3.has(key))
		}
	}

	retryObjectCleanups(db, cfg) // S3 still refuses
	if n := countRows(t, db, &store.ObjectCleanup{}, "1 = 1"); n != 2 {
		t.Fatalf("queued deletions after failed retry = %d, want 2", n)
	}
	s3.mu.Lock()
	s3.denyDelete = false
	s3.mu.Unlock()
	retryObjectCleanups(db, cfg)
	if s3.has(s.ObjectKey) || s3.has(formKey) || countRows(t, db, &store.ObjectCleanup{}, "1 = 1") != 0 {
		t.Fatal("retry did not delete the losing objects")
	}
	if !s3.has(releaseS3Key(v.ProductID, v.ID, winner, "app.tar.gz")) {
		t.Fatal("the winner's object was deleted")
	}
}
