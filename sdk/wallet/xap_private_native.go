//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"math/big"
	"slices"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type nativeWalletFee struct {
	gas      *wire.OutPoint
	sats     []wire.OutPoint
	gasFee   *big.Int
	satFee   int64
	relation string
}

// The single-receipt exact charge uses the same funded creation key
// selected by prepareFAllocation. Other payments use their actual rows.
func (q DevPrivatePay) gasRelation(k *txcore.PlanKeys, f devFunds, refund, withSats bool) string {
	if q.Mode == "F" {
		return f.relation
	}
	if q.Target == "F" && len(f.rows) == 1 && len(f.back) == 0 && !refund && !withSats {
		in := f.rows[0]
		if in.Entries < 1 {
			return ""
		}
		if in.Entries > len(k.Conversions) {
			keys, err := k.Baskets.ConversionsFor(in.Entries)
			if err != nil || keys.ExactFromT == nil || keys.ExactFromM == nil {
				return ""
			}
			if in.Tier == txcore.TierAmountHidden && keys.ExactCredit != nil {
				return k.TransferRelation(keys.ExactCredit.Relation())
			}
			if in.Tier == txcore.TierTransparent {
				return k.TransferRelation(keys.ExactFromT.Relation())
			}
			if in.Tier == txcore.TierAssetHidden {
				return k.TransferRelation(keys.ExactFromM.Relation())
			}
			return ""
		}
		keys := k.Conversions[in.Entries-1]
		switch in.Tier {
		case txcore.TierTransparent:
			return keys.ExactFromT.Relation()
		case txcore.TierAmountHidden:
			return keys.ExactCredit.Relation()
		default:
			return keys.ExactFromM.Relation()
		}
	}
	out, _ := devTier(q.Target)
	l := txcore.BasketLayout{Inputs: f.rows, Outputs: []txcore.BasketRow{{Tier: out, Entries: 1}}}
	if len(f.back) > 0 {
		tier, _ := devTier(q.Mode)
		at := 1
		if q.Target == "F" {
			at = 0
		}
		l.Outputs = slices.Insert(l.Outputs, at, txcore.BasketRow{Tier: tier, Entries: len(f.back)})
	}
	l = l.WithNativeGas(refund)
	if q.Target == "F" {
		return k.TransferRelation(l.NativeRelation(false))
	}
	return k.TransferRelation(txcore.PaymentSemiLayout(l.Inputs, l.Outputs...).Relation())
}

// Prefer one independent T GAS output. Try ordinary sats and then
// combine both when necessary. Never draw a fee from hidden principal.
func (p *Manager) nativePrivateFee(ctx context.Context, c *xap.IndexClient, k *txcore.PlanKeys, h XAPTAccount, q DevPrivatePay, f devFunds, r account.Rules, base *big.Int) (nativeWalletFee, error) {
	var z nativeWalletFee
	p.mutex.RLock()
	locker := p.utxoLockerL2
	p.mutex.RUnlock()
	if locker == nil || locker.Reload(h.Address) != nil {
		return z, indexapi.ErrNotReady
	}
	rates, err := amount.FeeRatesAt(account.PlanNativeChain, h.Heads.Native.Height+1)
	if err != nil {
		return z, err
	}
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(r.GasPrecision)), nil)
	var gas []xap.NativeTCoin
	var sats []wire.OutPoint
	var total int64
	seen := make(map[wire.OutPoint]bool)
	for _, point := range f.points {
		seen[wire.OutPoint{Hash: chainhash.Hash(point.Hash), Index: point.Index}] = true
	}
	missing := false
	// For each possible change pair solve paid sats + whole GAS = fee.
	// An absent change requires an exact spend of that input.
	try := func(coin *xap.NativeTCoin) (nativeWalletFee, bool) {
		var point *wire.OutPoint
		var available *big.Int
		if coin != nil {
			point = &coin.OutPoint
			available = coin.Previous.Output.Assets[0].Amount.Value
		}
		for change := 0; change < 4; change++ {
			gc, sc := change&1 != 0, change&2 != 0
			if gc && coin == nil || sc && total == 0 {
				continue
			}
			n := len(sats)
			if coin != nil {
				n++
			}
			due := base.Int64() + int64(n)*int64(rates.Input[0])
			if gc {
				due += int64(rates.Output[0])
			}
			if sc {
				due += int64(rates.Output[0])
			}
			paid := total
			if sc {
				paid = due
				if coin != nil {
					budget := new(big.Int).Set(available)
					if gc {
						budget.Sub(budget, big.NewInt(1))
					}
					whole := budget.Quo(budget, unit)
					if whole.Cmp(big.NewInt(due)) >= 0 {
						paid = 1
					} else {
						paid -= whole.Int64()
					}
				}
				if paid >= total {
					continue
				}
			}
			if paid > due || (paid == 0) != (len(sats) == 0) {
				continue
			}
			charge := new(big.Int).Mul(big.NewInt(due-paid), unit)
			if coin == nil && charge.Sign() != 0 || coin != nil && (charge.Sign() <= 0 || charge.Cmp(available) > 0 || gc != (charge.Cmp(available) < 0)) {
				continue
			}
			relation := f.relation
			if coin != nil {
				relation = q.gasRelation(k, f, gc, total != 0)
			}
			if !k.HasRelation(relation) {
				missing = true
				continue
			}
			return nativeWalletFee{gas: point, sats: sats, gasFee: charge, satFee: paid, relation: relation}, true
		}
		return z, false
	}
	if !base.IsInt64() || base.Sign() <= 0 {
		return z, indexapi.ErrRequest
	}
	for _, plain := range []bool{false, true} {
		var cursor *xap.NativeTCursor
		read := c.NativeTOutputs
		if plain {
			read = c.NativeSatOutputs
		}
		for {
			page, e := read(ctx, h.Address, cursor, indexapi.MaxItems)
			if e != nil {
				return z, e
			}
			if page.Heads != h.Heads {
				return z, indexapi.ErrChanged
			}
			for _, coin := range page.Coins {
				op := coin.OutPoint
				if seen[op] || !coin.Spendable || locker.IsLocked(op.String()) {
					continue
				}
				seen[op] = true
				out := coin.Previous.Output
				if !plain {
					if out.Value != 0 || len(out.Assets) != 1 || out.Assets[0].Name.Ticker != "gas" {
						continue
					}
					a := out.Assets[0]
					reg := coin.Previous.Assets[a.Name]
					if reg.Deployment.HostTxID != r.GasTxID || reg.Precision != r.GasPrecision || a.Amount.Precision != int(r.GasPrecision) || a.Amount.Value == nil || a.Amount.Value.Sign() <= 0 {
						return z, indexapi.ErrChanged
					}
					if plan, ok := try(&coin); ok {
						return plan, nil
					}
					gas = append(gas, coin)
					continue
				}
				if out.Value <= 0 || out.Value > btcutil.MaxSatoshi-total {
					return z, indexapi.ErrChanged
				}
				total += out.Value
				sats = append(sats, op)
				if plan, ok := try(nil); ok {
					return plan, nil
				}
				for i := range gas {
					if plan, ok := try(&gas[i]); ok {
						return plan, nil
					}
				}
			}
			cursor = page.Next
			if cursor == nil {
				break
			}
		}
	}
	if missing {
		return z, ErrDevLayout
	}
	return z, indexapi.ErrNotReady
}

func (p *Manager) privateNative(ctx context.Context, s *xapSession, c *xap.IndexClient, k *txcore.PlanKeys, q DevPrivatePay, h XAPTAccount, item txcore.TieredPublicAsset, funds devFunds, target privateTarget, fee nativeWalletFee, precision uint8) (DevPaymentView, *DevApproval, string, error) {
	var z DevPaymentView
	if len(funds.points) == 0 {
		return z, nil, "", indexapi.ErrRequest
	}
	sources := make([]wire.OutPoint, len(funds.points))
	for i, point := range funds.points {
		sources[i] = wire.OutPoint{Hash: chainhash.Hash(point.Hash), Index: point.Index}
	}
	source := sources[0]
	p.mutex.RLock()
	locker := p.utxoLockerL2
	p.mutex.RUnlock()
	if locker == nil || locker.Reload(h.Address) != nil {
		return z, nil, "", indexapi.ErrNotReady
	}
	for _, op := range sources {
		if locker.IsLocked(op.String()) {
			return z, nil, "", indexapi.ErrChanged
		}
	}
	if err := p.checkXAPScope(s); err != nil {
		return z, nil, "", err
	}
	checks := slices.Clone(sources)
	if fee.gas != nil {
		checks = append(checks, *fee.gas)
	}
	expires := time.Now().Add(2 * time.Minute)
	a := &DevApproval{scope: s, from: h.Address, expires: expires}
	a.submit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
		host, e := m.devHost(s, h.Address)
		if e != nil {
			return z, e
		}
		check := func() error {
			if e := m.checkXAPScope(s); e != nil {
				return e
			}
			if time.Now().After(expires) || locker.Reload(h.Address) != nil {
				return indexapi.ErrChanged
			}
			for _, op := range fee.sats {
				if locker.IsLocked(op.String()) {
					return indexapi.ErrChanged
				}
			}
			for _, op := range checks {
				if locker.IsLocked(op.String()) {
					return indexapi.ErrChanged
				}
				parent, e := c.NativeTTransaction(ctx, op.Hash.String())
				if e != nil {
					return e
				}
				if parent.Heads != h.Heads || !parent.Spendable(op.Index) {
					return indexapi.ErrChanged
				}
			}
			return ctx.Err()
		}
		if e = c.RefreshPayment(ctx); e != nil {
			return z, e
		}
		if e = check(); e != nil {
			return z, e
		}

		assets := []txcore.SemiEntry{{Name: wire.AssetName{Protocol: "xap", Type: "f", Ticker: item.Ticker}, Amount: item.Amount}}
		var signed *wire.NativeXAPSemiSpendFull
		switch {
		case q.jointExit(len(sources)) && q.Target == "F":
			signed, e = c.SignJointFullExit(ctx, host, sources, assets[0], q.Destination, *target.full)
		case q.cross() && q.Target != "F":
			switch q.Target {
			case "T":
				route, err := devExitRoute(XAPTRequest{Destination: q.Destination, To: q.To})
				if err != nil {
					return z, err
				}
				signed, e = c.SignNativeExit(ctx, host, sources, assets[0], route, nil, nil)
			case "C":
				signed, e = c.SignNativeCreditExit(ctx, host, k.Prover, sources, assets[0], target.tap, target.eth)
			case "M":
				signed, e = c.SignNativeExit(ctx, host, sources, assets[0], nil, target.btcM, target.eth)
			}
		default:
			var payments []xap.NativeMPayment
			var full []xap.NativeFPayment
			if q.Target == "F" {
				full = []xap.NativeFPayment{{ToF: *target.full, Assets: assets}}
			} else {
				pay := xap.NativeMPayment{Assets: assets, PublicTicker: q.Target == "C"}
				if q.Target == "T" {
					pay.ToT = q.To
				} else {
					pay.Invoice = *target.native
				}
				payments = []xap.NativeMPayment{pay}
			}
			if q.cross() || q.Mode == "F" {
				var frame *wire.NativeXAPFrame
				if q.cross() {
					frame, e = c.SignNativeF(ctx, host, xap.NativeFRequest{Source: source, ToF: target.full, Assets: assets, Target: q.Destination})
				} else {
					req := xap.NativeFJoint{Heads: h.Heads, Parts: []xap.NativeFPart{{Inputs: sources, Assets: assets}}, Payments: payments, Gas: fee.gas, Fee: fee.gasFee, SatInputs: fee.sats, SatFee: fee.satFee}
					if target.full != nil {
						req.ToF = *target.full
					}
					frame, e = c.SignNativeFJoint(ctx, []*xap.HostWallet{host}, []xap.NativeFJoint{req})
				}
				if e != nil {
					return z, e
				}
				if e = check(); e != nil {
					return z, e
				}
				ack, e := c.BroadcastNativeF(ctx, frame)
				return devSubmitted(h.Address, frame.TxID().String(), ack, e)
			}
			part := xap.NativeMPart{Inputs: sources, Assets: assets, ChangeC: q.Mode == "C", ChangeT: q.Mode == "T"}
			req := xap.NativeMJoint{Heads: h.Heads, Parts: []xap.NativeMPart{part}, Payments: payments, Full: full, Gas: fee.gas, Fee: fee.gasFee, SatInputs: fee.sats, SatFee: fee.satFee}
			signed, e = c.SignNativeMJoint(ctx, []*xap.HostWallet{host}, []xap.NativeMJoint{req})
		}
		if e != nil {
			return z, e
		}
		if e = check(); e != nil {
			return z, e
		}
		ack, e := c.BroadcastNativeM(ctx, signed)
		return devSubmitted(h.Address, signed.TxID().String(), ack, e)
	}
	view := funds.preview(h, q, target)
	view.SatFee, view.GasFee = fee.satFee, "0"
	if fee.gasFee != nil {
		gas, e := xapDecimal(fee.gasFee.String(), precision)
		if e != nil {
			return z, nil, "", e
		}
		view.GasFee = gas
	}
	return view, a, "", nil
}
