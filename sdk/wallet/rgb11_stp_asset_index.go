package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

// Owned by the wallet. Index updates share the asset publication lock so
// readers cannot observe a changed funding output with its old channel root.
type stpAssetState struct {
	stpObservedTip        rgbSTPIndexTip
	stpReconciledTip      rgbSTPIndexTip
	stpIndexPending       rgbSTPIndexTip
	stpIndexRunning       bool
	stpWake               chan<- struct{}
	stpIndexRoots         map[string]*rgbSTPIndexRoot
	stpChannels, stpDirty map[string]*Channel
	stpFunding            assetOwners
	poolSources           rgbPoolSources
	// The reservation directory follows the manager maps under Manager.mutex.
	closeWork         map[int64]*ClosingReservation
	spliceWork        map[int64]*SplicingReservation
	forceSettleReady  map[[32]byte]rgbForceCloseReady
	spliceSettleReady map[[32]byte]rgbSpliceReadyAt
}

func (p *Manager) bindAssetIndex(r *rgb11ScopeStateRegistry) {
	if p.stpAssets.stpChannels == nil {
		p.stpAssets = stpAssetState{
			closeWork: make(map[int64]*ClosingReservation), spliceWork: make(map[int64]*SplicingReservation),
			stpIndexRoots: make(map[string]*rgbSTPIndexRoot), stpFunding: make(assetOwners),
			stpChannels: make(map[string]*Channel), stpDirty: make(map[string]*Channel),
		}
	}
	r.evidence = p
	r.onPoint = p.stpAssets.touchFunding
	r.onReady = p.stpAssets.wakeSTPIndexLocked
	r.onView = func(scope string, v *l1AssetView) { p.stpAssets.poolSources.link(scope, v.pool) }
}

type rgbSTPIndexTip struct {
	point      RGB11L1ChainPoint
	epoch      uint64
	projection uint64
}

type rgbSTPIndexRoot struct {
	tip          rgbSTPIndexTip
	scope        [32]byte
	inventory    [32]byte
	inventoryRaw []byte
	facts        map[string][]rgb11wallet.ValidatedAllocation
	sources      []rgb11wallet.ChannelFunding
	lastPackage  []byte
	commitHeight int
	prior        map[[32]byte]rgbSTPBuiltMain
	exitProof    [32]byte // Owner archive published with a signed BTC exit.
}

type rgbSTPBacking struct {
	Asset  AssetName
	Point  string
	Value  int64
	Amount string
	Script []byte
}

func rgbSTPIndexScope(c *Channel) ([32]byte, []rgbSTPBacking) {
	var backing []rgbSTPBacking
	if c == nil || !c.IsPrivateChannel() {
		return [32]byte{}, nil
	}
	for name, outputs := range c.FundingUtxos {
		if name.Protocol != rgb11wallet.Protocol {
			continue
		}
		for _, output := range outputs {
			if output == nil || output.OutPointStr == "" {
				return [32]byte{}, nil
			}
			amount := output.GetAsset(&name.AssetName)
			if amount == nil || amount.Sign() <= 0 {
				return [32]byte{}, nil
			}
			backing = append(backing, rgbSTPBacking{name, output.OutPointStr, output.Value(), amount.String(),
				bytes.Clone(output.OutValue.PkScript)})
		}
	}
	if len(backing) == 0 && !hasSTPRGBPayMaterial(c) {
		return [32]byte{}, nil
	}
	sort.Slice(backing, func(i, j int) bool { return backing[i].Point < backing[j].Point })
	raw, err := json.Marshal(struct {
		Channel     string
		Generation  int64
		Local, Peer []byte
		Entropy     [32]byte
		Back        []rgbSTPBacking
	}{c.ChannelId, c.FundingTime, GobEncodePubKey(c.GetLocalPubKey()), GobEncodePubKey(c.GetRemotePubKey()), c.AssetEntropy, backing})
	if err != nil {
		return [32]byte{}, nil
	}
	return sha256.Sum256(raw), backing
}

func (p *Manager) observeRGBSTPTip(tip *bitcoinMonitorTip) {
	if tip == nil || p.rgbManager == nil || tip.point.Hash == "" {
		return
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	p.stpAssets.stpObservedTip = rgbSTPIndexTip{tip.point, p.l1CarrierReorgEpoch.Load(), r.projectionEpoch}
	r.mu.Unlock()
}

// Called only after the existing global block consumer reconciled the tip.
// It never pulls a new tip and never performs RGB work under a channel lock.
func (p *Manager) offerRGBSTPIndex(tip *bitcoinMonitorTip) {
	if tip == nil || p.rgbManager == nil || tip.point.Hash == "" {
		return
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	point := rgbSTPIndexTip{tip.point, p.l1CarrierReorgEpoch.Load(), r.projectionEpoch}
	defer r.mu.Unlock()
	if r.stopping {
		return
	}
	p.stpAssets.stpObservedTip = point
	if p.stpAssets.stpReconciledTip.epoch != point.epoch {
		// A change of branch invalidates branch-bound evidence. Only
		// registered RGB channels can have such a publication.
		maps.Copy(p.stpAssets.stpDirty, p.stpAssets.stpChannels)
	}
	p.stpAssets.stpReconciledTip = point
	if len(p.stpAssets.stpDirty) == 0 {
		return
	}
	p.stpAssets.stpIndexPending = point
	if p.stpAssets.stpIndexRunning {
		return
	}
	stop, ok := p.beginAccountBackgroundTask()
	if !ok {
		return
	}
	p.stpAssets.stpIndexRunning = true
	go p.publishRGBSTPIndex(r, stop)
}

// Signal only the running wallet monitor. Its initial wake covers channels
// installed before Start. A pending wake already covers all dirty channels.
func (r *stpAssetState) wakeSTPIndexLocked() {
	if len(r.stpChannels) == 0 {
		return
	}
	select {
	case r.stpWake <- struct{}{}:
	default:
	}
}

// Called on installation and removal under the manager lock. Index work
// never takes that lock or a channel lock while holding the registry lock.
func (p *Manager) trackChannelAssets(c *Channel, live bool) {
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return
	}
	r := p.rgbManager.scopeStates
	id := c.ChannelId
	active := live && hasSTPRGBPayMaterial(c)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !active || p.stpAssets.stpChannels[id] != c {
		p.stpAssets.putSTPRoot(id, nil)
		delete(p.stpAssets.stpChannels, id)
	}
	if active {
		p.stpAssets.stpChannels[id], p.stpAssets.stpDirty[id] = c, c
		if !r.stopping && c.Status == CS_READY && p.stpAssets.stpIndexRoots[id] == nil {
			p.stpAssets.wakeSTPIndexLocked()
		}
	}
}

// Invalidate a publication when one of its funding outputs gains or
// loses a local allocation. Other channels keep their authenticated facts.
func (r *stpAssetState) touchFunding(point string) {
	for id := range r.stpFunding[point] {
		r.putSTPRoot(id, nil)
		r.stpDirty[id] = r.stpChannels[id]
	}
}

// Registry lock held. Roots are immutable once visible to a reader.
func (r *stpAssetState) putSTPRoot(id string, root *rgbSTPIndexRoot) {
	if old := r.stpIndexRoots[id]; old != nil {
		for _, src := range old.sources {
			r.stpFunding.set(src.OutPoint, id, false)
		}
		delete(r.stpIndexRoots, id)
	}
	delete(r.stpDirty, id)
	if root != nil {
		r.stpIndexRoots[id] = root
		for _, src := range root.sources {
			r.stpFunding.set(src.OutPoint, id, true)
		}
	}
}

func (p *Manager) hasRGBSTPIndexWork() bool {
	if p.rgbManager == nil {
		return false
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(p.stpAssets.stpChannels) != 0
}

func (p *Manager) publishRGBSTPIndex(r *rgb11ScopeStateRegistry, stop <-chan struct{}) {
	defer p.finishAccountBackgroundTask()
	for {
		r.mu.Lock()
		tip := p.stpAssets.stpIndexPending
		if tip.point.Hash == "" || r.stopping {
			p.stpAssets.stpIndexRunning = false
			r.mu.Unlock()
			return
		}
		p.stpAssets.stpIndexPending = rgbSTPIndexTip{}
		jobs := maps.Clone(p.stpAssets.stpDirty)
		r.mu.Unlock()
		for id, c := range jobs {
			select {
			case <-stop:
				r.mu.Lock()
				p.stpAssets.stpIndexRunning = false
				r.mu.Unlock()
				return
			default:
			}
			r.mu.RLock()
			prior, pending := p.stpAssets.stpIndexRoots[id], p.stpAssets.stpDirty[id]
			r.mu.RUnlock()
			if pending != c {
				continue
			}
			c.Mutex.RLock()
			scope, backing := rgbSTPIndexScope(c)
			ready := c.Status == CS_READY && scope != ([32]byte{})
			c.Mutex.RUnlock()
			if !ready {
				continue
			}
			root, err := p.buildRGBSTPIndex(c, scope, backing, prior, tip)
			if err != nil {
				continue
			}
			// A payment, recovery or replacement may have won the race.
			c.Mutex.RLock()
			now, _ := rgbSTPIndexScope(c)
			if c.Status == CS_READY && now == root.scope && c.CommitHeight == root.commitHeight &&
				rgbLiveInventoryDigest(c) == root.inventory {
				r.mu.Lock()
				if !r.stopping && p.stpAssets.stpDirty[id] == c && p.stpAssets.stpIndexRoots[id] == prior &&
					p.stpAssets.stpObservedTip == tip && p.stpAssets.stpReconciledTip == tip &&
					r.projectionEpoch == tip.projection && p.l1CarrierReorgEpoch.Load() == tip.epoch {
					p.stpAssets.putSTPRoot(id, root)
				}
				r.mu.Unlock()
			}
			c.Mutex.RUnlock()
		}
	}
}

// The inventory decoder has already checked canonical ordering. Comparing
// exact source material does not re-run a consignment verifier, and includes
// reveals without pulling in the unrelated lifecycle LastPackage.
func sameRGBPaySources(a, b []rgb11wallet.ChannelFunding) bool {
	return slices.EqualFunc(a, b, func(x, y rgb11wallet.ChannelFunding) bool {
		return x.OutPoint == y.OutPoint && x.Value == y.Value && x.AssetName == y.AssetName &&
			x.Amount.Precision == y.Amount.Precision && x.Amount.Value.Cmp(y.Amount.Value) == 0 &&
			bytes.Equal(x.PkScript, y.PkScript) && bytes.Equal(x.Consignment, y.Consignment) &&
			slices.EqualFunc(x.Reveals, y.Reveals, bytes.Equal)
	})
}

// Read compact custody through the RGB owner instead of copying proof maps
// from the shared runtime. The signed snapshot and the proof references are
// exact even if the monitor wakes immediately before a new commitment.
func (p *Manager) rgbIndexSnapshot(c *Channel, scope [32]byte) (*Channel, error) {
	c.Mutex.RLock()
	exact, _ := rgbSTPIndexScope(c)
	if exact != scope || c.Status != CS_READY || c.LocalWallet() == nil {
		c.Mutex.RUnlock()
		return nil, errSTPRGBEvidenceMissing
	}
	ref := c.rgbOwnerRef.Load()
	if ref == nil || !ref.matches(&c.ChannelInDB) {
		snapshot, err := cloneSTPRecoveryChannel(c)
		c.Mutex.RUnlock()
		return snapshot, err
	}
	owner, peer := c.LocalWallet().Clone(), c.PeerRPC
	c.Mutex.RUnlock()
	stored, err := p.detachedRGBChannel(ref)
	if err != nil {
		return nil, err
	}
	return &Channel{ChannelInDB: *stored, manager: p, localWallet: owner, PeerRPC: peer}, nil
}

func (p *Manager) buildRGBSTPIndex(c *Channel, scope [32]byte, backing []rgbSTPBacking,
	prior *rgbSTPIndexRoot, tip rgbSTPIndexTip) (*rgbSTPIndexRoot, error) {
	snapshot, err := p.rgbIndexSnapshot(c, scope)
	if err != nil {
		return nil, err
	}
	// Published facts are prepared here inside the RGB module; a failed
	// local snapshot never asks the network as a request-path fallback.
	facts, err := p.prepareRGBChannelPaymentEvidence(snapshot, nil)
	if err != nil || facts == nil {
		return nil, errSTPRGBEvidenceMissing
	}
	inventoryRaw := snapshot.AssetFunding[rgb11wallet.Protocol]
	inventory, err := rgb11wallet.DecodeChannelInventory(inventoryRaw)
	if err != nil || len(inventory.Sources) != len(backing) {
		return nil, errSTPRGBEvidenceMissing
	}
	types := make(map[string]indexer.AssetName, len(inventory.Sources))
	for _, source := range inventory.Sources {
		types[source.OutPoint] = source.AssetName
	}
	if err := verifySTPRGB11KnownCoassets(p, types); err != nil {
		return nil, err
	}
	view := facts.useView()
	var factsByPoint map[string][]rgb11wallet.ValidatedAllocation
	sources := inventory.Sources
	if prior != nil && prior.scope == scope && prior.tip.epoch == tip.epoch && prior.tip.projection == tip.projection &&
		sameRGBPaySources(sources, prior.sources) {
		factsByPoint = prior.facts
		sources = prior.sources
	}
	if factsByPoint == nil {
		factsByPoint = make(map[string][]rgb11wallet.ValidatedAllocation, len(backing))
		for i, source := range inventory.Sources {
			want := backing[i]
			if source.OutPoint != want.Point || source.AssetName != want.Asset.AssetName ||
				source.Amount.String() != want.Amount || source.Value != want.Value || !bytes.Equal(source.PkScript, want.Script) {
				return nil, errSTPRGBEvidenceMissing
			}
			report, err := rgb11wallet.ValidateChannelFunding(context.Background(), source, view, nativeproof.Prepared, GetChainParam().Name)
			if err != nil {
				return nil, err
			}
			point, err := wire.NewOutPointFromString(source.OutPoint)
			if err != nil {
				return nil, err
			}
			total := new(big.Int)
			var allocs []rgb11wallet.ValidatedAllocation
			for _, state := range report.History.HistoricalStates {
				if state.Outpoint.TxID != [32]byte(point.Hash) || state.Outpoint.Vout != point.Index ||
					state.Reference.AssignmentType != 4000 || state.State.Class != "fungible" {
					continue
				}
				raw := new(big.Int).SetUint64(state.State.Amount)
				total.Add(total, raw)
				allocs = append(allocs, rgb11wallet.ValidatedAllocation{OutPoint: source.OutPoint,
					AssetName: source.AssetName, Amount: indexer.Decimal{Precision: source.Amount.Precision, Value: raw},
					OperationID:    fmt.Sprintf("%x", state.Reference.OperationID),
					AssignmentType: uint32(state.Reference.AssignmentType), AssignmentIndex: uint32(state.Reference.Index),
					StateClass: state.State.Class})
			}
			if len(allocs) == 0 || total.Cmp(source.Amount.Value) != 0 {
				return nil, errSTPRGBEvidenceMissing
			}
			factsByPoint[source.OutPoint] = allocs
		}
	}
	root := &rgbSTPIndexRoot{tip: tip, scope: scope, inventory: sha256.Sum256(inventoryRaw), inventoryRaw: inventoryRaw,
		commitHeight: snapshot.CommitHeight, facts: factsByPoint, sources: sources, lastPackage: inventory.LastPackage}
	root.prior, err = p.acceptSTPPriorFacts(snapshot, view, inventory.LastPackage, prior, tip, scope)
	if err != nil {
		return nil, err
	}
	return root, view.complete()
}

func (p *Manager) readSTPRGBIndex(c *Channel) *rgbSTPIndexRoot {
	if c == nil || p.rgbManager == nil {
		return nil
	}
	c.Mutex.RLock()
	defer c.Mutex.RUnlock()
	scope, _ := rgbSTPIndexScope(c)
	root := p.readSTPRGBRoot(c, scope)
	if root == nil || root.inventory != rgbLiveInventoryDigest(c) {
		return nil
	}
	return root
}

// The caller holds the live Channel read lock until the selected RGB root
// has been matched against that exact current commitment.
func (p *Manager) readSTPRGBRoot(c *Channel, scope [32]byte) *rgbSTPIndexRoot {
	if p.rgbManager == nil {
		return nil
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	root := p.stpAssets.stpIndexRoots[c.ChannelId]
	if r.stopping || root == nil || root.scope != scope || root.commitHeight != c.CommitHeight || p.stpAssets.stpObservedTip != p.stpAssets.stpReconciledTip ||
		root.tip.epoch != p.l1CarrierReorgEpoch.Load() || root.tip.epoch != p.stpAssets.stpReconciledTip.epoch ||
		p.stpAssets.stpReconciledTip.projection != r.projectionEpoch {
		return nil
	}
	// Same-branch growth changes only the reported tip. A funding edit
	// would already have removed this exact root under the same lock.
	if root.tip.point == p.stpAssets.stpReconciledTip.point {
		return root
	}
	current := *root
	current.tip.point = p.stpAssets.stpReconciledTip.point
	return &current
}

// IsSTPL1AssetAligned reads only local publication at the global observed tip.
// This currently exposes readiness for the RGB local indexer.
func (p *Manager) IsSTPL1AssetAligned(channelID, protocol string) bool {
	_, aligned := p.GetSTPL1AssetTip(channelID, protocol)
	return aligned
}

// GetSTPL1AssetTip reads the local publication, not the Bitcoin endpoint.
func (p *Manager) GetSTPL1AssetTip(channelID, protocol string) (RGB11L1ChainPoint, bool) {
	if protocol != rgb11wallet.Protocol {
		return RGB11L1ChainPoint{}, false
	}
	root := p.readSTPRGBIndex(p.GetChannel(channelID))
	if root == nil {
		return RGB11L1ChainPoint{}, false
	}
	return root.tip.point, true
}

func hasSTPRGBPayMaterial(c *Channel) bool {
	if c == nil || !c.IsPrivateChannel() {
		return false
	}
	if hasRGBOwnerMaterial(c) || len(c.AssetFunding[rgb11wallet.Protocol]) != 0 {
		return true
	}
	for _, commit := range []*ChannelCommitment{c.LocalCommitment, c.RemoteCommitment} {
		if commit != nil && (len(commit.AssetProofs[rgb11wallet.Protocol]) != 0 ||
			len(commit.RecoveryProofs[rgb11wallet.Protocol]) != 0) {
			return true
		}
	}
	return false
}

func (p *Manager) publishedRGBPayIndex(c *Channel) (*rgbSTPIndexRoot, error) {
	c.Mutex.RLock()
	defer c.Mutex.RUnlock()
	return p.publishedRootLocked(c)
}

func (p *Manager) publishedRootLocked(c *Channel) (*rgbSTPIndexRoot, error) {
	scope, _ := rgbSTPIndexScope(c)
	if scope == ([32]byte{}) && !hasSTPRGBPayMaterial(c) {
		return nil, nil
	}
	root := p.readSTPRGBRoot(c, scope)
	if root == nil {
		return nil, fmt.Errorf("RGB local channel index is not aligned")
	}
	return root, nil
}

// Maintain membership on the same events as the existing reservation maps.
// A fundee registers its close before the signed snapshot gets a proof ref.
// Only the durable reference permits settlement in the block consumer.
func (p *Manager) indexAssetReservation(id int64, value Reservation) {
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return
	}
	delete(p.stpAssets.closeWork, id)
	delete(p.stpAssets.spliceWork, id)
	switch v := value.(type) {
	case *ClosingReservation:
		if hasCloseProof(&v.ClosingDataInDB) || v.Channel != nil && len(v.Channel.ClosingAssetProofs[rgb11wallet.Protocol]) != 0 {
			p.stpAssets.closeWork[id] = v
		}
	case *SplicingReservation:
		if v.SettlementRef != ([32]byte{}) || v.AssetName != nil && v.AssetName.Protocol == rgb11wallet.Protocol {
			p.stpAssets.spliceWork[id] = v
		}
	}
}

func (p *Manager) resetAssetReservations() {
	if p.rgbManager != nil && p.rgbManager.scopeStates != nil {
		clear(p.stpAssets.closeWork)
		clear(p.stpAssets.spliceWork)
	}
}

func (p *Manager) assetCloseWork() map[int64]*ClosingReservation {
	if p.rgbManager == nil {
		return nil
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return maps.Clone(p.stpAssets.closeWork)
}

func (p *Manager) assetSpliceWork() map[int64]*SplicingReservation {
	if p.rgbManager == nil {
		return nil
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return maps.Clone(p.stpAssets.spliceWork)
}
