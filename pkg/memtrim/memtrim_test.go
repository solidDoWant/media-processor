//go:build linux && cgo

package memtrim_test

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/media-processor/pkg/memtrim"
	"github.com/solidDoWant/media-processor/pkg/memtrim/internal/cheap"
)

// residentBytes returns the process's resident set size from /proc.
func residentBytes(t *testing.T) int64 {
	t.Helper()

	status, err := os.ReadFile("/proc/self/status")
	require.NoError(t, err)

	for _, line := range strings.Split(string(status), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}

		fields := strings.Fields(line)
		require.Len(t, fields, 3)

		kibibytes, err := strconv.ParseInt(fields[1], 10, 64)
		require.NoError(t, err)

		return kibibytes * 1024
	}

	require.FailNow(t, "VmRSS not found in /proc/self/status")

	return 0
}

func TestReleaseReturnsFreedHeapMemoryToTheOperatingSystem(t *testing.T) {
	// 256 MiB in 4 KiB blocks: small enough to come from the heap rather than
	// mmap, and large enough to stand well clear of RSS noise.
	const (
		blockCount = 64 * 1024
		blockSize  = 4 * 1024
		retained   = int64(blockCount * blockSize)
	)

	kept := cheap.Fragment(blockCount, blockSize)
	require.NotNil(t, kept)
	t.Cleanup(func() { cheap.Free(kept) })

	before := residentBytes(t)

	assert.True(t, memtrim.Release(), "malloc_trim should report that it released memory")

	after := residentBytes(t)
	assert.Greater(t, before-after, retained/2,
		"RSS should drop by at least half of the freed heap memory (before %d, after %d)", before, after)
}
