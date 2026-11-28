// Package stableid reproduces archive identifiers across processes and restarts.
package stableid

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// FromParts uses the persisted format: a prefix and the first 12 SHA-256 bytes
// of the ordered, NUL-separated parts. The prefix is outside the digest.
func FromParts(prefix string, parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return prefix + "-" + hex.EncodeToString(digest[:12])
}
