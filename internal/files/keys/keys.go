// Package keys holds the rules every object key and compartment name must pass, whatever its
// source (CLI, UI, control API, guest tar entry), and the helpers that display them safely.
package keys

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxKeyBytes is what Garage with LMDB can store (it fails keys over 479 bytes; D-69).
	MaxKeyBytes       = 400
	MaxComponentBytes = 255
	MaxComponents     = 32
	// BucketPrefix marks the buckets sacabox owns; nothing else in Garage is ever touched.
	BucketPrefix = "ws-"
)

// Same pattern as the Nix assertion: ws-<name> must be a valid 3-63 character bucket name.
var validName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,58}[a-z0-9])?$`)

// ValidName reports whether name can own a compartment.
func ValidName(name string) bool { return validName.MatchString(name) }

// Bucket is the Garage bucket (global alias) of a machine's compartment.
func Bucket(name string) string { return BucketPrefix + name }

// NameOfBucket returns the machine of a sacabox bucket alias, or false for any other bucket.
func NameOfBucket(alias string) (string, bool) {
	name, ok := strings.CutPrefix(alias, BucketPrefix)
	if !ok || !ValidName(name) {
		return "", false
	}
	return name, true
}

// ErrComponentTooLong lets the CLI tell name_too_long apart from other invalid keys.
var ErrComponentTooLong = errors.New("path component longer than 255 bytes")

// Check applies the key rules of the functional spec (section 6) to a complete key.
func Check(key string) error {
	if key == "" {
		return errors.New("empty key")
	}
	if len(key) > MaxKeyBytes {
		return fmt.Errorf("key longer than %d bytes", MaxKeyBytes)
	}
	if !utf8.ValidString(key) {
		return errors.New("key is not valid UTF-8")
	}
	for _, r := range key {
		if forbidden(r) {
			return fmt.Errorf("key contains a control or format character (U+%04X)", r)
		}
	}
	parts := strings.Split(key, "/")
	if len(parts) > MaxComponents {
		return fmt.Errorf("key has more than %d components", MaxComponents)
	}
	for _, p := range parts {
		switch {
		case p == "":
			return errors.New("key has an empty component (leading, trailing or double /)")
		case p == "." || p == "..":
			return errors.New("key has a . or .. component")
		case len(p) > MaxComponentBytes:
			return ErrComponentTooLong
		}
	}
	return nil
}

// CheckPrefix accepts the empty prefix or a valid key followed by "/".
func CheckPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	k, ok := strings.CutSuffix(prefix, "/")
	if !ok {
		return errors.New("prefix must end in /")
	}
	return Check(k)
}

// IsPrefix reports whether k names a prefix (the compartment root or ending in /) rather than one key.
func IsPrefix(k string) bool { return k == "" || strings.HasSuffix(k, "/") }

// Base is the last component of a key or prefix.
func Base(k string) string {
	k = strings.TrimSuffix(k, "/")
	return k[strings.LastIndexByte(k, '/')+1:]
}

// forbidden: C0/C1 controls, DEL, format characters (bidi, zero-width, BOM) and line/paragraph
// separators, so a name can neither drive a terminal nor pretend to be another name.
func forbidden(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
		unicode.Is(unicode.Cf, r) || r == ' ' || r == ' '
}

// Display returns s with every character the key rules forbid (and invalid UTF-8) replaced by
// "?", for terminals; the result never carries escape sequences.
func Display(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || forbidden(r) {
			b.WriteByte('?')
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}
