package xap

import (
	"context"
	"fmt"
	"math/big"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func (c *IndexClient) FeeClaim(ctx context.Context, q indexapi.FeeClaimRequest) (indexapi.FeeClaim, error) {
	if c == nil || c.client == nil {
		return indexapi.FeeClaim{}, indexapi.ErrNotReady
	}
	return c.client.FeeClaim(ctx, q)
}

// PrepareNativeWithdraw binds a reviewed source cutoff to the ordinary
// pool-owner inputs and outputs before handing the Base to the host signer.
func PrepareNativeWithdraw(ctx wire.NativeXAPContext, height uint64,
	inputs []*wire.TxIn, outputs []*wire.TxOut, previous map[wire.OutPoint]txscript.NativeXAPPrevout,
	gas *txscript.NativeXAPRegisteredAsset, withdraw xwire.Withdraw, owner [32]byte,
	payout *big.Int, maxBytes int) (*wire.NativeXAPFrame, error) {
	if maxBytes <= 0 || maxBytes > indexapi.MaxSignedTransactionBytes {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	data, err := xwire.EncodeWithdraw(withdraw)
	if err != nil {
		return nil, fmt.Errorf("encode fee-pool cutoff: %w", err)
	}
	base, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion, inputs, outputs, data, 0, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("build native withdrawal: %w", err)
	}
	tx, _, err := wire.ParseNativeXAPTransparentBase(base.BaseBytes(), ctx, wire.TxVersion, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("decode native withdrawal: %w", err)
	}
	if _, _, err := txscript.CheckNativeXAPWithdraw(tx, previous, gas, height, owner, payout); err != nil {
		return nil, fmt.Errorf("check native withdrawal: %w", err)
	}
	return base, nil
}
