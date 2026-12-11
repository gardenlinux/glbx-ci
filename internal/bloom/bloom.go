// Package bloom implements the fixed-size cache-locality Bloom filter shared by
// glbx-ci workers and the scheduler.
//
// The filter is a packed 131072-bit (16 KiB) vector. Elements are raw 32-byte
// SHA-256 blob digests. The eight bit positions of a digest are its eight
// consecutive 4-byte segments read as big-endian uint32, masked to 17 bits. No
// additional hashing, no size or count fields, no configurable parameters.
package bloom

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

const (
	// Bits is the filter size m in bits.
	Bits = 512 * 256
	// Bytes is the packed filter size: exactly 16384 bytes.
	Bytes = Bits / 8
	// K is the number of bit positions per element.
	K    = 8
	mask = Bits - 1 // 0x1FFFF
)

// Digest is a raw SHA-256 digest.
type Digest [32]byte

// ParseDigest decodes a 64-character lowercase or uppercase hex digest,
// optionally prefixed with "sha256:".
func ParseDigest(s string) (Digest, error) {
	var d Digest
	if len(s) == 71 && s[:7] == "sha256:" {
		s = s[7:]
	}
	if len(s) != 64 {
		return d, fmt.Errorf("bloom: digest %q is not 64 hex characters", s)
	}
	if _, err := hex.Decode(d[:], []byte(s)); err != nil {
		return d, fmt.Errorf("bloom: digest %q: %w", s, err)
	}
	return d, nil
}

// String returns the lowercase hex form.
func (d Digest) String() string { return hex.EncodeToString(d[:]) }

// Filter is an immutable-by-convention snapshot of a cache. The zero value is
// not usable; construct with New or Decode.
type Filter struct {
	bits []byte
}

// New returns an empty (all-zero) filter.
func New() *Filter { return &Filter{bits: make([]byte, Bytes)} }

// FromDigests builds a filter from scratch containing exactly the digests.
func FromDigests(ds []Digest) *Filter {
	f := New()
	for _, d := range ds {
		f.Add(d)
	}
	return f
}

// Add inserts a digest by OR-ing its eight bit positions.
func (f *Filter) Add(d Digest) {
	for j := 0; j < K; j++ {
		pos := binary.BigEndian.Uint32(d[4*j:4*j+4]) & mask
		f.bits[pos>>3] |= 1 << (pos & 7)
	}
}

// MaybeContains reports whether all eight positions of d are set. A false
// result proves absence from the represented snapshot.
func (f *Filter) MaybeContains(d Digest) bool {
	for j := 0; j < K; j++ {
		pos := binary.BigEndian.Uint32(d[4*j:4*j+4]) & mask
		if f.bits[pos>>3]&(1<<(pos&7)) == 0 {
			return false
		}
	}
	return true
}

// Missing counts the digests the filter reports absent: the locality cost
// estimated_missing_blobs. A nil filter reports everything
// missing.
func (f *Filter) Missing(ds []Digest) int {
	if f == nil {
		return len(ds)
	}
	n := 0
	for _, d := range ds {
		if !f.MaybeContains(d) {
			n++
		}
	}
	return n
}

// Bytes returns the packed 16384-byte representation (not a copy).
func (f *Filter) Bytes() []byte { return f.bits }

// Decode validates and wraps a packed representation.
func Decode(b []byte) (*Filter, error) {
	if len(b) != Bytes {
		return nil, fmt.Errorf("bloom: invalid filter length %d (want %d)", len(b), Bytes)
	}
	c := make([]byte, Bytes)
	copy(c, b)
	return &Filter{bits: c}, nil
}

// SetBits returns the number of set bits (for diagnostics).
func (f *Filter) SetBits() int {
	n := 0
	for _, b := range f.bits {
		for ; b != 0; b &= b - 1 {
			n++
		}
	}
	return n
}

// MarshalJSON encodes the packed bytes as a standard Base64 JSON string.
func (f *Filter) MarshalJSON() ([]byte, error) {
	if f == nil {
		return []byte("null"), nil
	}
	return json.Marshal(base64.StdEncoding.EncodeToString(f.bits))
}

// UnmarshalJSON decodes a Base64 string and rejects any length but 16384 bytes.
func (f *Filter) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("bloom: %w", err)
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return fmt.Errorf("bloom: %w", err)
	}
	if len(b) != Bytes {
		return fmt.Errorf("bloom: invalid filter length %d (want %d)", len(b), Bytes)
	}
	f.bits = b
	return nil
}
