//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"math/big"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// A receipt proves payment to the reward script at this block. It makes
// no claim about current ownership or eligibility as a payment input.
type NativeMinerFee struct {
	Block    chainview.Point
	OutPoint wire.OutPoint
	Gas      *big.Int
	Sats     int64
}

type NativeMinerCursor struct {
	instance, script string
	heads            accounteth.Heads
	total, offset    int
}

type NativeMinerPage struct {
	Heads     accounteth.Heads
	DeployID  string
	Precision uint8
	Total     int
	Rows      []NativeMinerFee
	Next      *NativeMinerCursor
	Earned    *big.Int // Gross GAS for the entire scan, on the last page only.
}

// NativeMinerFees recovers GAS income and the corresponding sat payout from the same continuous
// header and coinbase proofs used for cross-chain observations. The address
// is matched locally. Only the first output can hold the producer's GAS.
func (c *IndexClient) NativeMinerFees(ctx context.Context, address string, after *NativeMinerCursor, limit int) (NativeMinerPage, error) {
	var z NativeMinerPage
	addr, err := nativeAddress(address, limit)
	if err != nil {
		return z, err
	}
	lock, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	offset := 0
	if after != nil {
		if after.instance != s.Instance || after.script != string(lock) || after.heads.ReplayEpoch != q.ReplayEpoch {
			return z, indexapi.ErrChanged
		}
		offset = after.offset
	}

	page := NativeMinerPage{DeployID: s.Rules.GasTxID, Precision: s.Rules.GasPrecision}
	earned := new(big.Int)
	collect := func(block chainview.Point, tx *wire.MsgTx) error {
		if len(tx.TxOut) == 0 {
			return indexapi.ErrChanged
		}
		for _, out := range tx.TxOut[1:] {
			if len(out.Assets) != 0 {
				return indexapi.ErrChanged
			}
		}
		out := tx.TxOut[0]
		if len(out.Assets) == 0 {
			return nil
		}
		a := out.Assets[0]
		gas := a.Amount.Value
		if len(out.Assets) != 1 || a.Name != (wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}) ||
			a.BindingSat != 0 || a.Amount.Precision != int(page.Precision) || gas == nil || gas.Sign() <= 0 || gas.BitLen() > 128 {
			return indexapi.ErrChanged
		}
		if bytes.Equal(out.PkScript, lock) {
			if page.Total >= offset && len(page.Rows) < limit {
				page.Rows = append(page.Rows, NativeMinerFee{Block: block, OutPoint: wire.OutPoint{Hash: tx.TxHash()}, Gas: gas, Sats: out.Value})
			}
			page.Total++
			earned.Add(earned, gas)
		}
		return nil
	}
	_, heads, err := c.scanNativeFrames(ctx, s, q.ReplayEpoch, collect)
	if err != nil {
		return z, err
	}
	if after != nil && (after.heads != heads || after.total != page.Total) {
		return z, indexapi.ErrChanged
	}
	if page.Total > 0 {
		if _, err := c.nativeDeployment(ctx, s, heads, "gas"); err != nil {
			return z, err
		}
	}
	if err := ctx.Err(); err != nil {
		return z, err
	}
	page.Heads = heads
	if next := offset + len(page.Rows); next < page.Total {
		page.Next = &NativeMinerCursor{instance: s.Instance, script: string(lock), heads: heads, total: page.Total, offset: next}
	} else {
		page.Earned = earned
	}
	return page, nil
}
