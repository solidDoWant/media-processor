//go:build !linux || !cgo

package memtrim

// Release is a no-op where glibc's malloc_trim is unavailable.
func Release() bool {
	return false
}
