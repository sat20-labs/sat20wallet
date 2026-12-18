package wallet

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

var errClosedFundingReturnWrite = errors.New("ordinary test: returned FundingCreated persistence unavailable")
var errClosedFundingReturnRPC = errors.New("ordinary test: FundingCreated returned error")

// Keep the real backend's atomic transaction, including when a failed batch is
// closed without Flush. The fault is armed by an already-returning RPC only.
type closedFundingReturnDB struct {
	indexer.KVDB
	failWrite, failBatch atomic.Bool
	beforeFlush          func()
}

func (d *closedFundingReturnDB) Write(key, value []byte) error {
	if d.failWrite.Load() {
		return errClosedFundingReturnWrite
	}
	return d.KVDB.Write(key, value)
}
func (d *closedFundingReturnDB) NewAtomicWriteBatch() indexer.WriteBatch {
	return &closedFundingReturnBatch{WriteBatch: d.KVDB.(indexer.AtomicWriteBatchDB).NewAtomicWriteBatch(), db: d}
}

type closedFundingReturnBatch struct {
	indexer.WriteBatch
	db *closedFundingReturnDB
}

func (b *closedFundingReturnBatch) Flush() error {
	if b.db.beforeFlush != nil {
		b.db.beforeFlush()
	}
	if b.db.failBatch.Load() {
		return errClosedFundingReturnWrite
	}
	return b.WriteBatch.Flush()
}

type closedFundingReturnIndexer struct{ IndexerRPCClient }

func (*closedFundingReturnIndexer) GetBestHeight() int64 { return 1000 }

// These fixtures use an ordinary, unstaked channel.
func (*closedFundingReturnIndexer) IsMinerNode([]byte) (bool, error) { return false, nil }

type closedFundingReturnClient struct {
	NodeRPCClient
	manager                                 *Manager
	old                                     *Channel
	openCalls, createdCalls, broadcastCalls atomic.Int32
	created                                 func(*FundingReservation, int) error
}

func (c *closedFundingReturnClient) SendOpenChannelReq(f *FundingReservation) error {
	c.openCalls.Add(1)
	server := NewInternalWalletWithMnemonic("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "", GetChainParam())
	fee := &ChannelFeeConfig{CommitmentFee: 1000, CommitmentFeeRate: 1}
	f.Id = 7002
	candidate := *f.Channel
	candidate.RemoteChanCfg.PaymentKey = server.GetPaymentPubKey()
	candidate.RemoteChanCfg.RevocationBasePoint = server.GetRevocationBaseKey()
	bind, err := c.manager.AnchorOutputsActive()
	if err != nil {
		return err
	}
	anchor := CreateOpeningAnchorTx(&candidate, f.FundingUtxos[0], candidate.Capacity, 0, nil, c.manager.GetDAOPkScript(&candidate), bind)
	if anchor == nil {
		return errors.New("fixture unsigned anchor")
	}
	invoice, err := c.manager.AnchorInvoice(anchor)
	if err != nil {
		return err
	}
	invoiceSig, err := server.SignMessage(invoice)
	if err != nil {
		return err
	}
	f.Accept = &wwire.AcceptChannel{Id: f.Id, CommitHeight: c.old.CommitHeight + 1, CsvDelay: 10, OpenFee: fee.ToOpenChannelFee(),
		FundingKey: server.GetPaymentPubKey().SerializeCompressed(), RevocationBasePoint: server.GetRevocationBaseKey().SerializeCompressed(),
		CommitmentPoint: server.GetCommitSecret(f.Req.NodeId, uint32(c.old.CommitHeight+1)).PubKey().SerializeCompressed(), InvoiceSig: invoiceSig}
	return nil
}
func (c *closedFundingReturnClient) SendFundingCreatedReq(f *FundingReservation) error {
	return c.created(f, int(c.createdCalls.Add(1)))
}
func (c *closedFundingReturnClient) SendFundingBroadcastedReq(*FundingReservation) error {
	c.broadcastCalls.Add(1)
	return nil
}
func closedFundingReturnSigned(c *closedFundingReturnClient, f *FundingReservation) error {
	server := NewInternalWalletWithMnemonic("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "", GetChainParam())
	point := f.LocalWallet().GetCommitSecret(f.Channel.PeerNodeId, uint32(f.Channel.CommitHeight))
	bootstrap := c.manager.GetBootstrapNodePaymentPubKey()
	keys := DeriveCommitmentKeys(point.PubKey(), 0, bootstrap, nil, f.Channel)
	tx, _, _, err := c.manager.CreateCommitTx(0, f.Channel, keys, bootstrap, f.Req.FeeRate)
	if err != nil {
		return err
	}
	sigs, err := PartialSignTxWithWallet(server, tx, f.Channel.GetCommitmentPrefetchor(), f.Channel.RedeemScript, false, f.LocalWallet().GetPaymentPubKey().SerializeCompressed())
	if err != nil {
		return err
	}
	deanchor, fetcher, err := CreateClosingDeAnchorTx(f.Channel, tx.TxID(), c.manager.GetDAOPkScript(f.Channel))
	if err != nil {
		return err
	}
	deSigs, err := PartialSignTxWithWallet_SatsNet(server, deanchor, fetcher, f.Channel.RedeemScript, f.LocalWallet().GetPaymentPubKey().SerializeCompressed())
	if err != nil {
		return err
	}
	f.FundingSigned = &wwire.FundingSigned{Id: f.Id, CommitSig: sigs, DeAnchorSig: deSigs}
	return nil
}
func newClosedFundingReturnFixture(t *testing.T) (*Manager, *Channel, *closedFundingReturnClient, *closedFundingReturnDB, string) {
	t.Helper()
	manager, old, _, _ := closedOpenDispatchFixture(t)
	directory := t.TempDir()
	backend := NewKVDB(directory)
	if backend == nil {
		t.Fatal("real funding-return database")
	}
	database := &closedFundingReturnDB{KVDB: backend}
	t.Cleanup(func() { _ = database.Close() })
	manager.db = database
	if err := manager.SaveChannelToDB(old); err != nil {
		t.Fatal(err)
	}
	manager.bootstrapNode = []*Node{manager.serverNode}
	manager.l2IndexerClient = &IndexerRPCClientMgr{active: &closedFundingReturnIndexer{}}
	client := &closedFundingReturnClient{NodeRPCClient: manager.serverNode.client, manager: manager, old: old}
	manager.serverNode.SetRPCClient(client)
	prepareLocalAccountGroup(t, manager)
	return manager, old, client, database, directory
}
func callClosedFundingReturn(m *Manager, old *Channel) error {
	_, err := m.FunderInitReOpenProcess(old.ChanPoint.Value(), old.ChanPoint, "reopen", false, false, nil, "")
	return err
}
func TestClosedFundingWriteFailureAfterHandoff(t *testing.T) {
	m, old, client, database, _ := newClosedFundingReturnFixture(t)
	client.created = func(f *FundingReservation, call int) error {
		database.failBatch.Store(call == 1)
		return closedFundingReturnSigned(client, f)
	}
	if err := callClosedFundingReturn(m, old); !errors.Is(err, errClosedFundingReturnWrite) {
		t.Fatal(err)
	}
	if len(m.GetFundingReservations()) != 1 || client.broadcastCalls.Load() != 1 {
		t.Fatal("local write failure lost the funding already accepted by Core")
	}
	if _, err := LoadReservation(database, nil, RESV_TYPE_OPEN, 7002); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("unexpected stored negotiation: %v", err)
	}
	database.failBatch.Store(false)
	if err := callClosedFundingReturn(m, old); err == nil {
		t.Fatal("a second Open started after Core accepted the first one")
	}
	if client.openCalls.Load() != 1 || client.createdCalls.Load() != 1 || client.broadcastCalls.Load() != 1 {
		t.Fatal("a local write error repeated the handoff")
	}
}

func TestClosedFundingCreatedErrorDiscardsAttempt(t *testing.T) {
	m, old, client, _, _ := newClosedFundingReturnFixture(t)
	client.created = func(*FundingReservation, int) error { return errClosedFundingReturnRPC }
	for i := 0; i < 2; i++ {
		if err := callClosedFundingReturn(m, old); !errors.Is(err, errClosedFundingReturnRPC) {
			t.Fatal(err)
		}
	}
	if client.createdCalls.Load() != 2 || client.openCalls.Load() != 2 || len(m.GetFundingReservations()) != 0 {
		t.Fatal("failed funding left a negotiation to replay")
	}
}

func TestClosedFundingCreatedLiveConcurrentCallStaysPending(t *testing.T) {
	m, old, client, database, _ := newClosedFundingReturnFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	client.created = func(f *FundingReservation, _ int) error {
		close(started)
		<-release
		database.failWrite.Store(true)
		return errClosedFundingReturnRPC
	}
	done := make(chan error, 1)
	go func() { done <- callClosedFundingReturn(m, old) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("FundingCreated did not start")
	}
	if err := callClosedFundingReturn(m, old); err == nil || client.createdCalls.Load() != 1 {
		t.Fatal("concurrent call released live FundingCreated dispatcher")
	}
	close(release)
	if err := <-done; !errors.Is(err, errClosedFundingReturnRPC) {
		t.Fatal(err)
	}
}

func TestClosedFundingCreatedRestartStartsFresh(t *testing.T) {
	m, old, client, database, directory := newClosedFundingReturnFixture(t)
	client.created = func(f *FundingReservation, call int) error {
		if call == 1 {
			return errClosedFundingReturnRPC
		}
		return closedFundingReturnSigned(client, f)
	}
	if err := callClosedFundingReturn(m, old); !errors.Is(err, errClosedFundingReturnRPC) {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database.KVDB = NewKVDB(directory)
	if database.KVDB == nil {
		t.Fatal("reopen real database")
	}
	m.ResetResvMaps()
	reservations, err := LoadAllResvFromDB(database, m)
	if err != nil || len(reservations) != 0 {
		t.Fatalf("negotiation survived restart: %v %v", reservations, err)
	}
	if err := callClosedFundingReturn(m, old); err != nil {
		t.Fatal(err)
	}
	if client.openCalls.Load() != 2 || client.createdCalls.Load() != 2 || client.broadcastCalls.Load() != 1 {
		t.Fatal("restart did not negotiate a fresh Open")
	}
}
