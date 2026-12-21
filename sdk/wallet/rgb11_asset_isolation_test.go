package wallet

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/schemas"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Both assets are RGB11 issued contracts with current Bitcoin evidence. The
// shared variant really imports both genesis allocations onto the same UTXO;
// it does not move an existing proof or invent an allocation after validation.
type rgbFaultFixture struct {
	sender    *Manager
	recipient *Manager
	a         *RGB11ImportResult
	b         *RGB11ImportResult
	aPoint    string
	bPoint    string
	evidence  *rgb11AddressEvidence
	rpc       *rgb11FlowIndexer
}

func newRGBFaultFixture(t *testing.T, shared bool) *rgbFaultFixture {
	t.Helper()
	sender, recipient, a, evidence, rpc := newRGB11GenericSendFixture(t)
	sender.rgbManager.scopeStates.stopReconciliations()
	recipient.rgbManager.scopeStates.stopReconciliations()
	aPoint := rgb11GenericFixtureSource(t, sender, a)
	bPoint := aPoint
	if !shared {
		bPoint = rpc.plain[len(rpc.plain)-1].OutPoint
	}
	allocations, err := rgb11IssueAllocations([]string{bPoint}, []uint64{7000})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := issuance.Issue(issuance.Spec{
		Kind: schemas.NIA, Network: rgb11IssuanceNetwork(GetChainParam()),
		Ticker: "FAULTB", Name: "Independent isolation asset B",
		Allocations: allocations, Timestamp: 1_700_000_123,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := sender.ImportRGB11Contract(context.Background(), []byte(issued.Armor))
	if err != nil || b == nil || b.Projected != 1 || b.ContractID == a.ContractID {
		t.Fatalf("import second RGB11 contract: result=%+v err=%v", b, err)
	}
	remote := sender.http.(*rgb11MemoryDKVSHTTP)
	installRGB11PublicContractFixture(t, sender, remote, b.ContractID)
	// Keep a separate plain fee UTXO: asset B must never become a fee input.
	script := rpc.outputs[aPoint].OutValue.PkScript
	feePoint := seedRGB11FlowEvidenceUTXO(t, evidence.rgb11FlowEvidence, script, 100_000, 94)
	feeOutput := indexer.NewTxOutput(100_000)
	feeOutput.OutPointStr, feeOutput.OutValue.PkScript = feePoint, append([]byte(nil), script...)
	rpc.outputs[feePoint] = feeOutput
	rpc.plain = append(rpc.plain, &indexerwire.TxOutputInfo{
		OutPoint: feePoint, Value: 100_000, PkScript: append([]byte(nil), script...),
	})
	if _, err := sender.RefreshRGB11State(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, err := sender.GetRGB11State()
	if err != nil || state == nil || !rgbFaultHasAsset(state.AvailableAssets, a.AssetName) ||
		!rgbFaultHasAsset(state.AvailableAssets, b.AssetName) {
		t.Fatalf("dual RGB11 baseline is not available: state_present=%t err=%v", state != nil, err)
	}
	return &rgbFaultFixture{sender: sender, recipient: recipient, a: a, b: b,
		aPoint: aPoint, bPoint: bPoint, evidence: evidence, rpc: rpc}
}

func rgbFaultHasAsset(assets indexer.TxAssets, name indexer.AssetName) bool {
	for _, asset := range assets {
		if asset.Name == name && asset.Amount.Sign() > 0 {
			return true
		}
	}
	return false
}

func (f *rgbFaultFixture) breakB(t *testing.T, kind string) (string, []byte, []byte) {
	t.Helper()
	key := "rgb11-" + f.sender.rgbManager.rgb11ScopeKey() + "-"
	switch kind {
	case "output":
		key += "output-" + f.bPoint
	case "receipt":
		proof, err := f.sender.rgbManager.projectionStore.LoadProof(f.bPoint, f.b.AssetName)
		if err != nil {
			t.Fatal(err)
		}
		key += "validation-" + proof.ConsignmentHash
	default:
		key += "proof-" + f.bPoint + "-" + f.b.AssetName.String()
	}
	original, err := f.sender.db.Read([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	damaged := []byte{0xff, 0x00, 0xff}
	if kind == "binding" || kind == "seal" {
		proof, err := f.sender.rgbManager.projectionStore.LoadProof(f.bPoint, f.b.AssetName)
		if err != nil || proof == nil {
			t.Fatalf("cannot read exact local proof: %v", err)
		}
		field := proof.ValidationHash
		if kind == "seal" {
			field = proof.SealCommitment
		}
		if field == "" || bytes.Count(original, []byte(field)) != 1 {
			t.Fatalf("cannot target exact proof field %s", kind)
		}
		damaged = bytes.Replace(original, []byte(field), []byte(strings.Repeat("0", len(field))), 1)
	}
	if err := f.sender.db.Write([]byte(key), damaged); err != nil {
		t.Fatal(err)
	}
	return key, append([]byte(nil), original...), append([]byte(nil), damaged...)
}

func (f *rgbFaultFixture) observeProofFault(t *testing.T, key string, original, damaged []byte) {
	t.Helper()
	stored, err := f.sender.db.Read([]byte(key))
	if err != nil || bytes.Equal(stored, original) || !bytes.Equal(stored, damaged) {
		t.Fatalf("fixture target record did not change as expected: %v", err)
	}
	state, err := f.sender.GetRGB11State()
	if err != nil || state == nil || state.ConsistencyStatus != "broken" {
		t.Fatalf("detailed state did not observe the carrier fault: state_present=%t err=%v", state != nil, err)
	}
	for _, fault := range f.sender.rgbManager.rgb11ScopeState().ProofFaults {
		if fault.OutPoint == f.bPoint {
			return
		}
	}
	t.Fatal("detailed state did not report the intended carrier")
}

func TestRGBFaultIndependentSend(t *testing.T) {
	for _, kind := range []string{"binding", "decode", "seal", "output", "receipt"} {
		t.Run(kind, func(t *testing.T) {
			f := newRGBFaultFixture(t, false)
			ctx := context.Background()
			lockKey := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, f.bPoint))
			beforeLock, err := f.sender.db.Read(lockKey)
			if err != nil {
				t.Fatal(err)
			}
			key, original, damaged := f.breakB(t, kind)
			if kind == "output" || kind == "receipt" {
				f.sender.rgbManager.invalidateL1AssetView()
				if err := f.sender.restoreLocalRGB11CarrierLocks(f.sender.localRGB11Accounts()); err != nil {
					t.Fatalf("cold restore rejected an independently protected B fault: %v", err)
				}
				if err := f.sender.rgbManager.rebuildRGB11Locks(); err != nil {
					t.Fatalf("explicit rebuild rejected independent carriers: %v", err)
				}
			} else {
				f.observeProofFault(t, key, original, damaged)
			}
			if _, err := f.sender.RefreshRGB11State(ctx); err == nil {
				t.Fatal("damaged asset B was not reported")
			}
			state, err := f.sender.GetRGB11State()
			if err != nil || state == nil || !rgbFaultHasAsset(state.AvailableAssets, f.a.AssetName) ||
				rgbFaultHasAsset(state.AvailableAssets, f.b.AssetName) {
				t.Fatalf("B damage contaminated independent A: state_present=%t err=%v", state != nil, err)
			}
			if amount, _ := state.PendingAssets.Find(&f.b.AssetName); amount != nil {
				t.Fatal("damaged B proof or output supplied an unverified pending amount")
			}
			localAssets, err := f.sender.rgbManager.localL1AssetView()
			if err != nil {
				t.Fatal(err)
			}
			if _, amount := localAssets.forScript(nil).Balance(f.b.AssetName, nil); amount != nil {
				t.Fatal("generic asset view published an unverified amount for damaged B")
			}
			rows, err := f.sender.indexedTickerOutputs(f.sender.GetWallet().GetAddress(), &f.a.AssetName)
			if err != nil || len(rows) != 1 || rows[0].OutPoint != f.aPoint {
				t.Fatalf("ticker listing lost healthy A alongside damaged B: %+v %v", rows, err)
			}
			lock := f.sender.utxoLockerL1.GetLockedUtxoList()[f.bPoint]
			if !isRGB11CarrierLock(lock) {
				t.Fatal("damaged carrier lost its UTXO protection")
			}
			view, err := f.sender.GetRGBView()
			if err != nil {
				t.Fatal(err)
			}
			damageLabeled := false
			for _, row := range view.Locks {
				if row.Damaged && row.Outpoint != f.bPoint {
					t.Fatal("damage label escaped the carrier")
				}
				damageLabeled = damageLabeled || row.Damaged && row.Outpoint == f.bPoint
			}
			if !damageLabeled {
				t.Fatal("damaged carrier was not labeled")
			}
			if _, err := f.sender.rgbManager.getL1TxOutput(f.bPoint); !errors.Is(err, ErrRGB11Inconsistent) {
				t.Fatalf("damaged carrier did not fail closed in the L1 overlay: %v", err)
			}
			// A visible balance alone is insufficient. Exercise the same public
			// prepare, recipient validation, signing and broadcast path as PWA.
			beforeGeneration := rgb11LocalModuleForTest(t, f.sender).Generation
			invoice, err := f.recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
				Mode: "witness", TransportMode: "out-of-band", ContractID: f.a.ContractID,
				AmountRaw: "10000", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := f.sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{
				Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
			})
			if err != nil {
				t.Fatalf("independent A could not prepare an actual send: %v", err)
			}
			for _, point := range prepared.State.InputOutPoints {
				if point == f.bPoint {
					t.Fatal("asset B was consumed as a carrier or fee input")
				}
			}
			if _, err := f.recipient.PrepareRGB11Consignment(ctx, invoice.RequestID,
				[]byte(prepared.RecipientConsignment)); err != nil {
				t.Fatal(err)
			}
			txid, err := f.sender.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
			if err != nil || txid != prepared.TxID {
				t.Fatalf("independent A did not broadcast: txid=%s err=%v", txid, err)
			}
			var witness wire.MsgTx
			if witness.Deserialize(bytes.NewReader(f.evidence.broadcasted)) != nil ||
				!witness.HasWitness() || witness.TxHash().String() != txid || f.evidence.broadcastCount != 1 {
				t.Fatal("actual signed witness was not broadcast exactly once")
			}
			for _, input := range witness.TxIn {
				if input.PreviousOutPoint.String() == f.bPoint {
					t.Fatal("signed witness spent asset B")
				}
			}
			id, err := f.sender.RGB11WalletID()
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.sender.rgbManager.exportRGB11WalletSnapshot(id); err == nil {
				t.Fatal("incomplete backup was reported complete after A sent")
			}
			module := rgb11LocalModuleForTest(t, f.sender)
			if module.Generation <= beforeGeneration || module.Generation <= module.Confirmed {
				t.Fatal("A mutation lost its pending backup generation")
			}
			stored, err := f.sender.db.Read([]byte(key))
			if err != nil || !bytes.Equal(stored, damaged) {
				t.Fatal("isolation changed or discarded the original damaged record")
			}
			if kind == "output" || kind == "receipt" {
				afterLock, err := f.sender.db.Read(lockKey)
				if err != nil || !bytes.Equal(beforeLock, afterLock) {
					t.Fatal("an untrusted output body changed the original Locker bytes")
				}
			}
		})
	}
}

func TestRGBFaultColdBatchProtectsOnlyDamagedCarrier(t *testing.T) {
	f := newRGBFaultFixture(t, false)
	// Install a fresh registry as on restart. The cold worker must derive its
	// exact inventory from persisted local rows, not the former RAM view.
	f.sender.rgbManager.scopeStates = newRGB11ScopeStateRegistry()
	key, _, raw := f.breakB(t, "decode")
	accounts := f.sender.localRGB11Accounts()
	if err := f.sender.restoreLocalRGB11CarrierLocks(accounts); err != nil {
		t.Fatalf("known damaged proof prevented local wallet startup: %v", err)
	}
	batch, restoreColdSource := withRGB11SummaryColdIndexer(f.sender, f.evidence.rgb11FlowEvidence)
	f.sender.startRGB11ColdCheck(accounts)
	f.sender.rgbManager.scopeStates.reconciliationWG.Wait()
	restoreColdSource()
	if len(batch.requests) != 1 || !reflect.DeepEqual(batch.requests[0], []string{f.aPoint}) {
		t.Fatalf("cold verification was not one batch for the healthy carrier: %v", batch.requests)
	}
	state, err := f.sender.GetRGB11State()
	if err != nil || state == nil || !rgbFaultHasAsset(state.AvailableAssets, f.a.AssetName) ||
		rgbFaultHasAsset(state.AvailableAssets, f.b.AssetName) {
		t.Fatalf("wrong availability after cold verification: state present=%t err=%v", state != nil, err)
	}
	stored, err := f.sender.db.Read([]byte(key))
	if err != nil || !bytes.Equal(stored, raw) || !f.sender.utxoLockerL1.IsLocked(f.bPoint) {
		t.Fatal("cold verification altered the damaged record or removed its lock")
	}
}

func TestRGBForkPreservesIsolatedFault(t *testing.T) {
	f := newRGBFaultFixture(t, false)
	ctx := context.Background()
	manager := f.sender
	probe := &rgb11L1MonitorEvidence{BitcoinEvidenceProvider: f.evidence}
	manager.rgbManager.evidence = probe
	chain := &rgb11L1MonitorIndexer{height: 10, hashes: rgb11MonitorHashes("fault-fork-", 10)}
	manager.l1IndexerClient = NewIndexerRPCClientMgr()
	manager.l1IndexerClient.Set(chain)
	if err := manager.handleRGB11L1MonitorTick(ctx); err != nil {
		t.Fatal(err)
	}
	key, _, damaged := f.breakB(t, "decode")
	healthy := allocationOutpointTxID(f.aPoint)
	chain.hashes[10] = "fault-replacement"
	f.evidence.setStatus(healthy, rgb11wallet.BitcoinTxStatus{TxID: healthy, Confirmed: true,
		Confirmations: 1, BlockHeight: 10, BlockHash: chain.hashes[10]})
	if err := manager.handleRGB11L1MonitorTick(ctx); err != nil {
		t.Fatalf("protected B fault prevented healthy A from recovering: %v", err)
	}
	proof, err := manager.rgbManager.projectionStore.LoadProof(f.aPoint, f.a.AssetName)
	if err != nil || proof == nil || proof.Confirmations != 1 {
		t.Fatalf("healthy A was not updated: %+v %v", proof, err)
	}
	checkpoint, err := manager.rgbManager.loadRGB11L1MonitorCheckpoint()
	if err != nil || checkpoint.Tip.Hash != chain.hashes[10] || manager.rgbManager.requireRGB11CurrentL1Branch() != nil {
		t.Fatalf("healthy A could not advance the scoped checkpoint and signing gate: %+v %v", checkpoint, err)
	}
	stored, err := manager.db.Read([]byte(key))
	lock := manager.utxoLockerL1.GetLockedUtxoList()[f.bPoint]
	if err != nil || !bytes.Equal(stored, damaged) || !isRGB11ExactCarrierMarker(lock) ||
		probe.pairs[allocationOutpointTxID(f.bPoint)] != 0 {
		t.Fatal("fork recovery changed or looked up quarantined B, or removed its protection")
	}
}

// Set the matching synthetic chain facts without changing the transaction or projection.
func setRGBFaultForkPlacement(t *testing.T, evidence *rgb11AddressEvidence, rpc *rgb11FlowIndexer,
	chain *rgb11L1MonitorIndexer, point string, height int) {
	t.Helper()
	txid := allocationOutpointTxID(point)
	hash := chain.hashes[height]
	depth := int64(chain.height - height + 1)
	output := rpc.outputs[point]
	if hash == "" || depth < 1 || output == nil {
		t.Fatal("fixture lacks a confirmed carrier at the requested block")
	}
	evidence.mu.Lock()
	utxo := evidence.utxos[point]
	if utxo != nil {
		utxo.Confirmations = depth
	}
	evidence.mu.Unlock()
	if utxo == nil {
		t.Fatal("fixture lacks matching UTXO evidence")
	}
	evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true,
		Confirmations: depth, BlockHeight: int64(height), BlockHash: hash})
	_, txIndex, vout := indexer.FromUtxoId(output.UtxoId)
	output.UtxoId = indexer.ToUtxoId(height, txIndex, vout)
	for _, candidate := range rpc.plain {
		if candidate.OutPoint == point {
			candidate.UtxoId = output.UtxoId
			return
		}
	}
	t.Fatal("fixture lacks the matching indexer outpoint")
}

func TestRGBForkKeepsCommonSpend(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stable, damaged bool
	}{
		{"common-chain", true, false}, {"displaced", false, false},
		{"damaged-common-chain", true, true}, {"damaged-displaced", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRGBFaultFixture(t, false)
			m := f.sender.rgbManager
			ctx := context.Background()
			height := int64(9)
			if !tc.stable {
				height = 10
			}
			hashes := rgb11MonitorHashes("old-", 10)
			var chain *rgb11L1MonitorIndexer
			if tc.name == "damaged-common-chain" {
				chain = &rgb11L1MonitorIndexer{height: 10, hashes: hashes}
				setRGBFaultForkPlacement(t, f.evidence, f.rpc, chain, f.aPoint, 1)
				setRGBFaultForkPlacement(t, f.evidence, f.rpc, chain, f.bPoint, 9)
				m.evidence = &rgbHistForkEvidence{
					rgb11L1MonitorEvidence: &rgb11L1MonitorEvidence{BitcoinEvidenceProvider: f.evidence},
					chain:                  chain,
				}
				// Record B's old inclusion through ordinary scoped verification.
				if _, err := m.refreshRGB11State(ctx, f.bPoint); err != nil {
					t.Fatalf("verify healthy B on the old branch: %v", err)
				}
				proof, err := m.projectionStore.LoadProof(f.bPoint, f.b.AssetName)
				if err != nil || proof == nil || proof.Confirmations != 2 {
					t.Fatalf("healthy B did not reach depth 2 on the old branch: %v", err)
				}
				height = 8
			}
			// The original applied-block path can retire a local STP carrier
			// without a wallet send journal. Its durable marker is the evidence.
			if _, err := m.applyRGB11CarrierObservations(ctx, rgb11CarrierObservation{f.aPoint: nil}, height, nil, false); err != nil {
				t.Fatal(err)
			}
			hashAt := func(height int64) (string, error) { return hashes[int(height)], nil }
			prior := RGB11L1ChainPoint{Height: 10, Hash: hashes[10]}
			if err := m.handleL1MonitorTick(ctx, prior, hashAt, nil); err != nil {
				t.Fatal(err)
			}
			var faultKey string
			var damaged []byte
			if tc.damaged {
				retired := *f
				retired.b, retired.bPoint = f.a, f.aPoint
				faultKey, _, damaged = retired.breakB(t, "decode")
				if f.sender.utxoLockerL1.GetLockedUtxoList()[f.aPoint] != nil {
					t.Fatal("fixture must leave confirmed-spent history without an active lock")
				}
			}
			hashes[10] = "new-10"
			other := allocationOutpointTxID(f.bPoint)
			if chain != nil {
				// Replace B's previous block above the common ancestor as well as the tip.
				hashes[9] = "new-9"
				setRGBFaultForkPlacement(t, f.evidence, f.rpc, chain, f.bPoint, 10)
			} else {
				f.evidence.setStatus(other, rgb11wallet.BitcoinTxStatus{TxID: other, Confirmed: true,
					Confirmations: 1, BlockHeight: 10, BlockHash: hashes[10]})
			}
			probe := &rgb11L1MonitorEvidence{BitcoinEvidenceProvider: f.evidence}
			if tc.stable {
				// The indexer omits the spender ID for mined transactions.
				f.evidence.mu.Lock()
				delete(f.evidence.utxos, f.aPoint)
				f.evidence.mu.Unlock()
				probe.BitcoinEvidenceProvider = &historicalUnknownSpendersEvidence{
					BitcoinEvidenceProvider: f.evidence, points: map[string]bool{f.aPoint: true},
				}
			}
			m.evidence = probe
			if chain != nil {
				m.evidence = &rgbHistForkEvidence{rgb11L1MonitorEvidence: probe, chain: chain}
			}
			replacement := RGB11L1ChainPoint{Height: 10, Hash: hashes[10]}
			err := m.handleL1MonitorTick(ctx, replacement, hashAt, nil)
			if (tc.stable && err != nil) || (!tc.stable && !errors.Is(err, errL1BranchRecoveryInProgress)) {
				t.Fatalf("unexpected recovery for a spend at %d: %v", height, err)
			}
			saved, err := m.loadRGB11L1MonitorCheckpoint()
			if err != nil || (saved.Tip == replacement) != tc.stable || probe.pairs[allocationOutpointTxID(f.aPoint)] != 0 {
				t.Fatalf("fork inferred a spender from the carrier producer or moved an unproved anchor: %+v %v", saved, err)
			}
			if tc.damaged {
				raw, err := f.sender.db.Read([]byte(faultKey))
				if err != nil || !bytes.Equal(raw, damaged) || f.sender.utxoLockerL1.GetLockedUtxoList()[f.aPoint] != nil {
					t.Fatal("fork rewrote or re-locked confirmed historical damage")
				}
				if tc.stable {
					proof, err := m.projectionStore.LoadProof(f.bPoint, f.b.AssetName)
					if err != nil || proof == nil || proof.Confirmations != 1 || m.requireRGB11CurrentL1Branch() != nil {
						t.Fatalf("damaged common-chain history blocked healthy proof: %+v %v", proof, err)
					}
					if chain != nil && probe.pairs[other] == 0 {
						t.Fatal("healthy B was not paired during fork reconciliation")
					}
				}
			}
		})
	}
}

func TestRGBFaultSharedCarrier(t *testing.T) {
	f := newRGBFaultFixture(t, true)
	key, original, damaged := f.breakB(t, "decode")
	f.observeProofFault(t, key, original, damaged)
	if _, err := f.sender.RefreshRGB11State(context.Background()); err == nil {
		t.Fatal("shared carrier damage was not reported")
	}
	state, err := f.sender.GetRGB11State()
	if err != nil || state == nil || rgbFaultHasAsset(state.AvailableAssets, f.a.AssetName) ||
		rgbFaultHasAsset(state.AvailableAssets, f.b.AssetName) {
		t.Fatalf("shared carrier remained available: state_present=%t err=%v", state != nil, err)
	}
	if _, _, _, _, _, _, err := f.sender.rgbManager.selectRGB11Allocations(f.a.ContractID, 1, 1); err == nil {
		t.Fatal("ordinary RGB selection spent a shared damaged carrier")
	}
	if inputs, err := (rgb11STPProtocol{}).PrepareInputs(f.sender, STPAssetInputRequest{
		Asset: &f.a.AssetName, Amount: indexer.NewDecimal(1, 0), Operation: STPOpLock,
	}); err == nil || inputs != nil && len(inputs.Inputs) != 0 {
		t.Fatal("STP selection spent a shared damaged carrier")
	}
	stored, err := f.sender.db.Read([]byte(key))
	if err != nil || !bytes.Equal(stored, damaged) || f.evidence.broadcastCount != 0 {
		t.Fatal("shared carrier refusal changed original data or broadcast")
	}
}

func TestRGBFaultReadFailureRecovery(t *testing.T) {
	f := newRGBFaultFixture(t, false)
	owner := f.sender
	runtime, database := owner.rgbManager, owner.db
	walletID, err := runtime.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := runtime.exportRGB11WalletSnapshot(walletID)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := owner.GetRGB11State()
	if err != nil || baseline == nil || !rgbFaultHasAsset(baseline.AvailableAssets, f.a.AssetName) ||
		!rgbFaultHasAsset(baseline.AvailableAssets, f.b.AssetName) {
		t.Fatalf("missing dual-asset baseline: %v", err)
	}
	wantAssets := baseline.AvailableAssets.Clone()
	scope := runtime.rgb11ScopeKey()
	beforeRaw := rgb11SnapshotRawDBRecords(t, database, scope)
	want := errors.New("temporary RGB scope read unavailable")
	fault := &rgb11SnapshotReadFailureDB{KVDB: database,
		prefix: []byte("rgb11-" + scope + "-"), failure: want}
	owner.db = fault
	owner.rgbManager, err = newRGB11Manager(owner, fault, owner.utxoLockerL1, f.evidence)
	if err != nil {
		t.Fatal(err)
	}
	owner.rgbManager.scopeStates = runtime.scopeStates
	if err := owner.rgbManager.selectRGB11Scope(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.db, owner.rgbManager = database, runtime })
	faultRuntime := owner.rgbManager
	published, err := faultRuntime.publishedView()
	if err != nil || published == nil {
		t.Fatalf("the switched store must start with the previously published RGB scope: %v", err)
	}
	// Check the post-retry publication before cleanup restores the original manager.
	defer func() {
		if t.Failed() {
			return
		}
		view, err := faultRuntime.publishedView()
		if owner.rgbManager != faultRuntime || err != nil || view == nil || view == published {
			t.Errorf("retry did not publish a fresh view in the same runtime: %v", err)
		}
	}()
	fault.armed = true
	// Retire the existing publication so Refresh reads through the armed store.
	owner.rgbManager.invalidateL1AssetScope(scope)
	_, refreshErr := owner.RefreshRGB11State(context.Background())
	if fault.hits == 0 || !errors.Is(refreshErr, want) {
		t.Fatalf("unlocatable DB failure did not fire with its cause: hits=%d err=%v", fault.hits, refreshErr)
	}
	if _, err := faultRuntime.publishedView(); !errors.Is(err, errL1ViewUnpublished) {
		t.Fatalf("replacement store published an index while unreadable: %v", err)
	}
	refreshHits := fault.hits
	state, err := owner.GetRGB11State()
	if fault.hits <= refreshHits || !errors.Is(err, want) || state != nil {
		t.Fatalf("Get must report its own failed read without a state: hits=%d->%d state_present=%t err=%v",
			refreshHits, fault.hits, state != nil, err)
	}
	// Only restore DB readability; keep the runtime that observed the failure.
	fault.armed = false
	state, err = owner.GetRGB11State()
	if err != nil || state == nil || !wantAssets.Equal(state.AvailableAssets) {
		t.Fatalf("read recovery did not restore both original balances: %v", err)
	}
	after, _, err := owner.rgbManager.exportRGB11WalletSnapshot(walletID)
	if err != nil || !reflect.DeepEqual(before, after) ||
		!reflect.DeepEqual(beforeRaw, rgb11SnapshotRawDBRecords(t, owner.db, scope)) {
		t.Fatalf("read failure modified durable records: %v", err)
	}
	refreshed, err := owner.RefreshRGB11State(context.Background())
	if err != nil || refreshed == nil || refreshed.Unresolved != 0 || len(refreshed.Inconsistent) != 0 {
		t.Fatalf("revalidation did not complete: result=%+v err=%v", refreshed, err)
	}
	state, err = owner.GetRGB11State()
	if err != nil || state == nil || state.ConsistencyStatus != "ok" || !wantAssets.Equal(state.AvailableAssets) {
		t.Fatalf("revalidated state did not restore both original balances: %v", err)
	}
	if f.evidence.broadcastCount != 0 {
		t.Fatalf("read recovery broadcast %d transactions", f.evidence.broadcastCount)
	}
}

func TestRGB11ColdObservationRejectsOnlyWrongCarrierAndAllowsSiblingSend(t *testing.T) {
	f := newRGBFaultFixture(t, false)
	ctx := context.Background()
	observed := make(rgb11CarrierObservation)
	points := []string{f.aPoint, f.bPoint}
	for _, point := range points {
		value, err := f.evidence.GetUTXO(point)
		if err != nil || value == nil {
			t.Fatalf("load authentic carrier evidence: %v", err)
		}
		observed[point] = value
	}
	// The service says A's Bitcoin value differs. This must not corrupt the
	// validated allocation or prevent B from using the existing signing path.
	observed[f.aPoint].Value++
	store := f.sender.rgbManager.projectionStore
	before, err := store.LoadProof(f.aPoint, f.a.AssetName)
	if err != nil || before.Confirmations < 1 {
		t.Fatalf("source A starts unresolved: %v", err)
	}
	status, err := f.sender.rgbManager.applyRGB11ColdRows(ctx, points, observed, nil)
	if err != nil || status != "partial" {
		t.Fatalf("apply attributed contradiction: %q %v", status, err)
	}
	f.sender.rgbManager.scopeStates.setColdCarrierCheck(f.sender.rgbManager.rgb11ScopeKey(), status)
	after, err := store.LoadProof(f.aPoint, f.a.AssetName)
	if err != nil || after.Confirmations != 0 || after.Status != "valid" || after.OperationID != before.OperationID ||
		after.ConsignmentHash != before.ConsignmentHash || !f.sender.utxoLockerL1.IsLocked(f.aPoint) {
		t.Fatalf("observation changed/dropped A's proof or lock: %+v err=%v", after, err)
	}
	state, err := f.sender.GetRGB11State()
	if err != nil || state == nil || rgbFaultHasAsset(state.AvailableAssets, f.a.AssetName) ||
		!rgbFaultHasAsset(state.AvailableAssets, f.b.AssetName) {
		t.Fatalf("contradiction escaped point A: %+v, %v", state, err)
	}
	invoice, err := f.recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: f.b.ContractID,
		AmountRaw: "1000", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := f.sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{
		Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, point := range prepared.State.InputOutPoints {
		if point == f.aPoint {
			t.Fatal("healthy carrier used the unverifiable carrier as a fee")
		}
	}
	if _, err := f.recipient.PrepareRGB11Consignment(ctx, invoice.RequestID, []byte(prepared.RecipientConsignment)); err != nil {
		t.Fatal(err)
	}
	if txid, err := f.sender.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID}); err != nil || txid != prepared.TxID {
		t.Fatalf("healthy carrier did not sign and broadcast: %s %v", txid, err)
	}
}

func TestRGB11ColdObservationRejectsUnattributedBatchFailures(t *testing.T) {
	points := []string{"a", "b"}
	observed := rgb11CarrierObservation{"b": &rgb11wallet.BitcoinUTXO{OutPoint: "b"}}
	temporary := errors.New("point a temporarily unavailable")
	if _, err := classifyRGB11ColdRows(points, observed, temporary); !errors.Is(err, temporary) {
		t.Fatalf("untrusted partial batch was accepted: %v", err)
	}
	if _, err := classifyRGB11ColdRows(points, observed, nil); err == nil {
		t.Fatal("missing row was mistaken for an attributable error")
	}
	rows := &rgb11UnavailableUTXORows{points: map[string]error{"a": temporary}, first: temporary}
	accepted, err := classifyRGB11ColdRows(points, observed, rows)
	if err != nil || !errors.Is(accepted["a"], temporary) || accepted["b"] != nil {
		t.Fatalf("structurally complete partial batch was not isolated: %v %v", accepted, err)
	}
}

func TestRGBFaultUnknownOutputAndMissingProtectionStayClosed(t *testing.T) {
	for _, variant := range []string{"unknown-outpoint", "missing-durable-lock", "ordinary-fee-lease"} {
		t.Run(variant, func(t *testing.T) {
			f := newRGBFaultFixture(t, false)
			if variant == "unknown-outpoint" {
				key := "rgb11-" + f.sender.rgbManager.rgb11ScopeKey() + "-output-" +
					l1CarrierFixturePoint(100, "not a wallet carrier").Hash + ":0"
				if err := f.sender.db.Write([]byte(key), []byte{0xff}); err != nil {
					t.Fatal(err)
				}
			} else {
				f.breakB(t, "output")
				key := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, f.bPoint))
				if err := f.sender.db.Delete(key); err != nil {
					t.Fatal(err)
				}
				if variant == "ordinary-fee-lease" {
					raw, err := EncodeToBytes(&LockedUtxo{Reason: sdkcommon.UtxoLockRGBPending, ReservationID: "ordinary-fee-input"})
					if err != nil {
						t.Fatal(err)
					}
					if err := f.sender.db.Write(key, raw); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.sender.rgbManager.invalidateL1AssetView()
			if err := f.sender.restoreLocalRGB11CarrierLocks(f.sender.localRGB11Accounts()); err == nil {
				t.Fatal("unknown ownership or absent durable carrier protection must not pass cold restore")
			}
		})
	}
}

func TestRGBFaultUsesExactPersistedPrivateChannelOwner(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	f.manager.rgbManager.scopeStates.stopReconciliations()
	local := f.manager.wallet
	peer, _ := btcec.PrivKeyFromBytes([]byte{49})
	redeem, script, err := GetP2WSHscript(local.GetPaymentPubKey().SerializeCompressed(), peer.PubKey().SerializeCompressed())
	if err != nil {
		t.Fatal(err)
	}
	id, err := AddrFromPkScript(script)
	if err != nil {
		t.Fatal(err)
	}
	stored := NewChannelInDB()
	stored.ChannelId, stored.Address, stored.Status = id, id, CS_CLOSED
	stored.LocalWalletId, stored.LocalChanCfg.WalletId = local.GetId(), local.GetSubAccount()
	stored.LocalChanCfg.PaymentKey, stored.RemoteChanCfg.PaymentKey = local.GetPaymentPubKey(), peer.PubKey()
	stored.RedeemScript = redeem
	binding := &rgb11wallet.CarrierBinding{
		DerivationIndex: local.GetSubAccount(), LogicalAddress: local.GetAddress(), ActualPkScript: script,
		CommitmentMethod: "genesis",
	}
	write := func() {
		t.Helper()
		raw, err := EncodeToBytes(stored)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.manager.db.Write([]byte(GetChannelKey(id)), raw); err != nil {
			t.Fatal(err)
		}
	}
	accepts := func() bool {
		// Wallet cold unlock already holds this lock, and the remote peer
		// for this saved private channel is deliberately not configured.
		f.manager.mutex.Lock()
		defer f.manager.mutex.Unlock()
		return f.manager.rgbManager.ownsRGB11DamagedCarrier(binding)
	}
	if accepts() {
		t.Fatal("unknown script acted as owned custody without a local channel record")
	}
	write()
	if !accepts() {
		t.Fatal("exact durable private channel of a non-current peer did not identify custody")
	}
	stored.LocalChanCfg.WalletId++
	write()
	if accepts() {
		t.Fatal("channel record with wrong local account was accepted")
	}
	stored.LocalChanCfg.WalletId--
	stored.RedeemScript = []byte{0x51}
	write()
	if accepts() {
		t.Fatal("channel record with changed redeem script was accepted")
	}
}
