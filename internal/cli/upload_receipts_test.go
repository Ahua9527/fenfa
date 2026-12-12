package cli

import (
	"bytes"
	"context"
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
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"github.com/openprx/fenfa/internal/client"
	"github.com/openprx/fenfa/internal/store"
)

// receiptHarness runs the CLI against the real server handlers and SQLite,
// behind a proxy that can lose replies, and an optional stand-in office cache
// that records through the server the way the real one does.
type receiptHarness struct {
	t       *testing.T
	db      *gorm.DB
	workDir string
	backend http.Handler
	proxy   *httptest.Server

	receipts bool   // the server declares upload_receipts
	cacheURL string // the office cache the server names, if any

	mu sync.Mutex
	// posts are the upload forms that reached the proxy ("vps") or the cache.
	posts []uploadPost
	// vpsFail and cacheFail choose what goes wrong for a file: "reject" answers
	// 502 without recording, "drop" records and then closes the connection,
	// "queue-failed" and "origin-unreachable" record and answer what the cache
	// answers then. "" passes the reply on.
	vpsFail, cacheFail func(file string) string
	lookups            atomic.Int32
}

type uploadPost struct {
	via, file, key, sha256, releaseID string
}

func newReceiptHarness(t *testing.T, receipts bool) *receiptHarness {
	t.Helper()
	backend, workDir, db := startTestFenfaServerDB(t)
	h := &receiptHarness{t: t, db: db, workDir: workDir, backend: backend.Config.Handler, receipts: receipts}
	h.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/admin/api/upload-config":
			data := map[string]any{"storage_type": "local", "lan_cache_origin": h.cacheURL}
			if h.receipts {
				data["upload_receipts"] = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
		case r.URL.Path == "/admin/api/upload-receipts":
			h.lookups.Add(1)
			h.backend.ServeHTTP(w, r)
		case r.Method == http.MethodPost && (r.URL.Path == "/upload" || r.URL.Path == "/smart-upload"):
			h.serveUpload(w, r, "vps", h.vpsFail)
		default:
			h.backend.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(h.proxy.Close)
	t.Setenv("FENFA_SERVER", h.proxy.URL)
	t.Setenv("FENFA_UPLOAD_URL", "")
	t.Setenv("FENFA_TOKEN", "test-admin-token")
	t.Setenv("FENFA_CONFIG", filepath.Join(workDir, "cli", "config.json"))
	return h
}

// startCache starts a stand-in office cache. passesKeys sets the probe header
// of a cache that passes request keys on.
func (h *receiptHarness) startCache(passesKeys bool) *httptest.Server {
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			if passesKeys {
				w.Header().Set("X-Fenfa-Upload-Receipts", "1")
			}
			return
		}
		h.serveUpload(w, r, "cache", h.cacheFail)
	}))
	h.t.Cleanup(cache.Close)
	h.cacheURL = cache.URL
	return cache
}

func (h *receiptHarness) serveUpload(w http.ResponseWriter, r *http.Request, via string, fail func(string) string) {
	body, _ := io.ReadAll(r.Body)
	form := r.Clone(r.Context())
	form.Body = io.NopCloser(bytes.NewReader(body))
	if err := form.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	post := uploadPost{via: via, file: form.MultipartForm.File["app_file"][0].Filename, key: form.FormValue("request_key"), sha256: form.FormValue("source_sha256")}
	mode := ""
	if fail != nil {
		mode = fail(post.file)
	}
	// Noted before answering, so the CLI never sees an answer before the test sees the post.
	note := func() { h.mu.Lock(); h.posts = append(h.posts, post); h.mu.Unlock() }
	if mode == "reject" {
		note()
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.backend.ServeHTTP(rec, r)
	var env struct {
		Data struct {
			Release struct {
				ID string `json:"id"`
			} `json:"release"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	post.releaseID = env.Data.Release.ID
	note()
	switch mode {
	case "drop":
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			conn.Close()
		}
	case "queue-failed":
		writeAPIError(w, http.StatusInternalServerError, "LAN_QUEUE_FAILED", "recorded "+post.releaseID+", but it could not be queued")
	case "origin-unreachable":
		writeAPIError(w, http.StatusBadGateway, "ORIGIN_UNREACHABLE", "lost the server's reply")
	default:
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}
}

func writeAPIError(w http.ResponseWriter, status int, code, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]any{"code": code, "message": msg}})
}

func (h *receiptHarness) postsSoFar() []uploadPost {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]uploadPost(nil), h.posts...)
}

func (h *receiptHarness) writePackage(name, content string) string {
	p := filepath.Join(h.workDir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *receiptHarness) upload(file string, extra ...string) (int, map[string]any, string) {
	h.t.Helper()
	code, env, _, stderr := runCLI(h.t, "", append([]string{"release", "upload", file, "--product", "orbit", "--create-missing", "--json"}, extra...)...)
	return code, env, stderr
}

func (h *receiptHarness) pendingKeys() int {
	entries, err := os.ReadDir(filepath.Join(h.workDir, "cli", "pending-uploads"))
	if err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}
	return len(entries)
}

func (h *receiptHarness) count(model any, where string, args ...any) int64 {
	var n int64
	if err := h.db.Model(model).Where(where, args...).Count(&n).Error; err != nil {
		h.t.Fatal(err)
	}
	return n
}

func uploadedRelease(env map[string]any) (string, bool) {
	data, _ := env["data"].(map[string]any)
	rel, _ := data["release"].(map[string]any)
	id, _ := rel["id"].(string)
	replayed, _ := data["replayed"].(bool)
	return id, replayed
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// The cache records the release but its reply to the CLI is lost. Running the
// same command again from a fresh CLI, with the cache gone, reports that
// release without uploading again: one release, one upload event, retention
// applied once. Once confirmed, the same package uploads as a new release.
func TestRerunAfterLostCacheReplyReportsRecordedRelease(t *testing.T) {
	for _, mode := range []string{"drop", "queue-failed", "origin-unreachable"} {
		t.Run(mode, func(t *testing.T) {
			h := newReceiptHarness(t, true)
			cache := h.startCache(true)
			var ids []string
			for _, v := range []string{"1.0.1", "1.0.2"} {
				code, env, stderr := h.upload(h.writePackage("Orbit-"+v+"-arm64.dmg", "package "+v))
				id, _ := uploadedRelease(env)
				if code != client.ExitOK || id == "" {
					t.Fatalf("upload %s: code=%d stderr=%s", v, code, stderr)
				}
				ids = append(ids, id)
			}
			if err := h.db.Model(&store.Product{}).Where("slug = ?", "orbit").Updates(store.Product{RetainReleases: 2}).Error; err != nil {
				t.Fatal(err)
			}

			pkg := h.writePackage("Orbit-1.0.3-arm64.dmg", "package 1.0.3")
			h.cacheFail = func(string) string { return mode }
			code, _, stderr := h.upload(pkg)
			// The cache's own message says the release was recorded; other failures leave it unknown.
			want := "request key is saved"
			if mode == "queue-failed" {
				want = "LAN_QUEUE_FAILED"
			}
			if code == client.ExitOK || !strings.Contains(stderr, want) || (mode == "queue-failed" && strings.Contains(stderr, "unknown")) {
				t.Fatalf("lost reply: code=%d stderr=%s", code, stderr)
			}
			posts := h.postsSoFar()
			lost := posts[len(posts)-1]
			if len(posts) != 3 || lost.via != "cache" || lost.key == "" || lost.sha256 != sha256Hex("package 1.0.3") || lost.releaseID == "" {
				t.Fatalf("the lost upload should have gone once through the cache with a request key: %+v", posts)
			}
			if h.pendingKeys() != 1 || h.count(&store.Release{}, "1 = 1") != 2 || h.count(&store.Event{}, "type = ?", "upload") != 3 {
				t.Fatalf("after the lost reply: pending=%d releases=%d events=%d", h.pendingKeys(), h.count(&store.Release{}, "1 = 1"), h.count(&store.Event{}, "type = ?", "upload"))
			}

			cache.Close()
			h.cacheFail = nil
			code, env, stderr := h.upload(pkg)
			id, replayed := uploadedRelease(env)
			if code != client.ExitOK || id != lost.releaseID || !replayed {
				t.Fatalf("rerun: code=%d id=%s replayed=%v, want %s; stderr=%s", code, id, replayed, lost.releaseID, stderr)
			}
			if n := len(h.postsSoFar()); n != 3 {
				t.Fatalf("rerun uploaded the package again: %d posts", n)
			}
			if h.count(&store.Event{}, "type = ?", "upload") != 3 || h.count(&store.Release{}, "1 = 1") != 2 || h.count(&store.Release{}, "id = ?", ids[1]) != 1 {
				t.Fatal("rerun recorded or pruned a release")
			}
			if h.pendingKeys() != 0 {
				t.Fatal("confirmed upload left its request key saved")
			}

			code, env, stderr = h.upload(pkg)
			again, replayed := uploadedRelease(env)
			posts = h.postsSoFar()
			if code != client.ExitOK || again == "" || again == lost.releaseID || replayed || len(posts) != 4 || posts[3].key == lost.key {
				t.Fatalf("uploading again after confirmation should record a new release with a new key: code=%d id=%s posts=%+v stderr=%s", code, again, posts, stderr)
			}
		})
	}
}

// The server recorded nothing: the rerun uploads with the same request key.
func TestRerunUploadsWithSameKeyWhenNothingRecorded(t *testing.T) {
	h := newReceiptHarness(t, true)
	h.vpsFail = func(string) string { return "reject" }
	pkg := h.writePackage("Orbit-1.0.0-arm64.dmg", "package")
	if code, _, stderr := h.upload(pkg); code == client.ExitOK || !strings.Contains(stderr, "request key is saved") {
		t.Fatalf("rejected upload: code=%d stderr=%s", code, stderr)
	}
	h.vpsFail = nil
	code, env, stderr := h.upload(pkg)
	id, replayed := uploadedRelease(env)
	posts := h.postsSoFar()
	if code != client.ExitOK || id == "" || replayed || len(posts) != 2 || posts[0].key == "" || posts[1].key != posts[0].key || h.lookups.Load() != 1 {
		t.Fatalf("rerun: code=%d id=%s replayed=%v posts=%+v lookups=%d stderr=%s", code, id, replayed, posts, h.lookups.Load(), stderr)
	}
	if h.count(&store.Release{}, "1 = 1") != 1 || h.pendingKeys() != 0 {
		t.Fatal("want one release and no saved key")
	}
}

// A server without upload receipts gets uploads as before, and a lost reply
// is reported as unknown instead of being retried.
func TestUploadToServerWithoutReceipts(t *testing.T) {
	h := newReceiptHarness(t, false)
	cache := h.startCache(true)
	if code, _, stderr := h.upload(h.writePackage("Orbit-1.0.0-arm64.dmg", "one")); code != client.ExitOK {
		t.Fatalf("upload through the cache: %s", stderr)
	}
	cache.Close()
	h.cacheURL = ""
	h.vpsFail = func(string) string { return "drop" }
	pkg := h.writePackage("Orbit-1.0.1-arm64.dmg", "two")
	code, _, stderr := h.upload(pkg)
	if code == client.ExitOK || !strings.Contains(stderr, "does not keep upload receipts") {
		t.Fatalf("lost reply: code=%d stderr=%s", code, stderr)
	}
	posts := h.postsSoFar()
	if len(posts) != 2 || posts[0].via != "cache" || posts[1].via != "vps" || posts[0].key != "" || posts[1].key != "" {
		t.Fatalf("uploads should go as before, without request keys: %+v", posts)
	}
	if h.lookups.Load() != 0 || h.pendingKeys() != 0 {
		t.Fatal("no receipts should be looked up or saved")
	}

	h.vpsFail = nil
	code, _, stderr = h.upload(pkg, "--idempotency-key", "ci-1")
	if code != client.ExitUsage || !strings.Contains(stderr, "IDEMPOTENCY_UNSUPPORTED") || len(h.postsSoFar()) != 2 {
		t.Fatalf("--idempotency-key on an older server: code=%d stderr=%s", code, stderr)
	}
}

// A cache that does not pass request keys on is skipped while the server
// keeps receipts; one that does gets the key.
func TestUploadSkipsCacheThatDropsRequestKeys(t *testing.T) {
	h := newReceiptHarness(t, true)
	h.startCache(false)
	if code, _, stderr := h.upload(h.writePackage("Orbit-1.0.0-arm64.dmg", "one")); code != client.ExitOK {
		t.Fatalf("upload: %s", stderr)
	}
	h.startCache(true)
	if code, _, stderr := h.upload(h.writePackage("Orbit-1.0.1-arm64.dmg", "two")); code != client.ExitOK {
		t.Fatalf("upload: %s", stderr)
	}
	posts := h.postsSoFar()
	if len(posts) != 2 || posts[0].via != "vps" || posts[1].via != "cache" || posts[0].sha256 != sha256Hex("one") || posts[1].sha256 != sha256Hex("two") || posts[0].key == "" || posts[1].key == "" {
		t.Fatalf("posts: %+v", posts)
	}
}

func TestUploadWithIdempotencyKey(t *testing.T) {
	h := newReceiptHarness(t, true)
	pkg := h.writePackage("Orbit-1.0.0-arm64.dmg", "package")
	if code, _, stderr := h.upload(pkg, "--idempotency-key", "not a key"); code != client.ExitUsage || !strings.Contains(stderr, "INVALID_IDEMPOTENCY_KEY") {
		t.Fatalf("invalid key: code=%d stderr=%s", code, stderr)
	}
	code, env, stderr := h.upload(pkg, "--idempotency-key", "ci-run-42")
	first, _ := uploadedRelease(env)
	if code != client.ExitOK || first == "" {
		t.Fatalf("upload: %s", stderr)
	}
	// The retry is sent without a lookup, and the server answers with the release it recorded.
	code, env, stderr = h.upload(pkg, "--idempotency-key", "ci-run-42")
	id, replayed := uploadedRelease(env)
	posts := h.postsSoFar()
	// Local storage: the server replays it from the direct upload start, before any bytes are sent.
	if code != client.ExitOK || id != first || !replayed || len(posts) != 1 || posts[0].key != "ci-run-42" {
		t.Fatalf("retry with the same key: code=%d id=%s replayed=%v posts=%+v stderr=%s", code, id, replayed, posts, stderr)
	}
	// The same key for another package must not report the first one's release.
	code, _, stderr = h.upload(h.writePackage("Orbit-1.0.1-arm64.dmg", "other"), "--idempotency-key", "ci-run-42")
	if code == client.ExitOK || !strings.Contains(stderr, "REQUEST_KEY_REUSED") {
		t.Fatalf("same key, other package: code=%d stderr=%s", code, stderr)
	}
	if h.pendingKeys() != 0 || h.lookups.Load() != 0 || h.count(&store.Release{}, "1 = 1") != 1 {
		t.Fatal("an explicit key should be neither saved nor looked up, and record one release")
	}
}

// The release an earlier run recorded was deleted: the rerun says so and
// forgets the key, and the next run uploads the package as a new release.
func TestRerunAfterRecordedReleaseWasDeleted(t *testing.T) {
	h := newReceiptHarness(t, true)
	h.vpsFail = func(string) string { return "drop" }
	pkg := h.writePackage("Orbit-1.0.0-arm64.dmg", "package")
	if code, _, stderr := h.upload(pkg); code == client.ExitOK {
		t.Fatalf("lost reply should fail: %s", stderr)
	}
	h.vpsFail = nil
	lost := h.postsSoFar()[0]
	if err := client.New(h.proxy.URL, "test-admin-token").DeleteRelease(context.Background(), lost.releaseID); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := h.upload(pkg)
	if code == client.ExitOK || !strings.Contains(stderr, "RELEASE_DELETED") || h.pendingKeys() != 0 || len(h.postsSoFar()) != 1 {
		t.Fatalf("rerun after delete: code=%d pending=%d stderr=%s", code, h.pendingKeys(), stderr)
	}
	code, env, stderr := h.upload(pkg)
	id, replayed := uploadedRelease(env)
	posts := h.postsSoFar()
	if code != client.ExitOK || id == "" || id == lost.releaseID || replayed || len(posts) != 2 || posts[1].key == lost.key {
		t.Fatalf("upload after delete: code=%d id=%s posts=%+v stderr=%s", code, id, posts, stderr)
	}
}

// Keys stay saved until the whole batch is confirmed: the rerun reports the
// upload that went through and uploads only the failed one, with its key.
func TestPublishKeepsKeysUntilBatchConfirmed(t *testing.T) {
	h := newReceiptHarness(t, true)
	dmg := h.writePackage("Orbit-1.0.0-arm64.dmg", "mac")
	exe := h.writePackage("Orbit-1.0.0-x64.exe", "MZ windows")
	h.vpsFail = func(file string) string {
		if strings.HasSuffix(file, ".exe") {
			return "reject"
		}
		return ""
	}
	publish := func() (int, map[string]any, string) {
		code, env, _, stderr := runCLI(t, "", "release", "publish", "--product", "orbit", "--create-missing", "--json", dmg, exe)
		return code, env, stderr
	}
	if code, _, stderr := publish(); code != client.ExitPartial {
		t.Fatalf("first publish: code=%d stderr=%s", code, stderr)
	}
	if h.pendingKeys() != 2 {
		t.Fatalf("pending keys after a partial batch = %d, want 2", h.pendingKeys())
	}
	first := h.postsSoFar()

	h.vpsFail = nil
	code, env, stderr := publish()
	if code != client.ExitOK {
		t.Fatalf("rerun: code=%d stderr=%s", code, stderr)
	}
	posts := h.postsSoFar()[len(first):]
	var exeKey string
	for _, p := range first {
		if strings.HasSuffix(p.file, ".exe") {
			exeKey = p.key
		}
	}
	if len(posts) != 1 || !strings.HasSuffix(posts[0].file, ".exe") || posts[0].key == "" || posts[0].key != exeKey {
		t.Fatalf("rerun should upload only the failed package, with its key: %+v", posts)
	}
	for _, r := range env["data"].(map[string]any)["results"].([]any) {
		r := r.(map[string]any)
		if wantReplay := strings.HasSuffix(r["file"].(string), ".dmg"); r["success"] != true || (r["replayed"] == true) != wantReplay {
			t.Fatalf("result %v", r)
		}
	}
	if h.count(&store.Release{}, "1 = 1") != 2 || h.pendingKeys() != 0 {
		t.Fatalf("releases=%d pending=%d", h.count(&store.Release{}, "1 = 1"), h.pendingKeys())
	}
}

// A server that stopped keeping receipts cannot tell whether an unconfirmed
// upload was recorded, so the CLI does not send it again without a key.
func TestUnconfirmedUploadIsNotResentWithoutReceipts(t *testing.T) {
	h := newReceiptHarness(t, true)
	h.vpsFail = func(string) string { return "drop" }
	pkg := h.writePackage("Orbit-1.0.0-arm64.dmg", "package")
	if code, _, stderr := h.upload(pkg); code == client.ExitOK {
		t.Fatalf("lost reply should fail: %s", stderr)
	}
	h.vpsFail, h.receipts = nil, false
	code, _, stderr := h.upload(pkg)
	if code == client.ExitOK || !strings.Contains(stderr, "UNCONFIRMED_UPLOAD") || len(h.postsSoFar()) != 1 || h.pendingKeys() != 1 {
		t.Fatalf("rerun on a server without receipts: code=%d posts=%d stderr=%s", code, len(h.postsSoFar()), stderr)
	}
	if code, _, stderr := h.upload(h.writePackage("Orbit-1.0.1-arm64.dmg", "other")); code != client.ExitOK {
		t.Fatalf("another package should upload as before: %s", stderr)
	}
	if posts := h.postsSoFar(); len(posts) != 2 || posts[1].key != "" {
		t.Fatalf("posts: %+v", posts)
	}
}

// --idempotency-key gives each artifact of a batch its own key, so two
// packages for one variant each record a release, and a rerun replays both.
func TestPublishWithIdempotencyKeyToOneVariant(t *testing.T) {
	h := newReceiptHarness(t, true)
	a := h.writePackage("Orbit-1.0.0-arm64.dmg", "first")
	b := h.writePackage("Orbit-1.0.1-arm64.dmg", "second")
	publish := func(key string) (int, map[string]any, string) {
		code, env, _, stderr := runCLI(t, "", "release", "publish", "--product", "orbit", "--create-missing", "--json", "--idempotency-key", key, a, b)
		return code, env, stderr
	}
	if code, _, stderr := publish(strings.Repeat("k", 120)); code != client.ExitUsage || !strings.Contains(stderr, "INVALID_IDEMPOTENCY_KEY") {
		t.Fatalf("a key too long to extend: code=%d stderr=%s", code, stderr)
	}
	for run := range 2 {
		code, env, stderr := publish("ci-7")
		if code != client.ExitOK {
			t.Fatalf("run %d: code=%d stderr=%s", run, code, stderr)
		}
		for _, r := range env["data"].(map[string]any)["results"].([]any) {
			if r := r.(map[string]any); r["success"] != true || (r["replayed"] == true) != (run == 1) {
				t.Fatalf("run %d result %v", run, r)
			}
		}
	}
	if h.count(&store.Release{}, "1 = 1") != 2 {
		t.Fatalf("releases = %d, want 2", h.count(&store.Release{}, "1 = 1"))
	}
	keys := map[string]bool{}
	for _, p := range h.postsSoFar() {
		if !strings.HasPrefix(p.key, "ci-7:") {
			t.Fatalf("key %q does not extend ci-7", p.key)
		}
		keys[p.key] = true
	}
	if len(keys) != 2 {
		t.Fatalf("want one key per artifact, got %v", keys)
	}
}

// An --idempotency-key given empty, as an unset CI variable gives it, is refused.
func TestEmptyIdempotencyKeyIsRefused(t *testing.T) {
	h := newReceiptHarness(t, true)
	pkg := h.writePackage("Orbit-1.0.0-arm64.dmg", "package")
	for _, args := range [][]string{
		{"release", "upload", pkg, "--product", "orbit", "--create-missing", "--json", "--idempotency-key="},
		{"release", "publish", "--product", "orbit", "--create-missing", "--json", "--idempotency-key", "", pkg},
	} {
		if code, _, _, stderr := runCLI(t, "", args...); code != client.ExitUsage || !strings.Contains(stderr, "INVALID_IDEMPOTENCY_KEY") {
			t.Fatalf("%v: code=%d stderr=%s", args, code, stderr)
		}
	}
	if len(h.postsSoFar()) != 0 {
		t.Fatal("nothing should be uploaded")
	}
}

// An artifact listed twice in one batch gets one key, so one release.
func TestPublishSameArtifactTwiceRecordsOneRelease(t *testing.T) {
	h := newReceiptHarness(t, true)
	dir := filepath.Join(h.workDir, "dist")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "Orbit-1.0.0-arm64.dmg")
	if err := os.WriteFile(pkg, []byte("package"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, env, _, stderr := runCLI(t, "", "release", "publish", "--product", "orbit", "--create-missing", "--json", "--dir", dir, pkg)
	if code != client.ExitOK {
		t.Fatalf("publish: code=%d stderr=%s", code, stderr)
	}
	results := env["data"].(map[string]any)["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["release_id"] != results[1].(map[string]any)["release_id"] {
		t.Fatalf("both entries should report one release: %v", results)
	}
	if h.count(&store.Release{}, "1 = 1") != 1 || h.count(&store.Event{}, "type = ?", "upload") != 1 || h.pendingKeys() != 0 {
		t.Fatal("want one release, one upload event and no saved key")
	}
}
