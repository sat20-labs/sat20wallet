package wallet

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"maps"
	"reflect"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// A live reference is local and opaque. It corresponds to an owner frame
// only after the exact signed channel row and its protected inputs commit.
type rgbChanOwnerRef struct {
	proof      [32]byte
	channelID  string
	generation int64
	height     int
	status     ChannelStatus
	update     int64
	hash       [32]byte
	digests    [3][32]byte
	roleTx     [2]string
	scope      [32]byte
	coopWTx    [32]byte
	initiator  bool
}

func (r *rgbChanOwnerRef) matches(c *ChannelInDB) bool {
	return r.matchesSigned(c) && r.status == c.Status
}

func (r *rgbChanOwnerRef) matchesSigned(c *ChannelInDB) bool {
	return r != nil && c != nil && r.channelID == c.ChannelId &&
		r.generation == c.FundingTime && r.height == c.CommitHeight &&
		r.update == c.UpdateTime && r.initiator == c.IsInitiator && bytes.Equal(r.hash[:], c.ChannelHash)
}

// Presence is not permission to use unverified data. A held reference or
// typed carrier must fail through the RGB adapter if exact content is absent;
// it cannot be mistaken for ordinary uncoloured funding.
func hasRGBOwnerMaterial(c *Channel) bool {
	return c != nil && c.IsPrivateChannel() &&
		(c.rgbOwnerRef.Load() != nil || c.HasProtocolAsset(rgb11wallet.Protocol))
}

func (c *Channel) setRGBOwnerRef(proof [32]byte, frames ...*ChannelInDB) {
	if proof == ([32]byte{}) || len(c.ChannelHash) != 32 {
		c.rgbOwnerRef.Store(nil)
		return
	}
	ref := &rgbChanOwnerRef{proof: proof, channelID: c.ChannelId, generation: c.FundingTime,
		height: c.CommitHeight, status: c.Status, update: c.UpdateTime, initiator: c.IsInitiator}
	copy(ref.hash[:], c.ChannelHash)
	ref.scope, _ = rgbSTPIndexScope(c)
	frame := &c.ChannelInDB
	if len(frames) != 0 && frames[0] != nil {
		frame = frames[0]
	}
	ref.digests[0] = sha256.Sum256(frame.AssetFunding[rgb11wallet.Protocol])
	if frame.LocalCommitment != nil {
		ref.digests[1] = sha256.Sum256(frame.LocalCommitment.AssetProofs[rgb11wallet.Protocol])
		if frame.LocalCommitment.CommitTx != nil {
			ref.roleTx[0] = frame.LocalCommitment.CommitTx.TxID()
		}
	}
	if frame.RemoteCommitment != nil {
		ref.digests[2] = sha256.Sum256(frame.RemoteCommitment.AssetProofs[rgb11wallet.Protocol])
		if frame.RemoteCommitment.CommitTx != nil {
			ref.roleTx[1] = frame.RemoteCommitment.CommitTx.TxID()
		}
	}
	c.rgbOwnerRef.Store(ref)
}

// Drop compatibility mirrors only after the exact durable reference owns
// the signed snapshot. A legacy or unresolved recovered frame stays intact.
func (c *Channel) stripOwnedRGBLive() {
	ref := c.rgbOwnerRef.Load()
	if ref == nil || !ref.matches(&c.ChannelInDB) {
		return
	}
	for i, branch := range []*ChannelCommitment{c.LocalCommitment, c.RemoteCommitment} {
		if branch == nil || branch.CommitTx == nil || ref.roleTx[i] != branch.CommitTx.TxID() {
			return
		}
	}
	c.AssetFunding = hideRGBProof(c.AssetFunding)
	c.LocalCommitment = hideRGBSTPBranch(c.LocalCommitment)
	c.RemoteCommitment = hideRGBSTPBranch(c.RemoteCommitment)
}

func rgbLiveProofDigest(c *Channel, ordinal int, raw []byte) [32]byte {
	if len(raw) == 0 {
		if ref := c.rgbOwnerRef.Load(); ref != nil && ref.matches(&c.ChannelInDB) {
			if ordinal == 0 {
				scope, _ := rgbSTPIndexScope(c)
				if scope == ref.scope {
					return ref.digests[0]
				}
			} else if ordinal == 1 || ordinal == 2 {
				commitment := []*ChannelCommitment{c.LocalCommitment, c.RemoteCommitment}[ordinal-1]
				if commitment != nil && commitment.CommitTx != nil &&
					commitment.CommitTx.TxID() == ref.roleTx[ordinal-1] {
					return ref.digests[ordinal]
				}
			}
		}
	}
	return sha256.Sum256(raw)
}

func rgbLiveInventoryDigest(c *Channel) [32]byte {
	return rgbLiveProofDigest(c, 0, c.AssetFunding[rgb11wallet.Protocol])
}

func (p *Manager) saveRuntimeChannel(c *Channel, rgbOwned bool, views ...stpAssetEvidenceView) error {
	if ref := c.rgbOwnerRef.Load(); ref != nil {
		if ref.coopWTx != ([32]byte{}) {
			return p.saveRGBCoopPhase(c, ref)
		}
		if c.CommitHeight == ref.height && c.FundingTime == ref.generation && missingLiveRGBBranch(c, ref) {
			return p.saveRGBSignedPhase(c, ref)
		}
	}
	var view stpAssetEvidenceView
	if len(views) != 0 {
		view = views[0]
	}
	frame, err := p.channelFundingFrame(c, view)
	if err != nil {
		return err
	}
	if frame != &c.ChannelInDB {
		rgbOwned = true
	}
	var ref [32]byte
	if err := saveChannelSnapshot(p.db, p.utxoLockerL1, frame, rgbOwned, &ref); err != nil {
		return err
	}
	if frame != &c.ChannelInDB {
		c.LocalAssetsMerkleRoot, c.RemoteAssetsMerkleRoot, c.ChannelHash =
			frame.LocalAssetsMerkleRoot, frame.RemoteAssetsMerkleRoot, frame.ChannelHash
	}
	c.setRGBOwnerRef(ref, frame)
	if c.Status == CS_READY && hasSTPRGBPayMaterial(c) && p.rgbManager != nil {
		r := p.rgbManager.scopeStates
		r.mu.Lock()
		// Enabling the L2 change saves the channel again after the BTC
		// exit. The archive binds the generation, both branches and their
		// recovery proofs. Never clear a pending invalidation here.
		root, owner := p.stpAssets.stpIndexRoots[c.ChannelId], c.rgbOwnerRef.Load()
		unchanged := root != nil && owner != nil && root.exitProof == owner.proof &&
			root.commitHeight == owner.height && root.scope == owner.scope && root.inventory == owner.digests[0] &&
			root.tip.epoch == p.l1CarrierReorgEpoch.Load() && root.tip.projection == r.projectionEpoch
		if p.stpAssets.stpChannels[c.ChannelId] == c && !unchanged {
			p.stpAssets.stpDirty[c.ChannelId] = c
		}
		r.mu.Unlock()
	}
	return nil
}

// Material is expanded only into a detached compatibility view; neither this
// reference lookup nor this decoding calls a protocol validator or a network.
func (p *Manager) readRGBSignedFrame(ref *rgbChanOwnerRef) (*rgbSTPChannelDisk, error) {
	if ref == nil || p.db == nil {
		return nil, fmt.Errorf("RGB channel owner reference is unavailable")
	}
	raw, err := p.db.Read([]byte(GetChannelKey(ref.channelID)))
	if err != nil {
		return nil, err
	}
	body, ok := bytes.CutPrefix(raw, []byte(rgbSTPChannelDiskMagic))
	if !ok {
		return nil, fmt.Errorf("RGB channel owner reference lost its exact signed row")
	}
	disk, err := decodeRGBChanEnvelope(body)
	if err != nil {
		return nil, err
	}
	if !ref.matches(disk.Channel) || disk.Proof != ref.proof {
		return nil, fmt.Errorf("RGB channel owner reference no longer matches signed state")
	}
	return disk, nil
}

func (p *Manager) detachedRGBChannel(ref *rgbChanOwnerRef) (*ChannelInDB, error) {
	disk, err := p.readRGBSignedFrame(ref)
	if err != nil {
		return nil, err
	}
	if err := hydrateRGBChanDisk(p.db, disk); err != nil {
		return nil, err
	}
	if ENABLE_TESTING {
		Log.Infof("RGB11 detached compatibility view uses exact live owner reference")
	}
	return disk.Channel, nil
}

func missingLiveRGBBranch(c *Channel, ref *rgbChanOwnerRef) bool {
	empty := sha256.Sum256(nil)
	for i, branch := range []*ChannelCommitment{c.LocalCommitment, c.RemoteCommitment} {
		if ref.digests[i+1] != ([32]byte{}) && ref.digests[i+1] != empty &&
			(branch == nil || len(branch.AssetProofs[rgb11wallet.Protocol]) == 0) {
			return true
		}
	}
	return false
}

// A metadata save cannot rebuild proof custody from its signed-only row.
// Reuse only the exact signed graph with the same RGB scope, never a prior
// graph for a changed role or a different closing transaction.
func (p *Manager) readRGBGraph(c *Channel, ref *rgbChanOwnerRef) (*ChannelInDB, []byte, error) {
	disk, err := p.readRGBSignedFrame(ref)
	if err != nil {
		return nil, nil, err
	}
	scope, _ := rgbSTPIndexScope(c)
	prior := disk.Channel
	if scope == ([32]byte{}) || scope != ref.scope || c.ChannelId != prior.ChannelId ||
		c.IsInitiator != prior.IsInitiator || c.AssetEntropy != prior.AssetEntropy ||
		c.LocalWalletId != prior.LocalWalletId || c.LocalChanCfg.WalletId != prior.LocalChanCfg.WalletId ||
		!bytes.Equal(c.PeerNodeId, prior.PeerNodeId) || len(c.AssetFunding[rgb11wallet.Protocol]) != 0 {
		return nil, nil, fmt.Errorf("RGB signed scope changed: %w", errSTPRGBEvidenceMissing)
	}
	if !equalRGBSignedBranch(c.LocalCommitment, prior.LocalCommitment) {
		return nil, nil, fmt.Errorf("RGB signed local branch changed: %w", errSTPRGBEvidenceMissing)
	}
	if !equalRGBSignedBranch(c.RemoteCommitment, prior.RemoteCommitment) {
		return nil, nil, fmt.Errorf("RGB signed remote branch changed: %w", errSTPRGBEvidenceMissing)
	}
	archive, err := p.db.Read(rgbChanArchiveKey(ref.proof))
	if err != nil || sha256.Sum256(archive) != ref.proof {
		return nil, nil, errSTPRGBEvidenceMissing
	}
	return prior, archive, nil
}

func (p *Manager) checkRGBSignedPhase(c *Channel, ref *rgbChanOwnerRef) ([]byte, error) {
	prior, archive, err := p.readRGBGraph(c, ref)
	if err != nil {
		return nil, err
	}
	if len(c.ClosingAssetProofs[rgb11wallet.Protocol]) != 0 || !equalSTPBitcoinTx(c.ClosingTx, prior.ClosingTx) {
		return nil, fmt.Errorf("RGB signed closing transaction changed: %w", errSTPRGBEvidenceMissing)
	}
	return archive, nil
}

func (p *Manager) saveRGBSignedPhase(c *Channel, ref *rgbChanOwnerRef) error {
	if _, err := p.checkRGBSignedPhase(c, ref); err != nil {
		return err
	}
	if err := c.PrepareForSave(); err != nil {
		return err
	}
	if err := p.putRGBSignedPhase(c, ref.proof); err != nil {
		return err
	}
	c.advanceRGBPhaseRef(ref, ref.proof)
	return nil
}

func (c *Channel) advanceRGBPhaseRef(ref *rgbChanOwnerRef, proof [32]byte) {
	next := *ref
	next.proof, next.status, next.update = proof, c.Status, c.UpdateTime
	copy(next.hash[:], c.ChannelHash)
	c.rgbOwnerRef.Store(&next)
}

func rgbSignedPhaseBytes(c *ChannelInDB, proof [32]byte) ([]byte, error) {
	raw, err := EncodeToBytes(&rgbSTPChannelDisk{Channel: stripRGBSTPSnapshot(c), Proof: proof})
	if err != nil {
		return nil, err
	}
	return append([]byte(rgbSTPChannelDiskMagic), raw...), nil
}

func (p *Manager) putRGBSignedPhase(c *Channel, proof [32]byte) error {
	row, err := rgbSignedPhaseBytes(&c.ChannelInDB, proof)
	if err != nil {
		return err
	}
	key := []byte(GetChannelKey(c.ChannelId))
	return putSTPChannelOwnedRecord(p.db, p.utxoLockerL1, key, row, collectSTPChannelInputClaims(&c.ChannelInDB))
}

func equalRGBSignedBranch(a, b *ChannelCommitment) bool {
	if a == nil || b == nil {
		return a == b
	}
	return equalSTPCommitmentPackage(hideRGBSTPBranch(a), hideRGBSTPBranch(b)) && sameRGBMainAnchor(a, b)
}

// A READY request can carry an owner frame without holding its business lock
// across DB reads. Its caller must check the same reference under that lock
// before accepting any part of the frame.
type rgbReadyOwnerFrame struct {
	ref     *rgbChanOwnerRef
	channel *ChannelInDB
}

func (p *Manager) readRGBReadyFrame(c *Channel) (*rgbReadyOwnerFrame, error) {
	c.Mutex.RLock()
	ref := c.rgbOwnerRef.Load()
	ready := c.Status == CS_READY && c.ResvId == 0
	exact := ref.matches(&c.ChannelInDB)
	c.Mutex.RUnlock()
	if !ready || ref == nil {
		return nil, nil // Legacy or in-flight state does not name this frame.
	}
	if !exact {
		return nil, errSTPRGBEvidenceMissing
	}
	stored, err := p.detachedRGBChannel(ref)
	if err != nil {
		return nil, err
	}
	return &rgbReadyOwnerFrame{ref: ref, channel: stored}, nil
}

// For a detached signer/persistence frame only. A prepared owner view can
// supply exact already-admitted inventory without extra I/O; an unrelated
// or changed funding scope cannot borrow the previous generation's bytes.
func (p *Manager) runtimeRGBFunding(c *Channel, view stpAssetEvidenceView) ([]byte, error) {
	if raw := c.AssetFunding[rgb11wallet.Protocol]; len(raw) != 0 {
		return raw, nil
	}
	ref := c.rgbOwnerRef.Load()
	if ref == nil {
		// Core's recovery-signing clones deliberately have no live ref.
		// Only exact current funding pinned by their request can be reused.
		if v, ok := view.(*stpRGBEvidenceView); ok && v != nil && v.facts != nil &&
			(v.facts.payIndex != nil || v.facts.ownerFrame) {
			f := v.facts
			expect, height := f.ownerScope, f.capturedHeight
			raw, digest := f.capturedInventory, f.payCommitDigests[0]
			if root := f.payIndex; root != nil {
				expect, height = root.scope, root.commitHeight
				raw, digest = root.inventoryRaw, root.inventory
			}
			owner := c.LocalWallet()
			scope, _ := rgbSTPIndexScope(c)
			if f.manager != p || f.channelID != c.ChannelId || f.entropy != c.AssetEntropy ||
				scope == ([32]byte{}) || scope != expect || height != c.CommitHeight ||
				owner == nil || owner.GetId() != f.walletID || owner.GetSubAccount() != f.account ||
				!bytes.Equal(owner.GetPaymentPubKey().SerializeCompressed(), f.paymentKey) ||
				len(raw) == 0 || sha256.Sum256(raw) != digest {
				return nil, errSTPRGBEvidenceMissing
			}
			return raw, nil
		}
		return nil, nil
	}
	scope, _ := rgbSTPIndexScope(c)
	if scope == ([32]byte{}) || scope != ref.scope || ref.generation != c.FundingTime ||
		ref.channelID != c.ChannelId || ref.initiator != c.IsInitiator ||
		(c.CommitHeight != ref.height && c.CommitHeight != ref.height+1) {
		return nil, errSTPRGBEvidenceMissing
	}
	if v, ok := view.(*stpRGBEvidenceView); ok && v != nil && v.facts != nil &&
		v.facts.manager == p && v.facts.channelID == c.ChannelId {
		if root := v.facts.payIndex; root != nil && root.scope == scope && root.inventory == ref.digests[0] && len(root.inventoryRaw) != 0 {
			return root.inventoryRaw, nil
		}
		if raw := v.facts.capturedInventory; len(raw) != 0 && sha256.Sum256(raw) == ref.digests[0] {
			return raw, nil
		}
	}
	if p == nil {
		return nil, errSTPRGBEvidenceMissing
	}
	detached, err := p.detachedRGBChannel(ref)
	if err != nil {
		return nil, err
	}
	raw := detached.AssetFunding[rgb11wallet.Protocol]
	if len(raw) == 0 || ref.digests[0] != sha256.Sum256(raw) {
		return nil, errSTPRGBEvidenceMissing
	}
	return raw, nil
}

// Keep the common path sharing its signed frame. Only the RGB owner fills a
// detached compatibility/commit frame when runtime no longer mirrors inventory.
func (p *Manager) channelFundingFrame(c *Channel, view stpAssetEvidenceView) (*ChannelInDB, error) {
	if len(c.AssetFunding[rgb11wallet.Protocol]) != 0 || c.rgbOwnerRef.Load() == nil && view == nil {
		return &c.ChannelInDB, nil
	}
	raw, err := p.runtimeRGBFunding(c, view)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return &c.ChannelInDB, nil
	}
	detached := c.ChannelInDB
	detached.AssetFunding = cloneSTPAssetProofs(c.AssetFunding)
	restoreRGBProof(&detached.AssetFunding, raw)
	return &detached, nil
}

func sameRuntimeSTPFunding(c *Channel, stored map[string][]byte) bool {
	if equalSTPAssetProofs(stored, c.AssetFunding) {
		return len(stored[rgb11wallet.Protocol]) != 0 || c.rgbOwnerRef.Load() == nil
	}
	ref := c.rgbOwnerRef.Load()
	if ref == nil || len(c.AssetFunding[rgb11wallet.Protocol]) != 0 || ref.generation != c.FundingTime ||
		ref.channelID != c.ChannelId || ref.initiator != c.IsInitiator || ref.digests[0] != sha256.Sum256(stored[rgb11wallet.Protocol]) {
		return false
	}
	scope, _ := rgbSTPIndexScope(c)
	return scope == ref.scope && equalSTPAssetProofs(hideRGBProof(stored), c.AssetFunding)
}

// paymentJournalFrame expands the unchanged opposite role only in a detached
// journal frame. It never substitutes the new role or changes live commitments.
// The source has already been loaded from the exact committed channel row.
func paymentJournalFrame(frame, old *ChannelInDB, role string) (*ChannelInDB, error) {
	if old == nil || len(old.AssetFunding[rgb11wallet.Protocol]) == 0 {
		return frame, nil
	}
	detached := *frame
	signed, source := detached.LocalCommitment, old.LocalCommitment
	if role == "local" {
		signed, source = detached.RemoteCommitment, old.RemoteCommitment
	}
	if signed == nil || source == nil || signed.CommitTx == nil || source.CommitTx == nil ||
		len(signed.AssetProofs[rgb11wallet.Protocol]) != 0 ||
		signed.CommitTx.TxHash() != source.CommitTx.TxHash() {
		return frame, nil // The opposite role advanced or still carries its original map.
	}
	if frame.ChannelId != old.ChannelId || frame.FundingTime != old.FundingTime ||
		frame.CommitHeight != old.CommitHeight || frame.IsInitiator != old.IsInitiator ||
		frame.AssetEntropy != old.AssetEntropy || frame.LocalWalletId != old.LocalWalletId ||
		frame.LocalChanCfg.WalletId != old.LocalChanCfg.WalletId ||
		!bytes.Equal(frame.PeerNodeId, old.PeerNodeId) ||
		!bytes.Equal(GobEncodePubKey(frame.GetLocalPubKey()), GobEncodePubKey(old.GetLocalPubKey())) ||
		!bytes.Equal(GobEncodePubKey(frame.GetRemotePubKey()), GobEncodePubKey(old.GetRemotePubKey())) ||
		!bytes.Equal(frame.AssetFunding[rgb11wallet.Protocol], old.AssetFunding[rgb11wallet.Protocol]) {
		return nil, errSTPRGBEvidenceMissing
	}
	material, err := rgbSTPBranch(source)
	if err != nil {
		return nil, err
	}
	existing, err := rgbSTPBranch(signed)
	if err != nil {
		return nil, err
	}
	if reflect.DeepEqual(material, existing) {
		return frame, nil
	}
	signedOnly, sourceOnly := hideRGBSTPBranch(signed), hideRGBSTPBranch(source)
	if !equalSTPCommitmentPackage(signedOnly, sourceOnly) || !sameRGBMainAnchor(signed, source) {
		return nil, errSTPRGBEvidenceMissing
	}
	// No proof-bearing map on signed may be overwritten, even if parts match
	// by TxID; only a signed-only opposite branch may borrow the exact material.
	expected, err := rgbSTPBranch(signedOnly)
	if err != nil || !reflect.DeepEqual(existing, expected) {
		return nil, errSTPRGBEvidenceMissing
	}
	// Graft just RGB bytes onto the signed copy. Its newer generic
	// balances, revocation data and transaction objects stay untouched.
	signedOnly.AssetProofs = maps.Clone(signedOnly.AssetProofs)
	signedOnly.RecoveryProofs = maps.Clone(signedOnly.RecoveryProofs)
	for _, child := range append(signedOnly.Others, signedOnly.AuxiliaryRecovery[rgb11wallet.Protocol]) {
		if child != nil {
			child.AssetProofs = maps.Clone(child.AssetProofs)
			child.RecoveryProofs = maps.Clone(child.RecoveryProofs)
		}
	}
	if err := restoreRGBSTPBranch(signedOnly, material); err != nil {
		return nil, err
	}
	if role == "local" {
		detached.RemoteCommitment = signedOnly
	} else {
		detached.LocalCommitment = signedOnly
	}
	if ENABLE_TESTING {
		Log.Infof("RGB11 staged exact prior signed sibling from owner: new-role=%s", role)
	}
	return &detached, nil
}

func sameRGBMainAnchor(a, b *ChannelCommitment) bool {
	if a.DeAnchorTx == nil || b.DeAnchorTx == nil {
		return a.DeAnchorTx == b.DeAnchorTx
	}
	x, err := EncodeMsgTx_SatsNet(a.DeAnchorTx)
	if err != nil {
		return false
	}
	y, err := EncodeMsgTx_SatsNet(b.DeAnchorTx)
	return err == nil && x == y
}
