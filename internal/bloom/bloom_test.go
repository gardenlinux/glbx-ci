package bloom

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func digest(i int) Digest {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(i))
	return sha256.Sum256(b[:])
}

func TestEmptyFilterReportsEverythingAbsent(t *testing.T) {
	f := New()
	if len(f.Bytes()) != 16384 {
		t.Fatalf("size %d", len(f.Bytes()))
	}
	for i := 0; i < 1000; i++ {
		if f.MaybeContains(digest(i)) {
			t.Fatal("empty filter reported a member")
		}
	}
	if f.Missing([]Digest{digest(1), digest(2)}) != 2 {
		t.Fatal("missing count")
	}
}

func TestInsertedAlwaysMember(t *testing.T) {
	var ds []Digest
	for i := 0; i < 20000; i++ {
		ds = append(ds, digest(i))
	}
	f := FromDigests(ds)
	for _, d := range ds {
		if !f.MaybeContains(d) {
			t.Fatal("false negative")
		}
	}
	if f.Missing(ds) != 0 {
		t.Fatal("inserted blobs counted missing")
	}
}

// The bit positions are exactly the eight big-endian 4-byte segments masked to
// 17 bits, with LSB-first bit order inside a byte.
func TestEncodingIsSpecified(t *testing.T) {
	var d Digest
	// segment j = 0x0000000j... choose distinctive values
	vals := []uint32{0, 1, 7, 8, 0x1FFFF, 0x20000, 0xFFFFFFFF, 0x12345}
	for j, v := range vals {
		binary.BigEndian.PutUint32(d[4*j:], v)
	}
	f := New()
	f.Add(d)
	want := map[uint32]bool{}
	for _, v := range vals {
		want[v&0x1FFFF] = true
	}
	for pos := uint32(0); pos < Bits; pos++ {
		set := f.Bytes()[pos>>3]&(1<<(pos&7)) != 0
		if set != want[pos] {
			t.Fatalf("bit %d set=%v want %v", pos, set, want[pos])
		}
	}
	// 0x20000 & mask == 0 collides with value 0: still valid.
	if f.SetBits() != len(want) {
		t.Fatalf("set bits %d want %d", f.SetBits(), len(want))
	}
	// byte 0 must have bits 0, 1 and 7 set (positions 0, 1, 7) => 0x83
	if f.Bytes()[0] != 0x83 || f.Bytes()[1] != 0x01 {
		t.Fatalf("byte0=%#x byte1=%#x", f.Bytes()[0], f.Bytes()[1])
	}
}

func TestFalsePositiveRateMatchesTable(t *testing.T) {
	const n = 10000
	var ds []Digest
	for i := 0; i < n; i++ {
		ds = append(ds, digest(i))
	}
	f := FromDigests(ds)
	fp := 0
	const probes = 200000
	for i := n; i < n+probes; i++ {
		if f.MaybeContains(digest(i)) {
			fp++
		}
	}
	rate := float64(fp) / probes
	want := math.Pow(1-math.Exp(-float64(n)/16384), 8) // 0.1897%
	if rate < want*0.6 || rate > want*1.4 {
		t.Fatalf("fp rate %.5f, expected about %.5f", rate, want)
	}
}

func TestJSONRoundTripAndLengthValidation(t *testing.T) {
	f := FromDigests([]Digest{digest(1), digest(2)})
	b, err := json.Marshal(struct {
		F *Filter `json:"f"`
	}{f})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"f":"`) {
		t.Fatalf("not base64 string: %.40s", b)
	}
	var out struct {
		F *Filter `json:"f"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !out.F.MaybeContains(digest(1)) || out.F.SetBits() != f.SetBits() {
		t.Fatal("round trip")
	}
	if err := json.Unmarshal([]byte(`{"f":"AAAA"}`), &out); err == nil {
		t.Fatal("short filter accepted")
	}
	if _, err := Decode(make([]byte, 100)); err == nil {
		t.Fatal("Decode accepted short filter")
	}
}

func TestParseDigest(t *testing.T) {
	d := digest(5)
	got, err := ParseDigest("sha256:" + d.String())
	if err != nil || got != d {
		t.Fatal(err)
	}
	if _, err := ParseDigest("abc"); err == nil {
		t.Fatal("accepted short")
	}
}
