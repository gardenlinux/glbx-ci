// Package gha is the GitHub Actions adapter of glbx-ci: workflow command
// files, OIDC identity tokens, run metadata, the setup job, service logins,
// job log URLs and the final report. The core binaries do not
// depend on it.
package gha

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/plan"
)

// Env abstracts the process environment (tests substitute it).
type Env func(string) string

// Getenv is the real environment.
var Getenv Env = os.Getenv

func appendFile(path, content string) error {
	if path == "" {
		return fmt.Errorf("not running in GitHub Actions (command file variable unset)")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.WriteString(f, content)
	return err
}

func delimiter() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "ghadelim_" + hex.EncodeToString(b)
}

// keyValue formats a command-file entry, using the heredoc form so values may
// contain newlines and '=' safely.
func keyValue(name, value string) (string, error) {
	if name == "" || strings.ContainsAny(name, "\n\r=") {
		return "", fmt.Errorf("invalid name %q", name)
	}
	d := delimiter()
	return fmt.Sprintf("%s<<%s\n%s\n%s\n", name, d, value, d), nil
}

// SetOutput appends a step output.
func SetOutput(env Env, name, value string) error {
	kv, err := keyValue(name, value)
	if err != nil {
		return err
	}
	return appendFile(env("GITHUB_OUTPUT"), kv)
}

// ExportEnv makes a variable available to later steps of the job.
func ExportEnv(env Env, name, value string) error {
	kv, err := keyValue(name, value)
	if err != nil {
		return err
	}
	return appendFile(env("GITHUB_ENV"), kv)
}

// Mask registers a secret with the runner's log masking.
func Mask(w io.Writer, secret string) {
	for _, line := range strings.Split(secret, "\n") {
		if line != "" {
			fmt.Fprintf(w, "::add-mask::%s\n", line)
		}
	}
}

// AppendSummary appends Markdown to the step summary.
func AppendSummary(env Env, md string) error {
	return appendFile(env("GITHUB_STEP_SUMMARY"), md)
}

// Annotate prints a workflow annotation (level: error, warning, notice).
func Annotate(w io.Writer, level, msg string) {
	msg = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(msg)
	fmt.Fprintf(w, "::%s::%s\n", level, msg)
}

// OIDCToken requests a GitHub Actions OIDC identity token for audience. The
// job needs `permissions: id-token: write`.
func OIDCToken(ctx context.Context, env Env, hc *http.Client, audience string) (string, error) {
	reqURL, reqTok := env("ACTIONS_ID_TOKEN_REQUEST_URL"), env("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if reqURL == "" || reqTok == "" {
		return "", fmt.Errorf("no GitHub OIDC token available: the job needs `permissions: id-token: write`")
	}
	u, err := url.Parse(reqURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("audience", audience)
	u.RawQuery = q.Encode()
	var tok struct {
		Value string `json:"value"`
	}
	err = retry(ctx, 4, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+reqTok)
		req.Header.Set("Accept", "application/json")
		return doJSON(hc, req, &tok)
	})
	if err != nil {
		return "", fmt.Errorf("requesting the OIDC token: %w", err)
	}
	if tok.Value == "" {
		return "", fmt.Errorf("empty OIDC token")
	}
	return tok.Value, nil
}

// httpError is a non-2xx response.
type httpError struct {
	Status int
	Body   string
}

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

func doJSON(hc *http.Client, req *http.Request, out any) error {
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &e) == nil && (e.Error != "" || e.Message != "") {
			msg = e.Error + e.Message
		}
		return &httpError{Status: resp.StatusCode, Body: msg}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// retry retries f on network errors and 5xx/429 responses.
func retry(ctx context.Context, attempts int, f func() error) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = f(); err == nil {
			return nil
		}
		if he, ok := err.(*httpError); ok && he.Status < 500 && he.Status != http.StatusTooManyRequests {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(1<<i) * time.Second):
		}
	}
	return err
}

// Exchange trades an OIDC token for a glbx-ci run token at a service.
func Exchange(ctx context.Context, hc *http.Client, serviceURL, oidcToken, run, role string) (string, error) {
	body, _ := json.Marshal(map[string]string{"oidc_token": oidcToken, "run_id": run, "role": role})
	var out struct {
		Token string `json:"token"`
	}
	err := retry(ctx, 4, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(serviceURL, "/")+"/v1/auth/exchange", strings.NewReader(string(body)))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		return doJSON(hc, req, &out)
	})
	if err != nil {
		return "", fmt.Errorf("token exchange at %s: %w", serviceURL, err)
	}
	if out.Token == "" {
		return "", fmt.Errorf("token exchange at %s returned no token", serviceURL)
	}
	return out.Token, nil
}

// RunMetadata derives provider metadata from the Actions environment and the
// event payload.
func RunMetadata(env Env) plan.RunMetadata {
	server := strings.TrimRight(nonEmpty(env("GITHUB_SERVER_URL"), "https://github.com"), "/")
	repo := env("GITHUB_REPOSITORY")
	m := plan.RunMetadata{
		Provider:      "github-actions",
		Repository:    repo,
		Event:         env("GITHUB_EVENT_NAME"),
		Ref:           env("GITHUB_REF_NAME"),
		Commit:        env("GITHUB_SHA"),
		ProviderRunID: env("GITHUB_RUN_ID"),
		Registry:      env("GLBX_REGISTRY"),
	}
	m.RunNumber, _ = strconv.Atoi(env("GITHUB_RUN_NUMBER"))
	m.RunAttempt, _ = strconv.Atoi(env("GITHUB_RUN_ATTEMPT"))
	if p := env("GITHUB_EVENT_PATH"); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			var ev struct {
				PullRequest *struct {
					Number int    `json:"number"`
					URL    string `json:"html_url"`
					Head   struct {
						Ref string `json:"ref"`
						SHA string `json:"sha"`
					} `json:"head"`
				} `json:"pull_request"`
			}
			if json.Unmarshal(b, &ev) == nil && ev.PullRequest != nil {
				m.PRNumber = ev.PullRequest.Number
				m.PRURL = ev.PullRequest.URL
				m.Ref = ev.PullRequest.Head.Ref
				if ev.PullRequest.Head.SHA != "" {
					m.Commit = ev.PullRequest.Head.SHA
				}
			}
		}
	}
	if repo != "" {
		m.RepositoryURL = server + "/" + repo
		if m.Commit != "" {
			m.CommitURL = m.RepositoryURL + "/commit/" + m.Commit
		}
		if m.Ref != "" && m.PRNumber == 0 {
			m.RefURL = m.RepositoryURL + "/tree/" + m.Ref
		}
		if m.ProviderRunID != "" {
			m.RunURL = m.RepositoryURL + "/actions/runs/" + m.ProviderRunID
			if m.RunAttempt > 1 {
				m.RunURL += "/attempts/" + strconv.Itoa(m.RunAttempt)
			}
		}
	}
	return m
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// JobURL finds the HTML URL of the job running on this runner via the
// Actions API (needs `permissions: actions: read`).
func JobURL(ctx context.Context, env Env, hc *http.Client, token string) (string, error) {
	api := strings.TrimRight(nonEmpty(env("GITHUB_API_URL"), "https://api.github.com"), "/")
	repo, runID, attempt, runner := env("GITHUB_REPOSITORY"), env("GITHUB_RUN_ID"), nonEmpty(env("GITHUB_RUN_ATTEMPT"), "1"), env("RUNNER_NAME")
	if repo == "" || runID == "" || runner == "" {
		return "", fmt.Errorf("GITHUB_REPOSITORY, GITHUB_RUN_ID and RUNNER_NAME are required")
	}
	type job struct {
		Status     string `json:"status"`
		RunnerName string `json:"runner_name"`
		HTMLURL    string `json:"html_url"`
	}
	for try := 0; try < 4; try++ {
		for page := 1; page <= 30; page++ {
			u := fmt.Sprintf("%s/repos/%s/actions/runs/%s/attempts/%s/jobs?per_page=100&page=%d", api, repo, runID, attempt, page)
			var out struct {
				TotalCount int   `json:"total_count"`
				Jobs       []job `json:"jobs"`
			}
			err := retry(ctx, 3, func() error {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
				if err != nil {
					return err
				}
				req.Header.Set("Accept", "application/vnd.github+json")
				req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				return doJSON(hc, req, &out)
			})
			if err != nil {
				return "", err
			}
			for _, j := range out.Jobs {
				if j.RunnerName == runner && j.Status == "in_progress" && j.HTMLURL != "" {
					return j.HTMLURL, nil
				}
			}
			if page*100 >= out.TotalCount {
				break
			}
		}
		// The jobs listing can lag behind the job start.
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(try+1) * 3 * time.Second):
		}
	}
	return "", fmt.Errorf("no in-progress job found for runner %q", runner)
}

// NewRunID returns a random UUIDv4 run ID.
func NewRunID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
