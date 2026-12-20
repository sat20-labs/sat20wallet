//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"bytes"
	"context"
	"math/big"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Destroy lists positive amounts in atomic units, ordered by ticker.
// The fee is additional even when GAS itself is being destroyed.
type NativeTBurnRequest struct {
	Heads   accounteth.Heads
	Inputs  []wire.OutPoint
	Destroy []txcore.TieredPublicAsset
	GasFee  *big.Int
	SatFee  int64
}

func (q NativeTBurnRequest) outputs(lock []byte, prev map[wire.OutPoint]txscript.NativeXAPPrevout, precision uint8) ([]*wire.TxOut, error) {
	return (nativeAllocation{q.Inputs, q.Destroy, q.GasFee, q.SatFee}).outputs(lock, txscript.NativeBurnScript(), prev, precision)
}

type nativeAllocation struct {
	Inputs []wire.OutPoint
	Items  []txcore.TieredPublicAsset
	GasFee *big.Int
	SatFee int64
}

func (q nativeAllocation) outputs(lock, target []byte, prev map[wire.OutPoint]txscript.NativeXAPPrevout, precision uint8) ([]*wire.TxOut, error) {
	var total wire.TxAssets
	var sats int64
	for _, id := range q.Inputs {
		out := prev[id].Output
		if out == nil || out.SAssets != nil || !bytes.Equal(out.PkScript, lock) {
			return nil, indexapi.ErrRequest
		}
		if txscript.PlanSat(out) {
			if out.Value > btcutil.MaxSatoshi-sats {
				return nil, indexapi.ErrRequest
			}
			sats += out.Value
		} else if out.Value != 0 || len(out.Assets) == 0 || total.Merge(out.Assets) != nil {
			return nil, indexapi.ErrRequest
		}
	}
	if len(total) < len(q.Items) || sats < q.SatFee {
		return nil, indexapi.ErrRequest
	}
	rest := wire.NewTxOut(0, total, lock)
	take := func(ticker string, n *big.Int, p uint8) (wire.TxAssets, error) {
		if rest == nil || n == nil || n.Sign() <= 0 || n.BitLen() > 128 {
			return nil, indexapi.ErrRequest
		}
		pay, change, err := nativeTExitParts(rest, wire.AssetName{Protocol: "xap", Type: "f", Ticker: ticker}, n)
		if err != nil || pay.Assets[0].Amount.Precision != int(p) {
			return nil, indexapi.ErrRequest
		}
		rest = change
		return pay.Assets, nil
	}
	var selected wire.TxAssets
	last := ""
	for _, a := range q.Items {
		if a.Ticker <= last {
			return nil, indexapi.ErrRequest
		}
		last = a.Ticker
		pay, err := take(a.Ticker, a.Amount, a.Precision)
		if err != nil {
			return nil, err
		}
		selected = append(selected, pay[0])
	}
	if q.GasFee.Sign() != 0 {
		if _, err := take("gas", q.GasFee, precision); err != nil {
			return nil, err
		}
	}
	outputs := []*wire.TxOut{wire.NewTxOut(0, selected, target)}
	if rest != nil {
		outputs = append(outputs, rest)
	}
	if sats > q.SatFee {
		outputs = append(outputs, wire.NewTxOut(sats-q.SatFee, nil, lock))
	}
	return outputs, nil
}

// SignNativeTBurn reviews a destruction, returns all other holdings to the
// input lock and signs the same base checked against the pinned parent.
// Submit only through the existing explicit BroadcastNativeT call.
func (c *IndexClient) SignNativeTBurn(ctx context.Context, w *HostWallet, q NativeTBurnRequest) (signed *wire.NativeXAPFrame, err error) {
	const limit = min(indexapi.MaxSignedTransactionBytes, wire.MaxBlockPayload)
	if c == nil || w == nil || nilWallet(w.backend) || len(q.Inputs) == 0 || len(q.Destroy) == 0 || q.SatFee < 0 || q.GasFee == nil || q.GasFee.Sign() < 0 || q.GasFee.BitLen() > 128 {
		return nil, indexapi.ErrRequest
	}
	lock, err := nativeLock(w.Address(), 1)
	if err != nil {
		return nil, err
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if q.Heads != v.heads {
		return nil, indexapi.ErrChanged
	}
	hold, err := c.holdNativeJoint(q.Inputs, nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err == nil && signed != nil {
			hold.finish(signed.TxID().String())
		} else {
			hold.discard()
		}
	}()
	inputs := make([]*wire.TxIn, len(q.Inputs))
	for i, id := range q.Inputs {
		inputs[i] = wire.NewTxIn(&id, nil, nil)
	}
	height := v.heads.Native.Height + 1
	prev, err := c.nativePrevouts(ctx, v, inputs, height, true)
	if err != nil {
		return nil, err
	}
	fixed := v.fixedGas()
	outputs, err := q.outputs(lock, prev, fixed.Precision)
	if err != nil {
		return nil, err
	}
	base, err := PrepareNativeTransfer(v.native, height, inputs, outputs, prev, &fixed, q.GasFee, new(big.Int), 0, limit)
	if err != nil {
		return nil, err
	}
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	signed, err = w.signNativeTBase(base, v.native, prev, txscript.SigHashDefault, limit, true)
	if err != nil {
		return nil, err
	}
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	return signed, nil
}
