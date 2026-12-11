package ui

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gardenlinux/glbx-ci/internal/protocol"
	"github.com/gardenlinux/glbx-ci/internal/snapshot"
)

// Store persists the latest accepted snapshot per run as one gzip-compressed
// JSON file (<dir>/runs/<run-id>.json.gz), replaced atomically. A small LRU
// keeps recently served snapshots in memory.
type Store struct {
	dir string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	lru   *list.List
	cache map[string]*list.Element
	max   int
}

// Entry is a stored snapshot in serving form.
type Entry struct {
	RunID    string
	Revision int64
	Finished bool
	Gzip     []byte // gzip-compressed JSON
	Modified time.Time

	mu   sync.Mutex
	snap *snapshot.Snapshot // parsed lazily (log lookups)
}

// ETag returns the entity tag of the entry.
func (e *Entry) ETag() string { return fmt.Sprintf(`"r%d"`, e.Revision) }

// Snapshot returns the parsed snapshot.
func (e *Entry) Snapshot() (*snapshot.Snapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.snap != nil {
		return e.snap, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(e.Gzip))
	if err != nil {
		return nil, err
	}
	var s snapshot.Snapshot
	if err := json.NewDecoder(zr).Decode(&s); err != nil {
		return nil, err
	}
	e.snap = &s
	return &s, nil
}

// ErrStale reports a snapshot whose revision is not newer than the stored one.
var ErrStale = errors.New("snapshot revision is not newer than the stored one")

// InvalidError reports a snapshot that failed basic validation.
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return "invalid snapshot: " + e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

// NewStore opens (creating) a data directory.
func NewStore(dir string, cacheEntries int) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "runs"), 0o755); err != nil {
		return nil, err
	}
	if cacheEntries <= 0 {
		cacheEntries = 32
	}
	return &Store{dir: dir, locks: map[string]*sync.Mutex{}, lru: list.New(), cache: map[string]*list.Element{}, max: cacheEntries}, nil
}

func (s *Store) path(run string) string { return filepath.Join(s.dir, "runs", run+".json.gz") }

func (s *Store) runLock(run string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[run]
	if !ok {
		l = &sync.Mutex{}
		s.locks[run] = l
	}
	return l
}

func (s *Store) cached(run string) *Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.cache[run]; ok {
		s.lru.MoveToFront(el)
		return el.Value.(*Entry)
	}
	return nil
}

func (s *Store) remember(e *Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.cache[e.RunID]; ok {
		el.Value = e
		s.lru.MoveToFront(el)
		return
	}
	s.cache[e.RunID] = s.lru.PushFront(e)
	for s.lru.Len() > s.max {
		old := s.lru.Back()
		s.lru.Remove(old)
		delete(s.cache, old.Value.(*Entry).RunID)
	}
}

func (s *Store) forget(run string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.cache[run]; ok {
		s.lru.Remove(el)
		delete(s.cache, run)
	}
}

// Get returns the stored snapshot of run, or (nil, nil) if none exists.
func (s *Store) Get(run string) (*Entry, error) {
	if err := protocol.ValidID("run id", run); err != nil {
		return nil, err
	}
	if e := s.cached(run); e != nil {
		return e, nil
	}
	l := s.runLock(run)
	l.Lock()
	defer l.Unlock()
	return s.load(run)
}

func (s *Store) load(run string) (*Entry, error) {
	if e := s.cached(run); e != nil {
		return e, nil
	}
	f, err := os.Open(s.path(run))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	st, _ := f.Stat()
	e := &Entry{RunID: run, Gzip: b, Modified: st.ModTime()}
	snap, err := e.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("stored snapshot %s is corrupt: %w", run, err)
	}
	e.Revision, e.Finished = snap.Revision, snap.Finished
	s.remember(e)
	return e, nil
}

// Put accepts a validated snapshot if its revision is newer than the stored
// one, persisting it atomically (temp file, fsync, rename, dir fsync).
func (s *Store) Put(snap *snapshot.Snapshot) error {
	if err := snap.Validate(); err != nil {
		return &InvalidError{Err: err}
	}
	l := s.runLock(snap.RunID)
	l.Lock()
	defer l.Unlock()
	cur, err := s.load(snap.RunID)
	if err != nil {
		return err
	}
	if cur != nil && snap.Revision <= cur.Revision {
		return ErrStale
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err := json.NewEncoder(zw).Encode(snap); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := writeAtomic(s.path(snap.RunID), buf.Bytes()); err != nil {
		return err
	}
	s.remember(&Entry{RunID: snap.RunID, Revision: snap.Revision, Finished: snap.Finished, Gzip: buf.Bytes(), Modified: time.Now(), snap: snap})
	return nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// RunInfo describes a stored run for administration.
type RunInfo struct {
	RunID    string
	Modified time.Time
	Size     int64
}

// List returns all stored runs, oldest first.
func (s *Store) List() ([]RunInfo, error) {
	ents, err := os.ReadDir(filepath.Join(s.dir, "runs"))
	if err != nil {
		return nil, err
	}
	var out []RunInfo
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".json.gz") || strings.HasPrefix(name, ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, RunInfo{RunID: strings.TrimSuffix(name, ".json.gz"), Modified: info.ModTime(), Size: info.Size()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.Before(out[j].Modified) })
	return out, nil
}

// Delete removes a stored run (administrative GC).
func (s *Store) Delete(run string) error {
	if err := protocol.ValidID("run id", run); err != nil {
		return err
	}
	l := s.runLock(run)
	l.Lock()
	defer l.Unlock()
	s.forget(run)
	err := os.Remove(s.path(run))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// CleanTemp removes leftover temporary files from interrupted writes.
func (s *Store) CleanTemp() {
	ents, _ := os.ReadDir(filepath.Join(s.dir, "runs"))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			os.Remove(filepath.Join(s.dir, "runs", e.Name()))
		}
	}
}
