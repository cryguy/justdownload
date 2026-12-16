package hfcache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// lockPoll is filelock's default poll_interval.
	lockPoll = 50 * time.Millisecond
	// lockLogEvery is hf's FILELOCK_LOG_EVERY_SECONDS: how often a waiter
	// says it is still waiting.
	lockLogEvery = 10 * time.Second
	// maxRetries bounds a run of errRetry answers, which a file being
	// deleted gives for a moment and a file we may not open gives forever.
	maxRetries = 20
)

var (
	// errBusy: another holder has the lock.
	errBusy = errors.New("hfcache: lock busy")
	// errRetry wraps an open error that is usually transient.
	errRetry = errors.New("hfcache: lock file not openable yet")
)

// Lock takes an exclusive lock on the file at path, creating it and its
// folder, the same lock hf's WeakFileLock takes through Python's filelock:
// flock(LOCK_EX) on Unix, LockFileEx on byte 0 on Windows. hf and
// justdownload holding the same path exclude each other.
//
// It blocks until the lock is acquired or ctx ends. While it waits, onWait
// (if not nil) is called about every 10 s with the time waited so far, where
// hf logs "Still waiting to acquire lock". unlock releases the lock; on
// Windows it then deletes the file unless another process has it open, as
// filelock does there.
func Lock(ctx context.Context, path string, onWait func(waited time.Duration)) (unlock func() error, err error) {
	return lockWith(ctx, path, onWait, realClock{})
}

type clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

func lockWith(ctx context.Context, path string, onWait func(time.Duration), clk clock) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	start := clk.Now()
	nextLog := lockLogEvery
	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		unlock, err := tryLock(path)
		switch {
		case err == nil:
			return once(unlock), nil
		case errors.Is(err, errBusy):
			retries = 0
		case errors.Is(err, errRetry):
			retries++
			if retries > maxRetries {
				return nil, err
			}
		default:
			return nil, err
		}
		if waited := clk.Now().Sub(start); onWait != nil && waited >= nextLog {
			onWait(waited)
			nextLog = waited + lockLogEvery
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-clk.After(lockPoll):
		}
	}
}

func once(f func() error) func() error {
	var o sync.Once
	var err error
	return func() error {
		o.Do(func() { err = f() })
		return err
	}
}
