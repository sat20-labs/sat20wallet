package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/wire"
)

// This fixture isolates exact Bitcoin authorization and journal atomicity.
// Its RGB sidecar is opaque; RGB11 consensus remains a separate mandatory
// integration test. No RGB11 verifier is relaxed or replaced in production.
func rgbRecoveryExchangeFixture(t *testing.T) (*otherJournalFixture, []string) {
	t.Helper()
	f := newOtherJournalFixture(t, false)
	full := append([]string(nil), f.packages[0]...)
	f.channel.RemoteCommitment.AuxiliaryRecovery = make(map[string]*CommitmentTx)
	f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"] = cloneAuxiliaryCommitment(f.channel.RemoteCommitment.Others[0])
	f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"].AssetProofs = map[string][]byte{"rgb11": []byte("opaque independently retained proof")}
	f.channel.RemoteCommitment.Others = nil
	f.channel.RemoteCommitment.AssetProofs["rgb11"] = []byte("opaque parent proof context")
	return f, full
}

func TestSTPRGBRecoveryRejectsChangedOrPartialPeerPackage(t *testing.T) {
	for _, scenario := range []string{"missing", "extra", "wrong-protocol", "changed-output", "missing-signature", "wrong-parent"} {
		t.Run(scenario, func(t *testing.T) {
			f, encoded := rgbRecoveryExchangeFixture(t)
			before, err := EncodeToBytes(f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"])
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "missing", "wrong-protocol":
			case "extra":
				encoded = append(encoded, encoded[0])
			default:
				tx, err := DecodeMsgTx(encoded[0])
				if err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "changed-output":
					tx.TxOut[0].Value--
				case "missing-signature":
					tx.TxIn[0].Witness[1] = nil
				case "wrong-parent":
					tx.TxIn[0].PreviousOutPoint.Hash[0]++
				}
				encoded[0], err = EncodeMsgTx(tx)
				if err != nil {
					t.Fatal(err)
				}
			}
			offered := map[string][]string{"rgb11": encoded}
			switch scenario {
			case "missing":
				offered = nil
			case "wrong-protocol":
				offered = map[string][]string{"unknown-protocol": encoded}
			}
			if _, err := verifyAuxiliaryRecoveryReply(f.channel, offered); err == nil {
				t.Fatal("invalid RGB recovery authorization accepted")
			}
			after, err := EncodeToBytes(f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"])
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("validation changed the frozen RGB candidate")
			}
		})
	}
}

func TestSTPRGBRecoveryAcceptanceIsAtomicAndDormant(t *testing.T) {
	f, encoded := rgbRecoveryExchangeFixture(t)
	before, _ := f.read(t, "remote")
	partial, err := EncodeToBytes(f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"])
	if err != nil {
		t.Fatal(err)
	}
	f.db.failFlush = true
	if err := f.manager.acceptSTPRecoveryTransactions(f.channel, nil, map[string][]string{"rgb11": encoded}, nil, nil); !errors.Is(err, errRGB11SettlementWrite) {
		t.Fatalf("failed atomic publication was not reported: %v", err)
	}
	after, _ := f.read(t, "remote")
	live, err := EncodeToBytes(f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"])
	if err != nil || !bytes.Equal(partial, live) || !bytes.Equal(before, after) {
		t.Fatal("failed batch published RGB signatures or changed its old journal")
	}
	f.db.failFlush = false
	if err := f.manager.acceptSTPRecoveryTransactions(f.channel, nil, map[string][]string{"rgb11": encoded}, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, record := f.read(t, "remote")
	if record.Commitment.AuxiliaryRecovery["rgb11"] == nil || len(record.Commitment.Others) != 0 ||
		!equalAuxiliaryCommitment(record.Commitment.AuxiliaryRecovery["rgb11"], f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"]) {
		t.Fatal("complete RGB recovery was not stored independently of Others")
	}
	_, err = encodeAuxiliaryRecovery(f.channel, f.channel.RemoteCommitment)
	if err != nil {
		t.Fatalf("accepted package lost complete Bitcoin authorization: %v", err)
	}
	proof := append([]byte(nil), record.Commitment.AuxiliaryRecovery["rgb11"].AssetProofs["rgb11"]...)
	f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"].AssetProofs["rgb11"][0]++
	_, immutable := f.read(t, "remote")
	if !bytes.Equal(proof, immutable.Commitment.AuxiliaryRecovery["rgb11"].AssetProofs["rgb11"]) {
		t.Fatal("live proof mutation aliased the durable RGB recovery")
	}
	f.reopen(t)
	_, restored := f.read(t, "remote")
	if !equalAuxiliaryCommitment(record.Commitment.AuxiliaryRecovery["rgb11"], restored.Commitment.AuxiliaryRecovery["rgb11"]) {
		t.Fatal("database reopen lost exact RGB child witness/proof bytes")
	}
}

func TestSTPRGBRecoveryNilDoesNotChangeNonRGBExchange(t *testing.T) {
	f := newOtherJournalFixture(t, false)
	if f.channel.LocalCommitment.AuxiliaryRecovery["rgb11"] != nil || f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"] != nil {
		t.Fatal("non-RGB fixture acquired RGB state")
	}
	if encoded, err := encodeAuxiliaryRecovery(f.channel, f.channel.LocalCommitment); err != nil || len(encoded) != 0 {
		t.Fatalf("non-RGB encoding changed: %v", err)
	}
	if _, err := verifyAuxiliaryRecoveryReply(f.channel, map[string][]string{"rgb11": {"unexpected"}}); err == nil {
		t.Fatal("non-RGB channel accepted an unsolicited RGB recovery")
	}
}

func TestSTPRGBRecoveryCloneKeepsIndependentBytes(t *testing.T) {
	f, _ := rgbRecoveryExchangeFixture(t)
	f.channel.LocalCommitment.AuxiliaryRecovery = make(map[string]*CommitmentTx)
	f.channel.LocalCommitment.AuxiliaryRecovery["rgb11"] = cloneAuxiliaryCommitment(f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"])
	cloned := f.channel.Clone()
	if !equalAuxiliaryCommitment(f.channel.LocalCommitment.AuxiliaryRecovery["rgb11"], cloned.LocalCommitment.AuxiliaryRecovery["rgb11"]) ||
		!equalAuxiliaryCommitment(f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"], cloned.RemoteCommitment.AuxiliaryRecovery["rgb11"]) {
		t.Fatal("channel clone dropped its RGB recovery obligation")
	}
	cloned.LocalCommitment.AuxiliaryRecovery["rgb11"].CommitTx.TxOut[0].Value--
	cloned.RemoteCommitment.AuxiliaryRecovery["rgb11"].AssetProofs["rgb11"][0]++
	if equalAuxiliaryCommitment(f.channel.LocalCommitment.AuxiliaryRecovery["rgb11"], cloned.LocalCommitment.AuxiliaryRecovery["rgb11"]) ||
		equalAuxiliaryCommitment(f.channel.RemoteCommitment.AuxiliaryRecovery["rgb11"], cloned.RemoteCommitment.AuxiliaryRecovery["rgb11"]) {
		t.Fatal("channel clone shared RGB transaction or proof bytes")
	}
}

// A dormant RGB slot must not change the ordinary dependency package or wait
// for its child to confirm. The signed child is a disjoint main output spend.
func TestSTPRGBRecoverySlotNeverJoinsDefaultForceClose(t *testing.T) {
	f := newReservedOthersFixture(t)
	parent := f.channel.LocalCommitment.CommitTx
	child := f.spend(t, wire.OutPoint{Hash: parent.TxHash(), Index: 1}, parent.TxOut[1], 40_000)
	f.channel.LocalCommitment.AuxiliaryRecovery = make(map[string]*CommitmentTx)
	f.channel.LocalCommitment.AuxiliaryRecovery["rgb11"] = &CommitmentTx{CommitTx: child,
		AssetProofs: map[string][]byte{"rgb11": []byte("opaque dormant package proof")}}
	if err := f.manager.SaveChannelToDB(f.channel); err != nil {
		t.Fatal(err)
	}
	original, err := EncodeToBytes(f.channel.LocalCommitment.AuxiliaryRecovery["rgb11"])
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.manager.ForcelyCloseChannel(f.channel, 1); err != nil {
		t.Fatalf("dormant child blocked the original default close: %v", err)
	}
	reservedOthersAssertPackage(t, f.rpc.broadcasts, f.expected, "RGB dormant default network package")
	var pending *ClosingReservation
	for _, candidate := range f.manager.GetClosingReservations() {
		pending = candidate
	}
	if pending == nil {
		t.Fatal("default package did not remain durable")
	}
	reservedOthersAssertPackage(t, pending.PreTxs, f.expected, "RGB dormant durable default package")
	after, err := EncodeToBytes(f.channel.LocalCommitment.AuxiliaryRecovery["rgb11"])
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("default close changed dormant signed RGB recovery bytes")
	}
}

func verifyAuxiliaryRecoveryReply(channel *Channel, offered map[string][]string) (map[string]*CommitmentTx, error) {
	if channel == nil || channel.RemoteCommitment == nil {
		return nil, fmt.Errorf("missing auxiliary peer recovery context")
	}
	commitment := channel.RemoteCommitment
	if len(offered) != len(commitment.AuxiliaryRecovery) {
		return nil, fmt.Errorf("unexpected auxiliary recovery package protocols")
	}
	if len(offered) == 0 {
		return nil, nil
	}
	out := make(map[string]*CommitmentTx, len(offered))
	for _, key := range slices.Sorted(maps.Keys(commitment.AuxiliaryRecovery)) {
		expected := commitment.AuxiliaryRecovery[key]
		adapter, err := auxiliaryRecoveryAdapter(channel, commitment, key)
		if err != nil {
			return nil, err
		}
		if expected == nil || expected.CommitTx == nil {
			return nil, fmt.Errorf("%s auxiliary recovery is missing its independently built transaction", key)
		}
		raw := offered[key]
		if len(raw) != 1 {
			return nil, fmt.Errorf("invalid %s auxiliary recovery package count", key)
		}
		tx, err := DecodeMsgTx(raw[0])
		if err != nil || tx == nil || tx.TxHash() != expected.CommitTx.TxHash() {
			return nil, fmt.Errorf("%s auxiliary recovery changed its independently built transaction", key)
		}
		child := cloneAuxiliaryCommitment(expected)
		child.CommitTx = tx
		fetcher, err := adapter.auxiliaryRecoveryPrevouts(channel, commitment.CommitTx, child)
		if err != nil {
			return nil, err
		}
		if err := VerifySignedTx(tx, fetcher); err != nil {
			return nil, fmt.Errorf("%s auxiliary recovery authorization: %w", key, err)
		}
		out[key] = child
	}
	return out, nil
}

// Validate auxiliary branches against a detached copy. Both these branches
// and any Others are durable in the same write before they become visible.
func (p *Manager) acceptSTPRecoveryTransactions(channel *Channel, packages [][]string, auxiliary map[string][]string,
	prepare func(*Channel) ([]byte, []byte, error), view stpAssetEvidenceView) error {
	if channel == nil || channel.RemoteCommitment == nil {
		return fmt.Errorf("missing remote commitment recovery context")
	}
	if !channel.RemoteCommitment.hasAuxiliaryAssetRecovery() && len(auxiliary) == 0 {
		return p.acceptOtherTxsWithJournalView(channel, packages, prepare, view)
	}
	candidate, err := cloneSTPRecoveryChannel(channel)
	if err != nil {
		return err
	}
	recovery, err := verifyAuxiliaryRecoveryReply(candidate, auxiliary)
	if err != nil {
		return err
	}
	candidate.RemoteCommitment.AuxiliaryRecovery = recovery
	if err := p.acceptOtherTxsWithJournalView(candidate, packages, prepare, view); err != nil {
		return err
	}
	channel.RemoteCommitment.Others = candidate.RemoteCommitment.Others
	channel.RemoteCommitment.AuxiliaryRecovery = cloneAuxiliaryRecovery(candidate.RemoteCommitment.AuxiliaryRecovery)
	return nil
}
