//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"math/big"

	common "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var ErrMarketFunds = errors.New("insufficient spendable market funds")

// MarketDraft never leaves the wallet. The review is a copy. Mutating a
// displayed quote cannot change the funding or payout at confirmation.
type MarketDraft struct {
	review  MarketReview
	auth    *marketAuth
	view    nativeTView
	points  []wire.OutPoint
	private *NativeMRequest
}

func (d *MarketDraft) Review() MarketReview { return d.review }

func (c *IndexClient) PreviewMarket(ctx context.Context, w *HostWallet, q MarketOrder, locked func(string) bool) (*MarketDraft, error) {
	if !wire.MarketGasEnabled() {
		return nil, indexapi.ErrUnsupported
	}
	if c == nil || w == nil || nilWallet(w.backend) {
		return nil, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if v.heads.Native.Height+1 < v.status.Rules.NativeStart {
		return nil, indexapi.ErrNotReady
	}
	var nonce [8]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	m, r, err := c.marketCall(ctx, w, v, q, binary.BigEndian.Uint64(nonce[:])>>1)
	if err != nil {
		return nil, err
	}
	d := &MarketDraft{auth: m, review: r, view: v}
	owner := w.Address()
	scan := func(sats bool, add func(NativeTCoin) bool) error {
		var cursor *NativeTCursor
		for {
			p, err := c.nativeOutputs(ctx, owner, cursor, indexapi.MaxItems, sats)
			if err != nil {
				return err
			}
			if p.Heads != v.heads || p.Context != v.native {
				return indexapi.ErrChanged
			}
			for _, coin := range p.Coins {
				if coin.Spendable && (locked == nil || !locked(coin.OutPoint.String())) && add(coin) {
					return nil
				}
			}
			cursor = p.Next
			if cursor == nil {
				return ErrMarketFunds
			}
		}
	}
	var satIDs []wire.OutPoint
	var total int64
	if m.funding.Value != 0 {
		err = scan(true, func(u NativeTCoin) bool {
			n := u.Previous.Output.Value
			if n > btcutil.MaxSatoshi-total {
				return false
			}
			total += n
			satIDs = append(satIDs, u.OutPoint)
			return total >= m.funding.Value
		})
		if err != nil {
			return nil, err
		}
	}
	rates, err := amount.FeeRatesAt(account.PlanNativeChain, r.Height)
	if err != nil {
		return nil, err
	}
	precision := v.fixedGas().Precision
	var tiers []amount.FeeTier
	var layout txcore.BasketLayout
	var backTier amount.FeeTier
	if q.Mode != "T" && len(m.principal) > 0 {
		if c.semi == nil {
			return nil, indexapi.ErrUnsupported
		}
		restore := c.RestoreNativeM
		tier := amount.FeeAssetHidden
		target := txcore.TierAssetHidden
		if q.Mode == "C" {
			restore = c.RestoreNativeC
			tier = amount.FeeAmountHidden
			target = txcore.TierAmountHidden
		}
		s, e := restore(ctx, w)
		if e != nil {
			return nil, e
		}
		if s.Heads != v.heads {
			return nil, indexapi.ErrChanged
		}
		balance := make(basketAmounts)
		for _, u := range s.Coins {
			if locked != nil && locked(u.OutPoint.String()) {
				continue
			}
			has := false
			for _, a := range u.Assets {
				if a.Name == m.principal[0].Name {
					has = true
					break
				}
			}
			if !has {
				continue
			}
			src, e := c.nativeTTransaction(ctx, v, u.OutPoint.Hash.String())
			if e != nil {
				return nil, e
			}
			if !src.Spendable(u.OutPoint.Index) {
				continue
			}
			if e = balance.collect(u.Assets); e != nil {
				return nil, e
			}
			d.points = append(d.points, u.OutPoint)
			tiers = append(tiers, tier)
			proof := txcore.TierAssetHidden
			if q.Mode == "C" && src.Outputs[u.OutPoint.Index].Output.SAssets.IsProofAnchor() {
				proof = txcore.TierAmountHidden
			}
			layout.Inputs = append(layout.Inputs, txcore.BasketRow{Tier: proof, Entries: len(u.Assets)})
			if val := balance[m.principal[0].Name]; val != nil && val.Cmp(m.principal[0].Amount) >= 0 {
				break
			}
		}
		if len(d.points) == 0 || balance.allocate(m.principal) != nil {
			return nil, ErrMarketFunds
		}
		left, e := balance.remaining()
		if e != nil {
			return nil, e
		}
		layout.Outputs = []txcore.BasketRow{{Tier: txcore.TierTransparent, Entries: len(m.funding.Assets)}}
		if len(left) > 0 {
			backTier = tier
			layout.Outputs = append(layout.Outputs, txcore.BasketRow{Tier: target, Entries: len(left)})
		}
		d.private = &NativeMRequest{market: m, ToT: owner, Source: d.points[0], MoreInputs: append([]wire.OutPoint(nil), d.points[1:]...), Assets: m.principal, SatInputs: satIDs, SatFee: m.funding.Value}
	}
	var held wire.TxAssets
	var fault error
	gas := wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}
	need := m.funding.Assets
	if d.private != nil {
		need = marketGas(m.result, precision)
	}
	err = scan(false, func(u NativeTCoin) bool {
		o := u.Previous.Output
		if d.private != nil {
			if len(o.Assets) != 1 || o.Assets[0].Name != gas {
				return false
			}
			held = o.Assets.Clone()
		} else {
			useful := false
			for _, a := range o.Assets {
				if a.Name == gas || a.Name.Ticker == q.Ticker && len(m.principal) > 0 {
					useful = true
					break
				}
			}
			if !useful {
				return false
			}
			if e := held.Merge(o.Assets); e != nil {
				fault = e
				return true
			}
			d.points = append(d.points, u.OutPoint)
		}
		// Keep the fee coin usable on the next C/M payment. A single
		// mixed change output would strand the only available T GAS.
		for _, count := range []int{0, 1, 2} {
			f := rates.NewFee()
			add := func(t amount.FeeTier, input bool) {
				if fault == nil {
					fault = f.Add(t, input)
				}
			}
			for _, t := range tiers {
				add(t, true)
			}
			n := len(d.points)
			if d.private != nil {
				n = 1
			}
			for i := 0; i < n+len(satIDs); i++ {
				add(amount.FeeTransparent, true)
			}
			add(amount.FeeTransparent, false)
			if total > m.funding.Value {
				add(amount.FeeTransparent, false)
			}
			if backTier != 0 {
				add(backTier, false)
			}
			for range count {
				add(amount.FeeTransparent, false)
			}
			if fault != nil {
				return true
			}
			fee, e := f.Quote(precision, 0, m.base)
			if e != nil {
				fault = e
				return true
			}
			left := held.Clone()
			if left.Split(need) != nil || left.Split(marketGas(fee, precision)) != nil || marketChangeCount(left) != count {
				continue
			}
			if d.private != nil {
				d.private.Gas = &u.OutPoint
				d.points = append(d.points, u.OutPoint)
				shape := layout.WithNativeGas(count != 0)
				l := txcore.PaymentSemiLayout(shape.Inputs, shape.Outputs...)
				key := c.semi.Verifiers().PaymentVerifier(l)
				if key == nil {
					fault = indexapi.ErrUnsupported
					return true
				}
				d.review.Relation = key.Relation()
			}
			m.fee = fee
			d.review.NetworkGas = (&common.Decimal{Value: new(big.Int).Sub(fee, m.base), Precision: int(precision)}).String()
			return true
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	if fault != nil {
		return nil, fault
	}
	d.points = append(d.points, satIDs...)
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	return d, nil
}

func marketChangeCount(left wire.TxAssets) int {
	if len(left) < 2 {
		return len(left)
	}
	for _, row := range left {
		if row.Name == (wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}) {
			return 2
		}
	}
	return 1
}

func marketGas(units *big.Int, p uint8) wire.TxAssets {
	return wire.TxAssets{{Name: wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}, Amount: common.Decimal{Value: new(big.Int).Set(units), Precision: int(p)}}}
}

func (d *MarketDraft) Locked(locked func(string) bool) bool {
	if locked != nil {
		for _, op := range d.points {
			if locked(op.String()) {
				return true
			}
		}
	}
	return false
}

type SignedMarket struct {
	T       *wire.NativeXAPFrame
	Private *wire.NativeXAPSemiSpendFull
}

func (s SignedMarket) TxID() string {
	if s.T != nil {
		return s.T.TxID().String()
	}
	if s.Private != nil {
		return s.Private.TxID().String()
	}
	return ""
}

func (c *IndexClient) SignMarket(ctx context.Context, w *HostWallet, d *MarketDraft, locked func(string) bool) (signed SignedMarket, err error) {
	if c == nil || w == nil || nilWallet(w.backend) || d == nil || d.auth == nil || len(d.points) == 0 || w.Address() != d.review.Owner {
		return signed, indexapi.ErrRequest
	}
	v := d.view
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return signed, err
	}
	if d.Locked(locked) {
		return signed, indexapi.ErrChanged
	}
	if d.private != nil {
		signed.Private, err = c.SignNativeM(ctx, w, *d.private)
		if err == nil {
			err = c.pinNativeJoint(ctx, v)
		}
		if err != nil {
			return SignedMarket{}, err
		}
		return signed, nil
	}
	hold, err := c.holdNativeJoint(d.points, nil, nil)
	if err != nil {
		return signed, err
	}
	defer func() {
		if err == nil && signed.T != nil {
			hold.finish(signed.TxID())
		} else {
			hold.discard()
		}
	}()
	inputs := make([]*wire.TxIn, len(d.points))
	for i, op := range d.points {
		inputs[i] = wire.NewTxIn(&op, nil, nil)
	}
	prev, err := c.nativePrevouts(ctx, v, inputs, d.review.Height, true)
	if err != nil {
		return signed, err
	}
	lock, err := nativeLock(w.Address(), 1)
	if err != nil {
		return signed, err
	}
	m := d.auth
	items := make([]txcore.TieredPublicAsset, len(m.funding.Assets))
	for i, a := range m.funding.Assets {
		items[i] = txcore.TieredPublicAsset{Ticker: a.Name.Ticker, Amount: a.Amount.Value, Precision: uint8(a.Amount.Precision)}
	}
	fixed := v.fixedGas()
	outs, err := (nativeAllocation{d.points, items, m.fee, m.funding.Value}).outputs(lock, m.funding.PkScript, prev, fixed.Precision)
	if err != nil {
		return signed, err
	}
	if !outs[0].Assets.Equal(m.funding.Assets) {
		return signed, indexapi.ErrChanged
	}
	if len(outs) > 1 && marketChangeCount(outs[1].Assets) == 2 {
		for _, a := range outs[1].Assets {
			if a.Name.Ticker == "gas" {
				feeCoin, assets, err := nativeTExitParts(outs[1], a.Name, a.Amount.Value)
				if err != nil || assets == nil {
					return signed, indexapi.ErrChanged
				}
				outs[1] = assets
				outs = append(outs, feeCoin)
				break
			}
		}
	}
	outs[0] = m.funding
	outs = append(outs, m.payload...)
	const limit = min(indexapi.MaxSignedTransactionBytes, wire.MaxBlockPayload)
	base, err := PrepareNativeTransfer(v.native, d.review.Height, inputs, outs, prev, &fixed, m.fee, new(big.Int), 0, limit)
	if err != nil {
		return signed, err
	}
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return signed, err
	}
	if err = m.check(base, v, prev); err != nil {
		return signed, err
	}
	signed.T, err = w.SignNativeXAPTransparent(base, v.native, prev, txscript.SigHashDefault, limit)
	if err == nil {
		err = c.pinNativeJoint(ctx, v)
	}
	if err != nil {
		return SignedMarket{}, err
	}
	return signed, nil
}

func (c *IndexClient) BroadcastMarket(ctx context.Context, s SignedMarket) (indexapi.BroadcastResponse, error) {
	if (s.T == nil) == (s.Private == nil) {
		return indexapi.BroadcastResponse{}, indexapi.ErrRequest
	}
	if s.T != nil {
		return c.BroadcastNativeT(ctx, s.T)
	}
	return c.BroadcastNativeM(ctx, s.Private)
}
