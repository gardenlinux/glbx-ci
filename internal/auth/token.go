// Package auth implements glbx-ci service authentication.
//
// The services accept two kinds of bearer credentials:
//
//   - Run-scoped tokens minted by the service itself (HMAC-SHA256 over a small
//     JSON claim set). Setup obtains one by exchanging a provider OIDC identity
//     token; downstream jobs of the same provider run obtain theirs the same way
//     and are admitted only if their OIDC identity matches the provider run the
//     setup exchange bound to the run ID (see Exchanger).
//   - Static administrator tokens loaded from a file, for non-OIDC substrates,
//     local operation and tests. They grant every role for every run.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// Role is a logical principal kind.
type Role string

const (
	RoleSetup     Role = "setup"
	RoleScheduler Role = "scheduler"
	RoleWorker    Role = "worker"
	RoleAdmin     Role = "admin" // static token: everything
)

// ParseRole validates a role name a client may request.
func ParseRole(s string) (Role, error) {
	switch Role(s) {
	case RoleSetup, RoleScheduler, RoleWorker:
		return Role(s), nil
	}
	return "", fmt.Errorf("unknown role %q", s)
}

// Claims is the payload of a run-scoped token.
type Claims struct {
	Service string `json:"svc"`  // audience: the minting service ("rdzv" or "ui")
	Run     string `json:"run"`  // glbx-ci run ID
	Role    Role   `json:"role"` // granted role
	Subject string `json:"sub"`  // provider identity summary, informational
	Issued  int64  `json:"iat"`
	Expires int64  `json:"exp"`
}

// Principal is an authenticated caller.
type Principal struct {
	Role Role
	Run  string // empty for admin
}

// Allows reports whether the principal may act in role for run.
func (p Principal) Allows(role Role, run string) bool {
	if p.Role == RoleAdmin {
		return true
	}
	return p.Role == role && p.Run == run
}

// Signer mints and verifies run-scoped tokens for one service.
type Signer struct {
	service string
	key     []byte
	now     func() time.Time
}

// NewSigner returns a signer with the given secret key (at least 32 bytes).
func NewSigner(service string, key []byte) (*Signer, error) {
	if len(key) < 32 {
		return nil, fmt.Errorf("auth: signing key must be at least 32 bytes")
	}
	return &Signer{service: service, key: key, now: time.Now}, nil
}

// RandomKey returns 32 random bytes.
func RandomKey() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// LoadOrCreateKey reads a key file, creating it with a random key (mode 0600)
// when it does not exist.
func LoadOrCreateKey(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		k, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if derr != nil || len(k) < 32 {
			return nil, fmt.Errorf("auth: key file %s is invalid", path)
		}
		return k, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	k := RandomKey()
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(k)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return k, nil
}

const tokenPrefix = "gci1."

// Mint issues a token for run/role valid for ttl.
func (s *Signer) Mint(run string, role Role, subject string, ttl time.Duration) (string, time.Time, error) {
	now := s.now()
	exp := now.Add(ttl)
	c := Claims{Service: s.service, Run: run, Role: role, Subject: subject, Issued: now.Unix(), Expires: exp.Unix()}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", time.Time{}, err
	}
	p := base64.RawURLEncoding.EncodeToString(payload)
	return tokenPrefix + p + "." + s.sign(p), exp, nil
}

func (s *Signer) sign(p string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(tokenPrefix + p))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Verify checks a token's signature, service and expiry.
func (s *Signer) Verify(tok string) (Claims, error) {
	var c Claims
	rest, ok := strings.CutPrefix(tok, tokenPrefix)
	if !ok {
		return c, errors.New("not a run token")
	}
	p, sig, ok := strings.Cut(rest, ".")
	if !ok {
		return c, errors.New("malformed token")
	}
	if subtle.ConstantTimeCompare([]byte(sig), []byte(s.sign(p))) != 1 {
		return c, errors.New("bad token signature")
	}
	payload, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return c, errors.New("malformed token payload")
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return c, errors.New("malformed token claims")
	}
	if c.Service != s.service {
		return c, fmt.Errorf("token issued for service %q", c.Service)
	}
	if s.now().Unix() >= c.Expires {
		return c, errors.New("token expired")
	}
	return c, nil
}

// Authenticator resolves request credentials into principals.
type Authenticator struct {
	Signer *Signer
	// Static admin tokens (exact match).
	Static []string
	// Insecure disables authentication entirely (every caller is admin). For
	// local development only.
	Insecure bool
}

// LoadStaticTokens reads one token per non-empty, non-comment line.
func LoadStaticTokens(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out, nil
}

// ErrNoCredentials means the request carried no bearer token.
var ErrNoCredentials = errors.New("no credentials")

// Authenticate extracts and verifies the bearer token of r.
func (a *Authenticator) Authenticate(r *http.Request) (Principal, error) {
	if a.Insecure {
		return Principal{Role: RoleAdmin}, nil
	}
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Bearer ")
	if !ok || tok == "" {
		return Principal{}, ErrNoCredentials
	}
	for _, s := range a.Static {
		if subtle.ConstantTimeCompare([]byte(s), []byte(tok)) == 1 {
			return Principal{Role: RoleAdmin}, nil
		}
	}
	if a.Signer == nil {
		return Principal{}, errors.New("invalid token")
	}
	c, err := a.Signer.Verify(tok)
	if err != nil {
		return Principal{}, err
	}
	return Principal{Role: c.Role, Run: c.Run}, nil
}
