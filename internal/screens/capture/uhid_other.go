//go:build !(darwin && cgo)

package capture

// UniversalHID reports whether this build links the Swift bridge that
// iOS 26 and later simulators' touches and keys go through; only macOS builds can.
const UniversalHID = false
