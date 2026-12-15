package wallet

import (
	"testing"
	"time"
)

func TestActionMonitorStopCancelsBeforeWaiting(t *testing.T) {
	// The startup L1 wake can inspect persisted work before Stop runs.
	manager := &Manager{db: newMemoryKVDB()}
	manager.startActionMonitor()
	manager.actionMonitorLock.Lock()
	ctx, cancel := manager.actionMonitorContext, manager.actionMonitorCancel
	manager.actionMonitorLock.Unlock()
	if ctx == nil || cancel == nil {
		t.Fatal("action monitor did not install a cancellation context")
	}
	t.Cleanup(cancel)

	// A worker that only exits on cancellation checks the stop order
	// independently of which built-in worker is scheduled first.
	manager.actionMonitorWG.Add(1)
	go func() {
		defer manager.actionMonitorWG.Done()
		<-ctx.Done()
	}()

	done := make(chan struct{})
	go func() {
		manager.stopActionMonitor()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("action monitor stop did not cancel and finish promptly")
	}
}
