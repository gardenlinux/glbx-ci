// Package rdzvclient is the HTTP client of the rendezvous service, shared by the
// setup adapter, the scheduler and the workers.
package rdzvclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/protocol"
)

// Client talks to one rendezvous service for one run.
type Client struct {
	BaseURL string
	Run     string
	Token   string
	// RPC is used for ordinary calls (default: 30 s timeout).
	RPC *http.Client
	// Stream is used for SSE subscriptions (default: no overall timeout).
	Stream *http.Client
	// IdleTimeout aborts a subscription that received nothing (not even a
	// keepalive) for this long. Default 50 s.
	IdleTimeout time.Duration
}

// New returns a client with default HTTP clients.
func New(baseURL, run, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Run:     run,
		Token:   token,
		RPC:     &http.Client{Timeout: 30 * time.Second},
		Stream:  &http.Client{},
	}
}

// APIError is a non-2xx response.
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("rendezvous: HTTP %d %s: %s", e.Status, e.Code, e.Msg)
}

// HasCode reports whether err is an APIError with the given code.
func HasCode(err error, code string) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == code
}

// IsTransient reports whether err is a network error or a 5xx/429 response,
// i.e. a failure a caller may retry.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status >= 500 || ae.Status == http.StatusTooManyRequests
	}
	return !errors.Is(err, context.Canceled)
}

func (c *Client) path(format string, args ...any) string {
	esc := make([]any, len(args))
	for i, a := range args {
		esc[i] = url.PathEscape(fmt.Sprint(a))
	}
	return c.BaseURL + fmt.Sprintf(format, esc...)
}

func (c *Client) do(ctx context.Context, method, u string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	rpc := c.RPC
	if rpc == nil {
		rpc = http.DefaultClient
	}
	resp, err := rpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e protocol.ErrorResponse
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(b, &e) != nil {
			e.Error = strings.TrimSpace(string(b))
		}
		return &APIError{Status: resp.StatusCode, Code: e.Code, Msg: e.Error}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// CreateSession creates the run's empty session.
func (c *Client) CreateSession(ctx context.Context, metadata map[string]string) error {
	return c.do(ctx, http.MethodPost, c.BaseURL+"/v1/sessions", protocol.CreateSessionRequest{RunID: c.Run, Metadata: metadata}, nil)
}

// Session fetches the complete session state.
func (c *Client) Session(ctx context.Context) (protocol.SessionState, error) {
	var st protocol.SessionState
	err := c.do(ctx, http.MethodGet, c.path("/v1/sessions/%s", c.Run), nil, &st)
	return st, err
}

// DeleteSession deletes the session.
func (c *Client) DeleteSession(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, c.path("/v1/sessions/%s", c.Run), nil, nil)
}

// SchedulerHeartbeat refreshes the scheduler's liveness.
func (c *Client) SchedulerHeartbeat(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, c.path("/v1/sessions/%s/scheduler/heartbeat", c.Run), nil, nil)
}

// Register registers a worker's initial record.
func (c *Client) Register(ctx context.Context, rec protocol.WorkerRecord) (int64, error) {
	var resp protocol.ReplaceResponse
	err := c.do(ctx, http.MethodPost, c.path("/v1/sessions/%s/workers", c.Run), rec, &resp)
	return resp.Revision, err
}

// Worker reads one worker record.
func (c *Client) Worker(ctx context.Context, id string) (protocol.WorkerView, error) {
	var v protocol.WorkerView
	err := c.do(ctx, http.MethodGet, c.path("/v1/sessions/%s/workers/%s", c.Run, id), nil, &v)
	return v, err
}

// Replace atomically replaces a worker record.
func (c *Client) Replace(ctx context.Context, id string, req protocol.ReplaceRequest) (int64, error) {
	var resp protocol.ReplaceResponse
	err := c.do(ctx, http.MethodPut, c.path("/v1/sessions/%s/workers/%s", c.Run, id), req, &resp)
	return resp.Revision, err
}

// WorkerHeartbeat refreshes a worker's liveness.
func (c *Client) WorkerHeartbeat(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, c.path("/v1/sessions/%s/workers/%s/heartbeat", c.Run, id), nil, nil)
}

// Subscription is an active SSE subscription. Changes is signalled (coalesced)
// for every change event; Done is closed when the stream ends for any reason,
// after which Err reports why (ErrDeleted for session deletion).
type Subscription struct {
	Changes <-chan struct{}
	Done    <-chan struct{}
	cancel  context.CancelFunc
	mu      sync.Mutex
	err     error
}

// ErrDeleted reports that the session was deleted.
var ErrDeleted = errors.New("session deleted")

// Err returns the reason the subscription ended (nil while active).
func (s *Subscription) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close ends the subscription.
func (s *Subscription) Close() { s.cancel() }

// SubscribeSession opens the session-scope stream (scheduler).
func (c *Client) SubscribeSession(ctx context.Context) (*Subscription, error) {
	return c.subscribe(ctx, c.path("/v1/sessions/%s/events", c.Run))
}

// SubscribeWorker opens a worker's own stream.
func (c *Client) SubscribeWorker(ctx context.Context, id string) (*Subscription, error) {
	return c.subscribe(ctx, c.path("/v1/sessions/%s/workers/%s/events", c.Run, id))
}

// subscribe connects and returns once the server confirmed the subscription
// with its ready event.
func (c *Client) subscribe(parent context.Context, u string) (*Subscription, error) {
	ctx, cancel := context.WithCancel(parent)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	stream := c.Stream
	if stream == nil {
		stream = &http.Client{}
	}
	// Bound connection setup separately from the open-ended stream.
	setup := time.AfterFunc(30*time.Second, cancel)
	resp, err := stream.Do(req)
	if err != nil {
		setup.Stop()
		cancel()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		setup.Stop()
		defer cancel()
		defer resp.Body.Close()
		var e protocol.ErrorResponse
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = json.Unmarshal(b, &e)
		return nil, &APIError{Status: resp.StatusCode, Code: e.Code, Msg: e.Error}
	}
	idle := c.IdleTimeout
	if idle <= 0 {
		idle = 50 * time.Second
	}
	changes := make(chan struct{}, 1)
	done := make(chan struct{})
	sub := &Subscription{Changes: changes, Done: done, cancel: cancel}
	events := make(chan string)
	go func() {
		defer close(events)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		var event string
		watchdog := time.AfterFunc(idle, cancel)
		defer watchdog.Stop()
		for sc.Scan() {
			watchdog.Reset(idle)
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case line == "":
				if event != "" {
					select {
					case events <- event:
					case <-ctx.Done():
						return
					}
				}
				event = ""
			}
		}
	}()
	// Wait for the ready event.
	select {
	case ev, ok := <-events:
		setup.Stop()
		if !ok || ev != protocol.EventReady {
			cancel()
			if ev == protocol.EventDeleted {
				return nil, ErrDeleted
			}
			return nil, fmt.Errorf("rendezvous: subscription not confirmed")
		}
	case <-ctx.Done():
		setup.Stop()
		return nil, fmt.Errorf("rendezvous: subscription setup: %w", context.Cause(ctx))
	}
	go func() {
		defer close(done)
		for ev := range events {
			switch ev {
			case protocol.EventChange:
				select {
				case changes <- struct{}{}:
				default:
				}
			case protocol.EventDeleted:
				sub.mu.Lock()
				sub.err = ErrDeleted
				sub.mu.Unlock()
				cancel()
			}
		}
		sub.mu.Lock()
		if sub.err == nil {
			sub.err = errors.New("rendezvous: stream closed")
		}
		sub.mu.Unlock()
		cancel()
	}()
	return sub, nil
}
