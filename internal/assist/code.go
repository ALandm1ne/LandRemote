// Package assist implements the temporary remote assistance protocol.
package assist

import (
	"crypto/rand"
	"encoding/base32"
	"errors"
	"math/big"
	"strings"
	"time"
)

const (
	RefreshAfterSession = "after_session"
	RefreshHourly       = "hourly"
	RefreshEvery12H     = "every_12h"
	RefreshEvery24H     = "every_24h"
	RefreshOff          = "off"

	codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

var (
	codeEncoding = base32.NewEncoding(codeAlphabet).WithPadding(base32.NoPadding)
	errID        = errors.New("assist: invalid device ID")
	errCode      = errors.New("assist: invalid verification code")
)

func GenerateID() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(900_000_000))
	if err != nil {
		return "", err
	}
	return n.Add(n, big.NewInt(100_000_000)).String(), nil
}

// NormalizeID accepts all nine-digit IDs, including leading zeroes.
func NormalizeID(raw string) (string, error) {
	id := strings.ReplaceAll(raw, " ", "")
	if len(id) != 9 {
		return "", errID
	}
	for i := range len(id) {
		if id[i] < '0' || id[i] > '9' {
			return "", errID
		}
	}
	return id, nil
}

// FormatID groups a valid ID for display. Invalid input produces an empty string.
func FormatID(id string) string {
	id, err := NormalizeID(id)
	if err != nil {
		return ""
	}
	return id[:3] + " " + id[3:6] + " " + id[6:]
}

func GenerateCode() (string, error) {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return codeEncoding.EncodeToString(b[:]), nil
}

func NormalizeCode(raw string) (string, error) {
	var code [8]byte
	n := 0
	for i := range len(raw) {
		c := raw[i]
		if c == ' ' || c == '-' {
			continue
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if n == len(code) || !strings.ContainsRune(codeAlphabet, rune(c)) {
			return "", errCode
		}
		code[n] = c
		n++
	}
	if n != len(code) {
		return "", errCode
	}
	return string(code[:]), nil
}

func ValidRefreshPolicy(p string) bool {
	return p == RefreshAfterSession || p == RefreshOff || RefreshInterval(p) != 0
}

func RefreshInterval(p string) time.Duration {
	switch p {
	case RefreshHourly:
		return time.Hour
	case RefreshEvery12H:
		return 12 * time.Hour
	case RefreshEvery24H:
		return 24 * time.Hour
	default:
		return 0
	}
}
