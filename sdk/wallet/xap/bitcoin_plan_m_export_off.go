//go:build !xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

func (c *IndexClient) btcMHistory(ctx context.Context, r *btcPlanReplay, epoch string, confirmed int) (*chainview.History, error) {
	return c.planPrefix(ctx, r.status, epoch, confirmed)
}

func (*IndexClient) verifyBTCMDeposit(context.Context, indexapi.AccountStatus, *BTCMDisclosure) error {
	return indexapi.ErrRequest
}

type nativeIncome struct{}

func (*nativeIncome) credit(*m.RunLedger, [32]byte, account.MIntent) (uint64, error) {
	return 0, indexapi.ErrUnsupported
}
func (*nativeIncome) open(*PersonalKeys, int) (m.Recovered, error) {
	return m.Recovered{}, indexapi.ErrUnsupported
}
