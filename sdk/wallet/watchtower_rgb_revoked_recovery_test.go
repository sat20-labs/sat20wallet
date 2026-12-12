package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

// These are local boundary tests, not RGB consensus fixtures. A collector must
// reject a detached or malformed dedicated slot rather than silently omit it.
// The real RGB11 50/10 punishment integration supplies the positive proof.
func TestTowerRequiresRGB11Recovery(t *testing.T) {
	for _, scenario := range []string{"missing-proof", "foreign-parent", "missing-signature", "foreign-proof", "missing-child"} {
		t.Run(scenario, func(t *testing.T) {
			f, encoded := rgbRecoveryExchangeFixture(t)
			delete(f.channel.RemoteCommitment.AssetProofs, "rgb11")
			child, err := DecodeMsgTx(encoded[0])
			if err != nil {
				t.Fatal(err)
			}
			recovery := f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"]
			recovery.CommitTx = child
			txs := []*wire.MsgTx{child}
			switch scenario {
			case "missing-proof":
				recovery.AssetProofs = nil
			case "foreign-parent":
				child.TxIn[0].PreviousOutPoint.Hash[0]++
			case "missing-signature":
				child.TxIn[0].Witness[1] = nil
			case "foreign-proof":
				recovery.AssetProofs["rgb11"] = []byte("foreign RGB proof")
			case "missing-child":
				txs = []*wire.MsgTx{minimalPersistedCommitmentTx(95)}
			}
			tower := newWatchTower(f.manager, false)
			if _, err := tower.buildPunishmentAssetProofs(f.channel, f.channel.RemoteCommitment.CommitTx, txs); err == nil {
				t.Fatal("watchtower silently omitted an unbound RGB recovery obligation")
			}
			if tower.HasCommitTx(f.channel.RemoteCommitment.CommitTx.TxID()) {
				t.Fatal("rejected recovery became a punishment package")
			}
		})
	}
}

func TestSTPRGBUnverifiedRevocationCannotPublishRecovery(t *testing.T) {
	f, _ := rgbRecoveryExchangeFixture(t)
	facts, funding, oldParent, oldProof := rgb11ResvEvidenceFixture(t)
	ctx := context.Background()
	f.channel.ChannelId, f.channel.CommitHeight = facts.channelID, int(facts.height)
	f.channel.AssetEntropy = facts.entropy
	f.channel.RemoteCommitment.CommitTx = oldParent
	f.channel.RemoteCommitment.AssetProofs = map[string][]byte{"rgb11": bytes.Clone(oldProof)}
	facts.oldRemoteTxID, facts.oldRemoteProof = oldParent.TxID(), bytes.Clone(oldProof)
	if err := facts.useView().addLocallyConstructed(oldParent, oldProof); err != nil {
		t.Fatalf("capture exact old proof and its locally constructed parent: %v", err)
	}
	current, err := cloneSTPRecoveryChannel(f.channel)
	if err != nil {
		t.Fatal(err)
	}
	current.CommitHeight++
	current.RemoteCommitment.AuxiliaryRecovery = nil // current-main close never activates the old child
	facts.height++
	facts.active = nil // reuse the captured facts, now bound to the new agreement height
	currentParent := wire.NewMsgTx(oldParent.Version)
	currentParent.AddTxIn(wire.NewTxIn(&oldParent.TxIn[0].PreviousOutPoint, nil, nil))
	if _, err := rgb11wallet.ReserveChannelDBC(currentParent, 0); err != nil {
		t.Fatal(err)
	}
	currentParent.AddTxOut(wire.NewTxOut(oldParent.TxOut[1].Value-1, oldParent.TxOut[1].PkScript))
	step, err := rgb11wallet.BuildChannelStep(ctx, funding, currentParent, 0,
		[]rgb11wallet.ChannelAssignment{{OutputIndex: 1, Amount: funding[0].Amount}},
		rgb11wallet.ChannelContext{ChannelID: facts.channelID, Operation: "commit", Branch: "server",
			Height: facts.height, Entropy: facts.entropy, BitcoinNetwork: facts.network}, facts.useView())
	if err != nil {
		t.Fatalf("build independent current commitment evidence: %v", err)
	}
	currentPkg := &rgb11wallet.ChannelPackage{Version: 1, Funding: funding, Steps: []rgb11wallet.ChannelStep{*step}}
	currentProof, err := rgb11wallet.EncodeChannelPackage(currentPkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := facts.useView().addLocallyConstructed(currentParent, currentProof); err != nil {
		t.Fatalf("capture current private proof: %v", err)
	}
	current.RemoteCommitment.CommitTx = currentParent
	current.RemoteCommitment.AssetProofs = map[string][]byte{"rgb11": currentProof}
	if currentParent.TxID() == oldParent.TxID() {
		t.Fatal("revocation fixture did not construct a distinct current parent")
	}
	evidence := &ChannelReservationEvidence{protocol: "rgb11", state: facts}
	tower := newWatchTower(f.manager, false)
	f.manager.watchTower = tower
	spy := &stpAdmissionNoIOIndexer{}
	f.manager.l1IndexerClient = NewIndexerRPCClientMgr()
	f.manager.l1IndexerClient.Set(spy)
	secret, _ := btcec.PrivKeyFromBytes([]byte{31})
	wrong, _ := btcec.PrivKeyFromBytes([]byte{32})
	msg := &wwire.RevokeAndAck{NextRevKey: secret.PubKey().SerializeCompressed()}
	copy(msg.Revocation[:], wrong.Serialize())
	info := &RevocationInfo{Channel: current, OldChannel: f.channel, RemoteRevKey: secret.PubKey().SerializeCompressed(),
		ChannelEvidence: evidence}
	// Positive preconditions: both private views resolve independently, so
	// the result cannot be attributed to missing/foreign captured material.
	view, err := reservationAssetEvidenceView(info)
	currentView, ok := view.(*stpRGBEvidenceView)
	if err != nil || !ok {
		t.Fatalf("current commitment evidence is unavailable before the secret check: %v", err)
	}
	if _, err := rgb11wallet.ValidateChannelPackage(ctx, currentPkg, currentParent, currentView); err != nil || currentView.complete() != nil {
		t.Fatalf("current commitment proof is incomplete: %v", err)
	}
	prior, err := evidence.oldObligationView(f.channel)
	oldView, ok := prior.(*stpRGBEvidenceView)
	if err != nil || !ok {
		t.Fatalf("old commitment evidence is unavailable before the secret check: %v", err)
	}
	oldPkg, err := rgb11wallet.DecodeChannelPackage(oldProof)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rgb11wallet.ValidateChannelPackage(ctx, oldPkg, oldParent, oldView); err != nil || oldView.complete() != nil {
		t.Fatalf("old commitment proof is incomplete: %v", err)
	}

	before := snapshotRGB11ProjectionDB(t, f.db)
	if err := f.manager.ReceiveRevocation(info, msg); err == nil || !strings.Contains(err.Error(), "revocation key mismatch") {
		t.Fatalf("incorrect secret was not rejected after private evidence admission: %v", err)
	}
	if info.SignedPunishTx != nil || info.RemoteRev != nil || tower.HasCommitTx(oldParent.TxID()) || spy.calls != 0 {
		t.Fatal("unverified revocation published, sent, or scheduled a recovery package")
	}
	if _, err := loadSTPPunishRecord(f.db, f.channel.ChannelId, oldParent.TxID()); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("unverified revocation left a durable punishment record: %v", err)
	}
	if !reflect.DeepEqual(before, snapshotRGB11ProjectionDB(t, f.db)) {
		t.Fatal("unverified revocation changed persisted channel or recovery bytes")
	}
	for _, commitment := range []*ChannelCommitment{f.channel.RemoteCommitment, current.RemoteCommitment} {
		if txs := appendCommitmentOtherTxs(nil, commitment); len(txs) != 0 {
			t.Fatal("the default/current commitment package acquired a dormant RGB child")
		}
	}
}

// This test-only protocol exercises the existing per-transaction confirmation,
// import and durable retry plumbing without claiming to validate RGB receipts.
// Its importer records unique transaction identities and can withhold one receipt.
type punishReceiptBoundaryProtocol struct {
	otherJournalTestProtocol
	accepted map[string]bool
	blocked  map[string]bool
}

func (*punishReceiptBoundaryProtocol) Protocol() string { return "punish-receipt-boundary-test" }
func (p *punishReceiptBoundaryProtocol) ImportChannelSettlement(_ *Manager, tx *wire.MsgTx, proof []byte) error {
	hash := tx.TxHash()
	if !bytes.Equal(hash[:], proof) || p.blocked[tx.TxID()] {
		return fmt.Errorf("test settlement receipt is unavailable")
	}
	p.accepted[tx.TxID()] = true
	return nil
}

func TestRGB11TowerReceiptRestart(t *testing.T) {
	for _, missing := range []int{0, 1} {
		t.Run(fmt.Sprintf("unconfirmed-branch-%d", missing), func(t *testing.T) {
			f := newRecoveryFixture(t)
			protocol := &punishReceiptBoundaryProtocol{accepted: make(map[string]bool), blocked: make(map[string]bool)}
			previous := stpAssetProtocols
			protocols := append([]STPAssetProtocol{}, previous.ordered...)
			var err error
			stpAssetProtocols, err = NewSTPAssetRegistry(append(protocols, protocol)...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stpAssetProtocols = previous })
			commit := f.channel.RemoteCommitment.CommitTx
			txs := []*wire.MsgTx{minimalPersistedCommitmentTx(96), minimalPersistedCommitmentTx(97)}
			record := &stpPunishRecord{Version: 1, ChannelID: f.channel.ChannelId, CommitTxID: commit.TxID(),
				Transactions: txs, Proofs: make(map[string]map[string][]byte)}
			for i, tx := range txs {
				hash := tx.TxHash()
				record.Proofs[tx.TxID()] = map[string][]byte{protocol.Protocol(): append([]byte(nil), hash[:]...)}
				f.rpc.raw[tx.TxID()], err = EncodeMsgTx(tx)
				if err != nil {
					t.Fatal(err)
				}
				f.rpc.confirmed[tx.TxID()] = i != missing
			}
			if err := saveSTPPunishRecord(f.db, record); err != nil {
				t.Fatal(err)
			}
			tower := newWatchTower(f.manager, false)
			f.manager.watchTower = tower
			if err := tower.markPunishPending(commit.TxID()); err != nil {
				t.Fatal(err)
			}
			if err := f.manager.completePunishBroadcastState(f.channel.ChannelId, commit.TxID()); err != nil {
				t.Fatalf("successful signed broadcast was coupled to asset receipts: %v", err)
			}
			if err := f.manager.importPunishmentAssets(f.channel.ChannelId, commit.TxID()); !errors.Is(err, errRGBPunishWait) {
				t.Fatalf("one confirmed branch completed both punishment receipts: %v", err)
			}
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			f.db.KVDB = NewKVDB(f.directory)
			tower = newWatchTower(f.manager, false)
			f.manager.watchTower = tower
			loaded, err := loadSTPPunishRecord(f.db, f.channel.ChannelId, commit.TxID())
			if err != nil || loaded == nil || !equalSTPBitcoinChain(record.Transactions, loaded.Transactions) {
				t.Fatalf("restart lost exact independent transaction bytes: %v", err)
			}
			for id, proofs := range record.Proofs {
				if !equalSTPAssetProofs(proofs, loaded.Proofs[id]) {
					t.Fatal("restart changed an independent recovery proof")
				}
			}
			if tower.HasCommitTx(commit.TxID()) || tower.HasBroadcastedCommitTx(commit.TxID()) {
				t.Fatal("restart rebroadcast an already acknowledged signed chain")
			}
			if _, err := f.db.Read(punishDoneKey(f.channel.ChannelId, commit.TxID())); err != nil {
				t.Fatal("restart lost the independent pending asset settlement")
			}
			for _, tx := range txs {
				f.rpc.confirmed[tx.TxID()] = true
			}
			protocol.blocked[txs[1].TxID()] = true
			if err := f.manager.importPunishmentAssets(f.channel.ChannelId, commit.TxID()); err == nil {
				t.Fatal("Bitcoin confirmation replaced the missing asset receipt")
			}
			if tower.HasCommitTx(commit.TxID()) || tower.HasBroadcastedCommitTx(commit.TxID()) {
				t.Fatal("failed second import reactivated the signed broadcast")
			}
			if _, err := f.db.Read(punishDoneKey(f.channel.ChannelId, commit.TxID())); err != nil {
				t.Fatal("failed second import cleaned up the durable recovery")
			}
			delete(protocol.blocked, txs[1].TxID())
			for i := 0; i < 2; i++ {
				if err := tower.importPunishmentAssets(f.channel.ChannelId, commit.TxID()); err != nil {
					t.Fatal(err)
				}
			}
			if len(protocol.accepted) != 2 {
				t.Fatal("retry did not import both unique transaction receipts")
			}
			f.manager.processRGBPunishEvents(context.Background())
			if _, err := f.db.Read(punishDoneKey(f.channel.ChannelId, commit.TxID())); !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatal("both imported receipts did not retire the durable pending event")
			}
			if tower.HasCommitTx(commit.TxID()) || tower.HasBroadcastedCommitTx(commit.TxID()) {
				t.Fatal("both imported receipts did not complete the recovery")
			}
		})
	}
}

type towerAuxiliarySlotTestProtocol struct {
	otherJournalTestProtocol
	name string
}

func (p towerAuxiliarySlotTestProtocol) Protocol() string { return p.name }
func (towerAuxiliarySlotTestProtocol) buildServerAssetRecovery(*Manager, *Channel, *wire.MsgTx, []stpPlannedAsset, []uint32,
	map[string][]byte, int64, stpAssetEvidenceView) (*CommitmentTx, error) {
	return nil, fmt.Errorf("unused in persisted tower test")
}
func (towerAuxiliarySlotTestProtocol) initialServerAssetJournal(*Channel, []byte) ([]byte, error) {
	return nil, fmt.Errorf("unused in persisted tower test")
}
func (towerAuxiliarySlotTestProtocol) auxiliaryRecoveryPrevouts(*Channel, *wire.MsgTx, *CommitmentTx) (txscript.PrevOutputFetcher, error) {
	return nil, fmt.Errorf("unused in persisted tower test")
}
func (p towerAuxiliarySlotTestProtocol) verifiedRevokedAssetRecovery(m *Manager, old *Channel, _ stpAssetEvidenceView) (*wire.MsgTx, error) {
	parent := old.RemoteCommitment.CommitTx
	child := old.RemoteCommitment.AuxiliaryRecovery[p.name]
	if len(child.CommitTx.TxIn) != 1 || child.CommitTx.TxIn[0].PreviousOutPoint.Hash != parent.TxHash() ||
		len(child.CommitTx.TxIn[0].Witness) != 1 || len(child.CommitTx.TxIn[0].Witness[0]) == 0 {
		return nil, fmt.Errorf("test auxiliary child lost exact parent authorization")
	}
	_, err := p.VerifyChannelProof(m, old, child.CommitTx, child.AssetProofs[p.name], STPOpPunish)
	return child.CommitTx, err
}

func TestTowerCollectsEachExactIndependentAuxiliaryChild(t *testing.T) {
	const left, right = "tower-test-left", "tower-test-right"
	for _, variant := range []string{"both", "missing-parent", "parent-proof-for-child", "foreign-proof", "missing-child", "duplicate-child", "changed-witness"} {
		t.Run(variant, func(t *testing.T) {
			manager := &Manager{db: newMemoryKVDB()}
			previous := stpAssetProtocols
			protocols := append(append([]STPAssetProtocol{}, previous.ordered...),
				towerAuxiliarySlotTestProtocol{name: left}, towerAuxiliarySlotTestProtocol{name: right})
			var err error
			stpAssetProtocols, err = NewSTPAssetRegistry(protocols...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stpAssetProtocols = previous })
			parent := minimalPersistedCommitmentTx(120)
			parent.AddTxOut(wire.NewTxOut(1_000, []byte{0x51}))
			parent.AddTxOut(wire.NewTxOut(1_000, []byte{0x51}))
			commitment := NewChannelCommitment()
			commitment.CommitTx = parent
			commitment.AssetProofs = make(map[string][]byte)
			commitment.AuxiliaryRecovery = make(map[string]*CommitmentTx)
			channel := &Channel{ChannelInDB: ChannelInDB{ChannelId: "tower-exact-two-children", RemoteCommitment: commitment}}
			var children []*wire.MsgTx
			for i, name := range []string{left, right} {
				parentHash := parent.TxHash()
				child := wire.NewMsgTx(2)
				child.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: parentHash, Index: uint32(i)}, nil, wire.TxWitness{{byte(i + 1)}}))
				child.AddTxOut(wire.NewTxOut(500, []byte{0x51}))
				childHash := child.TxHash()
				commitment.AssetProofs[name] = bytes.Clone(parentHash[:])
				commitment.AuxiliaryRecovery[name] = &CommitmentTx{CommitTx: child, AssetProofs: map[string][]byte{name: bytes.Clone(childHash[:])}}
				children = append(children, child)
			}
			switch variant {
			case "missing-parent":
				delete(commitment.AssetProofs, left) // right remains valid for the parent
			case "parent-proof-for-child":
				hash := children[0].TxHash()
				commitment.AssetProofs[left] = bytes.Clone(hash[:])
			case "foreign-proof":
				commitment.AuxiliaryRecovery[left].AssetProofs = map[string][]byte{right: commitment.AuxiliaryRecovery[right].AssetProofs[right]}
			case "missing-child":
				children = children[1:]
			case "duplicate-child":
				children = append(children, children[0])
			case "changed-witness":
				changed := children[0].Copy()
				changed.TxIn[0].Witness[0] = []byte{0xff} // same txid, different signed bytes
				children[0] = changed
			}
			tower := newWatchTower(manager, false)
			manager.watchTower = tower
			err = manager.RecordSTPRevocation(channel, parent, children)
			if variant != "both" {
				if err == nil || tower.HasCommitTx(parent.TxID()) {
					t.Fatalf("unauthenticated auxiliary slot was persisted: %v", err)
				}
				if _, err := loadSTPPunishRecord(manager.db, channel.ChannelId, parent.TxID()); err == nil {
					t.Fatal("rejected auxiliary slot left a persistent record")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			record, err := loadSTPPunishRecord(manager.db, channel.ChannelId, parent.TxID())
			if err != nil || len(record.Proofs[parent.TxID()]) != 2 ||
				!equalSTPBitcoinChain(record.Transactions, children) {
				t.Fatalf("failed to persist exact independent children: %+v %v", record, err)
			}
			for i, name := range []string{left, right} {
				proofs := record.Proofs[children[i].TxID()]
				if !equalSTPAssetProofs(proofs, commitment.AuxiliaryRecovery[name].AssetProofs) {
					t.Fatalf("wrong recovery proof associated with %s: %v", name, proofs)
				}
			}
		})
	}
}

// Legacy direct test fixtures exercise the RGB owner independently of the
// production Watchtower transaction-only reader.
func (p *WatchTower) importPunishmentAssets(channelID, commitID string) error {
	return p.manager.importPunishmentAssets(channelID, commitID)
}

func (p *WatchTower) buildPunishmentAssetProofs(channel *Channel, commit *wire.MsgTx, txs []*wire.MsgTx) (map[string]map[string][]byte, error) {
	return p.manager.buildPunishAssetProofsWithView(channel, commit, txs, nil)
}
