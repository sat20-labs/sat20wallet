//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// NativeMDisclosure opens one original output. The outpoint still
// identifies the historical receipt after the output has been spent.
type NativeMDisclosure struct {
	Instance         string
	Block            chainview.Point
	Slot             uint32
	OutPoint         wire.OutPoint
	Ticker, DeployID string
	Precision        uint8
	Amount           *big.Int
	Blind            [32]byte
}

func (c *IndexClient) nativeMItem(ctx context.Context, v nativeTView, op wire.OutPoint) (*NativeTStatus, nativeBook, error) {
	var z nativeBook
	r, err := c.nativeTTransaction(ctx, v, op.Hash.String())
	if err != nil {
		return nil, z, err
	}
	// Destruction and a D3 source do not create a native receipt.
	// A foreign receipt is authenticated at its actual destination.
	if r.exported(op.Index) || op.Index == 0 && r.PrivateBurn {
		return nil, z, indexapi.ErrRequest
	}
	if r.semi == nil && r.Registration == nil && !r.isCExitReturn(op.Index) && !r.isFPaymentReturn(op.Index) || uint64(op.Index) >= uint64(len(r.Outputs)) || r.Outputs[op.Index].Output.SAssets == nil || r.Outputs[op.Index].Output.SAssets.Mode != wire.PrivacyModeSemi {
		return nil, z, indexapi.ErrRequest
	}
	book, err := c.nativeMBook(ctx, v)
	if err != nil {
		return nil, z, err
	}
	book.Height = r.Block.Height
	return r, book, nil
}

// DiscloseNativeM accepts either a recipient viewing capability or the
// sender's recovery capability. For an outgoing mixed payment pass
// each F receipt's public viewing key in vout order. These stay local.
func (c *IndexClient) DiscloseNativeM(ctx context.Context, keys *PersonalKeys, op wire.OutPoint, incoming bool, changeView ...[32]byte) (*NativeMDisclosure, error) {
	if c.semi == nil {
		return nil, indexapi.ErrUnsupported
	}
	if keys == nil || incoming && keys.ViewSecret == ([32]byte{}) || !incoming && keys.SenderRecovery == ([32]byte{}) && keys.ViewSecret == ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if keys.Universe != v.native.Universe {
		return nil, indexapi.ErrInstance
	}
	r, book, err := c.nativeMItem(ctx, v, op)
	if err != nil {
		return nil, err
	}
	views := 0
	if !incoming && r.Registration != nil && r.basket != nil {
		for _, row := range r.basket.Body.Outputs {
			if row.Tier == txcore.TierFullyHidden {
				views++
			}
		}
	} else if !incoming && r.Registration == nil {
		for _, row := range r.Outputs {
			if row.Full != nil {
				views++
			}
		}
	}
	if views != len(changeView) {
		return nil, indexapi.ErrRequest
	}
	var opening txcore.SemiOpening
	if !incoming && (r.isCExitReturn(op.Index) || r.isFPaymentReturn(op.Index)) {
		return nil, indexapi.ErrRequest
	}
	if incoming {
		opening, err = openNativeM(book, r, op.Index, keys)
	} else {
		if r.Registration != nil {
			opening, err = r.openArrival(book, keys, false, changeView...)
		} else if keys.SenderRecovery != ([32]byte{}) {
			opening, err = r.semi.OpenNativeSent(book.View, op.Index, keys.SenderRecovery, changeView...)
		} else {
			return nil, indexapi.ErrRequest
		}
	}
	if err != nil {
		return nil, err
	}
	defer clear(opening.Seed[:])
	if opening.Index != r.sourceOrdinal(op.Index) || len(opening.Assets) != 1 {
		return nil, indexapi.ErrUnsupported
	}
	if err := r.checkItem(book.View, opening); err != nil {
		return nil, err
	}
	entry := opening.Assets[0]
	name := entry.Name.Ticker
	if err := c.checkPlanView(ctx, v); err != nil {
		return nil, err
	}
	return &NativeMDisclosure{Instance: v.status.Instance, Block: r.Block, Slot: r.Slot, OutPoint: op,
		Ticker: name, DeployID: book.NativeDeployments[name].HostTxID, Precision: book.NativeAssets[name].Precision,
		Amount: new(big.Int).Set(entry.Amount), Blind: opening.Seed}, nil
}

func (c *IndexClient) VerifyNativeMDisclosure(ctx context.Context, d *NativeMDisclosure) error {
	if c.semi == nil {
		return indexapi.ErrUnsupported
	}
	if d == nil || d.Amount == nil || d.Amount.Sign() <= 0 {
		return indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return err
	}
	if d.Instance != v.status.Instance {
		return indexapi.ErrInstance
	}
	r, book, err := c.nativeMItem(ctx, v, d.OutPoint)
	if err != nil {
		return err
	}
	if d.Block != r.Block || d.Slot != r.Slot {
		return indexapi.ErrChanged
	}
	if id, ok := book.NativeDeployments[d.Ticker]; !ok || id.HostTxID != d.DeployID ||
		book.NativeAssets[d.Ticker].Precision != d.Precision {
		return indexapi.ErrRequest
	}
	name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: d.Ticker}
	opening := txcore.SemiOpening{Index: r.sourceOrdinal(d.OutPoint.Index), Seed: d.Blind, Assets: []txcore.SemiEntry{{Name: name, Amount: d.Amount}}}
	if err := r.checkItem(book.View, opening); err != nil {
		return err
	}
	return c.checkPlanView(ctx, v)
}
