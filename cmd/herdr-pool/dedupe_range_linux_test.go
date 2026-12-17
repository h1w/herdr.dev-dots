//go:build linux

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

func dedupeFixtures(t *testing.T, srcData, dstData []byte) (*os.File, *os.File) {
	t.Helper()
	dir := t.TempDir()
	srcPath, dstPath := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.WriteFile(srcPath, srcData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstPath, dstData, 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(dstPath, os.O_RDWR, 0)
	if err != nil {
		_ = src.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close(); _ = dst.Close() })
	return src, dst
}

func TestDedupeFilePairIdenticalAndCopyOnWrite(t *testing.T) {
	for _, size := range []int{4096, 4099, 8191} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			data := bytes.Repeat([]byte("asset-data-"), (size+10)/11)[:size]
			src, dst := dedupeFixtures(t, data, data)
			shared, err := dedupeFilePair(src, dst, int64(size))
			if err != nil {
				if isDedupeUnsupported(err) {
					t.Skipf("filesystem does not support FIDEDUPERANGE: %v", err)
				}
				t.Fatal(err)
			}
			checkDedupeLength(t, src, shared, int64(size))
			gotSrc := make([]byte, size)
			gotDst := make([]byte, size)
			if _, err := src.ReadAt(gotSrc, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := dst.ReadAt(gotDst, 0); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotSrc, data) || !bytes.Equal(gotDst, data) {
				t.Fatal("dedupe changed file bytes")
			}
			if _, err := dst.WriteAt([]byte("changed"), 0); err != nil {
				t.Fatal(err)
			}
			if _, err := src.ReadAt(gotSrc, 0); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotSrc, data) {
				t.Fatal("destination write changed source")
			}
		})
	}
}

func TestDedupeFilePairMismatchPreservesBytes(t *testing.T) {
	srcData := bytes.Repeat([]byte{0x31}, 4099)
	dstData := bytes.Repeat([]byte{0x32}, 4099)
	src, dst := dedupeFixtures(t, srcData, dstData)
	shared, err := dedupeFilePair(src, dst, int64(len(srcData)))
	if err != nil {
		if isDedupeUnsupported(err) {
			t.Skipf("filesystem does not support FIDEDUPERANGE: %v", err)
		}
		t.Fatal(err)
	}
	if shared != 0 {
		t.Fatalf("shared = %d, want 0", shared)
	}
	got := make([]byte, len(dstData))
	if _, err := dst.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, dstData) {
		t.Fatal("mismatch overwrote destination")
	}
}

func TestDedupeFilePairClosedSourceReturnsEBADF(t *testing.T) {
	src, dst := dedupeFixtures(t, []byte("source"), []byte("source"))
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := dedupeFilePair(src, dst, 6)
	if err == nil {
		t.Fatal("dedupeFilePair with a closed source returned nil")
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) || errno != syscall.EBADF {
		t.Fatalf("error = %T %v, want syscall.EBADF", err, err)
	}
}

func isDedupeUnsupported(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == syscall.EOPNOTSUPP || errno == syscall.ENOTTY || errno == syscall.ENOSYS)
}

func checkDedupeLength(t *testing.T, src *os.File, shared, size int64) {
	t.Helper()
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(src.Fd()), &fs); err != nil {
		t.Fatal(err)
	}
	if shared <= 0 || (shared != size && shared != size-size%int64(fs.Bsize)) {
		t.Fatalf("shared = %d, want %d or the complete blocks", shared, size)
	}
}

func TestDedupeFilePairAlignmentRetry(t *testing.T) {
	src, _ := dedupeFixtures(t, nil, nil)
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(src.Fd()), &fs); err != nil {
		t.Fatal(err)
	}
	block := int64(fs.Bsize)
	attempts := 0
	got, err := dedupeWithAlignment(src, 2*block+3, func(n int64) (int64, error) {
		attempts++
		if n%block != 0 {
			return 0, syscall.EINVAL
		}
		return n, nil
	})
	if err != nil || got != 2*block || attempts != 2 {
		t.Fatalf("retry = %d, %v after %d tries", got, err, attempts)
	}
	for _, n := range []int64{block - 1, block, block + 1} {
		attempts = 0
		failure := syscall.EINVAL
		if n > block {
			failure = syscall.EBADF
		}
		_, err := dedupeWithAlignment(src, n, func(int64) (int64, error) {
			attempts++
			return 0, failure
		})
		if err != failure || attempts != 1 {
			t.Fatalf("unexpected retry for %d bytes: %v after %d tries", n, err, attempts)
		}
	}
}
