package wallet

import (
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

type stpServerAssetRecoveryAdapter interface {
	initialServerAssetJournal(*Channel, []byte) ([]byte, error)
	auxiliaryRecoveryPrevouts(*Channel, *wire.MsgTx, *CommitmentTx) (txscript.PrevOutputFetcher, error)
	verifiedRevokedAssetRecovery(*Manager, *Channel, stpAssetEvidenceView) (*wire.MsgTx, error)
}

// CompleteRecovery of a parent-finalizing adapter may still change the
// commitment txid. Call it before any adapter builds a dependent transaction.
type stpCommitmentParentFinalizer interface {
	finalizesCommitmentParent()
}

func selectServerAssetRecovery(proofs map[string][]byte) (string, stpServerAssetRecoveryAdapter, error) {
	var name string
	var adapter stpServerAssetRecoveryAdapter
	for _, protocol := range stpAssetProtocols.ordered {
		key := protocol.Protocol()
		if len(proofs[key]) == 0 {
			continue
		}
		next, ok := protocol.(stpServerAssetRecoveryAdapter)
		if !ok {
			continue
		}
		if adapter != nil {
			return "", nil, fmt.Errorf("multiple auxiliary asset recovery protocols are not supported")
		}
		name, adapter = key, next
	}
	return name, adapter, nil
}

func verifyServerRecoverySeparation(sweep *CommitmentTx, next []*InscribeResv, others []*CommitmentTx) error {
	group, err := stpOtherTransactions(sweep)
	if err != nil {
		return err
	}
	inputs := make(map[wire.OutPoint]struct{})
	for _, tx := range group {
		if tx == nil {
			return fmt.Errorf("missing channel sweep dependency")
		}
		for _, input := range tx.TxIn {
			if input == nil {
				return fmt.Errorf("missing channel sweep input")
			}
			if _, exists := inputs[input.PreviousOutPoint]; exists {
				return fmt.Errorf("channel sweep package consumes an input twice")
			}
			inputs[input.PreviousOutPoint] = struct{}{}
		}
	}
	check := func(txs ...*wire.MsgTx) error {
		for _, tx := range txs {
			if tx == nil {
				return fmt.Errorf("missing commitment recovery dependency")
			}
			for _, input := range tx.TxIn {
				if input == nil {
					return fmt.Errorf("missing commitment recovery input")
				}
				if _, shared := inputs[input.PreviousOutPoint]; shared {
					return fmt.Errorf("channel sweep shares an input with another commitment branch")
				}
			}
		}
		return nil
	}
	for _, candidate := range next {
		if candidate == nil {
			return fmt.Errorf("missing commitment successor")
		}
		if err := check(candidate.CommitTx, candidate.RevealTx); err != nil {
			return err
		}
	}
	for _, other := range others {
		if other == nil {
			return fmt.Errorf("missing commitment Other branch")
		}
		if err := check(other.CommitTx); err != nil {
			return err
		}
		if err := check(other.PrevTxs...); err != nil {
			return err
		}
		if err := check(other.NextTxs...); err != nil {
			return err
		}
	}
	return nil
}

// auxiliaryRecoveryAdapter is called only for a materialized, purpose-scoped
// branch. A wire key cannot choose an adapter independently of that branch.
func auxiliaryRecoveryAdapter(channel *Channel, commitment *ChannelCommitment, key string) (stpServerAssetRecoveryAdapter, error) {
	adapter, ok := stpAssetProtocols.byName[key].(stpServerAssetRecoveryAdapter)
	if !ok || channel == nil || commitment == nil ||
		(len(channel.AssetFunding[key]) == 0 && len(commitment.AssetProofs[key]) == 0) {
		return nil, fmt.Errorf("unexpected %s auxiliary channel recovery", key)
	}
	return adapter, nil
}

func cloneAuxiliaryRecovery(v map[string]*CommitmentTx) map[string]*CommitmentTx {
	if v == nil {
		return nil
	}
	out := make(map[string]*CommitmentTx, len(v))
	for key, tx := range v {
		out[key] = cloneAuxiliaryCommitment(tx)
	}
	return out
}

func equalAuxiliaryRecovery(a, b map[string]*CommitmentTx) bool {
	return maps.EqualFunc(a, b, equalAuxiliaryCommitment)
}

func cloneAuxiliaryCommitment(source *CommitmentTx) *CommitmentTx {
	if source == nil {
		return nil
	}
	copy := *source
	if source.CommitTx != nil {
		copy.CommitTx = source.CommitTx.Copy()
	}
	if source.DeAnchorTx != nil {
		copy.DeAnchorTx = source.DeAnchorTx.Copy()
	}
	copy.PrevTxs, copy.NextTxs = cloneSTPBitcoinChain(source.PrevTxs), cloneSTPBitcoinChain(source.NextTxs)
	copy.AssetProofs, copy.RecoveryProofs = cloneSTPAssetProofs(source.AssetProofs), cloneSTPAssetProofs(source.RecoveryProofs)
	cloneSigs := func(source [][]byte) [][]byte {
		if source == nil {
			return nil
		}
		result := make([][]byte, len(source))
		for i := range source {
			result[i] = append([]byte(nil), source[i]...)
		}
		return result
	}
	copy.CommitSig, copy.DeAnchorSig = cloneSigs(source.CommitSig), cloneSigs(source.DeAnchorSig)
	return &copy
}

func equalAuxiliaryCommitment(a, b *CommitmentTx) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !equalSTPBitcoinTx(a.CommitTx, b.CommitTx) || !equalSTPBitcoinChain(a.PrevTxs, b.PrevTxs) ||
		!equalSTPBitcoinChain(a.NextTxs, b.NextTxs) || !equalSTPAssetProofs(a.AssetProofs, b.AssetProofs) ||
		!equalSTPAssetProofs(a.RecoveryProofs, b.RecoveryProofs) || !reflect.DeepEqual(a.CommitSig, b.CommitSig) ||
		!reflect.DeepEqual(a.DeAnchorSig, b.DeAnchorSig) {
		return false
	}
	if a.DeAnchorTx == nil || b.DeAnchorTx == nil {
		return a.DeAnchorTx == b.DeAnchorTx
	}
	x, xe := EncodeMsgTx_SatsNet(a.DeAnchorTx)
	y, ye := EncodeMsgTx_SatsNet(b.DeAnchorTx)
	return xe == nil && ye == nil && x == y
}

func encodeAuxiliaryRecovery(channel *Channel, commitment *ChannelCommitment) (map[string][]string, error) {
	if !commitment.hasAuxiliaryAssetRecovery() {
		return nil, nil
	}
	out := make(map[string][]string, len(commitment.AuxiliaryRecovery))
	for _, key := range slices.Sorted(maps.Keys(commitment.AuxiliaryRecovery)) {
		child := commitment.AuxiliaryRecovery[key]
		adapter, err := auxiliaryRecoveryAdapter(channel, commitment, key)
		if err != nil {
			return nil, err
		}
		fetcher, err := adapter.auxiliaryRecoveryPrevouts(channel, commitment.CommitTx, child)
		if err != nil {
			return nil, err
		}
		if err := VerifySignedTx(child.CommitTx, fetcher); err != nil {
			return nil, err
		}
		raw, err := EncodeMsgTx(child.CommitTx)
		if err != nil {
			return nil, err
		}
		out[key] = []string{raw}
	}
	return out, nil
}

func (p *Manager) verifyRevokedAuxiliaryRecovery(channel *Channel, name string, view stpAssetEvidenceView,
	parentAlreadyVerified bool) (*wire.MsgTx, error) {
	old := channel.RemoteCommitment
	child := old.AuxiliaryRecovery[name]
	protocol := stpAssetProtocols.byName[name]
	adapter, ok := protocol.(stpServerAssetRecoveryAdapter)
	if !ok || old.CommitTx == nil || len(old.AssetProofs[name]) == 0 ||
		child == nil || child.CommitTx == nil || len(child.AssetProofs[name]) == 0 {
		return nil, fmt.Errorf("%s punishment is missing its own old commitment proof or auxiliary child", name)
	}
	if !parentAlreadyVerified {
		verifier, ok := stpProtocolWithAssetView(protocol, view).(STPAssetChannelProtocol)
		if !ok {
			return nil, fmt.Errorf("%s punishment has no verifier for its own old commitment proof", name)
		}
		if _, err := verifier.VerifyChannelProof(p, nil, old.CommitTx, old.AssetProofs[name], STPOpPunish); err != nil {
			return nil, fmt.Errorf("%s revoked parent proof: %w", name, err)
		}
	}
	verified, err := adapter.verifiedRevokedAssetRecovery(p, channel, view)
	if err != nil {
		return nil, err
	}
	if verified == nil || !equalSTPBitcoinTx(verified, child.CommitTx) {
		return nil, fmt.Errorf("%s punishment verified a different auxiliary child", name)
	}
	return verified, nil
}

// Called only after independently validating the old revocation secret and
// building punishment for that exact parent. No current state uses this path.
func (p *Manager) collectRevokedAuxiliaryRecovery(old *Channel, current *ChannelCommitment,
	punish *wire.MsgTx, view stpAssetEvidenceView) ([]*wire.MsgTx, error) {
	if punish == nil || old == nil || !old.RemoteCommitment.hasAuxiliaryAssetRecovery() {
		return nil, nil
	}
	commitment := old.RemoteCommitment
	if current == nil || current.CommitTx == nil || commitment.CommitTx == nil || current.CommitTx.TxID() == commitment.CommitTx.TxID() {
		return nil, fmt.Errorf("auxiliary punishment requires a distinct revoked remote commitment")
	}
	punishTxs := append([]*wire.MsgTx{}, commitment.NextTxs...)
	punishTxs = append(punishTxs, punish)
	punishTxs = appendCommitmentOtherTxs(punishTxs, commitment)
	used := make(map[wire.OutPoint]bool)
	record := func(tx *wire.MsgTx, checkConflict bool) error {
		if tx == nil {
			return fmt.Errorf("nil auxiliary punishment dependency")
		}
		for _, input := range tx.TxIn {
			if input == nil {
				return fmt.Errorf("nil auxiliary punishment dependency input")
			}
			if checkConflict && used[input.PreviousOutPoint] {
				return fmt.Errorf("auxiliary client recovery conflicts with the punishment chain")
			}
			used[input.PreviousOutPoint] = true
		}
		return nil
	}
	for _, tx := range punishTxs {
		if err := record(tx, false); err != nil {
			return nil, err
		}
	}
	var out []*wire.MsgTx
	for _, key := range slices.Sorted(maps.Keys(commitment.AuxiliaryRecovery)) {
		child, err := p.verifyRevokedAuxiliaryRecovery(old, key, view, false)
		if err != nil {
			return nil, err
		}
		if err := record(child, true); err != nil {
			return nil, err
		}
		out = append(out, child)
	}
	return out, nil
}
