package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A direct upload whose request key already has a release gets that release
// back from the start request and uploads nothing.
func TestDirectUploadStartReplay(t *testing.T) {
	var started map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/api/upload-config":
			_, _ = w.Write([]byte(`{"ok":true,"data":{"storage_type":"s3","upload_receipts":true}}`))
		case "/admin/api/uploads":
			_ = json.NewDecoder(r.Body).Decode(&started)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"data":{"replayed":true,"release":{"id":"rel_first"}}}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	pkg := filepath.Join(t.TempDir(), "Orbit.dmg")
	if err := os.WriteFile(pkg, []byte("package"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := New(srv.URL, "token").Upload(context.Background(), UploadRequest{VariantID: "var_1", FilePath: pkg, RequestKey: "key-1", SourceSHA256: "abc"})
	if err != nil || res.Release.ID != "rel_first" || !res.Replayed {
		t.Fatalf("Upload = %+v, %v; want replay of rel_first", res, err)
	}
	if started["request_key"] != "key-1" || started["source_sha256"] != "abc" {
		t.Fatalf("start request %v lacks the request key", started)
	}
}
