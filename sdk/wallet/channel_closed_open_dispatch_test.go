package wallet

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
)

var errClosedOpenWrite = errors.New("ordinary test: owner write unavailable")
var errClosedOpenReply = errors.New("ordinary test: Open reply unavailable")

type closedOpenFaultDB struct {
	*memoryKVDB
	failWrite, failBatch atomic.Bool
}

func (d *closedOpenFaultDB) Write(key, value []byte) error {
	if d.failWrite.Load() {
		return errClosedOpenWrite
	}
	return d.memoryKVDB.Write(key, value)
}
func (d *closedOpenFaultDB) NewAtomicWriteBatch() indexer.WriteBatch {
	// This existing memory backend stages Put and atomically publishes Flush.
	return &closedOpenFaultBatch{WriteBatch: d.memoryKVDB.NewWriteBatch(), db: d}
}

type closedOpenFaultBatch struct {
	indexer.WriteBatch
	db *closedOpenFaultDB
}

func (b *closedOpenFaultBatch) Flush() error {
	if b.db.failBatch.Load() {
		return errClosedOpenWrite
	}
	return b.WriteBatch.Flush()
}

type closedOpenDispatchClient struct {
	NodeRPCClient
	calls atomic.Int32
	send  func(*FundingReservation, int) error
}

func (p *closedOpenDispatchClient) SendOpenChannelReq(f *FundingReservation) error {
	return p.send(f, int(p.calls.Add(1)))
}
func closedOpenDispatchFixture(t *testing.T) (*Manager, *Channel, *closedOpenDispatchClient, *closedOpenFaultDB) {
	t.Helper()
	peer := &channelHeartbeatTestClient{}
	manager, old := newSignedChannelSyncState(t, peer)
	manager.DisableChannel(old)
	old.Status = CS_CLOSED_FORCELY
	if err := manager.SaveChannelToDB(old); err != nil {
		t.Fatal(err)
	}
	database := &closedOpenFaultDB{memoryKVDB: manager.db.(*memoryKVDB)}
	manager.db = database
	manager.refreshTimeL1, manager.feeRateL1 = time.Now().Unix(), 1
	manager.bInited, manager.actionMonitorRunning = true, true
	l1 := &singleUTXOExecutionRPC{outputs: map[string]*TxOutput{old.ChanPoint.OutPointStr: old.ChanPoint}}
	manager.l1IndexerClient.SetMaster(l1)
	manager.l2IndexerClient = &IndexerRPCClientMgr{active: &singleUTXOLegacyLedgerFailure{IndexerRPCClient: l1}}
	client := &closedOpenDispatchClient{NodeRPCClient: &singleUTXOLegacyReopenClient{}}
	manager.serverNode.SetRPCClient(client)
	return manager, old, client, database
}
func callClosedOpenDispatch(manager *Manager, old *Channel) error {
	_, err := manager.FunderInitReOpenProcess(old.ChanPoint.Value(), old.ChanPoint, "reopen", false, true, nil, "")
	return err
}
func TestClosedOpenFailureDiscardsRequest(t *testing.T) {
	manager, old, client, database := closedOpenDispatchFixture(t)
	database.failBatch.Store(true)
	client.send = func(r *FundingReservation, call int) error {
		if len(r.ReqSig) == 0 || len(manager.GetFundingReservations()) != 0 {
			t.Fatal("Open must be signed without a pending reservation")
		}
		return errClosedOpenReply
	}
	for i := 0; i < 2; i++ {
		if err := callClosedOpenDispatch(manager, old); !errors.Is(err, errClosedOpenReply) {
			t.Fatal(err)
		}
		if len(manager.GetFundingReservations()) != 0 || len(manager.GetLocalActionReservations()) != 0 {
			t.Fatal("failed Open left a pending operation")
		}
	}
	if client.calls.Load() != 2 {
		t.Fatal("retry did not dispatch a fresh Open")
	}
}

func TestClosedOpenConcurrentCallsStaySerialized(t *testing.T) {
	manager, old, client, database := closedOpenDispatchFixture(t)
	started := make(chan int, 2)
	release := make(chan struct{}, 2)
	client.send = func(_ *FundingReservation, call int) error {
		started <- call
		<-release
		if call == 1 {
			database.failWrite.Store(true)
		}
		return errClosedOpenReply
	}
	done := make(chan error, 1)
	go func() { done <- callClosedOpenDispatch(manager, old) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first Open did not start")
	}
	if err := callClosedOpenDispatch(manager, old); err == nil || client.calls.Load() != 1 {
		t.Fatal("concurrent call dispatched a second Open")
	}
	release <- struct{}{}
	if err := <-done; !errors.Is(err, errClosedOpenReply) {
		t.Fatalf("missing transport error: %v", err)
	}
	database.failWrite.Store(false)
	go func() { done <- callClosedOpenDispatch(manager, old) }()
	select {
	case call := <-started:
		if call != 2 {
			t.Fatal("wrong attempt")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("failed Open left retry blocked")
	}
	if err := callClosedOpenDispatch(manager, old); err == nil || client.calls.Load() != 2 {
		t.Fatal("live retry was released by another call")
	}
	release <- struct{}{}
	if err := <-done; !errors.Is(err, errClosedOpenReply) {
		t.Fatal(err)
	}
}
