package apipool

import (
	"context"
	"os"
	"syscall"
	"time"
)

// LockQuotaFile takes an exclusive lock for the caller's short local quota
// update. The caller must close the file on all paths. A suspended writer
// must not strand a canceled request or indefinitely delay an observation.
func LockQuotaFile(ctx context.Context, lock *os.File) error {
	fd := int(lock.Fd())
	try := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	}
	err := try()
	if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
		return err
	}
	// No polling or timer in the normal uncontended case.
	retry := time.NewTicker(5 * time.Millisecond)
	defer retry.Stop()
	limit := time.NewTimer(2 * time.Second)
	defer limit.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-limit.C:
			return context.DeadlineExceeded
		case <-retry.C:
			err = try()
			if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
				return err
			}
		}
	}
}
