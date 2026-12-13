package ui

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/auth"
	"github.com/gardenlinux/glbx-ci/internal/oci"
	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
)

const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testSnap(run string, rev int64, logRegistry string) *snapshot.Snapshot {
	return &snapshot.Snapshot{
		Schema: snapshot.Schema, RunID: run, Revision: rev, Result: snapshot.ResultRunning,
		Graph: &snapshot.Graph{ID: "g", Width: 10, Height: 10,
			Nodes: []snapshot.Node{{Key: "a:amd64", Name: "a", Group: "a", Type: "t", Arch: "amd64"}, {Key: "b:amd64", Name: "b", Group: "b", Type: "t", Arch: "amd64", X: 5}},
			Edges: [][2]int{{0, 1}}, Order: []int{0, 1}},
		States:  []string{"success", "pending"},
		Stages:  make([][3]string, 2),
		Details: map[string]*snapshot.Detail{"0": {Status: "SUCCESS", Logs: protocol.Logs{Build: &protocol.LogRef{Registry: logRegistry, Repository: "org/repo/objstore", Digest: digest}}}},
	}
}

// fakeRegistry serves one blob behind a bearer-token challenge.
func fakeRegistry(t *testing.T, body string) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") != "repository:org/repo/objstore:pull" {
				http.Error(w, "bad scope", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok", "expires_in": 300})
		case r.URL.Path == "/v2/org/repo/objstore/blobs/"+digest:
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, srv.URL))
				w.WriteHeader(401)
				return
			}
			_, _ = io.WriteString(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestServer(t *testing.T) {
	logBody := `[{"level":"info","component":"build","msg":"hello"}]`
	reg := fakeRegistry(t, logBody)
	regHost := strings.TrimPrefix(reg.URL, "http://")
	store, err := NewStore(t.TempDir(), 4)
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := auth.NewSigner("ui", auth.RandomKey())
	srv := &Server{
		Store: store, Auth: &auth.Authenticator{Signer: signer},
		Static: fstest.MapFS{"index.html": {Data: []byte("<!doctype html>viewer")}},
		OCI:    &oci.Client{Insecure: map[string]bool{regHost: true}}, LogSources: []string{regHost + "/org/repo"},
	}
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	ctx := context.Background()
	tok, _, _ := signer.Mint("run1", auth.RoleScheduler, "", time.Hour)
	other, _, _ := signer.Mint("run2", auth.RoleScheduler, "", time.Hour)
	worker, _, _ := signer.Mint("run1", auth.RoleWorker, "", time.Hour)

	// Not yet started.
	resp, _ := http.Get(hs.URL + "/api/v1/runs/run1")
	if resp.StatusCode != 404 {
		t.Fatalf("missing run: %d", resp.StatusCode)
	}
	// Authorization.
	for _, bad := range []string{"", other, worker} {
		if err := NewClient(hs.URL, bad).PutSnapshot(ctx, testSnap("run1", 1, regHost)); err == nil {
			t.Fatalf("token %q accepted", bad)
		}
	}
	c := NewClient(hs.URL, tok)
	if err := c.PutSnapshot(ctx, testSnap("run1", 2, regHost)); err != nil {
		t.Fatal(err)
	}
	// Stale revisions are ignored (no error, not stored).
	if err := c.PutSnapshot(ctx, testSnap("run1", 1, regHost)); err != nil {
		t.Fatal(err)
	}
	// Invalid snapshot.
	bad := testSnap("run1", 3, regHost)
	bad.States = bad.States[:1]
	if err := c.PutSnapshot(ctx, bad); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("invalid snapshot: %v", err)
	}
	// Read with gzip + ETag.
	req, _ := http.NewRequest("GET", hs.URL+"/api/v1/runs/run1", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err = http.DefaultTransport.RoundTrip(req)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("get: %v %v", err, resp)
	}
	zr, _ := gzip.NewReader(resp.Body)
	var got snapshot.Snapshot
	if err := json.NewDecoder(zr).Decode(&got); err != nil || got.Revision != 2 {
		t.Fatalf("decoded %v rev %d", err, got.Revision)
	}
	etag := resp.Header.Get("ETag")
	req.Header.Set("If-None-Match", etag)
	resp, _ = http.DefaultTransport.RoundTrip(req)
	if resp.StatusCode != 304 {
		t.Fatalf("conditional: %d", resp.StatusCode)
	}
	// Restart: a fresh store over the same directory serves the run.
	store2, _ := NewStore(srv.Store.dir, 4)
	if e, err := store2.Get("run1"); err != nil || e == nil || e.Revision != 2 {
		t.Fatalf("reload: %v %v", e, err)
	}
	// Log proxy.
	resp, err = http.Get(hs.URL + "/api/v1/runs/run1/logs/build?target=a:amd64")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("log: %v %d", err, resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	if string(b) != logBody {
		t.Fatalf("log body %q", b)
	}
	resp, _ = http.Get(hs.URL + "/api/v1/runs/run1/logs/rebuild?target=a:amd64")
	if resp.StatusCode != 404 {
		t.Fatalf("missing rebuild log: %d", resp.StatusCode)
	}
	resp, _ = http.Get(hs.URL + "/api/v1/runs/run1/logs/build?target=zzz")
	if resp.StatusCode != 404 {
		t.Fatalf("unknown target: %d", resp.StatusCode)
	}
	// A reference outside the allowlist is refused (SSRF guard).
	if err := c.PutSnapshot(ctx, testSnap("run1", 5, "evil.example.com")); err != nil {
		t.Fatal(err)
	}
	resp, _ = http.Get(hs.URL + "/api/v1/runs/run1/logs/build?target=a:amd64")
	if resp.StatusCode != 403 {
		t.Fatalf("allowlist: %d", resp.StatusCode)
	}
	// Static assets.
	resp, _ = http.Get(hs.URL + "/")
	b, _ = io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "viewer") {
		t.Fatalf("index: %q", b)
	}
	// GC.
	if err := store.Delete("run1"); err != nil {
		t.Fatal(err)
	}
	resp, _ = http.Get(hs.URL + "/api/v1/runs/run1")
	if resp.StatusCode != 404 {
		t.Fatalf("after delete: %d", resp.StatusCode)
	}
}

func TestManifest(t *testing.T) {
	h1, h2 := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	reg := fakeRegistry(t, h1+" .glbx-provenance\n"+h2+" rootfs.tar.gz\n")
	regHost := strings.TrimPrefix(reg.URL, "http://")
	store, _ := NewStore(t.TempDir(), 4)
	signer, _ := auth.NewSigner("ui", auth.RandomKey())
	srv := &Server{Store: store, Auth: &auth.Authenticator{Signer: signer}, Static: fstest.MapFS{},
		OCI: &oci.Client{Insecure: map[string]bool{regHost: true}}, LogSources: []string{regHost + "/org/repo"}}
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	tok, _, _ := signer.Mint("run1", auth.RoleScheduler, "", time.Hour)
	s := testSnap("run1", 1, regHost)
	s.Details["0"].Manifest = strings.TrimPrefix(digest, "sha256:")
	if err := NewClient(hs.URL, tok).PutSnapshot(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(hs.URL + "/api/v1/runs/run1/manifest?target=a:amd64")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("manifest: %v %v", err, resp.StatusCode)
	}
	var m ManifestResponse
	json.NewDecoder(resp.Body).Decode(&m)
	if m.Manifest != s.Details["0"].Manifest || len(m.Outputs) != 2 || m.Outputs[1] != (ManifestOutput{"rootfs.tar.gz", h2}) {
		t.Fatalf("%+v", m)
	}
	if resp, _ := http.Get(hs.URL + "/api/v1/runs/run1/manifest?target=b:amd64"); resp.StatusCode != 404 {
		t.Fatalf("no manifest: %d", resp.StatusCode)
	}
	if _, err := ParseManifest([]byte("nothex name\n")); err == nil {
		t.Fatal("malformed manifest accepted")
	}
}
