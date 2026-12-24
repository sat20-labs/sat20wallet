package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/sat20wallet/sdk/account"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/btcec"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

type rgb11L1MonitorIndexer struct {
	IndexerRPCClient
	height       int
	hashes       map[int]string
	blockStarted chan struct{}
	blockRelease chan struct{}
	startOnce    sync.Once
	onHash       func(int)
}

func (p *rgb11Manager) handleL1MonitorTick(ctx context.Context, point RGB11L1ChainPoint,
	hashAt func(int64) (string, error), fork *RGB11L1ReorgEvent, tip ...*bitcoinMonitorTip) error {
	_, err := p.applyL1MonitorTick(ctx, point, hashAt, fork, tip...)
	return err
}

func (p *rgb11L1MonitorIndexer) GetSyncHeight() int {
	return p.height
}

func (p *rgb11L1MonitorIndexer) GetBlockHash(height int) (string, error) {
	if p.onHash != nil {
		p.onHash(height)
	}
	if p.blockStarted != nil {
		p.startOnce.Do(func() { close(p.blockStarted) })
	}
	if p.blockRelease != nil {
		<-p.blockRelease
	}
	return p.hashes[height], nil
}

type rgb11L1MonitorEvidence struct {
	rgb11wallet.BitcoinEvidenceProvider
	statusCalls int
	rawCalls    int
	statusByID  map[string]int
	rawByID     map[string]int
	pairs       map[string]int
	statusError error
	tipCalls    int
	tipError    error
}

func (p *rgb11L1MonitorEvidence) GetRawTx(txid string) ([]byte, error) {
	p.rawCalls++
	if p.rawByID == nil {
		p.rawByID = make(map[string]int)
	}
	p.rawByID[txid]++
	return p.BitcoinEvidenceProvider.GetRawTx(txid)
}

func (p *rgb11L1MonitorEvidence) readRGB11TxPair(id string) (*rgb11wallet.BitcoinTxStatus, []byte) {
	if p.pairs == nil {
		p.pairs = make(map[string]int)
	}
	p.pairs[id]++
	if p.statusError != nil {
		return nil, nil
	}
	status, err := p.BitcoinEvidenceProvider.GetTxStatus(id)
	if err != nil {
		return nil, nil
	}
	raw, err := p.BitcoinEvidenceProvider.GetRawTx(id)
	if err != nil {
		return nil, nil
	}
	return status, raw
}

func (p *rgb11L1MonitorEvidence) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	p.statusCalls++
	if p.statusByID == nil {
		p.statusByID = make(map[string]int)
	}
	p.statusByID[txid]++
	if p.statusError != nil {
		return nil, p.statusError
	}
	return p.BitcoinEvidenceProvider.GetTxStatus(txid)
}

func (p *rgb11L1MonitorEvidence) GetTip() (*rgb11wallet.BitcoinTip, error) {
	p.tipCalls++
	if p.tipError != nil {
		return nil, p.tipError
	}
	return p.BitcoinEvidenceProvider.GetTip()
}

type rgb11MonitorReceiveFixture struct {
	manager *Manager
	flow    *rgb11AddressEvidence
	probe   *rgb11L1MonitorEvidence
	state   *rgb11wallet.TransferState
	carrier string
}

func newRGB11MonitorReceiveFixture(t *testing.T, blind ...bool) rgb11MonitorReceiveFixture {
	t.Helper()
	return buildRGB11MonitorReceiveFixture(t, len(blind) != 0 && blind[0], false)
}

func newRGB11PendingReceiveFixture(t *testing.T) rgb11MonitorReceiveFixture {
	t.Helper()
	return buildRGB11MonitorReceiveFixture(t, false, true)
}

func buildRGB11MonitorReceiveFixture(t *testing.T, blind, mempool bool) rgb11MonitorReceiveFixture {
	t.Helper()
	ctx := context.Background()
	sender, receiver, issued, flow, rpc := newRGB11GenericSendFixture(t)
	sender.rgbManager.scopeStates.stopReconciliations()
	receiver.rgbManager.scopeStates.stopReconciliations()
	request := RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: issued.ContractID, AmountRaw: "20000",
		WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	}
	if blind {
		request.Mode, request.WitnessVout = "blind", 0
		script, err := AddrToPkScript(receiver.wallet.GetAddress(), GetChainParam())
		if err != nil {
			t.Fatal(err)
		}
		point := seedRGB11FlowEvidenceUTXO(t, flow.rgb11FlowEvidence, script, 100000, 93)
		output := indexer.NewTxOutput(100000)
		output.OutPointStr, output.OutValue.PkScript = point, script
		rpc.outputs[point] = output
		rpc.plain = append(rpc.plain, &indexerwire.TxOutputInfo{OutPoint: point, Value: 100000, PkScript: script})
	}
	invoice, err := receiver.CreateRGB11Invoice(request)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	script, err := AddrToPkScript(receiver.wallet.GetAddress(), GetChainParam())
	if err != nil {
		t.Fatal(err)
	}
	witnessID, err := sender.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
	if err != nil || witnessID != prepared.TxID {
		t.Fatalf("fixture could not sign and broadcast its exact RGB send: %s %v", witnessID, err)
	}
	flow.mu.Lock()
	raw := bytes.Clone(flow.broadcasted)
	count := flow.broadcastCount
	flow.mu.Unlock()
	var signed wire.MsgTx
	if err := signed.Deserialize(bytes.NewReader(raw)); err != nil || !signed.HasWitness() || signed.TxID() != prepared.TxID || count != 1 {
		t.Fatalf("fixture confirmation needs the one actual signed RGB witness: %v", err)
	}
	if mempool {
		// On the first accept, the exact signed witness is visible but not mined.
		if err := acceptRGB11FlowTx(flow, rpc, raw, prepared.TxID); err != nil {
			t.Fatal(err)
		}
	} else if err := recordAcceptedRawSpend(flow, rpc, pending, raw, prepared.TxID, script); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.AcceptRGB11Consignment(ctx, invoice.RequestID, []byte(prepared.RecipientConsignment)); err != nil {
		t.Fatal(err)
	}
	wantStatus := "pending"
	if mempool {
		// The caller owns subsequent foreground observations of this receipt.
		receiver.stopAccountBackgroundTasks()
	} else {
		wantStatus = "settled"
		if _, err := receiver.RefreshRGB11State(ctx); err != nil {
			t.Fatal(err)
		}
	}
	local, err := receiver.GetRGB11State()
	if err != nil || local == nil || len(local.Proofs) != 1 || len(local.Transfers) != 1 ||
		local.Transfers[0].Status != wantStatus || local.Transfers[0].WitnessTxID != prepared.TxID {
		t.Fatalf("fixture has no %s real receive with receipt and carrier: state=%+v err=%v", wantStatus, local, err)
	}
	if mempool {
		view, err := receiver.rgbManager.publishedView()
		if err != nil || view == nil || !view.pendingChain || local.Proofs[0].Confirmations != 0 {
			t.Fatalf("fixture did not publish an unconfirmed receive for reconciliation: %v", err)
		}
	}
	probe := &rgb11L1MonitorEvidence{BitcoinEvidenceProvider: flow}
	receiver.rgbManager.evidence = probe
	return rgb11MonitorReceiveFixture{manager: receiver, flow: flow, probe: probe, state: local.Transfers[0],
		carrier: local.Proofs[0].OutPoint}
}

func (f rgb11MonitorReceiveFixture) setConfirmations(depth int64) {
	f.flow.setStatus(f.state.WitnessTxID, rgb11wallet.BitcoinTxStatus{TxID: f.state.WitnessTxID,
		Confirmed: depth > 0, InMempool: depth == 0, Confirmations: depth})
	f.flow.mu.Lock()
	f.flow.utxos[f.carrier].Confirmations = depth
	f.flow.mu.Unlock()
}

func rgb11MonitorHashes(prefix string, end int) map[int]string {
	result := make(map[int]string, end+1)
	for height := 0; height <= end; height++ {
		result[height] = prefix + string(rune('a'+height))
	}
	return result
}

// Controlled block consumers provide the known fork point themselves.
func observedRGBChange(t *testing.T, old *rgb11L1MonitorCheckpoint, tip RGB11L1ChainPoint,
	hashAt func(int64) (string, error)) *RGB11L1ReorgEvent {
	t.Helper()
	if _, err := compareRGB11ColdBranch(old, tip, hashAt); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("expected changed L1 observation: %v", err)
	}
	return &RGB11L1ReorgEvent{OldTip: old.Tip, NewTip: tip}
}

func TestRGB11L1MonitorReconcilesOnHealthyTicksAndReorg(t *testing.T) {
	f := newRGB11MonitorReceiveFixture(t)
	manager, evidence, state := f.manager, f.probe, f.state
	chain := &rgb11L1MonitorIndexer{height: 10, hashes: rgb11MonitorHashes("main-", 11)}
	l1 := NewIndexerRPCClientMgr()
	l1.Set(chain)
	manager.l1IndexerClient = l1

	var reads []int
	chain.onHash = func(height int) { reads = append(reads, height) }
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reads, []int{10, 10}) {
		t.Fatalf("first observation fetched historical blocks: %v", reads)
	}
	if evidence.statusCalls != 0 {
		t.Fatal("settled transfers were needlessly checked on a healthy tick")
	}
	reads = nil
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reads, []int{10}) {
		t.Fatalf("unchanged tip reread its checkpoint: %v", reads)
	}
	reads = nil
	chain.height = 11
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reads, []int{11, 10, 11}) {
		t.Fatalf("extension reread historical blocks: %v", reads)
	}
	if evidence.statusCalls != 0 {
		t.Fatal("normal block extension checked settled transfers again")
	}
	stored, err := manager.rgbManager.projectionStore.LoadTransferState(state.TransferID)
	if err != nil || stored.Status != "settled" {
		t.Fatalf("normal block extension changed a settled transfer: state=%+v err=%v", stored, err)
	}

	chain.hashes[11] = "fork-11"
	f.setConfirmations(0)
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, err = manager.rgbManager.projectionStore.LoadTransferState(state.TransferID)
	if err != nil || stored.Status != "pending" {
		t.Fatalf("reorg was not reconciled: state=%+v err=%v", stored, err)
	}
	checkpoint, err := manager.rgbManager.loadRGB11L1MonitorCheckpoint()
	if err != nil || checkpoint.Tip.Hash != "fork-11" {
		t.Fatalf("reorg checkpoint=%+v err=%v", checkpoint, err)
	}
	resvs, err := manager.rgbManager.loadRGB11Reservations()
	matches := 0
	for _, reservation := range resvs {
		if reservation != nil && reservation.State != nil && reservation.State.TransferID == state.TransferID {
			if reservation.Status != RS_RGB11_BROADCAST || reservation.State.Status != "pending" {
				t.Fatalf("reorg did not advance the exact linked common reservation: %+v", reservation)
			}
			matches++
		}
	}
	if err != nil || matches != 1 {
		t.Fatalf("reorg did not advance exactly one common reservation for this receive: %+v err=%v", resvs, err)
	}

	pendingCalls := evidence.statusCalls
	f.setConfirmations(2)
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, err = manager.rgbManager.projectionStore.LoadTransferState(state.TransferID)
	if err != nil || stored.Status != "settled" || evidence.statusCalls <= pendingCalls {
		t.Fatalf("pending transfer did not settle on same tip: state=%+v err=%v", stored, err)
	}

}

func TestBlindRGBForkKeepsCarrier(t *testing.T) {
	f := newRGB11MonitorReceiveFixture(t, true)
	ctx := context.Background()
	m := f.manager.rgbManager
	if allocationOutpointTxID(f.carrier) == f.state.WitnessTxID {
		t.Fatal("fixture does not have a separate assignment witness")
	}
	hashes := rgb11MonitorHashes("blind-", 11)
	hashAt := func(height int64) (string, error) { return hashes[int(height)], nil }
	old := RGB11L1ChainPoint{Height: 10, Hash: hashes[10]}
	if err := m.handleL1MonitorTick(ctx, old, hashAt, nil); err != nil {
		t.Fatal(err)
	}
	// Neither a lower source nor an unavailable historical hash proves a fork.
	if err := m.handleL1MonitorTick(ctx, RGB11L1ChainPoint{Height: 8, Hash: "lower-other"}, hashAt, nil); err != nil {
		t.Fatal(err)
	}
	badHash := func(int64) (string, error) { return "", nil }
	if err := m.handleL1MonitorTick(ctx, RGB11L1ChainPoint{Height: 11, Hash: hashes[11]}, badHash, nil); err == nil {
		t.Fatal("empty historical hash was accepted")
	}
	if saved, err := m.loadRGB11L1MonitorCheckpoint(); err != nil || saved.Tip != old {
		t.Fatalf("inconclusive observation replaced the checkpoint: %+v %v", saved, err)
	}
	carrier, err := f.flow.GetUTXO(f.carrier)
	if err != nil || carrier == nil || carrier.Confirmations <= 0 {
		t.Fatalf("the old Bitcoin carrier must remain confirmed: %+v %v", carrier, err)
	}
	f.flow.setStatus(f.state.WitnessTxID, rgb11wallet.BitcoinTxStatus{TxID: f.state.WitnessTxID, InMempool: true})
	hashes[10] = "blind-fork"
	before := f.probe.pairs[f.state.WitnessTxID]
	if err := m.handleL1MonitorTick(ctx, RGB11L1ChainPoint{Height: 10, Hash: hashes[10]}, hashAt, nil); err != nil {
		t.Fatal(err)
	}
	proof, err := m.projectionStore.LoadProof(f.carrier, f.state.Asset.Name)
	if err != nil || proof == nil || proof.Confirmations != 0 || !f.manager.utxoLockerL1.IsLocked(f.carrier) {
		t.Fatalf("carrier existence recredited a displaced assignment: %+v %v", proof, err)
	}
	if f.probe.pairs[f.state.WitnessTxID] != before+1 || f.probe.statusCalls != 0 || f.probe.rawCalls != 0 {
		t.Fatal("fork did not reuse one paired assignment observation")
	}
}

func TestRGBForkSkipsDetachedReceive(t *testing.T) {
	t.Run("manual-btc", func(t *testing.T) { testRGBForkDetached(t, false) })
	t.Run("new-rgb", func(t *testing.T) { testRGBForkDetached(t, true) })
}

func testRGBForkDetached(t *testing.T, rebind bool) {
	t.Helper()
	// Keep the assignment witness separate from the BTC carrier in both
	// branches. A valid BTC lookup after a manual lock must not also count
	// as a lookup of the detached RGB assignment just because IDs coincide.
	f := newRGB11MonitorReceiveFixture(t, true)
	if allocationOutpointTxID(f.carrier) == f.state.WitnessTxID {
		t.Fatal("detach fixture must separate the carrier and assignment witness")
	}
	ctx := context.Background()
	m := f.manager.rgbManager
	hashes := rgb11MonitorHashes("detached-", 10)
	hashes[1] = "test-tip"
	hashAt := func(height int64) (string, error) { return hashes[int(height)], nil }
	if err := m.handleL1MonitorTick(ctx, RGB11L1ChainPoint{Height: 10, Hash: hashes[10]}, hashAt, nil); err != nil {
		t.Fatal(err)
	}
	review, err := f.manager.PrepareSettingsUTXORelease("btc", f.carrier)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.manager.ConfirmSettingsUTXORelease(review.Token, true); err != nil {
		t.Fatal(err)
	}
	if f.manager.utxoLockerL1.IsLocked(f.carrier) {
		t.Fatal("Settings did not detach the old RGB lock")
	}
	var newProof *rgb11wallet.AllocationProof
	const label = "ordinary BTC after RGB detach"
	if rebind {
		allocations, err := rgb11IssueAllocations([]string{f.carrier}, []uint64{11})
		if err != nil {
			t.Fatal(err)
		}
		newContract, err := issuance.Issue(issuance.Spec{
			Kind: schemas.NIA, Network: rgb11IssuanceNetwork(GetChainParam()), Ticker: "NEWLOCK",
			Name: "New assignment on detached carrier", Allocations: allocations,
		})
		if err != nil {
			t.Fatal(err)
		}
		imported, err := f.manager.ImportRGB11Contract(ctx, []byte(newContract.Armor))
		if err != nil || imported.Projected != 1 {
			t.Fatalf("could not bind a new RGB allocation to the same carrier: %v", err)
		}
		newProof, err = m.projectionStore.LoadProof(f.carrier, imported.AssetName)
		if err != nil || !f.manager.utxoLockerL1.IsLocked(f.carrier) {
			t.Fatalf("the new allocation did not receive its own RGB lock: %v", err)
		}
	} else if err := f.manager.LockUtxo("", f.carrier, label); err != nil {
		t.Fatalf("could not place an ordinary manual BTC lock after detach: %v", err)
	}
	f.flow.setStatus(f.state.WitnessTxID, rgb11wallet.BitcoinTxStatus{TxID: f.state.WitnessTxID, InMempool: true})
	witness := f.state.WitnessTxID
	// Refresh may inspect other Bitcoin outputs. Only the discarded RGB
	// receive witness must not be re-observed, by either observation route.
	before := [3]int{f.probe.statusByID[witness], f.probe.rawByID[witness], f.probe.pairs[witness]}
	if _, err := f.manager.RefreshRGB11State(ctx); err != nil {
		t.Fatalf("ordinary refresh after detach: %v", err)
	}
	if after := ([3]int{f.probe.statusByID[witness], f.probe.rawByID[witness], f.probe.pairs[witness]}); !rebind && after != before {
		t.Fatalf("ordinary refresh re-observed the exact detached receive: before=%v after=%v", before, after)
	}
	state, err := m.projectionStore.LoadTransferState(f.state.TransferID)
	if err != nil || state.Status != "settled" {
		t.Fatalf("ordinary refresh changed detached receive history: %v", err)
	}
	// The same received transaction appears in the replacement block. Its
	// historical transfer still exists, but Settings removed the allocation.
	replacement := RGB11L1ChainPoint{Height: 10, Hash: "detached-fork"}
	hashes[10] = replacement.Hash
	f.flow.setStatus(f.state.WitnessTxID, rgb11wallet.BitcoinTxStatus{TxID: f.state.WitnessTxID,
		Confirmed: true, Confirmations: 1, BlockHeight: replacement.Height, BlockHash: replacement.Hash})
	reads := f.probe.pairs[f.state.WitnessTxID]
	if err := m.handleL1MonitorTick(ctx, replacement, hashAt, nil); err != nil {
		t.Fatalf("detached receive blocked a normal shallow fork: %v", err)
	}
	saved, err := m.loadRGB11L1MonitorCheckpoint()
	if err != nil || saved.Tip != replacement || m.requireRGB11CurrentL1Branch() != nil ||
		f.probe.pairs[f.state.WitnessTxID] != reads {
		t.Fatalf("fork did not advance without re-observing detached receive: %v", err)
	}
	state, err = m.projectionStore.LoadTransferState(f.state.TransferID)
	if err != nil || state.Status != "settled" || !reflect.DeepEqual(state.OutputOutPoints, f.state.OutputOutPoints) {
		t.Fatalf("fork changed the detached receive history: %v", err)
	}
	if _, err := m.projectionStore.LoadProof(f.carrier, f.state.Asset.Name); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("fork recreated the old RGB proof: %v", err)
	}
	row := f.manager.utxoLockerL1.GetLockedUtxoList()[f.carrier]
	if rebind {
		proof, err := m.projectionStore.LoadProof(f.carrier, newProof.AssetName)
		if err != nil || proof.ConsignmentHash != newProof.ConsignmentHash || !isRGB11ExactCarrierMarker(row) {
			t.Fatalf("fork did not preserve the new RGB allocation and lock: %v", err)
		}
	} else if row == nil || row.ManualLabel != label || row.ManualWalletID != f.manager.wallet.GetId() || isRGB11CarrierLock(row) {
		t.Fatal("fork did not preserve the ordinary manual BTC lock")
	}
}

func TestRGBColdKeepsOriginalAnchor(t *testing.T) {
	for _, blind := range []bool{false, true} {
		name := "witness"
		if blind {
			name = "blind"
		}
		t.Run(name, func(t *testing.T) {
			f := newRGB11MonitorReceiveFixture(t, blind)
			m := f.manager.rgbManager
			ctx := context.Background()
			hashes := rgb11MonitorHashes("cold-", 10)
			tip := RGB11L1ChainPoint{Height: 10, Hash: hashes[10]}
			hashAt := func(height int64) (string, error) { return hashes[int(height)], nil }
			before, err := m.loadRGB11L1MonitorCheckpoint()
			if before != nil || !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("fixture must lack a pre-existing checkpoint: %+v %v", before, err)
			}
			m.scopeStates.setColdCarrierCheck(m.rgb11ScopeKey(), "syncing")
			if err := m.handleL1MonitorTick(ctx, tip, hashAt, nil); err != nil {
				t.Fatal(err)
			}
			if saved, err := m.loadRGB11L1MonitorCheckpoint(); saved != nil || !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("monitor gave an unfinished cold check a new anchor: %+v %v", saved, err)
			}
			carrier, err := f.flow.GetUTXO(f.carrier)
			if err != nil || carrier == nil || carrier.Confirmations <= 0 {
				t.Fatalf("fixture carrier must still be live: %+v %v", carrier, err)
			}
			// Even if a new tip becomes durable during a retry, this batch
			// must use the preimage it opened with.
			checkpoint, err := buildRGB11L1MonitorCheckpoint(tip, hashAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.saveRGB11L1MonitorCheckpoint(checkpoint); err != nil {
				t.Fatal(err)
			}
			hold, err := m.checkRGB11ColdBranch(before, tip, hashAt)
			if err != nil || !hold {
				t.Fatalf("a late checkpoint was used as earlier blind evidence: %v", err)
			}
			if _, err := m.applyRGB11ColdRows(ctx, []string{f.carrier},
				rgb11CarrierObservation{f.carrier: carrier}, nil, hold); err != nil {
				t.Fatal(err)
			}
			proof, err := m.projectionStore.LoadProof(f.carrier, f.state.Asset.Name)
			if err != nil || proof == nil || (proof.Confirmations == 0) != blind || !f.manager.utxoLockerL1.IsLocked(f.carrier) {
				t.Fatalf("cold liveness changed the wrong assignment or dropped custody: %+v %v", proof, err)
			}
		})
	}
	t.Run("settled first checkpoint is atomic", func(t *testing.T) {
		f := newRGB11NamingIssueFixture(t)
		manager := f.manager
		ctx := context.Background()
		issued, err := manager.IssueRGB11Asset(ctx, RGB11IssueRequest{
			Schema: "NIA", Ticker: "NAMING", Name: "Settled before the first checkpoint", Amounts: []uint64{1000},
		})
		if err != nil || issued == nil || issued.Projected != 1 || len(issued.OutPoints) != 1 || issued.OutPoints[0] != f.outpoint {
			t.Fatalf("fixture needs one authentic issued carrier: %+v %v", issued, err)
		}
		m := manager.rgbManager
		anchor := l1CarrierFixturePoint(12, "first verified RGB checkpoint")
		mined := l1CarrierFixturePoint(1, "original carrier block")
		hashes := map[int64]string{mined.Height: mined.Hash, anchor.Height: anchor.Hash}
		hashes[6] = l1CarrierFixturePoint(6, "initial issuance confirmation").Hash
		txid := allocationOutpointTxID(f.outpoint)
		f.evidence.mu.Lock()
		status := f.evidence.txStatuses[txid]
		utxo := f.evidence.utxos[f.outpoint]
		if status == nil || !status.Confirmed || status.Confirmations != 6 || utxo == nil || utxo.Confirmations != 6 {
			f.evidence.mu.Unlock()
			t.Fatal("fixture needs six confirmed observations of the same producer and UTXO")
		}
		status.BlockHeight, status.BlockHash = mined.Height, mined.Hash
		initialHeight := mined.Height + status.Confirmations - 1
		f.evidence.mu.Unlock()
		initial := l1CarrierPoint{Height: initialHeight, Hash: hashes[initialHeight]}
		source := &rgb11RecoveryAnchorIndexer{evidenceTip: initial, rgb11FirstPublicationIndexer: &rgb11FirstPublicationIndexer{
			rgb11SummaryBatchIndexer: &rgb11SummaryBatchIndexer{IndexerRPCClient: f.rpc, tip: initial, evidence: f.evidence},
			hashes:                   hashes,
		}}
		m.evidence = newIndexerBitcoinEvidenceProvider(source)
		// Issuance imports a genuine proof at zero depth. The normal wallet
		// refresh must confirm that same raw vout before starting this test.
		if _, err := manager.RefreshRGB11State(ctx); err != nil {
			t.Fatalf("settle the original issued carrier through normal refresh: %v", err)
		}
		if _, err := m.loadRGB11L1MonitorCheckpoint(); !errors.Is(err, indexer.ErrKeyNotFound) {
			t.Fatalf("fixture refresh must not create a startup checkpoint: %v", err)
		}
		m.scopeStates.stopReconciliations()
		m.scopeStates = newRGB11ScopeStateRegistry()
		before, err := m.projectionStore.LoadProof(f.outpoint, issued.AssetName)
		if err != nil || before == nil || before.Status != "settled" || before.Confirmations != initial.Height-mined.Height+1 {
			t.Fatalf("original settled carrier missing: %+v %v", before, err)
		}
		if pending, err := m.hasPendingRGB11ChainReconciliation(); err != nil || pending {
			t.Fatalf("fixture must not require transfer settlement: %t %v", pending, err)
		}
		// Back the observer test with a real signed fixture revision, not
		// just a valid transport session with unconfirmed local data.
		installRGB11PublicContractFixture(t, manager, f.remote, issued.ContractID)
		coreReplayManagedOutbox(t, manager)
		accountScope, err := m.rgb11AccountManagedScopeID()
		if err != nil {
			t.Fatal(err)
		}
		client, err := manager.dkvs.primaryClient()
		if err != nil {
			t.Fatal(err)
		}
		manager.mutex.RLock()
		notice := accountSyncNotice{provider: rgb11AccountManagedProviderID, scope: accountScope, outcome: accountSyncAligned,
			accountID: manager.accountProfile.AccountID, generation: manager.accountGeneration,
			walletID: manager.status.CurrentWallet, accountIndex: manager.status.CurrentAccount,
			manager: manager.dkvs, client: client, session: manager.dkvs.sessionKey(client, "read")}
		manager.dkvs.mu.Lock()
		notice.run = manager.dkvs.done
		manager.dkvs.mu.Unlock()
		manager.mutex.RUnlock()
		beforeBackup, err := manager.readAccountLocal(notice.accountID, notice.provider, notice.scope)
		if err != nil || beforeBackup == nil || beforeBackup.Baseline == nil ||
			beforeBackup.Generation != beforeBackup.Confirmed || beforeBackup.Captured != beforeBackup.Confirmed {
			t.Fatalf("fixture needs the confirmed signed RGB account baseline: %v", err)
		}
		entry := account.ManagedEntry{Provider: notice.provider, Scope: notice.scope, Key: beforeBackup.Key, Codec: beforeBackup.Codec}
		notice.aligned = accountAlignRevision(entry, beforeBackup, dkvsindexer.RecordHash(beforeBackup.Baseline).String(), beforeBackup.Baseline.Seq)
		key := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, f.outpoint))
		beforeLock, err := manager.db.Read(key)
		if err != nil {
			t.Fatal(err)
		}
		locker := manager.utxoLockerL1
		beforeRAM := cloneLockedUtxo(locker.GetLockedUtxoList()[f.outpoint])
		if beforeRAM == nil || !locker.IsLocked(f.outpoint) {
			t.Fatal("fixture needs the genuine carrier's original input protection")
		}
		m.scopeStates.startColdStartup(m.rgb11ScopeKey())
		// A current transport alone cannot admit an outdated revision.
		observer := &rgb11AccountManagedDataProvider{owner: manager}
		stale := notice
		stale.aligned.seq--
		observer.onAccountSync([]accountSyncNotice{stale})
		if !m.coldCarrierCheckPending() || m.rgb11ScopeState().coldStartup != rgb11ColdAwaitAccount {
			t.Fatal("stale signed revision must leave startup awaiting account alignment")
		}
		observer.onAccountSync([]accountSyncNotice{notice})
		if !m.coldCarrierCheckPending() || m.rgb11ScopeState().coldStartup != rgb11ColdObservePending {
			t.Fatal("aligned without a checkpoint must admit observation, not spending")
		}
		setupReads := source.proofReads
		f.evidence.mu.Lock()
		utxo.Confirmations = anchor.Height - mined.Height + 1
		status.Confirmations = anchor.Height - mined.Height + 1
		f.evidence.mu.Unlock()
		source.evidenceTip, source.tip = anchor, anchor
		tip := &bitcoinMonitorTip{point: RGB11L1ChainPoint(anchor), source: source,
			hashAt: func(height int64) (string, error) { return source.GetBlockHash(int(height)) }}
		fault := &rgb11SettlementFaultDB{KVDB: manager.db, failFlush: true}
		manager.db = fault
		publication := manager.l1CarrierPublicationGeneration.Load()
		if err := manager.reconcileRGB11AtTip(ctx, tip); !errors.Is(err, errRGB11SettlementWrite) {
			t.Fatalf("failed first checkpoint and projection must abort together: %v", err)
		}
		failedProof, err := m.projectionStore.LoadProof(f.outpoint, issued.AssetName)
		if err != nil || failedProof == nil || failedProof.Confirmations != before.Confirmations || !m.coldCarrierCheckPending() {
			t.Fatalf("failure changed the proof or released the startup hold: %+v %v", failedProof, err)
		}
		if _, err := m.loadRGB11L1MonitorCheckpoint(); !errors.Is(err, indexer.ErrKeyNotFound) {
			t.Fatalf("failed transaction left a checkpoint: %v", err)
		}
		failedLock, err := manager.db.Read(key)
		if err != nil || !bytes.Equal(beforeLock, failedLock) ||
			!reflect.DeepEqual(beforeRAM, locker.GetLockedUtxoList()[f.outpoint]) || !locker.IsLocked(f.outpoint) {
			t.Fatalf("failed transaction changed durable/RAM carrier protection: %v", err)
		}
		fault.failFlush = false
		if err := manager.reconcileRGB11AtTip(ctx, tip); err != nil {
			t.Fatal(err)
		}
		if saved, err := m.loadRGB11L1MonitorCheckpoint(); err != nil || saved == nil || saved.Tip != tip.point ||
			!m.coldCarrierCheckPending() || m.rgb11ScopeState().coldStartup != rgb11ColdObservePending {
			t.Fatalf("first write must leave Observe until a normal trusted checkpoint tick: %+v %v", saved, err)
		}
		// Observe through the ordinary gate; running the existing same-tip
		// tick a second time must not repeat the first verification.
		reads := source.proofReads
		if err := manager.reconcileRGB11AtTip(ctx, tip); err != nil {
			t.Fatal(err)
		}
		proof, err := m.projectionStore.LoadProof(f.outpoint, issued.AssetName)
		saved, checkpointErr := m.loadRGB11L1MonitorCheckpoint()
		if err != nil || proof == nil || proof.Confirmations != anchor.Height-mined.Height+1 || checkpointErr != nil ||
			saved == nil || saved.Tip != tip.point || m.coldCarrierCheckPending() ||
			reads <= setupReads || source.proofReads != reads || manager.l1CarrierPublicationGeneration.Load() != publication {
			t.Fatalf("expected one verified local first checkpoint, not a new carrier publication: proof=%+v errors=%v / %v", proof, err, checkpointErr)
		}
		afterBackup, err := manager.readAccountLocal(notice.accountID, notice.provider, notice.scope)
		if err != nil || afterBackup == nil {
			t.Fatalf("RGB account row unavailable after observation: %v", err)
		}
		if afterBackup.Generation != beforeBackup.Generation {
			t.Fatalf("settled observation changed the original backup generation: %d -> %d",
				beforeBackup.Generation, afterBackup.Generation)
		}
	})
}

func TestRGBColdUsesCheckpointGate(t *testing.T) {
	f := newRGB11MonitorReceiveFixture(t)
	manager := f.manager
	registry := newRGB11ScopeStateRegistry()
	manager.rgbManager.scopeStates = registry
	batch, restore := withRGB11SummaryColdIndexer(manager, f.flow.rgb11FlowEvidence)
	defer restore()
	accounts := manager.localRGB11Accounts()
	if len(accounts) == 0 {
		t.Fatal("fixture does not expose its cold-start account")
	}
	frontier := &manager.l1CarrierFrontierMu
	frontier.Lock()
	defer func() {
		if frontier != nil {
			frontier.Unlock()
		}
	}()
	scheduled := make(chan struct{})
	go func() {
		manager.startRGB11ColdCheck(accounts)
		close(scheduled)
	}()
	deadline := time.Now().Add(time.Second)
	for {
		registry.mu.RLock()
		worker := registry.reconciliations["cold-carriers"]
		running := worker != nil && worker.running
		registry.mu.RUnlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cold worker did not register")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-scheduled:
		t.Fatal("cold startup crossed a writer's checkpoint gate")
	case <-time.After(20 * time.Millisecond):
	}
	if state := manager.rgbManager.rgb11ScopeState().ColdCarrierCheck; state != "" {
		t.Fatalf("cold startup changed the phase before owning the checkpoint gate: %s", state)
	}
	frontier.Unlock()
	frontier = nil
	<-scheduled
	registry.reconciliationWG.Wait()
	if len(batch.requests) != 1 {
		t.Fatalf("cold startup did not finish its batch after the gate opened: %v", batch.requests)
	}
}

func TestRGB11L1MonitorRetriesSameForkOnlyUntilRefreshSucceeds(t *testing.T) {
	f := newRGB11MonitorReceiveFixture(t)
	manager, evidence, state := f.manager, f.probe, f.state
	chain := &rgb11L1MonitorIndexer{height: 10, hashes: rgb11MonitorHashes("main-", 10)}
	l1 := NewIndexerRPCClientMgr()
	l1.Set(chain)
	manager.l1IndexerClient = l1
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The wallet has been offline through a replacement of the whole
	// former six-block window. No known common ancestor is available.
	chain.hashes = rgb11MonitorHashes("replacement-", 10)
	sentinel := errors.New("synthetic Bitcoin evidence unavailable")
	evidence.statusError = sentinel
	for attempt := 1; attempt <= 2; attempt++ {
		beforeCalls := evidence.pairs[state.WitnessTxID]
		if err := manager.handleRGB11L1MonitorTick(context.Background()); !errors.Is(err, errL1BranchRecoveryInProgress) {
			t.Fatalf("fork attempt %d did not keep the scope pending: %v", attempt, err)
		}
		if evidence.pairs[state.WitnessTxID] != beforeCalls+1 || evidence.statusCalls != 0 || evidence.rawCalls != 0 {
			t.Fatalf("fork attempt %d did not retry RGB11 evidence", attempt)
		}
		if got := manager.rgbManager.rgb11ScopeState().ReconciliationState; got != "reorging" {
			t.Fatalf("fork attempt %d sync state=%s, want reorging", attempt, got)
		}
		checkpoint, err := manager.rgbManager.loadRGB11L1MonitorCheckpoint()
		if err != nil || checkpoint.Tip.Hash == chain.hashes[10] {
			t.Fatalf("fork attempt %d advanced checkpoint despite failure: checkpoint=%+v err=%v", attempt, checkpoint, err)
		}
	}
	evidence.statusError = nil
	f.flow.setStatus(state.WitnessTxID, rgb11wallet.BitcoinTxStatus{
		TxID: state.WitnessTxID, Confirmed: true, Confirmations: 1, BlockHeight: 10, BlockHash: chain.hashes[10]})
	f.flow.mu.Lock()
	original := bytes.Clone(f.flow.rawTx[state.WitnessTxID])
	f.flow.rawTx[state.WitnessTxID] = []byte{0}
	f.flow.mu.Unlock()
	if err := manager.handleRGB11L1MonitorTick(context.Background()); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("new-chain status without its exact raw witness advanced the scope: %v", err)
	}
	if err := manager.rgbManager.requireRGB11CurrentL1Branch(); err == nil || !manager.utxoLockerL1.IsLocked(f.carrier) {
		t.Fatal("unverified replacement opened the signing gate or removed RGB custody")
	}
	f.flow.mu.Lock()
	f.flow.rawTx[state.WitnessTxID] = original
	f.flow.mu.Unlock()
	beforePairs := evidence.pairs[state.WitnessTxID]
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatalf("fork retry after evidence recovery: %v", err)
	}
	checkpoint, err := manager.rgbManager.loadRGB11L1MonitorCheckpoint()
	if err != nil || checkpoint.Tip.Hash != chain.hashes[10] {
		t.Fatalf("successful fork retry did not advance checkpoint: checkpoint=%+v err=%v", checkpoint, err)
	}
	if got := manager.rgbManager.rgb11ScopeState().ReconciliationState; got != "idle" {
		t.Fatalf("successful fork retry sync state=%s, want idle", got)
	}
	proof, err := manager.rgbManager.projectionStore.LoadProof(f.carrier, state.Asset.Name)
	if err != nil || proof == nil || proof.Confirmations != 1 {
		t.Fatalf("new-branch confirmations were not applied to the exact local proof: %+v %v", proof, err)
	}
	if evidence.pairs[state.WitnessTxID] != beforePairs+1 || evidence.statusCalls != 0 || evidence.rawCalls != 0 {
		t.Fatal("revalidation did not reuse the paired raw transaction and status")
	}
	beforeCalls := evidence.statusCalls
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if evidence.statusCalls != beforeCalls {
		t.Fatalf("same-tip healthy monitor rechecked settled chain material: before=%d after=%d", beforeCalls, evidence.statusCalls)
	}
	stored, err := manager.rgbManager.projectionStore.LoadTransferState(state.TransferID)
	if err != nil || stored == nil || stored.Status != "settled" {
		t.Fatalf("same-tip healthy monitor changed settled transfer: state=%+v err=%v", stored, err)
	}

	// A transient conflicting tip can disappear before the next observation.
	// The original tip still needs a successful witness check to release signing.
	chain.hashes[10] = "temporary-fork"
	evidence.statusError = sentinel
	if err := manager.handleRGB11L1MonitorTick(context.Background()); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("temporary fork failed to hold signing: %v", err)
	}
	chain.hashes[10] = checkpoint.Tip.Hash
	evidence.statusError = nil
	beforePairs = evidence.pairs[state.WitnessTxID]
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil ||
		evidence.pairs[state.WitnessTxID] != beforePairs+1 || manager.rgbManager.requireRGB11CurrentL1Branch() != nil {
		t.Fatalf("return to the verified tip left RGB unavailable: %v", err)
	}
}

func TestRGB11L1MonitorDoesNotBlockAccountSwitchDuringRemoteQuery(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	manager := newAccountManagementAutoTestManager(t)
	if _, err := manager.ImportWallet(coreE2ESenderMnemonic, "password"); err != nil {
		t.Fatal(err)
	}
	prepareRGBEndpoint(t, manager, manager.http.(*rgb11MemoryDKVSHTTP))
	chain := &rgb11L1MonitorIndexer{
		height: 10, hashes: rgb11MonitorHashes("main-", 10),
		blockStarted: make(chan struct{}), blockRelease: make(chan struct{}),
	}
	l1 := NewIndexerRPCClientMgr()
	l1.Set(chain)
	manager.l1IndexerClient = l1

	tickDone := make(chan error, 1)
	go func() { tickDone <- manager.handleRGB11L1MonitorTick(context.Background()) }()
	select {
	case <-chain.blockStarted:
	case <-time.After(time.Second):
		t.Fatal("monitor did not start remote block hash query")
	}

	switchDone := make(chan error, 1)
	go func() { switchDone <- manager.SwitchAccount(1) }()
	select {
	case err := <-switchDone:
		if err != nil {
			t.Fatalf("switch derivable account during monitor query: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("account switch waited for monitor remote query")
	}
	if got := manager.GetCurrentAccountId(); got != 1 {
		t.Fatalf("current account=%d want=1", got)
	}

	close(chain.blockRelease)
	select {
	case err := <-tickDone:
		if err != nil {
			t.Fatalf("monitor tick failed after query release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("monitor tick did not finish after query release")
	}

	manager.SwitchAccount(0)
	if got := manager.GetCurrentAccountId(); got != 0 {
		t.Fatalf("current account=%d want=0", got)
	}
}

func TestRGB11L1MonitorCoversEveryLocalAccountScope(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	manager := f.manager
	manager.rgbManager.scopeStates.stopReconciliations()
	ctx := context.Background()
	for i, ticker := range []string{"MONONE", "MONTWO"} {
		if err := manager.SwitchAccount(uint32(i)); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			script, err := AddrToPkScript(manager.wallet.GetAddress(), GetChainParam())
			if err != nil {
				t.Fatal(err)
			}
			point := seedRGB11FlowEvidenceUTXO(t, f.evidence, script, 10000, byte(90+i))
			output := indexer.NewTxOutput(10000)
			output.UtxoId = indexer.ToUtxoId(1, 90+i, 0)
			output.OutPointStr, output.OutValue.PkScript = point, script
			f.rpc.outputs[point] = output
			f.rpc.plain = append(f.rpc.plain, &indexerwire.TxOutputInfo{OutPoint: point, Value: 10000, PkScript: script})
		} else {
			f.rpc.outputs[f.outpoint].UtxoId = indexer.ToUtxoId(1, 89, 0)
		}
		issued, err := manager.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
			Schema: "NIA", Ticker: ticker, Name: "Monitor fixture owning genuine RGB", Amounts: []uint64{100},
		})
		if err != nil || issued == nil || issued.Projected != 1 {
			t.Fatalf("scope %d must have its own carrier and proof: %+v %v", i, issued, err)
		}
	}
	// The active selection is deliberately a *third*, empty account.
	if err := manager.SwitchAccount(2); err != nil {
		t.Fatal(err)
	}
	chain := &rgb11L1MonitorIndexer{height: 10, hashes: rgb11MonitorHashes("all-", 10)}
	l1 := NewIndexerRPCClientMgr()
	l1.Set(chain)
	manager.l1IndexerClient = l1
	if err := manager.handleRGB11L1MonitorTick(ctx); err != nil {
		t.Fatal(err)
	}
	accounts := manager.localRGB11Accounts()
	if len(accounts) != 3 {
		t.Fatalf("RGB11 account scopes=%d want two live and one empty scope", len(accounts))
	}
	for _, account := range accounts {
		scoped, err := manager.newScopedRGB11Manager(account)
		if err != nil {
			t.Fatal(err)
		}
		checkpoint, err := scoped.loadRGB11L1MonitorCheckpoint()
		if account.AccountIndex == 2 {
			if checkpoint != nil || !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("empty scope performed RGB monitor work: checkpoint=%+v err=%v", checkpoint, err)
			}
			continue
		}
		if err != nil || checkpoint == nil || checkpoint.Tip.Height != 10 {
			t.Fatalf("nonselected funded scope %d/%d checkpoint=%+v err=%v",
				account.WalletID, account.AccountIndex, checkpoint, err)
		}
	}
}

// An initialized manager can start wallet services before L1 endpoints exist.
// RGB startup reconciliation must not index the empty client list or publish
// an unverified checkpoint in that state.
func TestRGB11L1MonitorWithoutConfiguredIndexerKeepsLocalState(t *testing.T) {
	key, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	manager := newRGB11MultiDeviceManager(t, key, 990, accountGroupInactive)
	manager.l1IndexerClient = NewIndexerRPCClientMgr()
	before := snapshotRGB11ProjectionDB(t, manager.db)
	if err := manager.handleRGB11L1MonitorTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, snapshotRGB11ProjectionDB(t, manager.db)) {
		t.Fatal("unconfigured L1 monitor changed durable RGB state")
	}
}

func TestRGB11MonitorSharesOnlyHistoricalHashes(t *testing.T) {
	calls := map[int64]int{}
	lookup := shareRGB11HistoricalHashes(20, func(height int64) (string, error) {
		calls[height]++
		if calls[height] == 1 {
			return "first", nil
		}
		return "next", nil
	})
	for _, tc := range []struct {
		height int64
		want   string
	}{{19, "first"}, {19, "first"}, {20, "first"}, {20, "next"}} {
		got, err := lookup(tc.height)
		if err != nil || got != tc.want {
			t.Fatalf("height %d: got %q (%v), want %s", tc.height, got, err, tc.want)
		}
	}
	if calls[19] != 1 || calls[20] != 2 {
		t.Fatalf("historical and current-tip reads were not kept separate: %v", calls)
	}
	if rgb11MonitorHasLocalWork(&l1AssetView{}) ||
		!rgb11MonitorHasLocalWork(&l1AssetView{pendingProxy: true}) ||
		!rgb11MonitorHasLocalWork(&l1AssetView{points: map[string]struct{}{"history": {}}}) {
		t.Fatal("monitor did not distinguish empty, pending, and historically protected scopes")
	}
}

// One endpoint supplies both the block consumer and actual RGB resolver.
// The monitor can see B, the evidence service switch to coherent A during
// proof validation, and the final block hash probe see B again.
type rgb11RecoveryAnchorIndexer struct {
	*rgb11FirstPublicationIndexer
	evidenceTip l1CarrierPoint
	tipCalls    int
	proofReads  int
}

func (p *rgb11RecoveryAnchorIndexer) GetBitcoinTip() (*indexerwire.BitcoinTip, error) {
	p.tipCalls++
	return &indexerwire.BitcoinTip{Height: p.evidenceTip.Height, BlockHash: p.evidenceTip.Hash}, nil
}

func (p *rgb11RecoveryAnchorIndexer) GetBitcoinUTXOStatus(point string) (*indexerwire.BitcoinUTXOStatus, error) {
	p.proofReads++
	utxo, err := p.evidence.GetUTXO(point)
	if err != nil || utxo == nil {
		return nil, err
	}
	return &indexerwire.BitcoinUTXOStatus{Outpoint: point, Exists: true, Unspent: true,
		Value: utxo.Value, PkScript: hex.EncodeToString(utxo.PkScript), Confirmations: utxo.Confirmations}, nil
}

func (p *rgb11RecoveryAnchorIndexer) GetBitcoinTxStatus(id string) (*indexerwire.BitcoinTxStatus, error) {
	p.proofReads++
	status, err := p.evidence.GetTxStatus(id)
	if err != nil || status == nil {
		return nil, err
	}
	return &indexerwire.BitcoinTxStatus{TxID: id, Exists: true, Confirmed: status.Confirmed,
		InMempool: status.InMempool, Confirmations: status.Confirmations, BlockHeight: status.BlockHeight,
		BlockHash: status.BlockHash}, nil
}

func (p *rgb11RecoveryAnchorIndexer) GetBitcoinRawTx(id string) (*indexerwire.BitcoinRawTx, error) {
	p.proofReads++
	raw, err := p.evidence.GetRawTx(id)
	if err != nil {
		return nil, err
	}
	return &indexerwire.BitcoinRawTx{TxID: id, RawTx: hex.EncodeToString(raw)}, nil
}

func (p *rgb11RecoveryAnchorIndexer) GetBitcoinOutspend(point string) (*indexerwire.BitcoinOutspend, error) {
	p.proofReads++
	status, err := p.evidence.GetOutspend(point)
	if err != nil || status == nil {
		return nil, err
	}
	return &indexerwire.BitcoinOutspend{Outpoint: point, Exists: true, Spent: status.Spent,
		SpendingTx: status.SpendingTx}, nil
}

func TestForcedRGBRevalidationRejectsSameEndpointBranchRoundTrip(t *testing.T) {
	ctx := context.Background()
	f := newRGB11NamingIssueFixture(t)
	f.manager.rgbManager.scopeStates.stopReconciliations()
	issued, err := f.manager.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "FORKPIN", Name: "Forced recovery pins the consumed branch", Amounts: []uint64{8000},
	})
	if err != nil || issued == nil || issued.Projected != 1 {
		t.Fatalf("fixture needs one real issued RGB carrier: %+v %v", issued, err)
	}
	key := []byte("rgb11-" + f.manager.rgbManager.rgb11ScopeKey() + "-proof-" + f.outpoint + "-" + issued.AssetName.String())
	before, err := f.manager.db.Read(key)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := f.manager.rgbManager.projectionStore.LoadProof(f.outpoint, issued.AssetName)
	if err != nil {
		t.Fatal(err)
	}
	f.evidence.mu.Lock()
	// On the wrong branch the facts are internally valid but would change the
	// actual proof if they were mistaken for the already-consumed branch.
	wantDepth := initial.Confirmations + 6
	f.evidence.utxos[f.outpoint].Confirmations = wantDepth
	f.evidence.txStatuses[allocationOutpointTxID(f.outpoint)].Confirmations = wantDepth
	f.evidence.mu.Unlock()

	a := l1CarrierFixturePoint(12, "endpoint reports branch A during RGB evidence")
	b := l1CarrierFixturePoint(12, "already consumed branch B")
	hashes := map[int64]string{b.Height: b.Hash}
	for height := int64(6); height < b.Height; height++ {
		hashes[height] = l1CarrierFixturePoint(height, "accepted branch B").Hash
	}
	source := &rgb11RecoveryAnchorIndexer{evidenceTip: a, rgb11FirstPublicationIndexer: &rgb11FirstPublicationIndexer{
		rgb11SummaryBatchIndexer: &rgb11SummaryBatchIndexer{IndexerRPCClient: f.rpc, tip: b, evidence: f.evidence},
		hashes:                   hashes,
	}}
	indexers := f.manager.l1IndexerClient
	indexers.mutex.Lock()
	indexers.active = source
	indexers.mutex.Unlock()
	f.manager.rgbManager.evidence = newIndexerBitcoinEvidenceProvider(indexers)
	worker := f.manager.newL1CarrierMonitor()
	if err := worker.save(l1CarrierCursor{Blocks: []l1CarrierPoint{b}, RGBPublished: true,
		RGBPublication: &a, RGBPublicationConflict: true}, b, "seed consumed fork recovery"); err != nil {
		t.Fatal(err)
	}
	f.manager.monitorL1LocalState(ctx, worker)
	after, err := f.manager.db.Read(key)
	if err != nil || !bytes.Equal(before, after) || source.tipCalls == 0 || source.proofReads != 0 {
		t.Fatalf("same endpoint's wrong branch reached proof validation/publication, tip reads=%d fact reads=%d err=%v",
			source.tipCalls, source.proofReads, err)
	}
	if !worker.hasRGBPublication() || worker.forkHint() == nil {
		t.Fatal("observing B again after the invalid A candidate cleared recovery")
	}
	if err := f.manager.rgbManager.requireRGB11CurrentL1Branch(); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("wrong branch opened new signatures: %v", err)
	}

	// The recognized replacement branch is available, but DKVS is not.
	// A genuine local import-in-progress still takes precedence over automatic
	// maintenance; losing only cloud sync must not trap the local fork gate.
	source.evidenceTip = b
	f.manager.StopDKVSSync()
	f.manager.mutex.RLock()
	readyKey := f.manager.accountWriteScopeLocked()
	accountID := f.manager.accountProfile.AccountID
	f.manager.mutex.RUnlock()
	if readyKey == "" {
		t.Fatal("fixture has no synchronized account scope")
	}
	f.manager.dkvs.markNotReady(readyKey)
	scope, err := f.manager.rgbManager.rgb11AccountManagedScopeID()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.manager.CheckAccountWrite(rgb11AccountManagedProviderID, scope); !errors.Is(err, ErrDKVSPathNotSynced) {
		t.Fatalf("lost DKVS grant still permits ordinary RGB writes: %v", err)
	}
	record, err := f.manager.readAccountLocal(accountID, rgb11AccountManagedProviderID, scope)
	if err != nil || record == nil {
		t.Fatalf("could not find real local scope record: %+v %v", record, err)
	}
	record.Restoring = true
	if err := f.manager.writeAccountLocal(nil, record); err != nil {
		t.Fatal(err)
	}
	f.manager.monitorL1LocalState(ctx, worker)
	if !worker.hasRGBPublication() || source.proofReads != 0 {
		t.Fatalf("incomplete local import did not hold the fork gate or raced its proof changes")
	}
	record.Restoring = false
	if err := f.manager.writeAccountLocal(nil, record); err != nil {
		t.Fatal(err)
	}
	f.manager.monitorL1LocalState(ctx, worker)
	resolved, err := f.manager.rgbManager.projectionStore.LoadProof(f.outpoint, issued.AssetName)
	if err != nil || resolved.Confirmations != wantDepth || source.proofReads == 0 ||
		worker.forkHint() != nil || worker.hasRGBPublication() {
		t.Fatalf("matching B did not publish verified proof and clear recovery: proof=%+v err=%v cursor=%+v",
			resolved, err, worker.cursor)
	}
}

func TestForcedRGBRevalidationProvesAcceptedAncestorOnExtensions(t *testing.T) {
	a := l1CarrierFixturePoint(12, "accepted B anchor")
	b := l1CarrierFixturePoint(13, "provider tip above B")
	source := &rgb11FirstPublicationIndexer{hashes: map[int64]string{a.Height: a.Hash}}
	provider := &indexerBitcoinEvidenceProvider{client: source}
	ctx := context.WithValue(context.Background(), rgb11RecoveryAnchorKey{}, RGB11L1ChainPoint(a))
	tip := rgb11wallet.BitcoinTip{Height: b.Height, BlockHash: b.Hash}
	if err := checkRGB11RecoveryAnchor(ctx, provider, tip); err != nil {
		t.Fatalf("proved extension rejected: %v", err)
	}
	source.hashes[a.Height] = l1CarrierFixturePoint(a.Height, "unrelated A anchor").Hash
	if err := checkRGB11RecoveryAnchor(ctx, provider, tip); !errors.Is(err, ErrRGB11Inconsistent) {
		t.Fatalf("higher incompatible branch passed: %v", err)
	}
	if err := checkRGB11RecoveryAnchor(context.Background(), provider, tip); err != nil {
		t.Fatalf("normal refresh unexpectedly inherited a forced verifier: %v", err)
	}
}

type rgb11TransientJournalBranchIndexer struct {
	*rgb11RecoveryAnchorIndexer
	witness      string
	witnessReads int
	transient    bool
}

func (p *rgb11TransientJournalBranchIndexer) GetBitcoinTip() (*indexerwire.BitcoinTip, error) {
	// The endpoint has returned to B whenever the resolver reads its tip.
	p.transient = false
	return p.rgb11RecoveryAnchorIndexer.GetBitcoinTip()
}

func (p *rgb11TransientJournalBranchIndexer) GetBitcoinTxStatus(id string) (*indexerwire.BitcoinTxStatus, error) {
	if id == p.witness {
		p.witnessReads++
		if p.witnessReads == 2 {
			// With separate readers this is the middle builder, which
			// could orphan the send against A's positive parent facts.
			// With one tracked attempt it is the publication recheck.
			p.transient = true
		}
		if p.transient {
			return &indexerwire.BitcoinTxStatus{TxID: id}, nil
		}
		return &indexerwire.BitcoinTxStatus{TxID: id, Exists: true, InMempool: true}, nil
	}
	return p.rgb11RecoveryAnchorIndexer.GetBitcoinTxStatus(id)
}

func TestForcedRGBRevalidationDoesNotPublishMiddleBranchJournalDecision(t *testing.T) {
	ctx := context.Background()
	sender, recipient, issued, flow, rpc := newRGB11GenericSendFixture(t)
	sender.rgbManager.scopeStates.stopReconciliations()
	recipient.rgbManager.scopeStates.stopReconciliations()
	balance, err := sender.GetRGB11AssetBalance(&issued.AssetName)
	if err != nil || balance == nil || balance.Sign() <= 0 {
		t.Fatalf("fixture balance=%v err=%v", balance, err)
	}
	request, err := recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: issued.ContractID, AmountRaw: balance.Value.String(),
		WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: request.Invoice, FeeRate: 2, MinConfirmations: 1})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil || pending == nil || len(pending.ChangeSeals) != 0 {
		t.Fatalf("a full send with no change is required: %+v %v", pending, err)
	}
	// An already settled journal still has its immutable signed intent. B
	// sees its exact witness back in mempool; A temporarily sees it absent.
	pending.State.Status, pending.State.AckStatus = "settled", "accepted"
	if err := sender.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	parent := rgb11GenericFixtureSource(t, sender, issued)
	key := []byte("rgb11-" + sender.rgbManager.rgb11ScopeKey() + "-proof-" + parent + "-" + issued.AssetName.String())
	originalProof, err := sender.db.Read(key)
	if err != nil {
		t.Fatal(err)
	}
	originalLocks := sender.utxoLockerL1.GetLockedUtxoList()
	for _, point := range pending.State.InputOutPoints {
		if row := originalLocks[point]; row == nil || row.ReservationID != pending.ReservationID {
			t.Fatalf("missing fixture reservation for exact input %s", point)
		}
	}

	a := l1CarrierFixturePoint(12, "unrelated branch with missing witness")
	b := l1CarrierFixturePoint(12, "consumed branch with observed witness")
	hashes := map[int64]string{b.Height: b.Hash}
	for h := int64(6); h < b.Height; h++ {
		hashes[h] = l1CarrierFixturePoint(h, "consumed branch").Hash
	}
	source := &rgb11TransientJournalBranchIndexer{witness: prepared.TxID, rgb11RecoveryAnchorIndexer: &rgb11RecoveryAnchorIndexer{
		evidenceTip: b, rgb11FirstPublicationIndexer: &rgb11FirstPublicationIndexer{
			rgb11SummaryBatchIndexer: &rgb11SummaryBatchIndexer{IndexerRPCClient: rpc, tip: b, evidence: flow.rgb11FlowEvidence},
			hashes:                   hashes,
		},
	}}
	l1 := sender.l1IndexerClient
	l1.mutex.Lock()
	l1.active = source
	l1.mutex.Unlock()
	sender.rgbManager.evidence = newIndexerBitcoinEvidenceProvider(l1)
	worker := sender.newL1CarrierMonitor()
	if err := worker.save(l1CarrierCursor{Blocks: []l1CarrierPoint{b}, RGBPublished: true,
		RGBPublication: &a, RGBPublicationConflict: true}, b, "seed prior fork requiring actual replay"); err != nil {
		t.Fatal(err)
	}
	sender.monitorL1LocalState(ctx, worker)

	stored, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil || stored.State.Status != "settled" || source.witnessReads < 2 {
		t.Fatalf("transient A journal decision was published, or fixture never exercised it: reads=%d state=%+v err=%v",
			source.witnessReads, stored, err)
	}
	proof, err := sender.db.Read(key)
	if err != nil || !bytes.Equal(originalProof, proof) || !reflect.DeepEqual(originalLocks, sender.utxoLockerL1.GetLockedUtxoList()) {
		t.Fatalf("transient RGB journal modified the original proof or physical input locks: %v", err)
	}
	reopened := sender.newL1CarrierMonitor()
	if err := reopened.load(); err != nil || !reopened.hasRGBPublication() || reopened.forkHint() == nil {
		t.Fatalf("the invalid publication acknowledged the replay: cursor=%+v err=%v", reopened.cursor, err)
	}
	if err := sender.rgbManager.requireRGB11CurrentL1Branch(); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("transient builder branch opened new RGB signatures: %v", err)
	}
}
