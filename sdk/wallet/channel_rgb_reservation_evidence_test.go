package wallet

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/rgb11/seals"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Actual issuance and transition validators are used here. This fixture tests
// RGB11 evidence boundaries, not Bitcoin signature/broadcast authorization.
func rgb11ResvEvidenceFixture(t *testing.T) (*stpRGBReservationEvidence, []rgb11wallet.ChannelFunding, *wire.MsgTx, []byte) {
	t.Helper()
	genesis := wire.NewMsgTx(2)
	genesis.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 42}, nil, nil))
	script := append([]byte{0, 32}, bytes.Repeat([]byte{2}, 32)...)
	genesis.AddTxOut(wire.NewTxOut(1000, script))
	hash := genesis.TxHash()
	seal, err := seals.NewGraphBlindSeal(hash[:], 0, 21)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := issuance.Issue(issuance.Spec{Kind: schemas.NIA, Network: issuance.BitcoinRegtest,
		Ticker: "RESV", Name: "Reservation evidence", Precision: 2,
		Allocations: []issuance.Allocation{{Seal: seal, Amount: 7000}}, Timestamp: 1_700_000_001})
	if err != nil {
		t.Fatal(err)
	}
	asset, err := rgb11wallet.NewContractAssetKey(issued.ContractID, indexer.ASSET_TYPE_FT, "RESV")
	if err != nil {
		t.Fatal(err)
	}
	point := wire.OutPoint{Hash: hash}
	sources := []rgb11wallet.ChannelFunding{{OutPoint: point.String(), Value: 1000, PkScript: script,
		AssetName: asset, Amount: *indexer.NewDecimalWithScale(7000, 2), Consignment: []byte(issued.Armor)}}
	facts := newSTPRGBReservationEvidence()
	facts.genesisHash = chaincfg.RegressionNetParams.GenesisHash.String()
	facts.channelID, facts.network, facts.height, facts.entropy = "rgb-resv-evidence", "regtest", 8, [32]byte{1, 2, 3}
	var raw bytes.Buffer
	if err := genesis.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	facts.rawTxs[genesis.TxID()] = stpRGBRawFact{raw: append([]byte(nil), raw.Bytes()...)}
	facts.statuses[genesis.TxID()] = stpRGBStatusFact{value: &rgb11wallet.BitcoinTxStatus{TxID: genesis.TxID(), Confirmed: true,
		BlockHeight: 10, BlockHash: strings.Repeat("1", 64), Confirmations: 2}}
	facts.outspends[point.String()] = stpRGBOutspendFact{value: &rgb11wallet.BitcoinOutspend{}}
	facts.utxos[point.String()] = stpRGBUTXOFact{value: &rgb11wallet.BitcoinUTXO{OutPoint: point.String(), Value: 1000, PkScript: append([]byte(nil), script...), Confirmations: 2}}
	main := wire.NewMsgTx(2)
	main.AddTxIn(wire.NewTxIn(&point, nil, nil))
	if _, err := rgb11wallet.ReserveChannelDBC(main, 0); err != nil {
		t.Fatal(err)
	}
	main.AddTxOut(wire.NewTxOut(700, script))
	view := facts.newView()
	step, err := rgb11wallet.BuildChannelStep(context.Background(), sources, main, 0,
		[]rgb11wallet.ChannelAssignment{{OutputIndex: 1, Amount: sources[0].Amount}}, rgb11wallet.ChannelContext{
			ChannelID: facts.channelID, Operation: "commit", Branch: "server", Height: facts.height,
			Entropy: facts.entropy, BitcoinNetwork: facts.network}, view)
	if err != nil || view.complete() != nil {
		t.Fatalf("actual RGB11 source evidence could not construct its main transition: %v, complete=%v", err, view.complete())
	}
	proof, err := rgb11wallet.EncodeChannelPackage(&rgb11wallet.ChannelPackage{Version: 1, Funding: sources, Steps: []rgb11wallet.ChannelStep{*step}})
	if err != nil {
		t.Fatal(err)
	}
	return facts, sources, main, proof
}

func TestSTPRGBReservationEvidenceDetectsCorePreparedFallback(t *testing.T) {
	facts, _, main, proof := rgb11ResvEvidenceFixture(t)
	pkg, err := rgb11wallet.DecodeChannelPackage(proof)
	if err != nil {
		t.Fatal(err)
	}
	view := facts.newView() // No explicit locally constructed main is installed.
	if _, err := rgb11wallet.ValidateChannelPackage(context.Background(), pkg, main, view); err != nil {
		t.Fatalf("control: real core no longer accepts this embedded Prepared branch: %v", err)
	}
	if !errors.Is(view.complete(), errSTPRGBEvidenceMissing) {
		t.Fatal("a core-accepted embedded witness hid the missing reservation network fact")
	}
	// The guarded private view must not call a provider or silently invent a
	// new local witness: an unknown ID remains an explicit missing fact.
	if _, err := view.GetRawTx(strings.Repeat("f", 64)); !errors.Is(err, errSTPRGBEvidenceMissing) {
		t.Fatal("unknown network witness was not rejected locally")
	}
}

func TestSTPRGBReservationPreparedRequiresExactLocalProofContext(t *testing.T) {
	facts, _, main, proof := rgb11ResvEvidenceFixture(t)
	view := facts.newView()
	if err := view.addLocallyConstructed(main, proof); err != nil {
		t.Fatal(err)
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(proof)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rgb11wallet.ValidateChannelPackage(context.Background(), pkg, main, view); err != nil || view.complete() != nil {
		t.Fatalf("explicit exact local Prepared transaction was rejected: %v, complete=%v", err, view.complete())
	}
	changed := main.Copy()
	changed.TxOut[1].Value--
	if err := facts.newView().addLocallyConstructed(changed, proof); err == nil {
		t.Fatal("a different transaction reused a local Prepared proof")
	}
	other := *facts
	other.channelID = "another-channel"
	if err := other.newView().addLocallyConstructed(main, proof); err == nil {
		t.Fatal("a different reservation context reused a local Prepared proof")
	}
}

func TestSTPRGBReservationEvidenceReturnsIndependentFactBytes(t *testing.T) {
	facts, sources, _, _ := rgb11ResvEvidenceFixture(t)
	point, err := wire.NewOutPointFromString(sources[0].OutPoint)
	if err != nil {
		t.Fatal(err)
	}
	view := facts.newView()
	raw, err := view.GetRawTx(point.Hash.String())
	if err != nil {
		t.Fatal(err)
	}
	original := append([]byte(nil), raw...)
	raw[0]++
	got, err := view.GetRawTx(point.Hash.String())
	if err != nil || !bytes.Equal(got, original) {
		t.Fatal("consumer mutated reservation-owned transaction bytes")
	}
	utxo, err := view.GetUTXO(point.String())
	if err != nil {
		t.Fatal(err)
	}
	utxo.PkScript[0]++
	again, err := view.GetUTXO(point.String())
	if err != nil || !bytes.Equal(again.PkScript, sources[0].PkScript) {
		t.Fatal("consumer mutated reservation-owned output script")
	}
	if (&RevocationInfo{}).ChannelEvidence != nil {
		t.Fatal("ordinary reservation has RGB evidence")
	}
}

type stpRGBPaymentHistoryFixture struct {
	rgb11wallet.BitcoinEvidenceProvider // Unexpected methods, including outpoint RPCs, must not be called.
	observed                            *stpRGBReservationEvidence
	rawReads, statusReads               int
}

func (e *stpRGBPaymentHistoryFixture) GetRawTx(id string) ([]byte, error) {
	e.rawReads++
	return append([]byte(nil), e.observed.rawTxs[id].raw...), nil
}

func (e *stpRGBPaymentHistoryFixture) GetTxStatus(id string) (*rgb11wallet.BitcoinTxStatus, error) {
	e.statusReads++
	fact := e.observed.statuses[id].value
	if fact == nil {
		return nil, nil
	}
	copy := *fact
	return &copy, nil
}

func TestSTPPaymentUsesAcceptedHistoryWithoutBitcoinRPC(t *testing.T) {
	oldChain := _chain
	_chain = "regtest"
	t.Cleanup(func() { _chain = oldChain })
	observed, sources, main, proof := rgb11ResvEvidenceFixture(t)
	transport := &stpRGBPaymentHistoryFixture{observed: observed}
	oldHash, newHash := strings.Repeat("1", 64), strings.Repeat("2", 64)
	manager := &Manager{db: newMemoryKVDB(), rgbManager: &rgb11Manager{evidence: transport}, status: &Status{BlockHashMapL1: map[int]string{10: oldHash}}}
	channel := &Channel{}
	pkg, err := rgb11wallet.DecodeChannelPackage(proof)
	if err != nil {
		t.Fatal(err)
	}
	build := func() *stpRGBReservationEvidence {
		f := newSTPRGBReservationEvidence()
		f.channel = channel
		f.channelID, f.network, f.height, f.entropy = observed.channelID, observed.network, observed.height, observed.entropy
		f.prepared = make(map[string][]byte)
		if err := f.captureConstructedProof(main, proof, false); err != nil {
			t.Fatal(err)
		}
		return f
	}
	prepare := func(f *stpRGBReservationEvidence) error {
		return manager.prepareAcceptedSTPMaterial(f, nil, [][]byte{proof}, nil)
	}
	repair := func() error {
		return manager.prepareAcceptedSTPMaterial(build(), nil, [][]byte{proof}, manager.recoverSTPChannelWitnesses)
	}
	assertReads := func(want int) {
		t.Helper()
		if transport.rawReads != want || transport.statusReads != want {
			t.Fatalf("Bitcoin raw/status query counts = %d/%d; want %d", transport.rawReads, transport.statusReads, want)
		}
	}
	if err := prepare(build()); !errors.Is(err, errSTPRGBEvidenceMissing) {
		t.Fatalf("cold payment must request explicit channel recovery, got %v", err)
	}
	assertReads(0)
	if err := repair(); err != nil {
		t.Fatal(err)
	}
	assertReads(1)
	for phase := 0; phase < 3; phase++ {
		f := build()
		if err := prepare(f); err != nil {
			t.Fatalf("phase %d: %v", phase, err)
		}
		view := f.useView()
		if _, err := rgb11wallet.ValidateChannelPackage(context.Background(), pkg, main, view); err != nil || view.complete() != nil {
			t.Fatalf("phase %d could not recheck its commitment: %v; %v", phase, err, view.complete())
		}
		if _, err := view.GetRawTx(strings.Repeat("f", 64)); !errors.Is(err, errSTPRGBEvidenceMissing) || view.complete() == nil {
			t.Fatal("an unknown peer witness escaped the local boundary")
		}
	}
	assertReads(1)
	// A fresh channel object reopens persisted, already verified evidence.
	channel = &Channel{}
	inFlight := build()
	if err := prepare(inFlight); err != nil {
		t.Fatal(err)
	}
	assertReads(1)
	if err := manager.rewindSTPChannelWitnesses(9); err != nil {
		t.Fatal(err)
	}
	assertReads(1)
	if !manager.stpArchive.repairPending.Load() {
		t.Fatal("a branch change did not request a background channel repair")
	}
	if err := inFlight.useView().complete(); !errors.Is(err, errSTPRGBEvidenceMissing) {
		t.Fatalf("old reservation survived reorg: %v", err)
	}
	if err := prepare(build()); !errors.Is(err, errSTPRGBEvidenceMissing) {
		t.Fatalf("orphaned history was used: %v", err)
	}
	assertReads(1)
	point, err := wire.NewOutPointFromString(sources[0].OutPoint)
	if err != nil {
		t.Fatal(err)
	}
	manager.status.BlockHashMapL1[10] = newHash
	// A node still returning the old branch cannot poison the durable index.
	if err := repair(); !errors.Is(err, errSTPRGBEvidenceMissing) {
		t.Fatalf("accepted orphaned confirmation: %v", err)
	}
	assertReads(2)
	observed.statuses[point.Hash.String()].value.BlockHash = newHash
	if err := repair(); err != nil {
		t.Fatal(err)
	}
	if err := prepare(build()); err != nil {
		t.Fatal(err)
	}
	assertReads(3)
}

func TestSTPPlainFundingCannotSupplyRGBMaterial(t *testing.T) {
	c := &Channel{}
	manager := &Manager{} // no RGB provider
	if _, err := manager.PrepareChannelSplicingEvidence(c, &ASSET_PLAIN_SAT, nil, map[string][]byte{rgb11wallet.Protocol: {1}}, nil, nil); err == nil {
		t.Fatal("plain splice accepted an unsolicited RGB inventory")
	}
	if f, err := manager.PrepareChannelPaymentEvidence(c, []byte("lock")); err != nil || f != nil {
		t.Fatalf("plain channel entered proof collection: %v %v", f, err)
	}
}

func TestSTPMixedChannelPublicEvidenceLanesStayLocal(t *testing.T) {
	oldChain := _chain
	_chain = "regtest"
	t.Cleanup(func() { _chain = oldChain })
	confirmed, sources, main, proof := rgb11ResvEvidenceFixture(t)
	channel, _ := rgbReservationBindingFixture(t)
	channel.ChannelId, channel.CommitHeight, channel.AssetEntropy = confirmed.channelID, int(confirmed.height)-1, confirmed.entropy
	inventory, err := rgb11wallet.EncodeChannelInventory(sources)
	if err != nil {
		t.Fatal(err)
	}
	channel.AssetFunding = map[string][]byte{rgb11wallet.Protocol: inventory}
	channel.LocalCommitment.CommitTx = main
	channel.LocalCommitment.AssetProofs = map[string][]byte{rgb11wallet.Protocol: proof}
	transport := &stpRGBPaymentHistoryFixture{observed: confirmed}
	manager := &Manager{db: newMemoryKVDB(), rgbManager: &rgb11Manager{evidence: transport}, channelMap: map[string]*Channel{channel.ChannelId: channel}}
	if err := manager.recoverSTPChannelMaterial(channel); err != nil {
		t.Fatal(err)
	}
	request := []byte("existing material, unrelated funding")
	plainPoint := strings.Repeat("a", 64) + ":0"
	for label, prepare := range map[string]func() (*ChannelReservationEvidence, error){
		"payment": func() (*ChannelReservationEvidence, error) {
			return manager.PrepareChannelPaymentEvidence(channel, request)
		},
		"splice-in": func() (*ChannelReservationEvidence, error) {
			return manager.PrepareChannelSplicingEvidence(channel, &ASSET_PLAIN_SAT, []string{plainPoint}, nil, request, nil)
		},
		"splice-out": func() (*ChannelReservationEvidence, error) {
			return manager.PrepareChannelSplicingEvidence(channel, &ASSET_PLAIN_SAT, nil, nil, request, nil)
		},
		"expand-bitcoin": func() (*ChannelReservationEvidence, error) {
			return manager.prepareExpandEvidence(channel, &ASSET_PLAIN_SAT, plainPoint, request, nil)
		},
		"peer-splice": func() (*ChannelReservationEvidence, error) {
			f, metadata, err := manager.PreparePeerChannelSplicingIn(channel, &ASSET_PLAIN_SAT, []string{plainPoint}, nil, request)
			if metadata != nil {
				t.Fatal("plain funding was assigned private metadata")
			}
			return f, err
		},
	} {
		f, err := prepare()
		if err != nil || f == nil {
			t.Fatalf("%s: %v", label, err)
		}
		if err := f.ValidateForChannel(channel, request); err != nil {
			t.Fatalf("%s lost request binding: %v", label, err)
		}
	}
	if _, err := manager.prepareExpandEvidence(channel, &ASSET_PLAIN_SAT, sources[0].OutPoint, request, nil); !errors.Is(err, ErrRGB11AssetPreservation) {
		t.Fatalf("RGB carrier relabeled as a plain expansion: %v", err)
	}
	if transport.rawReads != 1 || transport.statusReads != 1 {
		t.Fatalf("ordinary payment/splice/expand queried Bitcoin again: raw=%d status=%d", transport.rawReads, transport.statusReads)
	}
}

func TestSTPAcceptedHistoryKeyIncludesLocalTransactionBytes(t *testing.T) {
	f := newSTPRGBReservationEvidence()
	f.prepared = map[string][]byte{"same-txid": {1}}
	first := acceptedSTPHistoryKey(f, nil, nil)
	f.prepared["same-txid"] = []byte{2}
	if first == acceptedSTPHistoryKey(f, nil, nil) {
		t.Fatal("different captured bytes inherited a cached plan")
	}
}
