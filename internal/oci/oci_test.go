package oci

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeRegistry mimics GHCR: blob GETs need a bearer token obtained from the
// realm advertised in the challenge; the token service optionally requires
// basic credentials.
func fakeRegistry(t *testing.T, needBasic bool) (*httptest.Server, *atomic.Int32) {
	var tokenCalls atomic.Int32
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		if r.URL.Query().Get("scope") != "repository:org/repo/objstore:pull" || r.URL.Query().Get("service") != "reg" {
			http.Error(w, "bad scope "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		if u, p, ok := r.BasicAuth(); needBasic && (!ok || u != "user" || p != "pw") {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"token": "tok123", "expires_in": 300})
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok123" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:org/repo/objstore:pull"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v2/org/repo/objstore/blobs/"+digest {
			http.Error(w, `{"errors":[{"code":"BLOB_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		io.WriteString(w, "blob-content")
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &tokenCalls
}

func host(srv *httptest.Server) string { u, _ := url.Parse(srv.URL); return u.Host }

func TestBearerChallengeAndTokenCache(t *testing.T) {
	srv, calls := fakeRegistry(t, false)
	h := host(srv)
	c := &Client{Insecure: map[string]bool{h: true}}
	for i := 0; i < 3; i++ {
		b, err := c.OpenBlob(context.Background(), h, "org/repo/objstore", digest)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(b.Body)
		b.Body.Close()
		if string(got) != "blob-content" {
			t.Fatalf("got %q", got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("token fetched %d times, want 1 (cached)", calls.Load())
	}
	_, err := c.OpenBlob(context.Background(), h, "org/repo/objstore", strings.Replace(digest, "0123", "ffff", 1))
	if e, ok := err.(*Error); !ok || e.Status != http.StatusNotFound {
		t.Fatalf("missing blob: %v", err)
	}
}

func TestBasicCredentialsForTokenService(t *testing.T) {
	srv, _ := fakeRegistry(t, true)
	h := host(srv)
	anon := &Client{Insecure: map[string]bool{h: true}}
	if _, err := anon.OpenBlob(context.Background(), h, "org/repo/objstore", digest); err == nil {
		t.Fatal("anonymous access to a private registry succeeded")
	}
	c := &Client{Insecure: map[string]bool{h: true}, Credentials: map[string]Credentials{h: {"user", "pw"}}}
	b, err := c.OpenBlob(context.Background(), h, "org/repo/objstore", digest)
	if err != nil {
		t.Fatal(err)
	}
	b.Body.Close()
}

func TestRealmMustBeHTTPS(t *testing.T) {
	srv, _ := fakeRegistry(t, false)
	h := host(srv)
	// The registry is reached over https in production; a plain-http realm is
	// only acceptable for hosts explicitly marked insecure.
	c := &Client{}
	if err := c.fetchToken(context.Background(), h, "repository:org/repo/objstore:pull",
		`Bearer realm="`+srv.URL+`/token",service="reg"`); err == nil {
		t.Fatal("accepted a plain-http token realm")
	}
}

func TestValidRef(t *testing.T) {
	good := [][3]string{{"ghcr.io", "gardenlinux/glbf-staging/objstore", digest}, {"127.0.0.1:5000", "a", digest}}
	for _, g := range good {
		if err := ValidRef(g[0], g[1], g[2]); err != nil {
			t.Errorf("%v: %v", g, err)
		}
	}
	bad := [][3]string{
		{"ghcr.io/x", "a", digest}, {"evil.com@ghcr.io", "a", digest}, {"ghcr.io", "../a", digest},
		{"ghcr.io", "A/B", digest}, {"ghcr.io", "a", "sha256:xyz"}, {"ghcr.io", "a", "md5:" + digest[7:]},
		{"", "a", digest}, {"ghcr.io", "a/", digest},
	}
	for _, b := range bad {
		if err := ValidRef(b[0], b[1], b[2]); err == nil {
			t.Errorf("%v accepted", b)
		}
	}
}

func TestParseChallenge(t *testing.T) {
	p := parseChallenge(`Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:a/b:pull"`)
	if p["realm"] != "https://ghcr.io/token" || p["service"] != "ghcr.io" || p["scope"] != "repository:a/b:pull" {
		t.Fatalf("%v", p)
	}
	p = parseChallenge(`Bearer realm=https://x/token, service=x`)
	if p["realm"] != "https://x/token" || p["service"] != "x" {
		t.Fatalf("%v", p)
	}
}
