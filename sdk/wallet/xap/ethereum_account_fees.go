//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

type ETHAccountQuote struct {
	accounteth.Heads
	indexapi.EthereumFees
	To string
}

// ETHAccountFees observes the current host costs for an ordinary transfer.
// An estimate neither reserves a nonce nor authorizes an XAP fee. It is
// scoped to the pinned Geth dev network and the reviewed EIP-1559 profile.
func (c *IndexClient) ETHAccountFees(ctx context.Context, i accounteth.Instruction,
	from, to [20]byte) (ETHAccountQuote, error) {
	var z ETHAccountQuote
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	x := envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: accounteth.Chain}
	data, err := accounteth.Encode(x, i, s.MaxActionBytes)
	if err != nil {
		return z, err
	}
	q.Owner, q.To = hex.EncodeToString(from[:]), hex.EncodeToString(to[:])
	q.FeeFacts = true
	if c.usingBalance() && i.Operation == envelope.Transfer && len(i.Assets) == 1 {
		t := i.Assets[0].Ticker
		q.Tickers = []string{"gas"}
		if t < "gas" {
			q.Tickers = []string{t, "gas"}
		} else if t > "gas" {
			q.Tickers = append(q.Tickers, t)
		}
	}
	p, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return z, err
	}
	resolved, err := accounteth.Resolve(x, data, from, to, sha256.Sum256(data), p.Heads.Ethereum.Height+1, s.MaxActionBytes)
	if err != nil {
		return z, err
	}
	if err := c.checkETHRecipients(ctx, q, p.Heads, resolved); err != nil {
		return z, err
	}
	if err := ctx.Err(); err != nil {
		return z, err
	}
	return quoteETHBytes(s, p, from, to, data)
}

func quoteETHBytes(s indexapi.AccountStatus, p indexapi.PlanViewPage, from, to [20]byte, data []byte) (ETHAccountQuote, error) {
	var z ETHAccountQuote
	f := *p.HostFees
	if f.EstimatedGas != "" || f.ChainID != big.NewInt(envelope.PlanETHID).String() {
		return z, indexapi.ErrInstance
	}
	// No creation, access list, authorization list, precompile or code.
	// For this bounded envelope the dev EVM charges the higher of intrinsic
	// calldata gas and the EIP-7623 data floor. Keep the actual bytes local.
	zeros := uint64(bytes.Count(data, []byte{0}))
	other := uint64(len(data)) - zeros
	intrinsic := zeros*params.TxDataZeroGas + other*params.TxDataNonZeroGasEIP2028
	floor := (zeros + other*params.TxTokenPerNonZeroByte) * params.TxCostFloorPerToken
	f.EstimatedGas = strconv.FormatUint(params.TxGas+max(intrinsic, floor), 10)
	host := indexapi.HostQuery{Instance: s.Instance, Chain: accounteth.Chain, Genesis: p.Heads.Genesis}
	request := indexapi.FeeRequest{HostQuery: host, From: common.Address(from).Hex(), Payload: data}
	response := indexapi.FeeResponse{HostQuery: host, Ethereum: &f, Head: indexapi.Frontier{
		Height: int64(p.Heads.Ethereum.Height), Hash: indexapi.Hex(p.Heads.Ethereum.Hash)}}
	if err := response.Validate(request); err != nil {
		return z, err
	}
	return ETHAccountQuote{Heads: p.Heads, EthereumFees: f, To: common.Address(to).Hex()}, nil
}
