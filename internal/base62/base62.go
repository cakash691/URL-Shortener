// Package base62 converts unsigned integers to and from Base62 strings
// using the 62 URL-safe digits 0-9, a-z, A-Z (in that order).
//
// The service turns each database id into a short key this way:
// id 125 → "21" (2×62 + 1), id 11157 → "2TX" (the example from the
// ByteByteGo chapter), and 62^7 - 1 ≈ 3.5 trillion → "ZZZZZZZ".
package base62

import (
	"errors"
	"fmt"
	"math"
)

const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// MaxLen is the length of the longest encoding, that of math.MaxUint64
// (62^11 > 2^64, so 11 digits always suffice).
const MaxLen = 11

var (
	ErrEmpty       = errors.New("base62: empty string")
	ErrInvalidChar = errors.New("base62: invalid character")
	ErrOverflow    = errors.New("base62: value overflows uint64")
)

// Encode returns the Base62 form of n. Encode(0) is "0".
func Encode(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [MaxLen]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = alphabet[n%62]
		n /= 62
	}
	return string(buf[i:])
}

// Decode parses a Base62 string back into the number it encodes.
func Decode(s string) (uint64, error) {
	if s == "" {
		return 0, ErrEmpty
	}
	var n uint64
	for i := 0; i < len(s); i++ {
		d := digit(s[i])
		if d < 0 {
			return 0, fmt.Errorf("%w %q at position %d", ErrInvalidChar, s[i], i)
		}
		// n*62 + d must not exceed MaxUint64.
		if n > (math.MaxUint64-uint64(d))/62 {
			return 0, ErrOverflow
		}
		n = n*62 + uint64(d)
	}
	return n, nil
}

// IsValid reports whether s is a plausible encoding: 1 to MaxLen characters,
// all Base62 digits. It does not check for overflow.
func IsValid(s string) bool {
	if len(s) == 0 || len(s) > MaxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if digit(s[i]) < 0 {
			return false
		}
	}
	return true
}

// digit returns the value of the Base62 digit c, or -1 if c isn't one.
func digit(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0')
	case 'a' <= c && c <= 'z':
		return int(c-'a') + 10
	case 'A' <= c && c <= 'Z':
		return int(c-'A') + 36
	}
	return -1
}
