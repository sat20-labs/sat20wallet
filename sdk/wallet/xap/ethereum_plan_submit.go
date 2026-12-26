//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// BroadcastETHAccount relays an already signed account instruction once.
// It does not authorize spending or replace SignETHAccount. Query the local
// txid with ETHTransaction after submission, including an unknown reply.
func (c *IndexClient) BroadcastETHAccount(ctx context.Context, network EthereumNetwork, signed *SignedEthereumCarrier) (indexapi.BroadcastResponse, error) {
	var z indexapi.BroadcastResponse
	if network.ChainID == nil || network.ChainID.Cmp(big.NewInt(envelope.PlanETHID)) != 0 || !ethCarrierGenesis(network.Genesis) {
		return z, indexapi.ErrInstance
	}
	raw, id, err := submissionBytes(accounteth.Chain, signed)
	if err != nil {
		return z, err
	}
	tx, from, err := readETHOriginal(id, raw)
	if err != nil {
		return z, err
	}
	to := tx.To()
	if to == nil || tx.Value().Sign() != 0 {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	// Recheck the ordinary sender and recipient on the current account
	// snapshot before releasing any signed bytes to the configured host.
	q.Owner, q.To = hex.EncodeToString(from[:]), hex.EncodeToString(to[:])
	q.Tickers = []string{"gas"}
	live := *c
	var heads *accounteth.Heads
	if c.usingBalance() {
		heads = &c.pages.heads
		live.pages = nil
	}
	p, err := live.accountPlanView(ctx, s, q, heads)
	if err != nil {
		return z, err
	}
	if p.Heads.Genesis != network.Genesis {
		return z, indexapi.ErrInstance
	}
	x := envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: accounteth.Chain}
	domain, err := accounteth.HistoryDomain(s.Instance, p.Heads.Genesis)
	if err != nil {
		return z, indexapi.ErrInstance
	}
	resolved, err := accounteth.ResolveHost(x, domain, tx.Data(), from, *to, tx.Nonce(), tx.Hash(), p.Heads.Ethereum.Height+1, s.MaxActionBytes)
	if err != nil {
		return z, indexapi.ErrRequest
	}
	if err := live.checkETHRecipients(ctx, q, p.Heads, resolved); err != nil {
		return z, err
	}
	host := indexapi.HostQuery{Instance: s.Instance, Chain: x.Chain, Genesis: network.Genesis}
	return c.broadcastBytes(ctx, host, raw, id)
}
