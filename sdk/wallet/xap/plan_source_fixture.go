//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && !xap_plan_chain

package xap

import (
	"context"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

func (*IndexClient) planPrefix(_ context.Context, _ indexapi.AccountStatus, _ string, confirmed int) (*chainview.History, error) {
	return m.FixturePrefix(confirmed)
}

func checkMintOriginal(indexapi.AccountStatus, indexapi.AccountEvent, account.Transaction) bool {
	return false
}
