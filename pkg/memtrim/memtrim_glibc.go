//go:build linux && cgo

package memtrim

/*
#include <malloc.h>
*/
import "C"

// Release returns free C heap memory to the operating system. It reports
// whether any memory was released. It is safe to call concurrently with
// other allocations; glibc locks each arena while trimming it.
func Release() bool {
	return C.malloc_trim(0) == 1
}
