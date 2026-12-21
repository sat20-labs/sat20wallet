//go:build xapnative && xap_plan_chain && xap_account_regtest && !xap_rules_20261216

package xap

import (
	"context"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
)

// This ruleset has no C replay or proving support. Never fund a
// requested C debit from a transparent balance.
func (c *IndexClient) fundBTCC(ctx context.Context, p *fullWitness, rules account.Rules, s btcBasketSession, d *BasketCFunds, keys *PersonalKeys) error {
	return indexapi.ErrUnsupported
}

func (c *IndexClient) fundETHC(ctx context.Context, p *fullWitness, rules account.Rules, s ethBasketSession, d *BasketCFunds, keys *PersonalKeys) error {
	return indexapi.ErrUnsupported
}
