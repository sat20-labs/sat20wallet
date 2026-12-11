package xap

import (
	"context"
	"errors"
	"math/big"
	"sort"

	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// TransferAmount uses a complete asset identity and integer base units. No
// ticker, floating-point amount or caller-supplied asset definition is trusted.
type TransferAmount struct {
	AssetKey string `json:"asset_key"`
	Amount   string `json:"amount"`
}

type TransferPayment struct {
	Universe      string           `json:"universe"`
	SpendChain    uint32           `json:"spend_chain"`
	OwnerRoot     string           `json:"owner_root"`
	ViewPublicKey string           `json:"view_public_key"`
	Assets        []TransferAmount `json:"assets"`
}

type TransferRequest struct {
	Chain    uint32            `json:"chain"`
	Inputs   []string          `json:"inputs"` // empty selects available whole baskets
	Payments []TransferPayment `json:"payments"`
	ExtraFee string            `json:"extra_fee"`
}

type PlannedOutput struct {
	SpendChain    uint32        `json:"spend_chain"`
	OwnerRoot     string        `json:"owner_root"`
	ViewPublicKey string        `json:"view_public_key"`
	Change        bool          `json:"change"`
	Assets        []AssetAmount `json:"assets"`
}

// TransferPlan is a read-only preview, not a reservation, PreparedAction or
// authorization to sign. It contains no plaintext Note witness or private key.
// Host fees require a later exact carrier and are deliberately not estimated.
type TransferPlan struct {
	Scope               LockerScope     `json:"scope"`
	View                indexapi.View   `json:"view"`
	Chain               uint32          `json:"chain"`
	Inputs              []AssetBasket   `json:"inputs"`
	Outputs             []PlannedOutput `json:"outputs"`
	GasFee              AssetAmount     `json:"gas_fee"`
	ExtraFee            string          `json:"extra_fee"`
	ShapeInputs         []int           `json:"shape_inputs"`
	ShapeOutputs        []int           `json:"shape_outputs"`
	Relation            string          `json:"relation"`
	VerifierFingerprint string          `json:"verifier_fingerprint"`
}

// PlanTransfer reuses the complete, authenticated balance/lock view. It never
// saves, reserves, generates proving parameters, signs or broadcasts. A caller
// must freshly validate the plan at the later construction/signing boundary.
func (m *AssetManager) PlanTransfer(ctx context.Context, keys *PersonalKeys, request TransferRequest) (TransferPlan, error) {
	snapshot, err := m.Balances(ctx, keys)
	if err != nil {
		return TransferPlan{}, err
	}
	status, err := m.client.Status(ctx)
	if err != nil {
		return TransferPlan{}, err
	}
	if !status.Ready {
		return TransferPlan{}, indexapi.ErrNotReady
	}
	if !snapshot.View.Equal(status.LiveView) {
		return TransferPlan{}, indexapi.ErrChanged
	}
	self, err := CompactRecipient(keys)
	if err != nil {
		return TransferPlan{}, err
	}
	plan, err := planTransfer(snapshot, status, m.network, self, request)
	if err != nil {
		return TransferPlan{}, err
	}
	if err = m.client.current(ctx, snapshot.View); err != nil {
		return TransferPlan{}, err
	}
	return plan, nil
}

func transferQuantity(text string, positive bool) (*big.Int, error) {
	if text == "" || len(text) > 39 {
		return nil, indexapi.ErrRequest
	}
	n, ok := new(big.Int).SetString(text, 10)
	if !ok || n.Sign() < 0 || positive && n.Sign() == 0 || n.BitLen() > 128 || n.String() != text {
		return nil, indexapi.ErrRequest
	}
	return n, nil
}

func planTransfer(snapshot AssetSnapshot, status indexapi.Status, network CompactNetwork, self txcore.Recipient, r TransferRequest) (TransferPlan, error) {
	zero := TransferPlan{}
	if err := checkNetwork(status, network); err != nil {
		return zero, err
	}
	extra, err := transferQuantity(r.ExtraFee, false)
	if err != nil || len(r.Payments) == 0 || len(r.Payments) > envelope.MaxTxOutputs || len(r.Inputs) > network.Budget.Bytes/envelope.TxInSize {
		return zero, indexapi.ErrRequest
	}
	enabled := make(map[uint32]bool)
	for _, h := range status.Identity.Hosts {
		enabled[h.Chain] = true
	}
	if !enabled[r.Chain] {
		return zero, indexapi.ErrUnsupported
	}
	metadata := make(map[string]AssetAmount)
	refs := make(map[string]asset.Ref)
	for _, a := range snapshot.Balances {
		if a.SpendChain != r.Chain || a.Deployment != nil {
			continue
		}
		n, e := indexapi.DecimalUint(a.Ref)
		if e != nil || asset.Ref(n).Validate() != nil {
			return zero, indexapi.ErrRequest
		}
		metadata[a.AssetKey] = AssetAmount{AssetKey: a.AssetKey, SpendChain: r.Chain, Ref: a.Ref, Mode: a.Mode, Precision: a.Precision}
		refs[a.AssetKey] = asset.Ref(n)
	}
	needs := make(map[string]*big.Int)
	var payments []PlannedOutput
	for _, payment := range r.Payments {
		if payment.Universe != snapshot.Scope.Universe || !enabled[payment.SpendChain] || len(payment.Assets) == 0 || len(payment.Assets) > network.Budget.Bytes/13 {
			return zero, indexapi.ErrRequest
		}
		owner, e := indexapi.ParseID(payment.OwnerRoot)
		if e != nil {
			return zero, e
		}
		view, e := indexapi.ParseID(payment.ViewPublicKey)
		if e != nil {
			return zero, e
		}
		if e = (txcore.Recipient{OwnerRoot: owner, View: view}).Validate(); e != nil {
			return zero, e
		}
		out := PlannedOutput{SpendChain: payment.SpendChain, OwnerRoot: payment.OwnerRoot, ViewPublicKey: payment.ViewPublicKey}
		seen := make(map[string]bool)
		for _, a := range payment.Assets {
			key, e := indexapi.ParseID(a.AssetKey)
			if e != nil || key == ([32]byte{}) || seen[a.AssetKey] {
				return zero, indexapi.ErrRequest
			}
			seen[a.AssetKey] = true
			amount, e := transferQuantity(a.Amount, true)
			if e != nil {
				return zero, e
			}
			item, ok := metadata[a.AssetKey]
			if !ok {
				return zero, ErrPersonalFunds
			}
			item.SpendChain, item.Amount = payment.SpendChain, amount.String()
			out.Assets = append(out.Assets, item)
			if needs[a.AssetKey] == nil {
				needs[a.AssetKey] = new(big.Int)
			}
			needs[a.AssetKey].Add(needs[a.AssetKey], amount)
		}
		sort.Slice(out.Assets, func(i, j int) bool { return refs[out.Assets[i].AssetKey] < refs[out.Assets[j].AssetKey] })
		payments = append(payments, out)
	}
	gasKey := indexapi.Hex(network.Policy.AssetKey())
	gas, ok := metadata[gasKey]
	if !ok {
		return zero, ErrPersonalFunds
	}
	policy := network.Policy.Fees(refs[gasKey])
	if gas.Mode != uint8(policy.Gas.Mode) || gas.Precision != policy.Gas.Precision {
		return zero, indexapi.ErrInstance
	}
	var inputs []AssetBasket
	totals := make(map[string]*big.Int)
	selected := make(map[string]bool)
	add := func(b AssetBasket) error {
		if b.Tier != nil {
			return indexapi.ErrUnsupported
		}
		if b.SpendChain != r.Chain || selected[b.ID] {
			return indexapi.ErrRequest
		}
		if !b.Spendable {
			return ErrPersonalImmature
		}
		if b.Reserved {
			return ErrSUTXOLocked
		}
		for _, a := range b.Assets {
			n, e := transferQuantity(a.Amount, true)
			if e != nil {
				return e
			}
			if totals[a.AssetKey] == nil {
				totals[a.AssetKey] = new(big.Int)
			}
			totals[a.AssetKey].Add(totals[a.AssetKey], n)
		}
		selected[b.ID] = true
		b.Assets = append([]AssetAmount(nil), b.Assets...)
		inputs = append(inputs, b)
		return nil
	}
	for _, id := range r.Inputs {
		point, e := indexapi.ParseOutPoint(id)
		if e != nil || point.String() != id {
			return zero, indexapi.ErrRequest
		}
		found := false
		for _, b := range snapshot.Baskets {
			if b.ID == id {
				if e = add(b); e != nil {
					return zero, e
				}
				found = true
				break
			}
		}
		if !found {
			return zero, indexapi.ErrNotFound
		}
	}
	keys := make([]string, 0, len(needs))
	for key := range needs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for {
		missing := ""
		for _, key := range keys {
			if totals[key] == nil || totals[key].Cmp(needs[key]) < 0 {
				missing = key
				break
			}
		}
		if missing == "" {
			plan, e := finishTransferPlan(snapshot, status, network, self, r, inputs, payments, metadata, refs, totals, needs, gasKey, extra)
			if e == nil || !errors.Is(e, ErrPersonalFunds) {
				return plan, e
			}
			missing = gasKey
		}
		if len(r.Inputs) > 0 {
			return zero, ErrPersonalFunds
		}
		// Deterministic bounded greedy selection, not combinatorial profile search.
		var best *AssetBasket
		bestAmount := new(big.Int)
		for i := range snapshot.Baskets {
			b := &snapshot.Baskets[i]
			if b.Tier != nil || b.SpendChain != r.Chain || !b.Spendable || b.Reserved || selected[b.ID] {
				continue
			}
			for _, a := range b.Assets {
				if a.AssetKey != missing {
					continue
				}
				n, e := transferQuantity(a.Amount, true)
				if e != nil {
					return zero, e
				}
				cmp := n.Cmp(bestAmount)
				if best == nil || cmp > 0 || cmp == 0 && (len(b.Assets) < len(best.Assets) || len(b.Assets) == len(best.Assets) && b.ID < best.ID) {
					best, bestAmount = b, n
				}
			}
		}
		if best == nil {
			return zero, ErrPersonalFunds
		}
		if err = add(*best); err != nil {
			return zero, err
		}
		if len(inputs) > network.Budget.Bytes/envelope.TxInSize {
			return zero, txcore.ErrBudget
		}
	}
}

func finishTransferPlan(snapshot AssetSnapshot, status indexapi.Status, network CompactNetwork, self txcore.Recipient, r TransferRequest, inputs []AssetBasket, payments []PlannedOutput, metadata map[string]AssetAmount, refs map[string]asset.Ref, totals, needs map[string]*big.Int, gasKey string, extra *big.Int) (TransferPlan, error) {
	zero := TransferPlan{}
	tip, ok := snapshot.View.Tip(r.Chain)
	if !ok || tip.Height < 0 || uint64(tip.Height) >= uint64(^uint32(0)) {
		return zero, indexapi.ErrNotReady
	}
	feeHeight := uint64(tip.Height) + 1
	if len(inputs) == 0 || totals[gasKey] == nil {
		return zero, ErrPersonalFunds
	}
	change := PlannedOutput{SpendChain: r.Chain, OwnerRoot: indexapi.Hex(self.OwnerRoot), ViewPublicKey: indexapi.Hex(self.View), Change: true}
	gasLeft := new(big.Int)
	for key, total := range totals {
		remaining := new(big.Int).Set(total)
		if needs[key] != nil {
			remaining.Sub(remaining, needs[key])
		}
		if remaining.Sign() < 0 {
			return zero, ErrPersonalFunds
		}
		if key == gasKey {
			gasLeft.Set(remaining)
			continue
		}
		if remaining.Sign() > 0 {
			if remaining.BitLen() > 128 {
				return zero, indexapi.ErrRequest
			}
			item := metadata[key]
			item.Amount = remaining.String()
			change.Assets = append(change.Assets, item)
		}
	}
	// The only two exact shapes are without or with a positive Gas change
	// entry. Enumerating them avoids fee/change oscillation or silent fee burns.
	for _, gasChange := range []bool{false, true} {
		out := change
		out.Assets = append([]AssetAmount(nil), change.Assets...)
		if gasChange {
			out.Assets = append(out.Assets, metadata[gasKey])
		}
		outputs := append([]PlannedOutput(nil), payments...)
		if len(out.Assets) > 0 {
			outputs = append(outputs, out)
		}
		shape := txcore.Shape{Operation: envelope.Transfer}
		for _, input := range inputs {
			shape.Inputs = append(shape.Inputs, len(input.Assets))
		}
		cross := 0
		for _, output := range outputs {
			shape.Outputs = append(shape.Outputs, len(output.Assets))
			if output.SpendChain != r.Chain {
				cross++
			}
		}
		if r.Chain>>8 == uint32(envelope.SatoshiNet) && cross != 0 {
			return zero, txcore.ErrProfile // requires the native DeAnchor builder
		}
		fee, err := network.Policy.Fees(refs[gasKey]).Quote(r.Chain, feeHeight, shape, cross, extra)
		if err != nil {
			return zero, err
		}
		left := new(big.Int).Sub(gasLeft, fee)
		if !gasChange && left.Sign() != 0 || gasChange && left.Sign() <= 0 {
			continue
		}
		if left.BitLen() > 128 {
			return zero, indexapi.ErrRequest
		}
		if err = shape.Validate(network.Budget); err != nil {
			return zero, err
		}
		fingerprint := ""
		for _, relation := range status.Identity.Relations {
			if relation.Name == shape.Relation() {
				fingerprint = relation.Fingerprint
				break
			}
		}
		if fingerprint == "" {
			return zero, ErrPersonalProfile
		}
		if len(out.Assets) > 0 {
			if gasChange {
				out.Assets[len(out.Assets)-1].Amount = left.String()
			}
			sort.Slice(out.Assets, func(i, j int) bool { return refs[out.Assets[i].AssetKey] < refs[out.Assets[j].AssetKey] })
			outputs[len(outputs)-1] = out
		}
		gas := metadata[gasKey]
		gas.Amount = fee.String()
		return TransferPlan{Scope: snapshot.Scope, View: snapshot.View, Chain: r.Chain, Inputs: inputs, Outputs: outputs, GasFee: gas, ExtraFee: extra.String(), ShapeInputs: shape.Inputs, ShapeOutputs: shape.Outputs, Relation: shape.Relation(), VerifierFingerprint: fingerprint}, nil
	}
	return zero, ErrPersonalFunds
}
