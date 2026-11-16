package base62

import (
	"errors"
	"math"
	"math/rand/v2"
	"testing"
)

func TestEncode(t *testing.T) {
	tests := []struct {
		n    uint64
		want string
	}{
		{0, "0"},
		{9, "9"},
		{10, "a"},
		{35, "z"},
		{36, "A"},
		{61, "Z"},
		{62, "10"},
		{125, "21"},
		{3843, "ZZ"},                   // 62^2 - 1
		{11157, "2TX"},                 // ByteByteGo example
		{2009215674938, "zn9edcu"},     // ByteByteGo example
		{3521614606207, "ZZZZZZZ"},     // 62^7 - 1: the last 7-character key
		{3521614606208, "10000000"},    // 62^7: keys grow to 8 characters
		{math.MaxInt64, "aZl8N0y58M7"}, // largest Postgres BIGINT id
		{math.MaxUint64, "lYGhA16ahyf"},
	}
	for _, tt := range tests {
		if got := Encode(tt.n); got != tt.want {
			t.Errorf("Encode(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) // fixed seed: failures are reproducible
	values := []uint64{0, 1, 61, 62, 63, math.MaxUint64 - 1, math.MaxUint64}
	for range 10_000 {
		values = append(values, r.Uint64())
	}
	for _, n := range values {
		s := Encode(n)
		got, err := Decode(s)
		if err != nil || got != n {
			t.Fatalf("Decode(Encode(%d)) = %d, %v (encoded %q)", n, got, err, s)
		}
		if !IsValid(s) {
			t.Fatalf("IsValid(%q) = false for an encoding", s)
		}
	}
}

func TestDecodeErrors(t *testing.T) {
	tests := []struct {
		in   string
		want error
	}{
		{"", ErrEmpty},
		{"abc-", ErrInvalidChar},
		{"héllo", ErrInvalidChar},
		{"lYGhA16ahyg", ErrOverflow}, // math.MaxUint64 + 1
		{"zzzzzzzzzzzz", ErrOverflow},
	}
	for _, tt := range tests {
		if _, err := Decode(tt.in); !errors.Is(err, tt.want) {
			t.Errorf("Decode(%q) error = %v, want %v", tt.in, err, tt.want)
		}
	}
}

func TestIsValid(t *testing.T) {
	tests := map[string]bool{
		"a":            true,
		"2TX":          true,
		"lYGhA16ahyf":  true,
		"":             false,
		"abc123def456": false, // longer than MaxLen
		"bad.key":      false,
		"favicon.ico":  false,
		"with space":   false,
		"under_score":  false,
	}
	for in, want := range tests {
		if got := IsValid(in); got != want {
			t.Errorf("IsValid(%q) = %v, want %v", in, got, want)
		}
	}
}

func BenchmarkEncode(b *testing.B) {
	for b.Loop() {
		Encode(2009215674938)
	}
}

func BenchmarkDecode(b *testing.B) {
	for b.Loop() {
		_, _ = Decode("zn9edcu")
	}
}
