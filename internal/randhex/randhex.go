// Package randhex makes the random ids and tokens the host hands out.
package randhex

import (
	"crypto/rand"
	"encoding/hex"
)

// New is n random bytes in hex, so twice as many characters.
func New(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
