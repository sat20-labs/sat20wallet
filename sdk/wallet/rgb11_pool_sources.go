package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

type rgbPoolQuery struct {
	channel string
	asset   indexer.AssetName
}

type rgbPoolOwner struct {
	scope, address, key string
}

func rgbPoolOwnerOf(wallet common.Wallet) rgbPoolOwner {
	if wallet == nil || wallet.GetPaymentPubKey() == nil {
		return rgbPoolOwner{}
	}
	return rgbPoolOwner{rgb11StorageScope(wallet.GetId(), wallet.GetSubAccount()), wallet.GetAddress(), string(wallet.GetPaymentPubKey().SerializeCompressed())}
}

type rgbPoolEntry struct {
	owner           rgbPoolOwner
	query           rgbPoolQuery
	output          *TxOutput
	proof, contract string
	blocked         bool

	// Guarded by the registry. No proof bytes or signing keys are retained.
	registered, receipt bool
}

type rgbPoolList struct {
	owner   rgbPoolOwner
	outputs []*TxOutput
	amount  *Decimal
	err     error
}

// A new pointer supersedes any in-flight read, including at the same tip.
type rgbPoolCheck struct {
	entry   *rgbPoolEntry
	recheck bool
}

// All maps belong to the existing publication lock. Entries are discovered
// from live RGB carriers, never by enumerating the channel history.
type rgbPoolSources struct {
	scopes   map[string]map[string]*rgbPoolEntry
	groups   map[rgbPoolQuery]map[*rgbPoolEntry]struct{}
	lists    map[rgbPoolQuery]rgbPoolList
	pending  map[*rgbPoolEntry]*rgbPoolCheck
	branches map[string]uint64
	paused   bool
}

func (v *l1AssetView) trackPoolOutput(owner rgbPoolOwner, out *TxOutput, conflict bool) error {
	point := out.OutPointStr
	allocations := v.index.Allocations(point)
	if len(allocations) == 0 || len(out.Assets) == 0 && v.faults[point] == nil && !conflict {
		return nil
	}
	channel, err := GetP2WSHaddressFromScript(out.OutValue.PkScript)
	if err != nil {
		return err
	}
	if v.pool == nil {
		v.pool = make(map[string]*rgbPoolEntry)
	}
	proof := allocations[0]
	v.pool[point] = &rgbPoolEntry{
		owner: owner, query: rgbPoolQuery{channel, proof.AssetName}, output: out,
		proof: proof.ValidationHash, contract: v.index.ContractID(proof),
		blocked: conflict || v.faults[point] != nil || v.index.IsMixed(point) || len(out.Assets) != 1,
	}
	return nil
}

func (e *rgbPoolEntry) matches(out *TxOutput) bool {
	return out != nil && len(out.Assets) == 1 && !e.blocked && e.output.OutPointStr == out.OutPointStr &&
		e.output.Value() == out.Value() && bytes.Equal(e.output.OutValue.PkScript, out.OutValue.PkScript) &&
		e.query.asset == out.Assets[0].Name && out.Assets[0].BindingSat == 0 &&
		out.Assets[0].Amount.Validate() == nil && out.Assets[0].Amount.Precision == e.output.Assets[0].Amount.Precision &&
		e.output.Assets[0].Amount.Cmp(&out.Assets[0].Amount) == 0
}

// Link only the publishing account. Stable carriers keep their admission and
// any outstanding retry across unrelated projection generations.
func (s *rgbPoolSources) link(scope string, next map[string]*rgbPoolEntry) {
	old := s.scopes[scope]
	if len(old) == 0 && len(next) == 0 {
		return
	}
	if s.scopes == nil {
		s.scopes = make(map[string]map[string]*rgbPoolEntry)
		s.groups = make(map[rgbPoolQuery]map[*rgbPoolEntry]struct{})
		s.lists = make(map[rgbPoolQuery]rgbPoolList)
		s.pending = make(map[*rgbPoolEntry]*rgbPoolCheck)
	}
	changed := make(map[rgbPoolQuery]bool)
	for point, prev := range old {
		entry := next[point]
		if entry != nil && prev.query == entry.query && prev.owner == entry.owner && prev.proof == entry.proof &&
			!entry.blocked && prev.matches(entry.output) {
			next[point] = prev
			continue
		}
		delete(s.groups[prev.query], prev)
		delete(s.pending, prev)
		changed[prev.query] = true
	}
	for point, e := range next {
		if old[point] == e {
			continue
		}
		if s.groups[e.query] == nil {
			s.groups[e.query] = make(map[*rgbPoolEntry]struct{})
		}
		s.groups[e.query][e] = struct{}{}
		if !e.blocked {
			s.pending[e] = &rgbPoolCheck{e, s.branches[e.query.channel] != 0}
		}
		changed[e.query] = true
	}
	if len(next) == 0 {
		delete(s.scopes, scope)
	} else {
		s.scopes[scope] = next
	}
	for query := range changed {
		s.publish(query)
	}
}

// Only the affected asset in its channel gets a new immutable result.
func (s *rgbPoolSources) publish(query rgbPoolQuery) {
	group := s.groups[query]
	if len(group) == 0 {
		delete(s.groups, query)
		delete(s.lists, query)
		return
	}
	var list rgbPoolList
	for e := range group {
		if e.blocked || s.pending[e] != nil {
			list.err = errL1ViewUnpublished
			break
		}
		if !e.registered {
			continue
		}
		if list.owner.scope != "" && list.owner != e.owner {
			list.err = fmt.Errorf("conflicting RGB11 public channel owners")
			break
		}
		list.owner = e.owner
		list.outputs = append(list.outputs, e.output)
		list.amount = list.amount.AddAlignPrecision(&e.output.Assets[0].Amount)
	}
	sort.Slice(list.outputs, func(i, j int) bool { return list.outputs[i].OutPointStr < list.outputs[j].OutPointStr })
	s.lists[query] = list
}

func (r *rgb11ScopeStateRegistry) poolReady(scope string) bool {
	state := r.states[scope]
	return !r.stopping && r.assetViews[scope] != nil && state.coldStartup == 0 &&
		!rgb11ColdCarrierScopeUnverified(state.ColdCarrierCheck)
}

func (p *Manager) readRGBPoolList(wallet common.Wallet, channel string, asset indexer.AssetName) (rgbPoolList, error) {
	if p == nil || p.rgbManager == nil || wallet == nil {
		return rgbPoolList{}, errL1ViewUnpublished
	}
	owner := rgbPoolOwnerOf(wallet)
	account, ok := p.localRGB11ScopeForAddress(owner.address)
	if !ok || account.walletID != wallet.GetId() || account.accountIndex != wallet.GetSubAccount() {
		return rgbPoolList{}, fmt.Errorf("RGB11 channel wallet is not a known local account")
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	s := &p.stpAssets.poolSources
	if p.accountGeneration != account.generation || !r.poolReady(owner.scope) || s.paused ||
		p.stpAssets.stpReconciledTip.epoch != p.l1CarrierReorgEpoch.Load() {
		return rgbPoolList{}, errL1ViewUnpublished
	}
	query := rgbPoolQuery{channel, asset}
	if err := r.assetViews[owner.scope].poolFaults[query]; err != nil {
		return rgbPoolList{}, err
	}
	list := s.lists[query]
	if list.err != nil {
		return rgbPoolList{}, list.err
	}
	if list.owner.scope != "" && list.owner != owner {
		return rgbPoolList{}, fmt.Errorf("RGB11 channel inventory belongs to another account")
	}
	return list, nil
}

func (p *Manager) hasRGBPoolWork() bool {
	if p.rgbManager == nil {
		return false
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(p.stpAssets.poolSources.groups) != 0
}

func (p *Manager) pauseRGBPoolQuotes() {
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	p.stpAssets.poolSources.paused = true
	r.mu.Unlock()
}

func (p *Manager) poolReceiptBranch(channel string) uint64 {
	if p.rgbManager == nil {
		return 0
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	return p.stpAssets.poolSources.branches[channel]
}

func (p *Manager) invalidatePoolReceipts(channel string, asset *indexer.AssetName) {
	if p.rgbManager == nil || asset == nil {
		return
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &p.stpAssets.poolSources
	if s.branches == nil {
		s.branches = make(map[string]uint64)
	}
	s.branches[channel]++
	query := rgbPoolQuery{channel, *asset}
	for e := range s.groups[query] {
		if !e.blocked && (e.receipt || s.pending[e] != nil) {
			s.pending[e] = &rgbPoolCheck{e, true}
		}
	}
	s.publish(query)
}

func (p *Manager) invalidatePoolPoint(point string) {
	if p.rgbManager == nil {
		return
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &p.stpAssets.poolSources
	for _, entries := range s.scopes {
		if e := entries[point]; e != nil && !e.blocked {
			prior := s.pending[e]
			s.pending[e] = &rgbPoolCheck{e, prior != nil && prior.recheck}
			s.lists[e.query] = rgbPoolList{err: errL1ViewUnpublished}
		}
	}
}

func poolHasReceipt(src *RGB11ChannelSource) bool {
	return len(src.PrivateWitness) != 0 || len(src.DescendTxIDs) != 0
}

// The admission already proved this source and receipt on the current
// chains. Serialize the byte comparison with monotonic receipt appends.
func (p *Manager) publishPoolAdmission(wallet common.Wallet, source *RGB11ChannelSource, epoch, branch uint64) {
	frontier := p.l1CarrierPublicationGeneration.Load()
	if epoch != p.l1CarrierReorgEpoch.Load() || p.requireCoreL1Branch() != nil {
		return
	}
	owner := rgbPoolOwnerOf(wallet)
	point := source.Output.OutPointStr
	raw, err := json.Marshal(source)
	if err != nil {
		return
	}
	rgb11ChannelInventoryMu.Lock()
	defer rgb11ChannelInventoryMu.Unlock()
	if p.IsServerMode() {
		if _, err := p.GetDB().Read(rgbPoolSpendKey(owner.scope, source.ChannelID, point)); !errors.Is(err, indexer.ErrKeyNotFound) {
			return
		}
	}
	stored, err := p.GetDB().Read(rgb11ChannelInventoryKey(source.ChannelID, point))
	if err != nil || !bytes.Equal(raw, stored) {
		return
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &p.stpAssets.poolSources
	e := s.scopes[owner.scope][point]
	if !r.poolReady(owner.scope) || e == nil || e.owner != owner || e.query.channel != source.ChannelID || !e.matches(source.Output) ||
		epoch != p.l1CarrierReorgEpoch.Load() || s.branches[source.ChannelID] != branch ||
		frontier != p.l1CarrierPublicationGeneration.Load() {
		return
	}
	e.registered, e.receipt = true, poolHasReceipt(source)
	delete(s.pending, e)
	s.publish(e.query)
}

// Restore only a projected carrier's exact authenticated local registration.
// A generic P2WSH allocation (including unregistered change) is not a pool.
// Only a notified receipt fork needs the original online settlement check.
func (p *Manager) checkRGBPoolPoint(ctx context.Context, job *rgbPoolCheck) (bool, bool, error) {
	e := job.entry
	src, err := p.loadRGB11ChannelSource(e.query.channel, e.output.OutPointStr)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !e.matches(src.Output) {
		return false, false, fmt.Errorf("RGB11 pool carrier differs from its registered source")
	}
	scope, ok := p.localRGB11ScopeForAddress(e.owner.address)
	if !ok {
		return false, false, errL1ViewUnpublished
	}
	account, ok := p.materializeLocalRGB11Scope(scope)
	if !ok || rgbPoolOwnerOf(account.Wallet) != e.owner {
		return false, false, errL1ViewUnpublished
	}
	if _, _, err := p.channelOwnerWitness(account.Wallet, e.query.channel); err != nil {
		return false, false, err
	}
	if p.IsServerMode() {
		point := e.output.OutPointStr
		_, err := p.GetDB().Read(rgbPoolSpendKey(e.owner.scope, e.query.channel, point))
		if err == nil {
			// After signing or restart a cosigner may have no pending send to
			// wake the normal monitor. Reconcile this carrier before admission.
			manager, err := p.newScopedRGB11Manager(account)
			if err != nil {
				return false, false, err
			}
			ctx = context.WithValue(ctx, rgb11ChainObservationKey{}, true)
			_, err = manager.runRGB11Refresh(ctx, []string{point})
			return false, false, err
		}
		if !errors.Is(err, indexer.ErrKeyNotFound) {
			return false, false, err
		}
	}
	material, err := nativeproof.Decode(src.PublicProof)
	if err != nil {
		return false, false, err
	}
	container, err := consignment.DecodeFile(material.Consignment)
	if err != nil || !container.GenesisValid || container.ContractID != e.contract {
		return false, false, fmt.Errorf("RGB11 pool proof differs from projected contract")
	}
	receipt := poolHasReceipt(src)
	if job.recheck && receipt {
		if p.l2IndexerClient == nil {
			return false, false, errL1ViewUnpublished
		}
		height := p.l2IndexerClient.GetSyncHeight()
		hash, err := p.l2IndexerClient.GetBlockHash(height)
		if err != nil || height < 0 || !canonicalSettlementTxID(hash) {
			return false, false, errL1ViewUnpublished
		}
		if err := p.ValidateRGB11ChannelReceipt(ctx, account.Wallet, e.query.channel, src); err != nil {
			return false, false, err
		}
		if current, err := p.l2IndexerClient.GetBlockHash(height); err != nil || current != hash {
			return false, false, errL1ViewUnpublished
		}
	}
	return true, receipt, nil
}

// The Bitcoin consumer already proved the tip and applied carrier changes.
// An empty work set costs no inventory or evidence reads. Failed jobs stay
// in the set, even if neither chain advances before the next monitor tick.
func (p *Manager) publishRGBPoolSources(ctx context.Context, observed *bitcoinMonitorTip) {
	if observed == nil || ctx.Err() != nil || p.requireCoreL1Branch() != nil {
		return
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	s := &p.stpAssets.poolSources
	tip := p.stpAssets.stpReconciledTip
	frontier := p.l1CarrierPublicationGeneration.Load()
	current := func() bool {
		return !r.stopping && p.stpAssets.stpReconciledTip == tip && p.stpAssets.stpObservedTip == tip && tip.point == observed.point &&
			r.projectionEpoch == tip.projection && p.l1CarrierReorgEpoch.Load() == tip.epoch &&
			frontier == p.l1CarrierPublicationGeneration.Load()
	}
	if !current() {
		r.mu.Unlock()
		return
	}
	s.paused = false
	jobs := make([]*rgbPoolCheck, 0, len(s.pending))
	for e, job := range s.pending {
		if r.poolReady(e.owner.scope) {
			jobs = append(jobs, job)
		}
	}
	r.mu.Unlock()
	if len(jobs) == 0 {
		return
	}
	type checkedPoint struct {
		job                 *rgbPoolCheck
		registered, receipt bool
	}
	results := make([]checkedPoint, 0, len(jobs))
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		registered, receipt, err := p.checkRGBPoolPoint(ctx, job)
		if err == nil {
			results = append(results, checkedPoint{job, registered, receipt})
		}
	}
	if len(results) == 0 || ctx.Err() != nil || p.requireCoreL1Branch() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !current() {
		return
	}
	changed := make(map[rgbPoolQuery]bool)
	for _, result := range results {
		e := result.job.entry
		if s.pending[e] != result.job || !r.poolReady(e.owner.scope) {
			continue
		}
		delete(s.pending, e)
		e.registered, e.receipt = result.registered, result.receipt
		changed[e.query] = true
	}
	for query := range changed {
		s.publish(query)
	}
}
