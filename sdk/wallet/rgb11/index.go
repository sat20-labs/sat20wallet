package rgb11wallet

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/btcsuite/btcd/txscript"
	indexer "github.com/sat20-labs/indexer/common"
)

// AssetIndex belongs to one published wallet/account generation. It retains
// output and allocation facts, never the snapshot or consignment bodies.
// The account includes derived keys. A script query is always physical.
type AssetIndex struct {
	account    Holdings
	walletRows map[string]RGB11Output
	known      map[string]bool
	scripts    map[string]*Holdings
	outputs    map[string]*indexer.TxOutput
	proofs     map[string][]*AllocationProof
	byContract map[string][]*AllocationProof
	contracts  map[string]string
	mixed      map[string]bool
	spendable  map[string]bool
}

type Holdings struct {
	channel bool
	assets  map[indexer.AssetName]*holding
}

type holding struct {
	available, locked *indexer.Decimal
	rows              []*indexer.TxOutput
	candidates        []*indexer.TxOutput
}

// IndexState supplies the decisions that require the wallet's validated
// custody, reservation and chain state. No callback is retained by the index.
type IndexState struct {
	Retired    map[string]bool
	Faults     map[string]error
	Available  func(*AllocationProof) bool
	OwnsFrozen func(*CarrierBinding) bool
}

func newHoldings(channel bool) *Holdings {
	return &Holdings{channel: channel, assets: make(map[indexer.AssetName]*holding)}
}

func (h *Holdings) add(asset *indexer.AssetInfo, output *indexer.TxOutput, available bool) {
	row := h.assets[asset.Name]
	if row == nil {
		row = &holding{}
		h.assets[asset.Name] = row
	}
	if output != nil {
		row.rows = append(row.rows, output)
	}
	if available {
		row.available = row.available.AddAlignPrecision(&asset.Amount)
		row.candidates = append(row.candidates, output)
	} else {
		row.locked = row.locked.AddAlignPrecision(&asset.Amount)
	}
}

func (i *AssetIndex) script(script []byte) *Holdings {
	key := string(script)
	h := i.scripts[key]
	if h == nil {
		h = newHoldings(txscript.IsPayToWitnessScriptHash(script))
		i.scripts[key] = h
	}
	return h
}

// BuildAssetIndex consumes the already classified local projection. No
// database or external service is consulted by any subsequent query.
func BuildAssetIndex(local *LocalProjection, state IndexState) (*AssetIndex, error) {
	i := &AssetIndex{
		account: *newHoldings(false), known: make(map[string]bool), walletRows: make(map[string]RGB11Output), scripts: make(map[string]*Holdings),
		outputs: make(map[string]*indexer.TxOutput), mixed: make(map[string]bool),
		proofs: make(map[string][]*AllocationProof), byContract: make(map[string][]*AllocationProof), contracts: local.contracts,
		spendable: make(map[string]bool),
	}
	for _, r := range local.Records {
		if !strings.HasPrefix(r.Key, "receive-key-") {
			continue
		}
		var key ReceiveKey
		if decode(r.Value, &key) != nil || len(key.WitnessScript) == 0 {
			return nil, ErrValidationReceipt
		}
		digest := sha256.Sum256(key.WitnessScript)
		if r.Key != "receive-key-"+hex.EncodeToString(digest[:]) {
			return nil, ErrValidationReceipt
		}
		i.script(key.WitnessScript)
		i.known[string(key.WitnessScript)] = true
	}
	// Projection records are ordered by point and asset at the storage
	// boundary. Preserve this order when spending all co-located allocations.
	for _, proof := range local.Proofs {
		point := proof.OutPoint
		id := i.contracts[proof.ConsignmentHash]
		i.proofs[point] = append(i.proofs[point], proof)
		if !state.Retired[point] && ProofCurrent(proof) {
			i.byContract[id] = append(i.byContract[id], proof)
		}
	}
	for _, binding := range local.DamagedCarriers {
		if binding != nil {
			i.script(binding.ActualPkScript)
		}
	}
	// One deterministic order for account selection and exact script lists.
	points := make([]string, 0, len(local.Outputs))
	for point := range local.Outputs {
		if !state.Retired[point] {
			points = append(points, point)
		}
	}
	sort.Strings(points)
	for _, point := range points {
		output := local.Outputs[point]
		if output == nil || output.OutPointStr != point {
			return nil, ErrProjectionMismatch
		}
		projected := output.Clone()
		projected.Assets = nil
		channel := txscript.IsPayToWitnessScriptHash(output.OutValue.PkScript)
		var frozen indexer.TxAssets
		protected := local.Points[point]
		for j := range output.Assets {
			asset := &output.Assets[j]
			if asset.Name.Protocol != Protocol {
				continue
			}
			if local.Points[point] {
				if !channel && state.OwnsFrozen(local.FrozenAmounts[point][asset.Name]) {
					frozen = append(frozen, *asset.Clone())
					i.account.add(asset, nil, false)
					i.script(output.OutValue.PkScript).add(asset, nil, false)
				}
				continue
			}
			proof := i.Allocation(point, asset.Name)
			if proof == nil {
				state.Faults[point] = fmt.Errorf("%w: proof missing for %s %s", ErrRGB11Inconsistent, point, asset.Name.String())
				protected = true
				continue
			}
			if !ProofCurrent(proof) {
				protected = protected || proof.Status != "spending"
				continue
			}
			protected = true
			projected.Assets = append(projected.Assets, *asset.Clone())
		}
		if !protected {
			continue
		}
		i.outputs[point] = projected
		script := i.script(projected.OutValue.PkScript)
		if len(frozen) > 0 {
			i.walletRows[point] = RGB11Output{OutPointStr: point, Assets: frozen}
		}
		if state.Faults[point] != nil {
			continue
		}
		if !channel && len(projected.Assets) > 0 {
			i.walletRows[point] = RGB11Output{OutPointStr: point, Assets: projected.Assets}
		}
		if len(output.Assets) != 1 || len(i.proofs[point]) != 1 {
			i.mixed[point] = true
		}
		for j := range projected.Assets {
			asset := &projected.Assets[j]
			if projected.GetAsset(&asset.Name) == nil {
				continue
			}
			available := !channel && state.Available(i.Allocation(point, asset.Name))
			script.add(asset, projected, available)
			if !channel {
				i.account.add(asset, projected, available)
			}
			if available {
				i.spendable[point] = true
			}
		}
	}
	return i, nil
}

// WalletOutputs includes authenticated frozen amounts for detail screens.
// These rows never participate in selection or signing.
func (i *AssetIndex) WalletOutputs() []*RGB11Output {
	out := make([]*RGB11Output, len(i.walletRows))
	for k, key := range slices.Sorted(maps.Keys(i.walletRows)) {
		row := i.walletRows[key]
		out[k] = &RGB11Output{OutPointStr: row.OutPointStr, Assets: row.Assets.Clone()}
	}
	return out
}

func ProofCurrent(p *AllocationProof) bool {
	return p != nil && p.Status != "spending" && p.Status != "inconsistent" && p.Status != "orphaned"
}

func (i *AssetIndex) Holdings(script []byte) *Holdings {
	if script == nil {
		return &i.account
	}
	return i.scripts[string(script)]
}

func (i *AssetIndex) Scripts(visit func(string)) {
	for script := range i.scripts {
		visit(script)
	}
}

// Borrowed records stay private to SDK readers. Clone before passing to a
// caller that can mutate them (including the script slice in a TxOutput).
func (i *AssetIndex) Output(point string) *indexer.TxOutput       { return i.outputs[point] }
func (i *AssetIndex) Outputs() map[string]*indexer.TxOutput       { return i.outputs }
func (i *AssetIndex) IsAvailable(point string) bool               { return i.spendable[point] }
func (i *AssetIndex) IsMixed(point string) bool                   { return i.mixed[point] }
func (i *AssetIndex) Allocations(point string) []*AllocationProof { return i.proofs[point] }
func (i *AssetIndex) Allocation(point string, name indexer.AssetName) *AllocationProof {
	for _, proof := range i.proofs[point] {
		if proof.AssetName == name {
			return proof
		}
	}
	return nil
}
func (i *AssetIndex) ContractID(proof *AllocationProof) string {
	return i.contracts[proof.ConsignmentHash]
}
func (i *AssetIndex) ForContract(id string) []*AllocationProof { return i.byContract[id] }

func (h *Holdings) IsChannel() bool { return h != nil && h.channel }

func (h *Holdings) Names() []indexer.AssetName {
	names := make([]indexer.AssetName, 0, len(h.assets))
	for name := range h.assets {
		names = append(names, name)
	}
	return names
}

func (h *Holdings) Rows(name indexer.AssetName) []*indexer.TxOutput {
	if h == nil || h.assets[name] == nil {
		return nil
	}
	return h.assets[name].rows
}

func (h *Holdings) Candidates(name indexer.AssetName) []*indexer.TxOutput {
	if h == nil || h.assets[name] == nil {
		return nil
	}
	return h.assets[name].candidates
}

// Balance without a dynamic lock filter is a single map lookup. A live
// filter only visits candidates of the requested asset.
func (h *Holdings) Balance(name indexer.AssetName, blocked func(string) bool) (available, locked *indexer.Decimal) {
	if h == nil || h.assets[name] == nil {
		return nil, nil
	}
	row := h.assets[name]
	available, locked = row.available.Clone(), row.locked.Clone()
	if blocked != nil {
		for _, out := range row.candidates {
			if blocked(out.OutPointStr) {
				amount := out.GetAsset(&name)
				available = available.SubAlignPrecision(amount)
				locked = locked.AddAlignPrecision(amount)
			}
		}
	}
	return available, locked
}

func CloneOutput(out *indexer.TxOutput) *indexer.TxOutput {
	copy := out.Clone()
	copy.OutValue.PkScript = bytes.Clone(out.OutValue.PkScript)
	return copy
}

// WithChanges leaves the previous generation usable by readers. Only
// touched script/asset groups receive new selection lists and balance deltas.
func (i *AssetIndex) WithChanges(d *AssetIndex, points, removed map[string]bool) *AssetIndex {
	n := &AssetIndex{
		outputs: maps.Clone(i.outputs), proofs: maps.Clone(i.proofs), mixed: maps.Clone(i.mixed),
		spendable: maps.Clone(i.spendable), walletRows: maps.Clone(i.walletRows),
		contracts: maps.Clone(i.contracts), byContract: maps.Clone(i.byContract),
		known: maps.Clone(i.known), scripts: maps.Clone(i.scripts), account: copyHoldings(&i.account),
	}
	scripts := maps.Clone(removed)
	for k := range removed {
		delete(n.known, k)
	}
	ids := make(map[string]bool)
	for pt := range points {
		if old := i.outputs[pt]; old != nil {
			scripts[string(old.OutValue.PkScript)] = true
		}
		for _, p := range i.proofs[pt] {
			ids[i.ContractID(p)] = true
		}
		delete(n.outputs, pt)
		delete(n.proofs, pt)
		delete(n.mixed, pt)
		delete(n.spendable, pt)
		delete(n.walletRows, pt)
	}
	maps.Copy(n.outputs, d.outputs)
	maps.Copy(n.proofs, d.proofs)
	maps.Copy(n.mixed, d.mixed)
	maps.Copy(n.spendable, d.spendable)
	maps.Copy(n.walletRows, d.walletRows)
	maps.Copy(n.contracts, d.contracts)
	maps.Copy(n.known, d.known)
	for id := range d.byContract {
		ids[id] = true
	}
	for id := range ids {
		rows := slices.DeleteFunc(slices.Clone(i.byContract[id]), func(a *AllocationProof) bool { return points[a.OutPoint] })
		rows = append(rows, d.byContract[id]...)
		slices.SortFunc(rows, func(a, b *AllocationProof) int {
			if a.OutPoint == b.OutPoint {
				return strings.Compare(a.AssetName.String(), b.AssetName.String())
			}
			return strings.Compare(a.OutPoint, b.OutPoint)
		})
		if len(rows) == 0 {
			delete(n.byContract, id)
		} else {
			n.byContract[id] = rows
		}
	}
	for script := range d.scripts {
		scripts[script] = true
	}
	for script := range scripts {
		h := copyHoldings(i.scripts[script])
		if d.scripts[script] != nil {
			h.channel = d.scripts[script].channel
		}
		n.scripts[script] = &h
	}
	for pt := range points {
		out := i.outputs[pt]
		if out == nil {
			continue
		}
		h := n.scripts[string(out.OutValue.PkScript)]
		if h.channel {
			h.remove(pt, out.Assets)
			continue
		}
		assets := i.walletRows[pt].Assets
		h.remove(pt, assets)
		n.account.remove(pt, assets)
	}
	n.account.merge(&d.account)
	for script := range scripts {
		h := n.scripts[script]
		h.merge(d.scripts[script])
		if len(h.assets) == 0 && !n.known[script] && d.scripts[script] == nil {
			delete(n.scripts, script)
		}
	}
	return n
}

func copyHoldings(old *Holdings) Holdings {
	if old == nil {
		return *newHoldings(false)
	}
	return Holdings{channel: old.channel, assets: maps.Clone(old.assets)}
}

func (h *Holdings) remove(point string, assets indexer.TxAssets) {
	drop := func(rows []*indexer.TxOutput) ([]*indexer.TxOutput, bool) {
		k, ok := slices.BinarySearchFunc(rows, point, func(o *indexer.TxOutput, p string) int { return strings.Compare(o.OutPointStr, p) })
		if !ok {
			return rows, false
		}
		return slices.Delete(slices.Clone(rows), k, k+1), true
	}
	for _, asset := range assets {
		old := h.assets[asset.Name]
		if old == nil {
			continue
		}
		row := *old
		row.rows, _ = drop(row.rows)
		var available bool
		row.candidates, available = drop(row.candidates)
		if available {
			row.available = row.available.SubAlignPrecision(&asset.Amount)
		} else {
			row.locked = row.locked.SubAlignPrecision(&asset.Amount)
		}
		if len(row.rows) == 0 && row.locked.Sign() == 0 && row.available.Sign() == 0 {
			delete(h.assets, asset.Name)
		} else {
			h.assets[asset.Name] = &row
		}
	}
}

func (h *Holdings) merge(other *Holdings) {
	if other == nil {
		return
	}
	join := func(a, b []*indexer.TxOutput) []*indexer.TxOutput {
		if len(b) == 0 {
			return a
		}
		out := slices.Concat(a, b)
		slices.SortFunc(out, func(x, y *indexer.TxOutput) int { return strings.Compare(x.OutPointStr, y.OutPointStr) })
		return out
	}
	for name, add := range other.assets {
		if old := h.assets[name]; old != nil {
			h.assets[name] = &holding{available: old.available.AddAlignPrecision(add.available),
				locked: old.locked.AddAlignPrecision(add.locked), rows: join(old.rows, add.rows), candidates: join(old.candidates, add.candidates)}
		} else {
			h.assets[name] = add
		}
	}
}
