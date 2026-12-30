// Package ids generates opaque identifiers for host-owned records.
package ids

import "github.com/repogoapp/host/internal/randhex"

// New returns 128 random bits as 32 lowercase hex characters.
func New() string { return randhex.New(16) }
