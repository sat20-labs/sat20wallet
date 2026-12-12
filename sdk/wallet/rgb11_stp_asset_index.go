package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"sort"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

type rgbSTPIndexTip struct {
	point      RGB11L1ChainPoint
	epoch      uint64
	projection uint64
}

type rgbSTPIndexRoot struct {
	expansionCommitHeight int
	tip                   rgbSTPIndexTip
	scope                 [32]byte
	inventory             [32]byte
	inventoryRaw          []byte
	facts                 map[string][]rgb11wallet.ValidatedAllocation
	sources               []rgb11wallet.ChannelFunding
	lastPackage           []byte
	commitHeight          int
	prior                 map[[32]byte]rgbSTPBuiltMain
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
	r.stpObservedTip = rgbSTPIndexTip{tip.point, p.l1CarrierReorgEpoch.Load(), r.stpProjectionEpoch}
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
	point := rgbSTPIndexTip{tip.point, p.l1CarrierReorgEpoch.Load(), r.stpProjectionEpoch}
	defer r.mu.Unlock()
	if r.stopping {
		return
	}
	r.stpObservedTip = point
	r.stpReconciledTip = point
	r.stpIndexPending = point
	if r.stpIndexRunning {
		return
	}
	stop, ok := p.beginAccountBackgroundTask()
	if !ok {
		return
	}
	r.stpIndexRunning = true
	go p.publishRGBSTPIndex(r, stop)
}

func (p *Manager) rgbSTPLiveChannels() []*Channel {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	channels := make([]*Channel, 0, len(p.channelMap))
	for _, c := range p.channelMap {
		if c != nil {
			channels = append(channels, c)
		}
	}
	return channels
}

// A channel-owned RGB carrier is not a personal-wallet carrier. Keep the
// existing shared tip monitor alive even after the last wallet RGB asset
// moves into an active private channel; this creates no second watcher.
func (p *Manager) hasRGBSTPIndexWork() bool {
	if p.rgbManager == nil {
		return false
	}
	for _, c := range p.rgbSTPLiveChannels() {
		c.Mutex.RLock()
		needed := c.Status == CS_READY && hasSTPRGBPayMaterial(c)
		c.Mutex.RUnlock()
		if needed {
			return true
		}
	}
	return false
}

func (p *Manager) publishRGBSTPIndex(r *rgb11ScopeStateRegistry, stop <-chan struct{}) {
	defer p.finishAccountBackgroundTask()
	for {
		r.mu.Lock()
		select {
		case <-stop:
			r.stpIndexRunning = false
			r.mu.Unlock()
			return
		default:
		}
		tip := r.stpIndexPending
		if tip.point.Hash == "" {
			r.stpIndexRunning = false
			r.mu.Unlock()
			return
		}
		r.stpIndexPending = rgbSTPIndexTip{}
		previous := r.stpIndexRoots
		r.mu.Unlock()

		fresh := make(map[string]*rgbSTPIndexRoot)
	scan:
		for _, channel := range p.rgbSTPLiveChannels() {
			select {
			case <-stop:
				break scan
			default:
			}
			channel.Mutex.RLock()
			id := channel.ChannelId
			scope, backing := rgbSTPIndexScope(channel)
			status := channel.Status
			height := channel.CommitHeight
			inventoryHash := rgbLiveInventoryDigest(channel)
			channel.Mutex.RUnlock()
			if scope == ([32]byte{}) || status != CS_READY {
				continue
			}
			prior := previous[id]
			if prior != nil && prior.scope == scope && prior.tip.epoch == tip.epoch && prior.tip.projection == tip.projection &&
				prior.commitHeight == height && prior.inventory == inventoryHash {
				// Promotion on the same chain needs no proof validation.
				copy := *prior
				copy.tip = tip
				fresh[id] = &copy
				continue
			}
			root, err := p.buildRGBSTPIndex(channel, scope, backing, prior, tip)
			if err == nil {
				fresh[id] = root
			}
		}

		r.mu.Lock()
		if !r.stopping && r.stpObservedTip == tip && r.stpProjectionEpoch == tip.projection && p.l1CarrierReorgEpoch.Load() == tip.epoch {
			for id, root := range fresh {
				if now := r.stpIndexRoots[id]; now != nil && now.scope == root.scope &&
					now.tip.epoch == tip.epoch && now.tip.projection == tip.projection && now.commitHeight > root.commitHeight {
					copied := *now
					copied.tip = tip
					fresh[id] = &copied
				}
			}
			// A newer callback publication can arrive after this scan skipped
			// the changing channel. Preserve only that exact same-tip result.
			for id, now := range r.stpIndexRoots {
				if now != nil && now.expansionCommitHeight > 0 && now.expansionCommitHeight == now.commitHeight &&
					now != previous[id] && now.tip == tip && fresh[id] == nil {
					fresh[id] = now
				}
			}
			r.stpIndexRoots = fresh
		}
		r.mu.Unlock()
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
	root := r.stpIndexRoots[c.ChannelId]
	if r.stopping || root == nil || root.scope != scope || root.commitHeight != c.CommitHeight || root.tip != r.stpObservedTip ||
		root.tip.epoch != p.l1CarrierReorgEpoch.Load() || root.tip.projection != r.stpProjectionEpoch {
		return nil
	}
	return root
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

func (p *Manager) needRGBSTPPayIndex(c *Channel, protocol string, ordinary bool) (*rgbSTPIndexRoot, error) {
	if !ordinary || protocol != rgb11wallet.Protocol {
		return nil, nil
	}
	c.Mutex.RLock()
	defer c.Mutex.RUnlock()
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

// Ordinary payments pin the verified funding snapshot at admission. A new
// block on the same branch is not a new payment input. Re-check only the
// branch revocation epoch here, not publication of later tip/projection work,
// which can lag while the three-message exchange is already irrevocable.
func (p *Manager) checkRGBPayNewState(info *RevocationInfo) error {
	if info == nil || !info.RGBRecoveryJournal || info.ChannelEvidence == nil {
		return nil
	}
	facts, err := stpRGBPriorReservationEvidence(info.ChannelEvidence)
	if err != nil || facts == nil || facts.payIndex == nil {
		return err
	}
	if p.rgbManager == nil || info.Channel == nil ||
		facts.payIndex.tip.epoch != p.l1CarrierReorgEpoch.Load() {
		return fmt.Errorf("%w: Bitcoin branch changed during channel payment", errSTPRGBEvidenceMissing)
	}
	return nil
}
