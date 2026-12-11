package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"sync"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/protocol"
)

// Policy decides which OIDC identities may start runs.
type Policy struct {
	// Repositories lists allowed "owner/repo" patterns (path.Match syntax, e.g.
	// "gardenlinux/*"). Empty denies everything.
	Repositories []string
}

// Admits reports whether claims satisfy the policy.
func (p Policy) Admits(c OIDCClaims) error {
	if c.Repository == "" {
		return fmt.Errorf("identity carries no repository claim")
	}
	for _, pat := range p.Repositories {
		if ok, _ := path.Match(pat, c.Repository); ok {
			return nil
		}
	}
	return fmt.Errorf("repository %q is not allowed", c.Repository)
}

// Binding ties a glbx-ci run ID to the provider run that set it up.
type Binding struct {
	Repository      string
	ProviderRun     string
	ProviderAttempt string
	Expires         time.Time
}

func bindingOf(c OIDCClaims, ttl time.Duration) Binding {
	return Binding{Repository: c.Repository, ProviderRun: c.RunID, ProviderAttempt: c.RunAttempt, Expires: time.Now().Add(ttl)}
}

func (b Binding) matches(c OIDCClaims) bool {
	return b.Repository == c.Repository && b.ProviderRun == c.RunID && b.ProviderAttempt == c.RunAttempt
}

// Exchanger turns provider OIDC identity tokens into run-scoped service tokens.
//
// Role "setup" is admitted by Policy and binds the run ID to the caller's
// provider run (repository, run id, run attempt). Roles "scheduler" and
// "worker" are admitted only for a run ID that is already bound, and only to
// identities of exactly that provider run and attempt. This resolves OPEN-16's
// distribution question without moving secrets through job outputs: every job
// proves membership in the run with its own provider identity, and a partial
// rerun (new attempt) can never obtain credentials for the old run.
type Exchanger struct {
	Verifier *OIDCVerifier
	Policy   Policy
	Signer   *Signer
	TokenTTL time.Duration // default 12h

	mu       sync.Mutex
	bindings map[string]Binding
}

// ExchangeRequest is the body of POST /v1/auth/exchange.
type ExchangeRequest struct {
	OIDCToken string `json:"oidc_token"`
	RunID     string `json:"run_id"`
	Role      string `json:"role"`
}

// ExchangeResponse carries the minted token.
type ExchangeResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Exchange validates the request and mints a token.
func (e *Exchanger) Exchange(ctx context.Context, req ExchangeRequest) (ExchangeResponse, int, error) {
	if err := protocol.ValidID("run id", req.RunID); err != nil {
		return ExchangeResponse{}, http.StatusBadRequest, err
	}
	role, err := ParseRole(req.Role)
	if err != nil {
		return ExchangeResponse{}, http.StatusBadRequest, err
	}
	if e.Verifier == nil {
		return ExchangeResponse{}, http.StatusNotImplemented, fmt.Errorf("OIDC exchange is not configured on this service")
	}
	claims, err := e.Verifier.Verify(ctx, req.OIDCToken)
	if err != nil {
		return ExchangeResponse{}, http.StatusUnauthorized, err
	}
	if err := e.Policy.Admits(claims); err != nil {
		return ExchangeResponse{}, http.StatusForbidden, err
	}
	ttl := e.TokenTTL
	if ttl == 0 {
		ttl = 12 * time.Hour
	}

	e.mu.Lock()
	if e.bindings == nil {
		e.bindings = make(map[string]Binding)
	}
	now := time.Now()
	for k, b := range e.bindings {
		if now.After(b.Expires) {
			delete(e.bindings, k)
		}
	}
	b, bound := e.bindings[req.RunID]
	switch {
	case role == RoleSetup && !bound:
		e.bindings[req.RunID] = bindingOf(claims, 4*ttl)
	case !bound:
		e.mu.Unlock()
		return ExchangeResponse{}, http.StatusForbidden, fmt.Errorf("run %s is not bound on this service (was setup run?)", req.RunID)
	case !b.matches(claims):
		e.mu.Unlock()
		return ExchangeResponse{}, http.StatusForbidden, fmt.Errorf("run %s belongs to provider run %s attempt %s, caller is run %s attempt %s; partial reruns are not supported, re-run all jobs",
			req.RunID, b.ProviderRun, b.ProviderAttempt, claims.RunID, claims.RunAttempt)
	}
	e.mu.Unlock()

	subject := fmt.Sprintf("%s run %s attempt %s", claims.Repository, claims.RunID, claims.RunAttempt)
	tok, exp, err := e.Signer.Mint(req.RunID, role, subject, ttl)
	if err != nil {
		return ExchangeResponse{}, http.StatusInternalServerError, err
	}
	return ExchangeResponse{Token: tok, ExpiresAt: exp}, http.StatusOK, nil
}

// ServeHTTP implements POST /v1/auth/exchange.
func (e *Exchanger) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		WriteError(w, http.StatusMethodNotAllowed, protocol.CodeBadRequest, "POST required")
		return
	}
	var req ExchangeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, protocol.CodeBadRequest, "invalid JSON: "+err.Error())
		return
	}
	resp, status, err := e.Exchange(r.Context(), req)
	if err != nil {
		code := protocol.CodeForbidden
		switch status {
		case http.StatusBadRequest:
			code = protocol.CodeBadRequest
		case http.StatusUnauthorized:
			code = protocol.CodeUnauthorized
		}
		WriteError(w, status, code, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// WriteError writes a protocol.ErrorResponse.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(protocol.ErrorResponse{Error: msg, Code: code})
}
