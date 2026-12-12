package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	swire "github.com/sat20-labs/satoshinet/wire"
)

func TestRGB11DepositHandoffFlushesRealProjectionWithAccountMetadata(t *testing.T) {
	f := newRGB11RawFixture(t, false)
	owner, runtime := f.manager, f.manager.rgbManager
	owner.cfg = &sdkcommon.Config{Mode: SERVER_NODE, Chain: "testnet"}
	parent := l1CarrierFixturePoint(100, "RGB account-commit parent")
	block := l1CarrierFixturePoint(101, "RGB account-commit block")
	if err := owner.SaveBlockMonitorProgress(true, int(parent.Height), parent.Hash, 7); err != nil {
		t.Fatal(err)
	}
	point := f.source
	key, raw := rgb11DepositKey("receive", point), []byte("immutable already verified receive")
	if err := owner.utxoLockerL1.putWithProtectedInputs(key, raw, map[string]struct{}{point: {}}); err != nil {
		t.Fatal(err)
	}
	initial := f.local(t)
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(initial.ProjectionRecords)
	if err != nil || len(proofs) != 1 || proofs[0].OutPoint != point {
		t.Fatalf("need one real issued allocation: %+v %v", proofs, err)
	}
	outputs, err := rgb11wallet.OutputsFromProjectionSnapshot(initial.ProjectionRecords)
	if err != nil || outputs[point] == nil {
		t.Fatalf("real carrier missing: %v", err)
	}
	next := *initial
	next.ProjectionRecords, err = rgb11wallet.UpdateProjectionSnapshotProofs(initial.ProjectionRecords,
		[]rgb11wallet.SnapshotProofUpdate{{OutPoint: point, AssetName: proofs[0].AssetName, Status: proofs[0].Status,
			Confirmations: proofs[0].Confirmations + 1}})
	if err != nil || !rgb11SnapshotChanged(initial, &next) {
		t.Fatalf("fixture must stage genuine changed projection metadata: %v", err)
	}
	observed := make(chan *l1ApplyObligation, 1)
	dkvs := owner.ensureDKVSManager()
	dkvs.setStatusCallback(func() {
		// StageAccountChange notifies synchronously even in this Core
		// fixture. It must see Status after the atomic publish, not
		// reenter Status/Locker while the completion still owns them.
		owner.status.RLock()
		state := cloneL1ApplyObligation(owner.status.L1PendingEffects)
		owner.status.RUnlock()
		select {
		case observed <- state:
		default:
		}
	})
	defer dkvs.setStatusCallback(nil)
	view, err := owner.l1PublicationViewLocked()
	if err != nil {
		t.Fatal(err)
	}
	source := &RGB11ChannelSource{Version: 1, ChannelID: "fixture channel", Output: outputs[point], PublicProof: []byte("fixture source")}
	h := &rgb11DepositHandoff{obligation: l1ApplyObligation{Block: block, ParentHash: parent.Hash}, view: view,
		scope: runtime.rgb11ScopeKey(), channel: source.ChannelID, contractURL: "fixture contract", receiptKey: key,
		receipt: raw, sourceMaterial: source, outpoint: point, witness: []byte("verified Bitcoin witness")}
	ctx := context.WithValue(context.Background(), rgb11DepositHandoffKey{}, h)
	done := make(chan error, 1)
	go func() {
		done <- runtime.importRGB11ReservationSnapshotWithMutation(ctx, &next, nil, map[string]string{point: sdkcommon.UtxoLockRGB},
			nil, ctx.Err, initial, true, &rgb11ResolvedRecoveryProjection{preserveFaults: true}, nil)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("actual projection/metadata commit is blocked on its own lock")
	}
	select {
	case state := <-observed:
		if state == nil || state.Block != block {
			t.Fatalf("account observer saw a partial publication: %+v", state)
		}
	default:
		t.Fatal("test did not actually stage and finish account metadata")
	}
	updated := f.local(t)
	if !reflect.DeepEqual(next.ProjectionRecords, updated.ProjectionRecords) ||
		loadStatusFromDB(owner.db).L1PendingEffects == nil || owner.status.SyncHeightL1 != int(parent.Height) {
		t.Fatal("projection, protected receipt and Core obligation were not atomically published without advancing ACK")
	}
}

func TestRGB11DepositHandoffKeepsExactReceiveAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	parent := l1CarrierFixturePoint(99, "unmodified Core checkpoint")
	previous := &wire.OutPoint{Index: 14}
	block, raw := l1CarrierFixtureBlock(t, parent, previous, 1)
	replacement, alternative := l1CarrierFixtureBlock(t, parent, previous, 2)
	parse := func(raw string) *btcutil.Block {
		t.Helper()
		data, err := hex.DecodeString(raw)
		if err != nil {
			t.Fatal(err)
		}
		result, err := btcutil.NewBlockFromBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	tx := parse(raw).MsgBlock().Transactions[0]
	point := wire.OutPoint{Hash: tx.TxHash(), Index: 0}
	face := indexer.NewTxOutput(tx.TxOut[point.Index].Value)
	face.OutPointStr = point.String()
	key, receive := rgb11DepositKey("receive", point.String()), []byte("immutable exact receive bytes")
	cfg := &sdkcommon.Config{Mode: SERVER_NODE, Chain: "testnet"}

	for _, name := range []string{"ack", "replacement", "same-checkpoint-aba", "wrong-output", "wrong-receipt", "foreign-lock", "apply-failed"} {
		t.Run(name, func(t *testing.T) {
			database := newMemoryKVDB()
			restart := func() *Manager {
				locker := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
				if err := locker.Init(); err != nil {
					t.Fatal(err)
				}
				return &Manager{db: database, utxoLockerL1: locker, status: loadStatusFromDB(database), cfg: cfg}
			}
			owner := restart()
			if err := owner.SaveBlockMonitorProgress(true, int(parent.Height), parent.Hash, 7); err != nil {
				t.Fatal(err)
			}
			other := wire.OutPoint{Hash: point.Hash, Index: 1}
			protect := point.String()
			if name == "wrong-output" {
				protect = other.String()
			}
			rawReceive := receive
			if name == "wrong-receipt" {
				rawReceive = []byte("different receipt")
			}
			locker := owner.utxoLockerL1
			if err := locker.putWithProtectedInputs(key, rawReceive, map[string]struct{}{protect: {}}); err != nil {
				t.Fatal(err)
			}
			if name == "foreign-lock" {
				if err := locker.LockUtxo(point.String(), sdkcommon.UtxoLockManual); err != nil {
					t.Fatal(err)
				}
			}
			view, err := owner.l1PublicationViewLocked()
			if err != nil {
				t.Fatal(err)
			}
			handoff := &rgb11DepositHandoff{obligation: l1ApplyObligation{Block: block, ParentHash: parent.Hash},
				view: view, receiptKey: key, receipt: receive, outpoint: point.String(), scope: "fixture",
				contractURL: "public/fixture", witness: []byte(raw), sourceMaterial: &RGB11ChannelSource{Output: face}}
			if name == "same-checkpoint-aba" {
				if err := owner.RewindL1State(parent.Height); err != nil {
					t.Fatal(err)
				}
			}
			write := func() error {
				batch, err := NewAtomicWriteBatch(database)
				if err != nil {
					return err
				}
				defer batch.Close()
				lock, err := locker.stageRGB11LockReasonsForDeposit(batch, map[string]string{point.String(): sdkcommon.UtxoLockRGB}, nil, nil, handoff)
				if err != nil {
					return err
				}
				finish, err := handoff.stageFrontier(&rgb11Manager{Manager: owner}, batch, true)
				if err != nil {
					lock(false)
					return err
				}
				err = batch.Flush()
				finish(err == nil)
				lock(err == nil)
				return err
			}
			before := locker.GetLockedUtxoList()
			err = write()
			switch name {
			case "same-checkpoint-aba", "wrong-output", "wrong-receipt", "foreign-lock":
				if err == nil || owner.status.L1PendingEffects != nil || !reflect.DeepEqual(before, locker.GetLockedUtxoList()) ||
					(name == "same-checkpoint-aba" && !errors.Is(err, errRGB11StaleLocal)) {
					t.Fatalf("a stale/disputed deposit staged any protection or L1 effect: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			owner = restart()
			saved := owner.status.L1PendingEffects
			if row := owner.utxoLockerL1.GetLockedUtxoList()[point.String()]; row == nil || face.Value() <= 0 || row.Value != face.Value() {
				t.Fatal("first durable deposit lock did not retain the verified BTC value")
			}
			if saved == nil || saved.Block != block || len(saved.Proofs) != 1 ||
				owner.status.SyncHeightL1 != int(parent.Height) || !owner.utxoLockerL1.IsLocked(point.String()) {
				t.Fatalf("deposit protection and effect were not durable without advancing Core: %+v", saved)
			}
			savedReceive, err := database.Read(key)
			if err != nil || !bytes.Equal(savedReceive, receive) {
				t.Fatal("prepared deposit evidence changed")
			}
			if err := owner.SaveBlockMonitorProgress(true, int(block.Height), block.Hash, 7); err == nil {
				t.Fatal("an attempted deposit without local block application was acknowledged")
			}
			if name == "replacement" {
				if err := owner.BeginL1BranchRecovery(int(block.Height), block.Hash, replacement.Hash); err != nil {
					t.Fatal(err)
				}
				if err := owner.RewindL1State(parent.Height); err != nil {
					t.Fatal(err)
				}
				if err := owner.SaveL1BranchRollback(int(parent.Height), parent.Hash, 7); err != nil {
					t.Fatal(err)
				}
				owner = restart()
				fork, actual := owner.coreL1BranchState()
				if owner.status.L1PendingEffects != nil || actual != parent || fork == nil || !fork.RolledBack ||
					fork.OldTip != block || fork.ConflictingHash != replacement.Hash ||
					!errors.Is(owner.requireCoreL1Branch(), errL1BranchRecoveryInProgress) {
					t.Fatalf("replacement did not promote an un-ACKed deposit into real recovery: %+v %s", fork, actual)
				}
				return
			}
			if err := owner.CheckL1BlockForCheckpoint(ctx, parse(alternative), replacement.Height); err != nil {
				t.Fatal(err)
			}
			if err := owner.SaveBlockMonitorProgress(true, int(block.Height), block.Hash, 7); err == nil {
				t.Fatal("application of a sibling block authorized this exact ACK")
			}
			if name == "apply-failed" {
				if err := owner.utxoLockerL1.LockUtxo(previous.String(), sdkcommon.UtxoLockRGB); err != nil {
					t.Fatal(err)
				}
			}
			err = owner.CheckL1BlockForCheckpoint(ctx, parse(raw), block.Height)
			if name == "apply-failed" {
				if err == nil || owner.SaveBlockMonitorProgress(true, int(block.Height), block.Hash, 7) == nil {
					t.Fatal("a failed physical-input application authorized ACK")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := owner.SaveBlockMonitorProgress(true, int(block.Height), block.Hash, 7); err != nil {
				t.Fatal(err)
			}
			owner = restart()
			_, actual := owner.coreL1BranchState()
			if owner.status.L1PendingEffects != nil || actual != block || !owner.utxoLockerL1.IsLocked(point.String()) {
				t.Fatalf("exact successful block did not atomically clear the application obligation: %s", actual)
			}
		})
	}
}

func TestOrdinaryCoreBlockDoesNotCreateDepositHandoff(t *testing.T) {
	parent := l1CarrierFixturePoint(4, "ordinary checkpoint")
	database := newMemoryKVDB()
	owner := &Manager{db: database, status: newDefaultStatus(), utxoLockerL1: NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN),
		cfg: &sdkcommon.Config{Mode: SERVER_NODE, Chain: "testnet"}}
	if err := owner.SaveBlockMonitorProgress(true, int(parent.Height), parent.Hash, 7); err != nil {
		t.Fatal(err)
	}
	point, raw := l1CarrierFixtureBlock(t, parent, &wire.OutPoint{Index: 4}, 7)
	b, err := hex.DecodeString(raw)
	if err != nil {
		t.Fatal(err)
	}
	block, err := btcutil.NewBlockFromBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.CheckL1BlockForCheckpoint(context.Background(), block, point.Height); err != nil {
		t.Fatal(err)
	}
	if err := owner.SaveBlockMonitorProgress(true, int(point.Height), point.Hash, 7); err != nil {
		t.Fatal(err)
	}
	out := wire.OutPoint{Hash: block.MsgBlock().Transactions[0].TxHash(), Index: 0}
	if owner.status.L1PendingEffects != nil || owner.utxoLockerL1.IsLocked(out.String()) {
		t.Fatal("ordinary block acquired RGB deposit state or a carrier lock")
	}
	if _, err := database.Read(rgb11DepositKey("receive", out.String())); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("ordinary block read or wrote a deposit receipt: %v", err)
	}
}

func TestRGB11PeerDepositDispatchRejectsReminedWitnessAndStaleLedger(t *testing.T) {
	parent := l1CarrierFixturePoint(70, "already consumed parent")
	input := &wire.OutPoint{Index: 17}
	a, _ := l1CarrierFixtureBlock(t, parent, input, 30)
	b, _ := l1CarrierFixtureBlock(t, parent, input, 31) // same transaction, different hash at the same height
	database := newMemoryKVDB()
	owner := &Manager{db: database, status: newDefaultStatus(), utxoLockerL1: NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN),
		cfg: &sdkcommon.Config{Mode: SERVER_NODE, Chain: "testnet"}}
	if err := owner.SaveBlockMonitorProgress(true, int(parent.Height), parent.Hash, 7); err != nil {
		t.Fatal(err)
	}
	outpoint := (wire.OutPoint{Index: 2}).String()
	receipt, witness := []byte("immutable prepared authorization"), []byte("exact same previously checked signed Bitcoin witness")
	key := rgb11DepositKey("receive", outpoint)
	if err := owner.utxoLockerL1.putWithProtectedInputs(key, receipt, map[string]struct{}{outpoint: {}}); err != nil {
		t.Fatal(err)
	}
	view, err := owner.l1PublicationViewLocked()
	if err != nil {
		t.Fatal(err)
	}
	h := rgb11DepositHandoff{obligation: l1ApplyObligation{Block: a, ParentHash: parent.Hash}, view: view,
		scope: "scope", contractURL: "contract", outpoint: outpoint, receipt: receipt, receiptKey: key, witness: witness}
	batch, err := NewAtomicWriteBatch(database)
	if err != nil {
		t.Fatal(err)
	}
	finish, err := h.stageFrontier(&rgb11Manager{Manager: owner}, batch, true)
	if err != nil {
		t.Fatal(err)
	}
	err = batch.Flush()
	finish(err == nil)
	batch.Close()
	if err != nil {
		t.Fatal(err)
	}
	anchor := swire.NewMsgTx(2)
	anchor.AddTxIn(&swire.TxIn{Sequence: swire.AnchorTxOutIndex, SignatureScript: []byte{0x01, 0x01}})
	anchor.AddTxOut(swire.NewTxOut(0, nil, []byte{0x6a}))
	var signed bytes.Buffer
	if err := anchor.Serialize(&signed); err != nil {
		t.Fatal(err)
	}
	d := &rgb11DepositDispatch{owner: owner, epoch: owner.l1CarrierReorgEpoch.Load(), block: a,
		identity: rgb11DepositHandoffIdentity(h.scope, h.contractURL, outpoint, receipt), digest: sha256.Sum256(witness),
		receipt: h, anchorID: anchor.TxID(), anchorRaw: signed.Bytes()}
	deal := &DealInfo{assetDepositDispatch: []func([]*swire.MsgTx) error{func(txs []*swire.MsgTx) error {
		return d.checkDispatch(int(a.Height), txs)
	}}}
	signedTxs := []*swire.MsgTx{anchor}
	if err := deal.CheckAssetDepositDispatch(signedTxs); err != nil {
		t.Fatalf("same actual H and witness must preserve the pre-ACK anchor path: %v", err)
	}
	d.block = b // the backend observed the identical witness re-mined in B
	if err := deal.CheckAssetDepositDispatch(signedTxs); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("same witness in a sibling hash authorized stale H_A data: %v", err)
	}
	d.block = a
	if err := d.checkDispatch(int(a.Height)+1, signedTxs); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("a different real ledger position borrowed old authorization: %v", err)
	}
	if err := owner.BeginL1BranchRecovery(int(a.Height), a.Hash, b.Hash); err != nil {
		t.Fatal(err)
	}
	if err := deal.CheckAssetDepositDispatch(signedTxs); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("previously valid peer acceptance survived a local fork before dispatch: %v", err)
	}
	if err := (&DealInfo{}).CheckAssetDepositDispatch(signedTxs); err != nil {
		t.Fatalf("a plain contract result acquired an RGB branch policy: %v", err)
	}
}
