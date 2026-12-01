package daemon

import (
	"context"
	"errors"
	"time"
)

// lifecycleLockRetry is how soon daemon work retries while a registry-auth pass
// holds the lifecycle lock.
const lifecycleLockRetry = 2 * time.Second

// errLifecycleBusy reports that node-lifecycle work held the lifecycle lock for
// longer than a registry-auth pass waits for it.
var errLifecycleBusy = errors.New("node lifecycle work is in progress")

// lifecycleLock lets one piece of work change the node stack at a time. The
// daemon controller already runs its repaves and MachineOperations one at a
// time; the lock also keeps registry-auth passes, which run in their own
// controller and change the same kubelet, from overlapping them. A nil lock
// excludes nothing.
type lifecycleLock chan struct{}

func newLifecycleLock() lifecycleLock {
	return make(lifecycleLock, 1)
}

// tryLock takes the lock if it is free. Daemon reconciles use it and requeue
// when it is held, so they never block the daemon's queue.
func (l lifecycleLock) tryLock() bool {
	if l == nil {
		return true
	}

	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l lifecycleLock) unlock() {
	if l != nil {
		<-l
	}
}

// lockWithin waits up to wait for the lock and returns the function that
// releases it.
func (l lifecycleLock) lockWithin(ctx context.Context, wait time.Duration) (func(), error) {
	if l == nil {
		return func() {}, nil
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case l <- struct{}{}:
		return l.unlock, nil
	case <-timer.C:
		return nil, errLifecycleBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
