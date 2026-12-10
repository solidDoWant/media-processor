// Package memtrim returns memory that the C allocator is holding but no longer
// uses back to the operating system.
//
// FFmpeg (libavcodec, libavformat) and encoders such as x265 allocate large
// frame buffers on worker threads that they start for every transcode. glibc
// serves those threads from per-thread malloc arenas and, once its dynamic
// mmap threshold has risen, from arena heaps instead of mmap. Memory freed
// there is not returned to the operating system, and because every transcode
// starts new threads, the process RSS grows with each activity even though
// nothing is leaked: a worker that ran a few hundred transcodes was measured
// at more than 40 GiB of RSS with only a few MiB actually allocated.
//
// Release calls glibc's malloc_trim(0), which releases the free pages of every
// arena. Call it after an activity that ran native media code has freed its
// FFmpeg objects.
package memtrim
