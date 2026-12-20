//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type NativePayPlan struct {
	approval  NativeTApproval
	points    []wire.OutPoint
	Precision uint8
}

func (d *NativePayPlan) Points() []wire.OutPoint { return slices.Clone(d.points) }
func (d *NativePayPlan) Fees() (*big.Int, int64) {
	return new(big.Int).Set(d.approval.GasFee), d.approval.SatFee
}

func (c *IndexClient) SignNativePay(ctx context.Context, w *HostWallet, d *NativePayPlan) (*wire.NativeXAPFrame, error) {
	if d == nil || d.approval.Base == nil || w == nil {
		return nil, indexapi.ErrRequest
	}
	a := d.approval
	const limit = min(indexapi.MaxSignedTransactionBytes, wire.MaxBlockPayload)
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if a.Heads != v.heads {
		return nil, indexapi.ErrChanged
	}
	tx, _, err := wire.ParseNativeXAPTransparentBase(a.Base.BaseBytes(), v.native, wire.TxVersion, limit)
	if err != nil {
		return nil, err
	}
	if !txscript.PlanLocalT(tx) || txscript.NativeTBurn(tx) || !txscript.PlanTOutputs(tx) {
		return nil, indexapi.ErrRequest
	}
	height := v.heads.Native.Height + 1
	prev, err := c.nativeInputs(ctx, v, tx, height)
	if err != nil {
		return nil, err
	}
	fixed := v.fixedGas()
	sats, gas, err := txscript.CheckNativeXAPTransparentTransferBalance(tx, prev, &fixed, height)
	if err != nil {
		return nil, err
	}
	if sats != a.SatFee || gas.Cmp(a.GasFee) != 0 {
		return nil, indexapi.ErrChanged
	}
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	signed, err := w.SignNativeXAPTransparent(a.Base, v.native, prev, txscript.SigHashDefault, limit)
	if err != nil {
		return nil, err
	}
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	return signed, nil
}

// Select the principal first, then additional GAS and finally plain sats.
// Quote each possible change layout against the actual input set.
func (c *IndexClient) PlanNativePay(ctx context.Context, from, to string, heads accounteth.Heads, item txcore.TieredPublicAsset, free func(string) bool) (*NativePayPlan, error) {
	if free == nil || item.Amount == nil || item.Amount.Sign() <= 0 || item.Amount.BitLen() > 128 {
		return nil, indexapi.ErrRequest
	}
	lock, err := nativeLock(from, 1)
	if err != nil {
		return nil, err
	}
	dest, err := nativeLock(to, 1)
	if err != nil {
		return nil, err
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if heads != v.heads {
		return nil, indexapi.ErrChanged
	}
	fixed := v.fixedGas()
	height := heads.Native.Height + 1
	var inputs []*wire.TxIn
	prev := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
	q := nativeAllocation{Items: []txcore.TieredPublicAsset{item}}
	principal, gas := new(big.Int), new(big.Int)
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(fixed.Precision)), nil)
	var sats int64
	add := func(u NativeTCoin) (*NativePayPlan, error) {
		id := u.OutPoint
		if _, seen := prev[id]; seen {
			return nil, indexapi.ErrChanged
		}
		out := u.Previous.Output
		if out.Value < 0 || out.Value > btcutil.MaxSatoshi-sats {
			return nil, indexapi.ErrChanged
		}
		sats += out.Value
		for _, a := range out.Assets {
			if a.Name.Ticker == item.Ticker {
				principal.Add(principal, a.Amount.Value)
			}
			if u.Previous.Assets[a.Name] == fixed {
				gas.Add(gas, a.Amount.Value)
			}
		}
		q.Inputs = append(q.Inputs, id)
		inputs = append(inputs, wire.NewTxIn(&id, nil, nil))
		prev[id] = u.Previous
		if principal.Cmp(item.Amount) < 0 {
			return nil, nil
		}
		available := new(big.Int).Set(gas)
		if item.Ticker == "gas" {
			available.Sub(available, item.Amount)
		}
		if available.Sign() < 0 {
			return nil, indexapi.ErrChanged
		}
		whole := new(big.Int).Quo(available, unit)
		for count := 1; count <= 3; count++ {
			required, e := tQuote(account.PlanNativeChain, height, 0, len(inputs), count, false)
			if e != nil {
				return nil, e
			}
			paid := required
			if whole.Cmp(required) < 0 {
				paid = whole
			}
			delta := new(big.Int).Sub(required, paid)
			if !delta.IsInt64() || delta.Int64() > sats {
				break
			}
			q.SatFee = delta.Int64()
			q.GasFee = new(big.Int).Mul(paid, unit)
			outputs, e := q.outputs(lock, dest, prev, fixed.Precision)
			if e != nil {
				return nil, e
			}
			if len(outputs) != count {
				continue
			}
			base, e := PrepareNativeTransfer(v.native, height, inputs, outputs, prev, &fixed, q.GasFee, new(big.Int), 0, indexapi.MaxSignedTransactionBytes)
			if e != nil {
				return nil, e
			}
			if e = c.pinNativeJoint(ctx, v); e != nil {
				return nil, e
			}
			return &NativePayPlan{NativeTApproval{Heads: heads, Base: base, GasFee: q.GasFee, SatFee: q.SatFee}, q.Inputs, fixed.Precision}, nil
		}
		return nil, nil
	}
	var extra []NativeTCoin
	var cursor *NativeTCursor
	for {
		page, e := c.NativeTOutputs(ctx, from, cursor, indexapi.MaxItems)
		if e != nil {
			return nil, e
		}
		if page.Heads != heads {
			return nil, indexapi.ErrChanged
		}
		for _, u := range page.Coins {
			if !u.Spendable || !free(u.OutPoint.String()) {
				continue
			}
			hasItem, hasGas := false, false
			for _, a := range u.Previous.Output.Assets {
				hasItem = hasItem || a.Name.Ticker == item.Ticker
				hasGas = hasGas || u.Previous.Assets[a.Name] == fixed
			}
			if hasItem && principal.Cmp(item.Amount) < 0 {
				if plan, e := add(u); e != nil || plan != nil {
					return plan, e
				}
			} else if hasGas {
				extra = append(extra, u)
			}
		}
		cursor = page.Next
		if cursor == nil {
			break
		}
	}
	if principal.Cmp(item.Amount) < 0 {
		return nil, errors.New("insufficient unlocked native XAP balance")
	}
	for _, u := range extra {
		if plan, e := add(u); e != nil || plan != nil {
			return plan, e
		}
	}
	for {
		page, e := c.NativeSatOutputs(ctx, from, cursor, indexapi.MaxItems)
		if e != nil {
			return nil, e
		}
		if page.Heads != heads {
			return nil, indexapi.ErrChanged
		}
		for _, u := range page.Coins {
			if !u.Spendable || !free(u.OutPoint.String()) {
				continue
			}
			if plan, e := add(u); e != nil || plan != nil {
				return plan, e
			}
		}
		cursor = page.Next
		if cursor == nil {
			break
		}
	}
	return nil, errors.New("insufficient unlocked native fees or change")
}
