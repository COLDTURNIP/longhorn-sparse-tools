package test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	. "github.com/longhorn/sparse-tools/sparse"
)

// createEraseTestFile creates a file with the data intervals filled with 0xAB,
// the unwritten intervals preallocated, and holes elsewhere.
func createEraseTestFile(t *testing.T, size int64, data, unwritten []Interval) string {
	path := filepath.Join(t.TempDir(), "volume-head-000.img")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = f.Close()
	}()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	for _, interval := range data {
		if _, err := f.WriteAt(bytes.Repeat([]byte{0xAB}, int(interval.Len())), interval.Begin); err != nil {
			t.Fatal(err)
		}
	}
	for _, interval := range unwritten {
		if err := syscall.Fallocate(int(f.Fd()), 0, interval.Begin, interval.Len()); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	return path
}

// fileLayout returns the allocated size, the merged written extents, and the
// merged unwritten extents of the file.
func fileLayout(t *testing.T, path string) (int64, []Interval, []Interval) {
	f, err := NewBufferedFileIoProcessor(path, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = f.Close()
	}()
	exts, err := GetFiemapExtents(f)
	if err != nil {
		t.Fatal(err)
	}
	var written, unwritten []Extent
	for _, e := range exts {
		if e.Flags&FIEMAP_EXTENT_UNWRITTEN != 0 {
			unwritten = append(unwritten, e)
		} else {
			written = append(written, e)
		}
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Blocks * BlockSizeLinux, mergeExts(written), mergeExts(unwritten)
}

func checkIntervalBytes(t *testing.T, path string, interval Interval, value byte) {
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = f.Close()
	}()
	content := make([]byte, interval.Len())
	if _, err := f.ReadAt(content, interval.Begin); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, bytes.Repeat([]byte{value}, len(content))) {
		t.Fatalf("Interval %v does not hold only 0x%02x", interval, value)
	}
}

func openEraseTestFile(t *testing.T, path string) *os.File {
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = f.Close()
	})
	return f
}

func TestEraseFile(t *testing.T) {
	// D H U D H: data, hole, unwritten, data, hole at the end of the file
	data := []Interval{{Begin: 0, End: 1*MB + 4*KB}, {Begin: 3 * MB, End: 4 * MB}}
	unwritten := []Interval{{Begin: 2 * MB, End: 3 * MB}}
	const size = 5 * MB
	path := createEraseTestFile(t, size, data, unwritten)
	allocatedBefore, writtenBefore, unwrittenBefore := fileLayout(t, path)
	total := writtenBefore[0].Len() + writtenBefore[1].Len()

	f := openEraseTestFile(t, path)
	var calls []int64
	written, completed, err := EraseFile(context.Background(), f, func(written, callTotal int64) bool {
		if callTotal != total {
			t.Errorf("Unexpected total %v in a progress call, expected %v", callTotal, total)
		}
		calls = append(calls, written)
		return true
	})
	if err != nil || !completed || written != total {
		t.Fatalf("Unexpected result: written %v of %v, completed %v, error %v", written, total, completed, err)
	}

	for _, interval := range data {
		checkIntervalBytes(t, path, interval, 0)
	}
	allocatedAfter, writtenAfter, unwrittenAfter := fileLayout(t, path)
	if allocatedAfter != allocatedBefore ||
		!slices.Equal(writtenAfter, writtenBefore) || !slices.Equal(unwrittenAfter, unwrittenBefore) {
		t.Fatalf("Layout changed: allocated %v to %v, written %v to %v, unwritten %v to %v",
			allocatedBefore, allocatedAfter, writtenBefore, writtenAfter, unwrittenBefore, unwrittenAfter)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != size {
		t.Fatalf("Unexpected size %v", info.Size())
	}

	// progress: once with 0 before the first chunk, then after each chunk of
	// 1 MiB or less, up to the total.
	if len(calls) == 0 || calls[0] != 0 || calls[len(calls)-1] != total {
		t.Fatalf("Unexpected progress %v, total %v", calls, total)
	}
	for i := 1; i < len(calls); i++ {
		if calls[i] <= calls[i-1] || calls[i]-calls[i-1] > MB {
			t.Fatalf("Unexpected progress %v", calls)
		}
	}
}

func TestEraseFileStop(t *testing.T) {
	data := []Interval{{Begin: 0, End: 3 * MB}}

	for _, tc := range []struct {
		name string
		stop func(cancel context.CancelFunc) bool
	}{
		{"progress returns false", func(context.CancelFunc) bool { return false }},
		{"context canceled", func(cancel context.CancelFunc) bool { cancel(); return true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := createEraseTestFile(t, 3*MB, data, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// The overwrite stops after the first chunk. The data is one
			// range, so the first chunk is 1 MiB, also when the filesystem
			// reports more than one extent for it.
			written, completed, err := EraseFile(ctx, openEraseTestFile(t, path), func(written, total int64) bool {
				return written == 0 || tc.stop(cancel)
			})
			if err != nil || completed || written != 1*MB {
				t.Fatalf("Unexpected result: written %v, completed %v, error %v", written, completed, err)
			}
			checkIntervalBytes(t, path, Interval{Begin: 0, End: 1 * MB}, 0)
			checkIntervalBytes(t, path, Interval{Begin: 1 * MB, End: 3 * MB}, 0xAB)
		})
	}
}

func TestEraseFileWriteError(t *testing.T) {
	// A write that ends after the file size limit fails with EFBIG. The Go
	// runtime ignores SIGXFSZ. The limit is high, so that no other file of
	// the process reaches it.
	const limit = 1 << 40
	path := createEraseTestFile(t, limit+1*MB, []Interval{{Begin: limit - 1*MB, End: limit + 1*MB}}, nil)

	var rlimit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &rlimit); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: limit, Max: rlimit.Max}); err != nil {
		t.Fatal(err)
	}
	written, completed, err := EraseFile(context.Background(), openEraseTestFile(t, path), func(int64, int64) bool { return true })
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &rlimit); err != nil {
		t.Fatal(err)
	}

	if err == nil || completed || written != 1*MB {
		t.Fatalf("Unexpected result: written %v, completed %v, error %v", written, completed, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != limit+1*MB {
		t.Fatalf("Unexpected size %v after the error", info.Size())
	}
	checkIntervalBytes(t, path, Interval{Begin: limit - 1*MB, End: limit}, 0)
	checkIntervalBytes(t, path, Interval{Begin: limit, End: limit + 1*MB}, 0xAB)
}
