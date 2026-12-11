package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMintVerify(t *testing.T) {
	s, _ := NewSigner("rdzv", RandomKey())
	tok, _, err := s.Mint("run-1", RoleWorker, "x", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Verify(tok)
	if err != nil || c.Run != "run-1" || c.Role != RoleWorker {
		t.Fatalf("%v %+v", err, c)
	}
	other, _ := NewSigner("ui", RandomKey())
	if _, err := other.Verify(tok); err == nil {
		t.Fatal("foreign token accepted")
	}
	same, _ := NewSigner("ui", s.key)
	if _, err := same.Verify(tok); err == nil {
		t.Fatal("token for other service accepted")
	}
	if _, err := s.Verify(tok[:len(tok)-2] + "AA"); err == nil {
		t.Fatal("tampered token accepted")
	}
	s.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if _, err := s.Verify(tok); err == nil {
		t.Fatal("expired token accepted")
	}
}

type testIssuer struct {
	key *rsa.PrivateKey
	srv *httptest.Server
}

func newIssuer(t *testing.T) *testIssuer {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ti := &testIssuer{key: k}
	ti.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"jwks_uri": ti.srv.URL + "/jwks"})
		case "/jwks":
			json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kty": "RSA", "kid": "k1",
				"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ti.srv.Close)
	return ti
}

func (ti *testIssuer) token(t *testing.T, claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, ti.key, crypto.SHA256, d[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (ti *testIssuer) claims(repo, run, attempt string) map[string]any {
	return map[string]any{
		"iss": ti.srv.URL, "aud": "glbx-ci", "exp": time.Now().Add(5 * time.Minute).Unix(),
		"repository": repo, "run_id": run, "run_attempt": attempt, "sub": "repo:" + repo,
	}
}

func TestOIDCVerify(t *testing.T) {
	ti := newIssuer(t)
	v := &OIDCVerifier{Issuer: ti.srv.URL, Audience: "glbx-ci"}
	c, err := v.Verify(context.Background(), ti.token(t, ti.claims("o/r", "1", "1")))
	if err != nil || c.Repository != "o/r" {
		t.Fatalf("%v %+v", err, c)
	}
	bad := ti.claims("o/r", "1", "1")
	bad["aud"] = []string{"other"}
	if _, err := v.Verify(context.Background(), ti.token(t, bad)); err == nil {
		t.Fatal("wrong audience accepted")
	}
	bad = ti.claims("o/r", "1", "1")
	bad["exp"] = time.Now().Add(-time.Hour).Unix()
	if _, err := v.Verify(context.Background(), ti.token(t, bad)); err == nil {
		t.Fatal("expired accepted")
	}
	tok := ti.token(t, ti.claims("o/r", "1", "1"))
	parts := strings.Split(tok, ".")
	forged, _ := json.Marshal(ti.claims("evil/r", "1", "1"))
	parts[1] = base64.RawURLEncoding.EncodeToString(forged)
	if _, err := v.Verify(context.Background(), strings.Join(parts, ".")); err == nil {
		t.Fatal("forged claims accepted")
	}
}

func TestExchangeBinding(t *testing.T) {
	ti := newIssuer(t)
	s, _ := NewSigner("rdzv", RandomKey())
	e := &Exchanger{
		Verifier: &OIDCVerifier{Issuer: ti.srv.URL, Audience: "glbx-ci"},
		Policy:   Policy{Repositories: []string{"gardenlinux/*"}},
		Signer:   s,
	}
	ctx := context.Background()
	ex := func(repo, run, attempt, role, runID string) (int, error) {
		_, st, err := e.Exchange(ctx, ExchangeRequest{OIDCToken: ti.token(t, ti.claims(repo, run, attempt)), RunID: runID, Role: role})
		return st, err
	}
	if st, _ := ex("gardenlinux/x", "7", "1", "worker", "r1"); st != 403 {
		t.Fatalf("worker before setup: %d", st)
	}
	if st, _ := ex("other/x", "7", "1", "setup", "r1"); st != 403 {
		t.Fatalf("disallowed repo: %d", st)
	}
	if _, err := ex("gardenlinux/x", "7", "1", "setup", "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := ex("gardenlinux/x", "7", "1", "worker", "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := ex("gardenlinux/x", "7", "1", "scheduler", "r1"); err != nil {
		t.Fatal(err)
	}
	if st, _ := ex("gardenlinux/x", "7", "2", "worker", "r1"); st != 403 {
		t.Fatalf("partial rerun admitted: %d", st)
	}
	if st, _ := ex("gardenlinux/x", "8", "1", "setup", "r1"); st != 403 {
		t.Fatalf("hijack of bound run admitted: %d", st)
	}
	resp, _, err := e.Exchange(ctx, ExchangeRequest{OIDCToken: ti.token(t, ti.claims("gardenlinux/x", "7", "1")), RunID: "r1", Role: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	a := &Authenticator{Signer: s}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer "+resp.Token)
	p, err := a.Authenticate(r)
	if err != nil || !p.Allows(RoleWorker, "r1") || p.Allows(RoleScheduler, "r1") || p.Allows(RoleWorker, "r2") {
		t.Fatalf("%v %+v", err, p)
	}
}
