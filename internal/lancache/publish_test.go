package lancache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openprx/fenfa/internal/client"
)

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// fakeServer is enough of the Fenfa server for the cache's sync and uploads.
type fakeServer struct {
	mu       sync.Mutex
	lanOnly  []LANOnly // nil: the server is too old to list them
	failList bool
	afters   []string
	parts    map[string][]byte // uploaded bytes by release ID
	complete []string
	shas     []string // sha256 sent with start and complete
	feed     []File
}

func (f *fakeServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		reply := func(data any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			ReleaseID string `json:"release_id"`
			SHA256    string `json:"sha256"`
		}
		_ = json.Unmarshal(raw, &body)
		switch r.URL.Path {
		case FeedPath:
			files := f.feed
			if files == nil {
				files = []File{}
			}
			reply(map[string]any{"files": files})
		case LANOnlyPath:
			if f.lanOnly == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if f.failList {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			after := r.URL.Query().Get("after")
			f.afters = append(f.afters, after)
			page := []LANOnly{}
			for _, rel := range f.lanOnly {
				if rel.ID > after && len(page) < LANOnlyPageSize {
					page = append(page, rel)
				}
			}
			reply(map[string]any{"releases": page})
		case "/internal/lan-cache/uploads/start":
			f.shas = append(f.shas, body.SHA256)
			reply(map[string]any{"key": "k", "upload_id": "u", "part_size": 1 << 20, "parts": []map[string]string{{"url": srv.URL + "/part/" + body.ReleaseID}}})
		case "/internal/lan-cache/uploads/complete":
			f.complete = append(f.complete, body.ReleaseID)
			f.shas = append(f.shas, body.SHA256)
			reply(map[string]any{})
		default:
			if id, ok := strings.CutPrefix(r.URL.Path, "/part/"); ok {
				f.parts[id] = raw
				w.Header().Set("ETag", `"e"`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeOld(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// The server recorded a release published here but its reply was lost, so
// the cache has its file and no upload record. The sync queues it again,
// only when the file has the digest the server has now, keeps the files of
// all LAN-only releases, and the queued upload sends that file for that release.
func TestSyncQueuesLANOnlyReleasesWithoutRecord(t *testing.T) {
	dir := t.TempDir()
	good := []byte("signed build")
	wrong := []byte("other bytes!") // as long as good, so only the digest tells them apart
	queued := []byte("queued build")
	unused := []byte("unused build")
	f := &fakeServer{parts: map[string][]byte{}}
	// A full first page, so the cache has to ask for the next one.
	for i := range LANOnlyPageSize {
		f.lanOnly = append(f.lanOnly, LANOnly{ID: fmt.Sprintf("rel_a%04d", i), SHA256: digest([]byte{byte(i), byte(i >> 8)}), Size: 2})
	}
	// The file here named after rel_wrong's digest holds other bytes.
	serverHas := digest([]byte("what the server has"))
	f.lanOnly = append(f.lanOnly,
		LANOnly{ID: "rel_good", SHA256: digest(good), Size: int64(len(good))},
		LANOnly{ID: "rel_wrong", SHA256: serverHas, Size: int64(len(wrong))},
		LANOnly{ID: "rel_queued", SHA256: digest(queued), Size: int64(len(queued))},
	)
	writeOld(t, filepath.Join(dir, digest(good)), good)
	writeOld(t, filepath.Join(dir, serverHas), wrong)
	writeOld(t, filepath.Join(dir, digest(queued)), queued)
	writeOld(t, filepath.Join(dir, digest(unused)), unused)
	if err := AddPending(dir, Pending{ReleaseID: "rel_queued", SHA256: digest(queued)}); err != nil {
		t.Fatal(err)
	}
	srv := f.start(t)

	// While an upload holds the lock, the sync does not wait: it keeps the
	// files and queues nothing.
	PendingMu.Lock()
	err := syncFiles(context.Background(), http.DefaultClient, dir, srv.URL, []byte("key"), 10)
	PendingMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if ids, _ := ListPending(dir); len(ids) != 1 || !exists(dir, digest(good)) {
		t.Fatalf("sync during an upload: pending %v, file kept %v", ids, exists(dir, digest(good)))
	}
	f.afters = nil

	if err := syncFiles(context.Background(), http.DefaultClient, dir, srv.URL, []byte("key"), 10); err != nil {
		t.Fatal(err)
	}
	if !Requeues() {
		t.Fatal("Requeues() = false after the server listed LAN-only releases")
	}
	// Listed before and again after the downloads, a page after rel_a0499 each time.
	if strings.Join(f.afters, ",") != ",rel_a0499,,rel_a0499" {
		t.Fatalf("pages asked after %q", f.afters)
	}
	pending, err := ListPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range pending {
		got[p.ReleaseID] = p.SHA256
	}
	if len(got) != 2 || got["rel_good"] != digest(good) || got["rel_queued"] != digest(queued) {
		t.Fatalf("pending = %v, want rel_good and rel_queued only", got)
	}
	for _, name := range []string{digest(good), serverHas, digest(queued)} {
		if !exists(dir, name) {
			t.Fatalf("file %s of a LAN-only release was removed", name)
		}
	}
	if exists(dir, digest(unused)) {
		t.Fatal("unused file was kept")
	}

	err = uploadPending(context.Background(), http.DefaultClient, &client.Client{UploadHTTP: http.DefaultClient}, dir, srv.URL, []byte("key"), Pending{ReleaseID: "rel_good"})
	if err != nil {
		t.Fatal(err)
	}
	if digest(f.parts["rel_good"]) != digest(good) || len(f.complete) != 1 || f.complete[0] != "rel_good" {
		t.Fatalf("uploaded %q for %v", f.parts["rel_good"], f.complete)
	}
	// The server takes the upload only for the file the release has.
	if len(f.shas) != 2 || f.shas[0] != digest(good) || f.shas[1] != digest(good) {
		t.Fatalf("start and complete named files %q", f.shas)
	}
	if path, _ := pendingPath(dir, "rel_good"); exists(filepath.Dir(path), filepath.Base(path)) {
		t.Fatal("upload record kept after the upload")
	}
}

// A server that cannot list LAN-only releases syncs as before; one that fails
// to list them now keeps every file until it can.
func TestSyncWithoutLANOnlyList(t *testing.T) {
	unused := []byte("unused build")
	for _, tc := range []struct {
		name     string
		f        *fakeServer
		wantKept bool
	}{
		{"older server", &fakeServer{}, false},
		{"list fails", &fakeServer{lanOnly: []LANOnly{}, failList: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requeues.Store(true)
			dir := t.TempDir()
			writeOld(t, filepath.Join(dir, digest(unused)), unused)
			srv := tc.f.start(t)
			err := syncFiles(context.Background(), http.DefaultClient, dir, srv.URL, []byte("key"), 10)
			if (err != nil) != tc.wantKept || exists(dir, digest(unused)) != tc.wantKept {
				t.Fatalf("err = %v, file kept = %v", err, exists(dir, digest(unused)))
			}
			// Only a server that lists LAN-only releases gets lost records queued again.
			if Requeues() != tc.wantKept {
				t.Fatalf("Requeues() = %v", Requeues())
			}
		})
	}
}

// R1-2: a lost record is queued again before the sync downloads older builds
// from S3, which can take long. R2-1: a release published while they download,
// whose reply was lost too, keeps its file and gets its record, even when the
// file is more than an hour old by then.
func TestSyncQueuesBeforeDownloads(t *testing.T) {
	dir := t.TempDir()
	build := []byte("signed build")
	writeOld(t, filepath.Join(dir, digest(build)), build)
	release := make(chan struct{})
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusNotFound)
	}))
	defer slow.Close()
	f := &fakeServer{
		lanOnly: []LANOnly{{ID: "rel_lost", SHA256: digest(build), Size: int64(len(build))}},
		feed:    []File{{SHA256: digest([]byte("older build")), Size: 11, URL: slow.URL + "/older"}},
		parts:   map[string][]byte{},
	}
	srv := f.start(t)
	done := make(chan error)
	go func() { done <- syncFiles(context.Background(), slow.Client(), dir, srv.URL, []byte("key"), 10) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pending, _ := ListPending(dir); len(pending) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	pending, _ := ListPending(dir)
	later := []byte("published while downloading")
	writeOld(t, filepath.Join(dir, digest(later)), later)
	f.mu.Lock()
	f.lanOnly = append(f.lanOnly, LANOnly{ID: "rel_later", SHA256: digest(later), Size: int64(len(later))})
	f.mu.Unlock()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ReleaseID != "rel_lost" {
		t.Fatalf("pending while downloading = %+v, want rel_lost", pending)
	}
	if !exists(dir, digest(later)) {
		t.Fatal("file of a release published during the downloads was removed")
	}
	if p, err := readPending(filepath.Join(dir, ".pending", "rel_later.json")); err != nil || p.SHA256 != digest(later) {
		t.Fatalf("record of rel_later: %+v %v", p, err)
	}
}
