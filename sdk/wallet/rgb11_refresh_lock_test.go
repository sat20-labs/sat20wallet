package wallet

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type rgb11RefreshLockWait struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *rgb11RefreshLockWait) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestRGB11RefreshLockContext(t *testing.T) {
	fixture := newRGB11PendingReceiveFixture(t)
	manager := fixture.manager
	// An idle published scope no longer takes the commit lock. Observe the
	// normal confirmation of the original signed, unconfirmed receive.
	fixture.setConfirmations(6)
	beforeConsistency := manager.rgbManager.consistencyStatus
	beforeLocks := manager.utxoLockerL1.GetLockedUtxoList()
	lock := &manager.rgbManager.scopeStates.chainRefresh
	lock.Lock()
	locked := true
	defer func() {
		if locked {
			lock.Unlock()
		}
	}()
	deadline, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx := &rgb11RefreshLockWait{Context: deadline, waiting: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := manager.RefreshRGB11State(ctx)
		done <- err
	}()

	select {
	case err := <-done:
		select {
		case <-ctx.waiting:
		default:
			t.Fatalf("refresh never reached the context-aware wait: %v", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("refresh lock error=%v", err)
		}
	case <-time.After(2 * time.Second):
		lock.Unlock()
		locked = false
		<-done
		t.Fatal("refresh ignored context while waiting for the chain lock")
	}
	if manager.rgbManager.consistencyStatus != beforeConsistency {
		t.Fatalf("consistency changed while waiting: %s", manager.rgbManager.consistencyStatus)
	}
	if len(manager.utxoLockerL1.GetLockedUtxoList()) != len(beforeLocks) {
		t.Fatal("locks changed while waiting for refresh ownership")
	}
	state, err := manager.rgbManager.projectionStore.LoadTransferState(fixture.state.TransferID)
	if err != nil || state == nil || state.Status != "pending" {
		t.Fatalf("a canceled commit advanced the original receive: %v, %v", state, err)
	}
	lock.Unlock()
	locked = false
	if _, err := manager.RefreshRGB11State(context.Background()); err != nil {
		t.Fatalf("retrying the same confirmation after releasing the gate: %v", err)
	}
	state, err = manager.rgbManager.projectionStore.LoadTransferState(fixture.state.TransferID)
	if err != nil || state == nil || state.Status != "settled" {
		t.Fatalf("the original receive did not settle after releasing the gate: %v, %v", state, err)
	}
}
