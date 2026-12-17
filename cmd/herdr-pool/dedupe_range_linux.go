//go:build linux

package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const fideduperange = 0xc0189436 // Linux UAPI: _IOWR(0x94, 54, struct file_dedupe_range).

type fileDedupeRange struct {
	SrcOffset uint64
	SrcLength uint64
	DestCount uint16
	Reserved1 uint16
	Reserved2 uint32
}

type fileDedupeRangeInfo struct {
	DestFd     int64
	DestOffset uint64
	BytesDedup uint64
	Status     int32
	Reserved   uint32
}

// dedupeFilePair asks the filesystem to share identical bytes from src with dst.
// shared is the number of bytes the kernel reports as sharing extents; zero means
// no bytes were deduplicated. It does not imply a permanent physical-space saving.
func dedupeFilePair(src, dst *os.File, size int64) (shared int64, err error) {
	if src == nil || dst == nil {
		return 0, fmt.Errorf("dedupe files: nil file")
	}
	if size < 0 {
		return 0, fmt.Errorf("dedupe files: negative size %d", size)
	}
	if size == 0 {
		return 0, nil
	}
	srcFD, dstFD := src.Fd(), dst.Fd()
	info := fileDedupeRangeInfo{DestFd: int64(dstFD)}
	req := struct {
		Range fileDedupeRange
		Info  fileDedupeRangeInfo
	}{
		Range: fileDedupeRange{SrcLength: uint64(size), DestCount: 1},
		Info:  info,
	}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, srcFD, uintptr(fideduperange), uintptr(unsafe.Pointer(&req)))
	runtime.KeepAlive(src)
	runtime.KeepAlive(dst)
	if errno != 0 {
		return 0, errno
	}
	if req.Info.Status == 1 { // FILE_DEDUPE_RANGE_DIFFERS
		return 0, nil
	}
	if req.Info.Status < 0 {
		return 0, syscall.Errno(-req.Info.Status)
	}
	if req.Info.Status != 0 {
		return 0, fmt.Errorf("dedupe files: invalid status %d", req.Info.Status)
	}
	if req.Info.BytesDedup > uint64(size) {
		return 0, fmt.Errorf("dedupe files: invalid shared byte count %d for size %d", req.Info.BytesDedup, size)
	}
	return int64(req.Info.BytesDedup), nil
}
