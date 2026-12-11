// Package oci is a minimal OCI distribution client for reading blobs by
// digest, with the registry bearer-token challenge flow (anonymous or with
// basic credentials). It is used by glbx-ci-ui to proxy log blobs.
package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Credentials authenticate against a registry's token service.
type Credentials struct {
	Username, Password string
}

// Client fetches blobs.
type Client struct {
	HTTP *http.Client
	// Credentials per registry host (optional; anonymous otherwise).
	Credentials map[string]Credentials
	// Insecure lists registry hosts reached over plain HTTP.
	Insecure map[string]bool

	mu     sync.Mutex
	tokens map[string]cachedToken // key: host + " " + scope
}

type cachedToken struct {
	token   string
	expires time.Time
}

// Error is a registry error response.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("registry: HTTP %d: %s", e.Status, e.Msg) }

var (
	digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	repoRE   = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	hostRE   = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]+)?$`)
)

// ValidRef checks registry host, repository and digest syntax.
func ValidRef(registry, repository, digest string) error {
	if !hostRE.MatchString(registry) {
		return fmt.Errorf("invalid registry host %q", registry)
	}
	if !repoRE.MatchString(repository) {
		return fmt.Errorf("invalid repository %q", repository)
	}
	if !digestRE.MatchString(digest) {
		return fmt.Errorf("invalid digest %q", digest)
	}
	return nil
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) scheme(host string) string {
	if c.Insecure[host] {
		return "http"
	}
	return "https"
}

// Blob is an open blob stream.
type Blob struct {
	Body io.ReadCloser
	Size int64 // -1 if unknown
}

// OpenBlob opens registry/repository@digest for reading.
func (c *Client) OpenBlob(ctx context.Context, registry, repository, digest string) (*Blob, error) {
	if err := ValidRef(registry, repository, digest); err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", c.scheme(registry), registry, repository, digest)
	scope := "repository:" + repository + ":pull"
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		if tok := c.token(registry, scope); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		} else if cr, ok := c.Credentials[registry]; ok && attempt > 0 {
			req.SetBasicAuth(cr.Username, cr.Password)
		}
		resp, err := c.http().Do(req)
		if err != nil {
			return nil, err
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			return &Blob{Body: resp.Body, Size: resp.ContentLength}, nil
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0:
			challenge := resp.Header.Get("WWW-Authenticate")
			drain(resp)
			if strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
				if err := c.fetchToken(ctx, registry, scope, challenge); err != nil {
					return nil, err
				}
			} else if _, ok := c.Credentials[registry]; !ok {
				return nil, &Error{Status: http.StatusUnauthorized, Msg: "authentication required"}
			}
			continue
		default:
			msg := readMsg(resp)
			return nil, &Error{Status: resp.StatusCode, Msg: msg}
		}
	}
	return nil, &Error{Status: http.StatusUnauthorized, Msg: "not authorized"}
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

func readMsg(resp *http.Response) string {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return strings.TrimSpace(string(b))
}

func (c *Client) token(host, scope string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tokens[host+" "+scope]
	if !ok || time.Now().After(t.expires) {
		return ""
	}
	return t.token
}

// parseChallenge parses `Bearer realm="...",service="...",scope="..."`.
func parseChallenge(h string) map[string]string {
	out := map[string]string{}
	h = strings.TrimSpace(h[len("bearer "):])
	for len(h) > 0 {
		eq := strings.IndexByte(h, '=')
		if eq < 0 {
			break
		}
		k := strings.ToLower(strings.TrimSpace(h[:eq]))
		h = h[eq+1:]
		var v string
		if strings.HasPrefix(h, `"`) {
			end := strings.IndexByte(h[1:], '"')
			if end < 0 {
				break
			}
			v, h = h[1:end+1], h[end+2:]
		} else {
			end := strings.IndexByte(h, ',')
			if end < 0 {
				end = len(h)
			}
			v, h = h[:end], h[end:]
		}
		out[k] = v
		h = strings.TrimLeft(h, ", ")
	}
	return out
}

func (c *Client) fetchToken(ctx context.Context, host, scope, challenge string) error {
	p := parseChallenge(challenge)
	realm := p["realm"]
	ru, err := url.Parse(realm)
	if err != nil || (ru.Scheme != "https" && !(ru.Scheme == "http" && c.Insecure[host])) {
		return fmt.Errorf("registry: unusable token realm %q", realm)
	}
	q := ru.Query()
	if s := p["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", scope)
	ru.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ru.String(), nil)
	if err != nil {
		return err
	}
	if cr, ok := c.Credentials[host]; ok {
		req.SetBasicAuth(cr.Username, cr.Password)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &Error{Status: resp.StatusCode, Msg: "token: " + readMsg(resp)}
	}
	defer resp.Body.Close()
	var tr struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return fmt.Errorf("registry token: %w", err)
	}
	tok := tr.Token
	if tok == "" {
		tok = tr.AccessToken
	}
	if tok == "" {
		return fmt.Errorf("registry token response has no token")
	}
	ttl := time.Duration(tr.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	c.mu.Lock()
	if c.tokens == nil {
		c.tokens = map[string]cachedToken{}
	}
	c.tokens[host+" "+scope] = cachedToken{token: tok, expires: time.Now().Add(ttl - ttl/10)}
	c.mu.Unlock()
	return nil
}
