package wallet

import (
	"bytes"
	"crypto/sha256"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func visitSTPPriorProofs(snapshot *Channel, last []byte, visit func(*wire.MsgTx, []byte) error) error {
	for _, commit := range []*ChannelCommitment{snapshot.LocalCommitment, snapshot.RemoteCommitment} {
		if commit == nil {
			continue
		}
		if err := visit(commit.CommitTx, commit.AssetProofs[rgb11wallet.Protocol]); err != nil {
			return err
		}
		for _, child := range commit.Others {
			if child != nil {
				if err := visit(child.CommitTx, child.AssetProofs[rgb11wallet.Protocol]); err != nil {
					return err
				}
			}
		}
		if child := commit.AuxiliaryRecovery[rgb11wallet.Protocol]; child != nil {
			if err := visit(child.CommitTx, child.AssetProofs[rgb11wallet.Protocol]); err != nil {
				return err
			}
		}
	}
	if len(last) == 0 {
		return nil
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(last)
	if err != nil {
		return err
	}
	tx := new(wire.MsgTx)
	if err := tx.Deserialize(bytes.NewReader(pkg.Steps[len(pkg.Steps)-1].Tx)); err != nil {
		return err
	}
	return visit(tx, last)
}

// This runs only in the RGB publisher, never on the channel request stack.
func (p *Manager) acceptSTPPriorFacts(snapshot *Channel, view *stpRGBEvidenceView, last []byte,
	prior *rgbSTPIndexRoot, tip rgbSTPIndexTip, scope [32]byte) (map[[32]byte]rgbSTPBuiltMain, error) {
	result := make(map[[32]byte]rgbSTPBuiltMain)
	protocol := rgb11STPProtocol{view: view}
	err := visitSTPPriorProofs(snapshot, last, func(tx *wire.MsgTx, raw []byte) error {
		if len(raw) == 0 {
			return nil
		}
		if tx == nil {
			return errSTPRGBEvidenceMissing
		}
		digest := sha256.Sum256(raw)
		if fact, ok := result[digest]; ok && fact.id == tx.TxID() {
			return nil
		}
		if prior != nil && prior.scope == scope && prior.tip.epoch == tip.epoch && prior.tip.projection == tip.projection {
			if fact, ok := prior.prior[digest]; ok && fact.id == tx.TxID() {
				result[digest] = fact
				return nil
			}
		}
		var allocs []rgb11wallet.ValidatedAllocation
		outputs, err := protocol.verifyChannelProof(p, snapshot, tx, raw, view, &allocs)
		if err != nil {
			return err
		}
		pkg, err := rgb11wallet.DecodeChannelPackage(raw)
		if err != nil {
			return err
		}
		points := make(map[string][]rgb11wallet.ValidatedAllocation)
		for _, allocation := range allocs {
			points[allocation.OutPoint] = append(points[allocation.OutPoint], allocation)
		}
		result[digest] = rgbSTPBuiltMain{tx.TxID(), pkg.Steps[len(pkg.Steps)-1].Context, outputs, points}
		return nil
	})
	return result, err
}

// Payments and BTC exits can advance the prior-branch view after the
// signed frame commits, provided the RGB funding is unchanged.
func (p *Manager) publishRGBCommit(resv *RevocationInfo) {
	if p.rgbManager == nil {
		return
	}
	facts, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence)
	if err != nil || facts == nil || facts.payIndex == nil {
		return
	}
	base := facts.payIndex
	c := resv.Channel
	if facts.pinL1Branch {
		scope, _ := rgbSTPIndexScope(c)
		if facts.manager != p || facts.channel != c || scope != base.scope ||
			facts.height != uint64(c.CommitHeight) || facts.useView().complete() != nil {
			return
		}
	}
	if rgbLiveInventoryDigest(c) != base.inventory {
		return
	}
	inventory, err := rgbJournalInventory(c, base)
	if err != nil {
		return
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	defer r.mu.Unlock()
	current := p.stpAssets.stpIndexRoots[c.ChannelId]
	if p.stpAssets.stpChannels[c.ChannelId] != c || current == nil || current.scope != base.scope || current.inventory != base.inventory ||
		current.tip.epoch != base.tip.epoch || current.tip.epoch != p.l1CarrierReorgEpoch.Load() ||
		current.tip.projection != base.tip.projection || r.stopping {
		return
	}
	ready := make(map[[32]byte]rgbSTPBuiltMain)
	err = visitSTPPriorProofs(c, inventory.LastPackage, func(tx *wire.MsgTx, raw []byte) error {
		if len(raw) == 0 {
			return nil
		}
		key := sha256.Sum256(raw)
		fact, ok := facts.builtRGBMain[key]
		if !ok {
			fact, ok = current.prior[key]
		}
		if !ok || tx == nil || fact.id != tx.TxID() {
			return errSTPRGBEvidenceMissing
		}
		ready[key] = fact
		return nil
	})
	if err != nil {
		return
	}
	next := *current
	next.commitHeight = c.CommitHeight
	next.prior = ready
	next.exitProof = [32]byte{}
	if facts.pinL1Branch {
		if ref := c.rgbOwnerRef.Load(); ref.matches(&c.ChannelInDB) && ref.scope == next.scope && ref.digests[0] == next.inventory {
			next.exitProof = ref.proof
		}
	}
	p.stpAssets.putSTPRoot(c.ChannelId, &next)
}

// localCommitOutputs is called with the channel read lock already held.
// Unknown or stale owner facts are not equivalent to an uncoloured output.
func (rgb11STPProtocol) localCommitOutputs(p *Manager, c *Channel, tx *wire.MsgTx) ([]*TxOutput, error) {
	digest := rgbLiveProofDigest(c, 1, c.LocalCommitment.AssetProofs[rgb11wallet.Protocol])
	if !c.HasProtocolAsset(rgb11wallet.Protocol) && (digest == sha256.Sum256(nil) || digest == ([32]byte{})) {
		return nil, nil // A retired channel need not have a current allocation.
	}
	scope, _ := rgbSTPIndexScope(c)
	root := p.readSTPRGBRoot(c, scope)
	if root != nil {
		fact, ok := root.prior[digest]
		if ok && tx != nil && fact.id == tx.TxID() {
			return fact.outputs, nil
		}
	}
	return nil, fmt.Errorf("RGB local channel outputs are not aligned")
}

// Reuse the owner-published proof only for the exact durable local parent.
// An absent fact (including cold or reorg state) never bars emergency close.
func (p *Manager) forceCloseProofView(c *Channel, tx *wire.MsgTx, proofs map[string][]byte) stpAssetEvidenceView {
	raw := proofs[rgb11wallet.Protocol]
	if len(raw) == 0 || tx == nil {
		return nil
	}
	ref := c.rgbOwnerRef.Load()
	digest := sha256.Sum256(raw)
	id := tx.TxID()
	if ref == nil || !ref.matches(&c.ChannelInDB) || ref.digests[1] != digest || ref.roleTx[0] != id {
		return nil
	}
	scope, _ := rgbSTPIndexScope(c)
	root := p.readSTPRGBRoot(c, scope)
	if root == nil || root.inventory != ref.digests[0] {
		return nil
	}
	fact, ok := root.prior[digest]
	branch := "client"
	if IsServerCommitment(0, c) {
		branch = "server"
	}
	if !ok || fact.id != id || fact.context.ChannelID != c.ChannelId ||
		fact.context.Branch != branch || fact.context.Operation != string(STPOpCommit) ||
		fact.context.Height != uint64(c.CommitHeight) || fact.context.Entropy != c.AssetEntropy ||
		fact.context.BitcoinNetwork != GetChainParam().Name {
		return nil
	}
	facts := &stpRGBReservationEvidence{manager: p, payIndex: root, archiveBound: true, pinL1Branch: true,
		archiveGeneration: p.stpArchive.generation.Load()}
	view := facts.useView()
	if view.complete() != nil {
		return nil
	}
	if ENABLE_TESTING {
		Log.Infof("RGB11 force-close reuses exact accepted local parent")
	}
	return view
}
