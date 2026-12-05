package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"

	agentdaemon "github.com/Azure/unbounded/pkg/agent/daemon"
)

func TestLifecycleLock(t *testing.T) {
	t.Parallel()

	t.Run("excludes", func(t *testing.T) {
		t.Parallel()
		lock := newLifecycleLock()
		if !lock.tryLock() {
			t.Fatal("tryLock on a free lock failed")
		}
		if lock.tryLock() {
			t.Fatal("tryLock on a held lock succeeded")
		}
		if _, err := lock.lockWithin(t.Context(), 10*time.Millisecond); !errors.Is(err, errLifecycleBusy) {
			t.Fatalf("lockWithin on a held lock = %v, want errLifecycleBusy", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := lock.lockWithin(ctx, time.Minute); !errors.Is(err, context.Canceled) {
			t.Fatalf("lockWithin after cancellation = %v, want context.Canceled", err)
		}
		lock.unlock()
		if !lock.tryLock() {
			t.Fatal("tryLock after unlock failed")
		}
	})

	t.Run("a waiting pass gets the lock when lifecycle work ends", func(t *testing.T) {
		t.Parallel()
		lock := newLifecycleLock()
		if !lock.tryLock() {
			t.Fatal("tryLock on a free lock failed")
		}
		var unlock func()
		acquired := make(chan error, 1)
		go func() {
			var err error
			unlock, err = lock.lockWithin(t.Context(), time.Minute)
			acquired <- err
		}()

		select {
		case err := <-acquired:
			t.Fatalf("lockWithin returned while the lock was held: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		lock.unlock()
		if err := <-acquired; err != nil {
			t.Fatalf("lockWithin after unlock: %v", err)
		}
		if lock.tryLock() {
			t.Fatal("lifecycle work took the lock a registry-auth pass holds")
		}
		unlock()
		if !lock.tryLock() {
			t.Fatal("the registry-auth pass did not release the lock")
		}
	})

	t.Run("nil excludes nothing", func(t *testing.T) {
		t.Parallel()
		var lock lifecycleLock
		for range 2 {
			if !lock.tryLock() {
				t.Fatal("tryLock on a nil lock failed")
			}
		}
		lock.unlock()
		unlock, err := lock.lockWithin(t.Context(), 0)
		if err != nil {
			t.Fatalf("lockWithin on a nil lock: %v", err)
		}
		unlock()
	})
}

// lockProbe is lifecycle work that records whether it ran under lock.
type lockProbe struct {
	lock     lifecycleLock
	calls    int
	unlocked bool
}

func (p *lockProbe) SetupController(b *builder.TypedBuilder[agentdaemon.Request]) *builder.TypedBuilder[agentdaemon.Request] {
	return b
}

func (p *lockProbe) ReconcileRepave(context.Context, string) (ctrl.Result, error) {
	return p.run()
}

func (p *lockProbe) ReconcileMachineOperation(context.Context, string) (ctrl.Result, error) {
	return p.run()
}

func (p *lockProbe) run() (ctrl.Result, error) {
	p.calls++
	if p.lock.tryLock() {
		p.lock.unlock()
		p.unlocked = true
	}
	return ctrl.Result{}, nil
}

// Daemon work runs under the lifecycle lock, and requeues rather than blocking
// the daemon's queue while a registry-auth pass holds it.
func TestGatedReconcilersTakeTheLifecycleLock(t *testing.T) {
	t.Parallel()

	gate := newStartupGate()
	gate.open()
	lock := newLifecycleLock()
	probe := &lockProbe{lock: lock}
	repave := gatedRepaveReconciler{delegate: probe, gate: gate, lifecycle: lock}
	operations := gatedMachineOperationReconciler{delegate: probe, gate: gate, lifecycle: lock}
	reconciles := []func() (ctrl.Result, error){
		func() (ctrl.Result, error) { return repave.ReconcileRepave(t.Context(), "node-change") },
		func() (ctrl.Result, error) { return operations.ReconcileMachineOperation(t.Context(), "node-reboot") },
	}

	if !lock.tryLock() {
		t.Fatal("tryLock on a free lock failed")
	}
	for _, reconcile := range reconciles {
		result, err := reconcile()
		if err != nil || result.RequeueAfter != lifecycleLockRetry {
			t.Fatalf("reconcile during a registry-auth pass = %+v, %v; want a requeue after %s", result, err, lifecycleLockRetry)
		}
	}
	if probe.calls != 0 {
		t.Fatalf("lifecycle work ran %d times during a registry-auth pass", probe.calls)
	}
	lock.unlock()

	for _, reconcile := range reconciles {
		if _, err := reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if probe.calls != 2 || probe.unlocked {
		t.Fatalf("lifecycle work ran %d times, unlocked=%v; want 2 runs under the lock", probe.calls, probe.unlocked)
	}
	if !lock.tryLock() {
		t.Fatal("lifecycle work did not release the lock")
	}
}
