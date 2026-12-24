package wallet

import (
	"bytes"
	"crypto/sha256"
	"maps"

	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/indexer/common"
	rgb "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// This handoff is only for regular expansions of a non-RGB carrier into a
// private channel with already accepted RGB funding. Existing RGB intake,
// paid LockWithExpand, recover-ascended, and Splicing In/Out are unchanged.
func ordinaryRGBExpand(resv *SplicingReservation) bool {
	return resv != nil && resv.Channel != nil && resv.Channel.IsPrivateChannel() &&
		resv.InReq != nil && resv.InReq.Reason != SPLICING_REASON_REMOTE &&
		len(resv.InReq.PreTxInputs) == 0 && !resv.NeedSendSplicingTx && !resv.RecoverAscended &&
		resv.AssetName != nil && resv.AssetName.Protocol != rgb.Protocol
}

func (p *Manager) needsRGBExpandIndex(resv *SplicingReservation) bool {
	return ordinaryRGBExpand(resv) && p.rgbManager != nil && resv.Channel.rgbOwnerRef.Load() != nil
}

func (p *Manager) captureExpansion(resv *SplicingReservation) {
	if !ordinaryRGBExpand(resv) || p.rgbManager == nil {
		return
	}
	f, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence)
	if err == nil && f != nil && f.manager == p && f.channel == resv.Channel && len(f.capturedInventory) != 0 {
		f.expandFacts = make(map[[32]byte]rgbSTPBuiltMain)
	}
}

// Record the result of the validation already performed for this signed
// transition, never a blob, guessed assignment, or a second verifier call.
func (protocol rgb11STPProtocol) rememberRGBExpand(pkg *rgb.ChannelPackage, tx *wire.MsgTx,
	raw []byte, allocations []rgb.ValidatedAllocation) {
	if protocol.view == nil || protocol.view.facts == nil || protocol.view.facts.expandFacts == nil ||
		pkg == nil || len(pkg.Steps) == 0 || tx == nil {
		return
	}
	step := pkg.Steps[len(pkg.Steps)-1]
	f := protocol.view.facts
	if step.Context.ChannelID != f.channelID || step.Context.Height != f.height ||
		step.Context.Entropy != f.entropy || step.Context.BitcoinNetwork != f.network {
		return
	}
	digest, txid := sha256.Sum256(raw), tx.TxID()
	if fact, ok := f.expandFacts[digest]; ok && fact.id == txid {
		return
	}
	out := make([]*TxOutput, len(tx.TxOut))
	for i := range out {
		out[i] = common.GenerateTxOutput(tx, i)
	}
	allocs := make(map[string][]rgb.ValidatedAllocation)
	for _, a := range allocations {
		point, err := wire.NewOutPointFromString(a.OutPoint)
		if err != nil || point.Hash.String() != txid || uint64(point.Index) >= uint64(len(out)) {
			return
		}
		if err := out[point.Index].Assets.Add(&common.AssetInfo{Name: a.AssetName, Amount: *a.Amount.Clone()}); err != nil {
			return
		}
		allocs[a.OutPoint] = append(allocs[a.OutPoint], a)
	}
	f.expandFacts[digest] = rgbSTPBuiltMain{txid, step.Context, out, allocs}
}

func (p *Manager) publishRGBExpand(resv *SplicingReservation) bool {
	c := resv.Channel
	if p.GetChannel(c.ChannelId) != c {
		return false
	}
	c.Mutex.RLock()
	defer c.Mutex.RUnlock()
	ref := c.rgbOwnerRef.Load()
	if c.Status != CS_READY || c.UpdateTime != resv.Id || ref == nil || !ref.matches(&c.ChannelInDB) {
		return false
	}
	scope, _ := rgbSTPIndexScope(c)
	inventoryHash := rgbLiveInventoryDigest(c)
	if root := p.readSTPRGBRoot(c, scope); root != nil && root.inventory == inventoryHash {
		return true
	}
	f, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence)
	if err != nil || f == nil || len(f.expandFacts) == 0 && len(f.builtRGBMain) == 0 || f.height != uint64(c.CommitHeight) ||
		f.channel != c || f.manager != p || !f.archiveBound || f.useView().complete() != nil {
		return false // The existing owner monitor can still publish after restart.
	}
	// The installed shared Channel may already be opaque. Read the exact
	// signed frame through its RGB owner, never rehydrate it into the channel.
	owned, err := p.detachedRGBChannel(ref)
	if err != nil {
		return false
	}
	raw := owned.AssetFunding[rgb.Protocol]
	inventory, err := rgb.DecodeChannelInventory(raw)
	if err != nil || sha256.Sum256(raw) != inventoryHash {
		return false
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	base, tip := p.stpAssets.stpIndexRoots[c.ChannelId], p.stpAssets.stpReconciledTip
	r.mu.RUnlock()
	if base == nil || scope != base.scope || !sameRGBPaySources(base.sources, inventory.Sources) ||
		base.tip.epoch != tip.epoch || tip.point.Hash == "" {
		return false
	}
	facts := make(map[[32]byte]rgbSTPBuiltMain)
	if err := visitSTPPriorProofs(&Channel{ChannelInDB: *owned}, inventory.LastPackage, func(tx *wire.MsgTx, raw []byte) error {
		if len(raw) == 0 {
			return nil
		}
		digest := sha256.Sum256(raw)
		fact, ok := f.builtRGBMain[digest]
		if !ok {
			fact, ok = f.expandFacts[digest]
		}
		if !ok {
			fact, ok = base.prior[digest]
		}
		if !ok || tx == nil || tx.TxID() != fact.id {
			return errSTPRGBEvidenceMissing
		}
		facts[digest] = fact
		return nil
	}); err != nil {
		return false
	}
	next := *base
	next.tip, next.commitHeight = tip, c.CommitHeight
	next.prior, next.inventory = facts, inventoryHash
	next.inventoryRaw = bytes.Clone(raw)
	next.lastPackage = inventory.LastPackage
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping || p.stpAssets.stpChannels[c.ChannelId] != c || p.stpAssets.stpIndexRoots[c.ChannelId] != base || p.stpAssets.stpReconciledTip != tip ||
		tip.epoch != p.l1CarrierReorgEpoch.Load() || tip.projection != r.projectionEpoch {
		return false
	}
	p.stpAssets.putSTPRoot(c.ChannelId, &next)
	return true
}

// A non-RGB expansion or plain BTC exit can change the channel point
// while retaining the exact same RGB funding. The channel lock fixes
// both old signed roles. A same-branch extension preserves that evidence.
func (p *Manager) bindUnchangedRGBRoot(c *Channel, f, prior *stpRGBReservationEvidence) bool {
	if c == nil || f == nil || !c.IsPrivateChannel() || f.channel != c || p.rgbManager == nil ||
		c.LocalCommitment == nil || c.RemoteCommitment == nil || c.LocalCommitment.CommitTx == nil ||
		c.RemoteCommitment.CommitTx == nil || len(f.capturedInventory) == 0 {
		return false
	}
	scope, _ := rgbSTPIndexScope(c)
	digests := payRGBCommitDigests(c)
	var root *rgbSTPIndexRoot
	if prior == nil {
		root = p.readSTPRGBRoot(c, scope)
	} else {
		root = prior.payIndex
	}
	if root == nil || scope != root.scope || root.commitHeight != c.CommitHeight || root.inventory != digests[0] ||
		sha256.Sum256(f.capturedInventory) != root.inventory {
		return false
	}
	oldRemote := c.RemoteCommitment
	if f.reservation != nil && f.reservation.OldChannel != nil {
		oldRemote = f.reservation.OldChannel.RemoteCommitment
	}
	if oldRemote == nil || oldRemote.CommitTx == nil || oldRemote.CommitTx.TxID() != f.oldRemoteTxID {
		return false
	}
	remoteDigest := digests[2]
	if len(f.oldRemoteProof) != 0 {
		remoteDigest = sha256.Sum256(f.oldRemoteProof)
	}
	isKnown := func(tx *wire.MsgTx, digest [32]byte, allowNew bool) bool {
		if digest == sha256.Sum256(nil) {
			return true
		}
		if tx == nil {
			return false
		}
		known, ok := root.prior[digest]
		if !ok && allowNew && prior != nil {
			known, ok = prior.builtRGBMain[digest]
		}
		return ok && known.id == tx.TxID()
	}
	// The last Core request already has both new in-memory roles, but
	// still owes the immutable OLD remote branch from the reservation.
	if !isKnown(oldRemote.CommitTx, remoteDigest, false) ||
		!isKnown(c.LocalCommitment.CommitTx, digests[1], true) ||
		!isKnown(c.RemoteCommitment.CommitTx, digests[2], true) {
		return false
	}
	f.payIndex, f.payCommitDigests, f.pinL1Branch = root, digests, true
	f.oldRemoteDigest, f.oldRemoteExists = remoteDigest, remoteDigest != sha256.Sum256(nil)
	f.archiveBound, f.archiveGeneration = true, p.stpArchive.generation.Load()
	f.genesisHash = GetChainParam().GenesisHash.String()
	if prior != nil {
		f.archiveGeneration = prior.archiveGeneration
		f.builtRGBMain = maps.Clone(prior.builtRGBMain)
	}
	return true
}

func (p *Manager) publishExpansion(resv *SplicingReservation) {
	if p.needsRGBExpandIndex(resv) {
		p.publishRGBExpand(resv)
	}
}

func admittedSpliceInputs(view stpAssetEvidenceView, points []string) ([]*TxOutput, bool, error) {
	v, ok := view.(*stpRGBEvidenceView)
	if !ok || v.facts.spliceAdmission == nil {
		return nil, false, nil
	}
	inputs, err := v.facts.spliceAdmission.readInputs(points)
	return inputs, true, err
}

// The terminal owner snapshot is durable by this stage. A newer operation
// or a detached old reservation must not mutate the current shared Channel.
func (p *Manager) stripSettledSpliceSnapshot(resv *SplicingReservation) {
	c := resv.Channel
	if c == nil || c.rgbOwnerRef.Load() == nil {
		return
	}
	c.Mutex.Lock()
	defer c.Mutex.Unlock()
	if c.Status != CS_READY || p.GetChannel(c.ChannelId) != c || c.ResvId != 0 && c.ResvId != resv.Id {
		return
	}
	c.stripOwnedRGBLive()
}

func (p *Manager) saveSpliceInSnapshot(resv *SplicingReservation) error {
	c := resv.Channel
	// An indexed asset can still advance a commitment with RGB funding.
	compact := canStoreRGBChan(&c.ChannelInDB) || hasRGBOwnerMaterial(c)
	if resv.NeedSendSplicingTx {
		compact = useRGBSpliceSnapshot(c, resv.AssetName) || c.rgbOwnerRef.Load() != nil
	}
	if !compact {
		return p.saveRuntimeChannel(c, false)
	}
	if err := p.saveRuntimeChannel(c, true, resv.ChannelEvidence.useView()); err != nil {
		return err
	}
	// A first splice into a plain channel updates its existing instance.
	// There is no EnableChannel event for that transition. Never enqueue
	// an old negotiation or a detached recovery candidate.
	p.mutex.RLock()
	if p.channelMap[c.ChannelId] == c {
		p.trackChannelAssets(c, true)
	}
	p.mutex.RUnlock()
	return nil
}
