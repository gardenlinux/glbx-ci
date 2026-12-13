package glbx

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A partial answer from `glbx graph --inputs -` yields the resolved blobs and
// the unresolved list; only an "error" answer is an error.
func TestResolverPartialAnswer(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "glbx")
	os.WriteFile(script, []byte(`#!/bin/sh
while read -r key; do
  case "$key" in
    partial) echo '{"key":"partial","blobs":["aa"],"unresolved":["dependency x: map key 3d not found"]}' ;;
    unknown) echo '{"key":"unknown","blobs":[],"error":"no artifact with Key \"unknown\" in graph"}' ;;
    *) echo '{"key":"'"$key"'","blobs":["bb","cc"]}' ;;
  esac
done
`), 0o755)
	r := (&CLI{Path: script}).NewResolver("amd64")
	defer r.Close()
	ctx := context.Background()
	blobs, unresolved, err := r.Inputs(ctx, "partial")
	if err != nil || len(blobs) != 1 || blobs[0] != "aa" || len(unresolved) != 1 {
		t.Fatalf("partial: %v %v %v", blobs, unresolved, err)
	}
	blobs, unresolved, err = r.Inputs(ctx, "full")
	if err != nil || len(blobs) != 2 || unresolved != nil {
		t.Fatalf("full: %v %v %v", blobs, unresolved, err)
	}
	if _, _, err := r.Inputs(ctx, "unknown"); err == nil {
		t.Fatal("unknown key: no error")
	}
	// The co-process survives in-band errors.
	if blobs, _, err := r.Inputs(ctx, "again"); err != nil || len(blobs) != 2 {
		t.Fatalf("after error: %v %v", blobs, err)
	}
}
