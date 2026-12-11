package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// OIDCClaims are the identity-token claims glbx-ci evaluates. The GitHub
// Actions token carries all of them; other providers may carry a subset.
type OIDCClaims struct {
	Issuer          string          `json:"iss"`
	Subject         string          `json:"sub"`
	Audience        json.RawMessage `json:"aud"`
	Expires         int64           `json:"exp"`
	NotBefore       int64           `json:"nbf"`
	IssuedAt        int64           `json:"iat"`
	Repository      string          `json:"repository"`
	RepositoryOwner string          `json:"repository_owner"`
	RunID           string          `json:"run_id"`
	RunAttempt      string          `json:"run_attempt"`
	Ref             string          `json:"ref"`
	SHA             string          `json:"sha"`
	EventName       string          `json:"event_name"`
	WorkflowRef     string          `json:"workflow_ref"`
	JobWorkflowRef  string          `json:"job_workflow_ref"`
}

// Audiences returns the token's audience list.
func (c OIDCClaims) Audiences() []string {
	var one string
	if json.Unmarshal(c.Audience, &one) == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(c.Audience, &many)
	return many
}

// OIDCVerifier validates JWTs from one issuer against its published JWKS.
type OIDCVerifier struct {
	Issuer   string
	Audience string
	Client   *http.Client
	// JWKSURL overrides discovery (tests).
	JWKSURL string
	Now     func() time.Time

	mu      sync.Mutex
	keys    map[string]crypto.PublicKey
	fetched time.Time
}

// Verify checks signature, issuer, audience and time validity.
func (v *OIDCVerifier) Verify(ctx context.Context, token string) (OIDCClaims, error) {
	var claims OIDCClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, errors.New("oidc: malformed token")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &header); err != nil {
		return claims, fmt.Errorf("oidc: header: %w", err)
	}
	if err := decodeSegment(parts[1], &claims); err != nil {
		return claims, fmt.Errorf("oidc: claims: %w", err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return claims, errors.New("oidc: malformed signature")
	}
	key, err := v.key(ctx, header.Kid)
	if err != nil {
		return claims, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	switch header.Alg {
	case "RS256":
		pk, ok := key.(*rsa.PublicKey)
		if !ok {
			return claims, errors.New("oidc: key type does not match RS256")
		}
		if err := rsa.VerifyPKCS1v15(pk, crypto.SHA256, digest[:], sig); err != nil {
			return claims, errors.New("oidc: bad signature")
		}
	case "ES256":
		pk, ok := key.(*ecdsa.PublicKey)
		if !ok || len(sig) != 64 {
			return claims, errors.New("oidc: key type does not match ES256")
		}
		r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
		if !ecdsa.Verify(pk, digest[:], r, s) {
			return claims, errors.New("oidc: bad signature")
		}
	default:
		return claims, fmt.Errorf("oidc: unsupported alg %q", header.Alg)
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	t := now().Unix()
	const skew = 60
	if claims.Expires == 0 || t > claims.Expires+skew {
		return claims, errors.New("oidc: token expired")
	}
	if claims.NotBefore != 0 && t+skew < claims.NotBefore {
		return claims, errors.New("oidc: token not yet valid")
	}
	if claims.Issuer != v.Issuer {
		return claims, fmt.Errorf("oidc: untrusted issuer %q", claims.Issuer)
	}
	okAud := false
	for _, a := range claims.Audiences() {
		if a == v.Audience {
			okAud = true
		}
	}
	if !okAud {
		return claims, fmt.Errorf("oidc: audience mismatch (want %q)", v.Audience)
	}
	return claims, nil
}

func decodeSegment(seg string, dst any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

func (v *OIDCVerifier) key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	// Unknown kid: refresh, at most every 30 s (key rotation).
	if time.Since(v.fetched) < 30*time.Second && v.keys != nil {
		return nil, fmt.Errorf("oidc: unknown key id %q", kid)
	}
	keys, err := v.fetch(ctx)
	if err != nil {
		return nil, err
	}
	v.keys, v.fetched = keys, time.Now()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("oidc: unknown key id %q", kid)
}

func (v *OIDCVerifier) client() *http.Client {
	if v.Client != nil {
		return v.Client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (v *OIDCVerifier) getJSON(ctx context.Context, url string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := v.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func (v *OIDCVerifier) fetch(ctx context.Context) (map[string]crypto.PublicKey, error) {
	jwksURL := v.JWKSURL
	if jwksURL == "" {
		var disc struct {
			JWKSURI string `json:"jwks_uri"`
		}
		if err := v.getJSON(ctx, strings.TrimRight(v.Issuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
			return nil, fmt.Errorf("oidc: discovery: %w", err)
		}
		jwksURL = disc.JWKSURI
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"keys"`
	}
	if err := v.getJSON(ctx, jwksURL, &set); err != nil {
		return nil, fmt.Errorf("oidc: jwks: %w", err)
	}
	keys := make(map[string]crypto.PublicKey)
	for _, k := range set.Keys {
		switch k.Kty {
		case "RSA":
			n, err1 := base64.RawURLEncoding.DecodeString(k.N)
			e, err2 := base64.RawURLEncoding.DecodeString(k.E)
			if err1 != nil || err2 != nil {
				continue
			}
			keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		case "EC":
			if k.Crv != "P-256" {
				continue
			}
			x, err1 := base64.RawURLEncoding.DecodeString(k.X)
			y, err2 := base64.RawURLEncoding.DecodeString(k.Y)
			if err1 != nil || err2 != nil {
				continue
			}
			keys[k.Kid] = &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("oidc: jwks has no usable keys")
	}
	return keys, nil
}
