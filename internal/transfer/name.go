// Package transfer implements the ordered, reliable file-transfer channel.
package transfer

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

func ValidateFileName(name string) error {
	if name == "" || len(name) > 240 || !utf8.ValidString(name) || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") || strings.ContainsAny(name, "/\\:*?\"<>|") {
		return errors.New("invalid Windows filename")
	}
	for _, r := range name {
		if r < 32 {
			return errors.New("control character in filename")
		}
	}
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return errors.New("reserved filename")
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		if suffix := []rune(stem[3:]); len(suffix) == 1 && strings.ContainsRune("123456789¹²³", suffix[0]) {
			return errors.New("reserved filename")
		}
	}
	return nil
}

func UniqueFileName(base string, exists func(string) bool) (string, error) {
	if err := ValidateFileName(base); err != nil {
		return "", err
	}
	if !exists(base) {
		return base, nil
	}
	ext := path.Ext(base)
	if ext == base {
		ext = ""
	}
	stem := strings.TrimSuffix(base, ext)
	for i := 1; i <= 10000; i++ {
		suffix := fmt.Sprintf(" (%d)", i)
		// Keep even a maximum-length name usable after adding the suffix.
		for len(ext)+len(suffix) > 236 {
			_, n := utf8.DecodeLastRuneInString(ext)
			ext = ext[:len(ext)-n]
		}
		ext = strings.TrimRight(ext, " .")
		for len(stem)+len(suffix)+len(ext) > 240 {
			_, n := utf8.DecodeLastRuneInString(stem)
			stem = stem[:len(stem)-n]
		}
		name := stem + suffix + ext
		if !exists(name) {
			return name, nil
		}
	}
	return "", errors.New("too many filename collisions")
}
