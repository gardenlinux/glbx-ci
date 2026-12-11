package ui

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
)

// Client uploads snapshots to glbx-ci-ui (used by the scheduler).
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// NewClient returns a client with a default timeout.
func NewClient(base, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(base, "/"), Token: token, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// PutSnapshot uploads one snapshot (gzip-compressed). A stale revision (a
// newer snapshot is already stored) is not an error.
func (c *Client) PutSnapshot(ctx context.Context, s *snapshot.Snapshot) error {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err := json.NewEncoder(zw).Encode(s); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.BaseURL+"/api/v1/runs/"+s.RunID+"/snapshot", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		return nil
	}
	var e protocol.ErrorResponse
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	_ = json.Unmarshal(b, &e)
	if resp.StatusCode == http.StatusConflict && e.Code == "stale" {
		return nil
	}
	if e.Error == "" {
		e.Error = strings.TrimSpace(string(b))
	}
	return fmt.Errorf("ui: HTTP %d: %s", resp.StatusCode, e.Error)
}
