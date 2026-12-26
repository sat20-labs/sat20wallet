//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"reflect"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// SignETHAccount signs one reviewed account action in the disposable
// London transaction profile. Host gas and XAP T GAS are separate budgets.
func (w *HostWallet) SignETHAccount(ctx context.Context, reader *IndexClient,
	network EthereumNetwork, xctx envelope.Context, to [20]byte, i accounteth.Instruction,
	budget EthereumFeeBudget) (*SignedEthereumCarrier, error) {
	if ctx == nil || reader == nil || !ethCarrierGenesis(network.Genesis) || network.ChainID == nil ||
		network.ChainID.Cmp(big.NewInt(envelope.PlanETHID)) != 0 || xctx.Chain != accounteth.Chain || to == ([20]byte{}) {
		return nil, indexapi.ErrRequest
	}
	address, err := w.EthereumAddress()
	if err != nil {
		return nil, err
	}
	from := ethcommon.HexToAddress(address)
	fees, maxFee, err := ethereumCarrierFeeTemplate(network.ChainID, budget)
	if err != nil {
		return nil, err
	}
	data, err := accounteth.Encode(xctx, i, indexapi.MaxBytes)
	if err != nil {
		return nil, err
	}
	review := func() (accounteth.Preview, error) {
		p, err := reader.PreviewETH(ctx, i, from, to)
		if err != nil {
			return p, err
		}
		if p.Context != xctx || p.Genesis != network.Genesis || p.MaxBytes < 8 || p.MaxBytes > indexapi.MaxBytes ||
			p.Bitcoin.Hash == ([32]byte{}) || p.Ethereum.Hash == ([32]byte{}) || p.Native.Hash == ([32]byte{}) {
			return p, indexapi.ErrInstance
		}
		actual, err := accounteth.Encode(xctx, i, p.MaxBytes)
		if err != nil || !bytes.Equal(actual, data) {
			return p, indexapi.ErrChanged
		}
		if !p.Result.Accepted() || p.Result.Fee == nil || p.Result.Fee.Cmp(i.GasFee) != 0 {
			return p, errors.New("Ethereum account operation or T GAS payment rejected")
		}
		return p, ctx.Err()
	}
	before, err := review()
	if err != nil {
		return nil, err
	}
	unsigned := ethereumCarrierTo(fees, to, data)
	signed, err := w.SignEthereumIntent(ctx, unsigned, maxFee)
	if err != nil {
		return nil, err
	}
	if err := reader.RefreshPayment(ctx); err != nil {
		return nil, err
	}
	after, err := review()
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(before, after) {
		return nil, indexapi.ErrChanged
	}
	return signed, nil
}
