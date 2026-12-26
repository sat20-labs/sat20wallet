//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"math/big"

	"github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/contract/template"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Check the exact base, including ordinary sats, execution and the
// separate RESULT deposit. The asset projection alone cannot price them.
func checkMarketBase(tx *wire.MsgTx, prev map[wire.OutPoint]txscript.NativeXAPPrevout, sats int64, gas *big.Int, height uint64, precision uint8) error {
	if xwire.MarketCall(tx.TxOut) == 0 {
		return wire.ErrMarketRoute
	}
	physical := make([]*wire.TxOut, len(tx.TxIn))
	for i, in := range tx.TxIn {
		physical[i] = prev[in.PreviousOutPoint].Output
	}
	return template.CheckMarketFees(tx, physical, sats, gas, height, precision)
}

// An ordinary contract RESULT is checked by the node and rebuilt by the
// indexer. The wallet checks its canonical membership and derives only
// payments, never treats contract carry or metadata as wallet funds.
func (c *IndexClient) marketResult(ctx context.Context, v nativeTView, id string, r *indexapi.NativeTRecord) (*NativeTStatus, error) {
	var tx wire.MsgTx
	if r == nil || !r.Plain || r.Registration != nil || r.Slot == 0 || c.semi == nil {
		return nil, indexapi.ErrChanged
	}
	rd := bytes.NewReader(r.Original)
	if tx.Deserialize(rd) != nil || rd.Len() != 0 || !contract.MarketResult(&tx) || tx.HasSUTXOOutputs() || len(tx.TxOut) != len(r.Spent) || nativeMember(v, id, r, &tx) != nil {
		return nil, indexapi.ErrChanged
	}
	facts := make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset)
	for _, out := range tx.TxOut {
		for _, a := range out.Assets {
			if _, ok := facts[a.Name]; ok {
				continue
			}
			d, err := c.nativeDeployment(ctx, v.status, v.heads, a.Name.Ticker)
			if err != nil {
				return nil, err
			}
			facts[a.Name] = d
		}
	}
	view, err := c.semi.View(r.Block.Height, facts)
	if err != nil {
		return nil, err
	}
	result := &NativeTStatus{TxID: id, NativeTRecord: *r, Heads: v.heads, GasFee: new(big.Int), market: make(map[uint32]txcore.SemiOpening)}
	op := wire.OutPoint{Hash: tx.TxHash()}
	for i, out := range tx.TxOut {
		op.Index = uint32(i)
		coin, opening, err := txscript.MarketOutput(view, c.semi.Slot(), op, out)
		if err != nil {
			return nil, indexapi.ErrChanged
		}
		row := txscript.NativeXAPPrevout{Output: out}
		if coin != nil {
			row.Output = coin
			if coin.SAssets != nil {
				result.market[op.Index] = opening
			} else {
				row.Assets = make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset)
				for _, a := range coin.Assets {
					row.Assets[a.Name] = facts[a.Name]
				}
			}
		} else if !txscript.PlanSat(out) && !xwire.TemplateFunding(out) && !txscript.IsUnspendable(out.PkScript) {
			return nil, indexapi.ErrChanged
		}
		result.Outputs = append(result.Outputs, row)
	}
	return result, nil
}

func (r *NativeTStatus) marketOpening(i uint32, k *PersonalKeys) (txcore.SemiOpening, error) {
	var z txcore.SemiOpening
	row, ok := r.market[i]
	if !ok || k == nil || uint64(i) >= uint64(len(r.Outputs)) || row.Index != i || len(row.Assets) != 1 {
		return z, indexapi.ErrChanged
	}
	key, err := encryption.PublicKey(encryption.EdwardsPoseidon2V0, k.ViewSecret)
	s := r.Outputs[i].Output.SAssets
	if err != nil || !s.IsSemiReturn() || !bytes.Equal(key[:], s.Disclosure[1:33]) {
		return z, indexapi.ErrChanged
	}
	a := row.Assets[0]
	row.Assets = []txcore.SemiEntry{{Name: a.Name, Amount: new(big.Int).Set(a.Amount)}}
	return row, nil
}
