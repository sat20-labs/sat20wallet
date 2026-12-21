package wallet

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

type rgbRefreshOverlap struct {
	rgb11wallet.BitcoinEvidenceProvider
	tick func() error
}

func (e rgbRefreshOverlap) GetTip() (*rgb11wallet.BitcoinTip, error) {
	if err := e.tick(); err != nil {
		return nil, err
	}
	return e.BitcoinEvidenceProvider.GetTip()
}

func TestRGB11PendingRefreshOverlap(t *testing.T) {
	ctx := context.Background()
	f := newRGB11PendingReceiveFixture(t)
	worker, err := f.manager.rgbManager.fixedRGB11NetworkScope()
	require.NoError(t, err)
	require.NoError(t, worker.refreshRGB11OnHealthyTip(ctx))
	revision := func() uint64 {
		worker.scopeStates.mu.RLock()
		defer worker.scopeStates.mu.RUnlock()
		return worker.scopeStates.revisions[worker.rgb11ScopeKey()]
	}
	before := revision()
	// The resolver samples the tip before and after reading evidence.
	// Complete an unchanged background observation at the final tip check.
	reads, ticks := 0, 0
	f.manager.rgbManager.evidence = rgbRefreshOverlap{f.flow, func() error {
		reads++
		if reads%3 != 0 {
			return nil
		}
		ticks++
		return worker.refreshRGB11OnHealthyTip(ctx)
	}}
	balance := func() (string, string) {
		available, locked, err := f.manager.GetAssetAmountForJS(f.manager.wallet.GetAddress(), f.state.Asset.Name.String())
		require.NoError(t, err)
		return available.String(), locked.String()
	}
	want := f.state.Asset.Amount.String()
	_, err = f.manager.RefreshRGB11State(ctx)
	t.Logf("background observations=%d, revision %d -> %d", ticks, before, revision())
	require.Positive(t, ticks)
	require.NoError(t, err)
	require.Equal(t, before, revision())
	state, err := worker.projectionStore.LoadTransferState(f.state.TransferID)
	require.NoError(t, err)
	require.Equal(t, "pending", state.Status)
	available, locked := balance()
	require.Equal(t, "0", available)
	require.Equal(t, want, locked)

	f.setConfirmations(6)
	require.NoError(t, worker.refreshRGB11OnHealthyTip(ctx))
	state, err = worker.projectionStore.LoadTransferState(f.state.TransferID)
	require.NoError(t, err)
	require.Equal(t, "settled", state.Status)
	require.Greater(t, revision(), before)
	available, locked = balance()
	require.Equal(t, want, available)
	require.Equal(t, "0", locked)
}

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
