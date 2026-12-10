//go:build linux && cgo

// Package cheap allocates and frees C heap memory so tests can create the
// retained-but-free heap memory that memtrim.Release is meant to return.
package cheap

/*
#include <stdlib.h>
#include <string.h>

// fragment allocates count blocks of size bytes, touches every block so the
// pages become resident, then frees all but the last block. Keeping the last
// (top-most) block alive stops free() from trimming the heap top on its own,
// so the freed pages stay resident until malloc_trim releases them. The
// surviving block is returned so the caller can free it.
static void *fragment(size_t count, size_t size) {
	void **blocks = malloc(count * sizeof(void *));
	if (blocks == NULL) {
		return NULL;
	}

	for (size_t i = 0; i < count; i++) {
		blocks[i] = malloc(size);
		if (blocks[i] != NULL) {
			memset(blocks[i], 1, size);
		}
	}

	for (size_t i = 0; i + 1 < count; i++) {
		free(blocks[i]);
	}

	void *last = blocks[count - 1];
	free(blocks);

	return last;
}
*/
import "C"

import "unsafe"

// Fragment leaves roughly count*size bytes of freed but still resident C heap
// memory behind and returns the one block it kept, which must be passed to
// Free.
func Fragment(count, size int) unsafe.Pointer {
	return C.fragment(C.size_t(count), C.size_t(size))
}

// Free releases a block returned by Fragment.
func Free(block unsafe.Pointer) {
	C.free(block)
}
