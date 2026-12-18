//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap

import (
	"context"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Only the external regtest package supplies incomplete candidate histories
// and inspects individual openings. Neither operation is a wallet API.
var NewPlanReplayForTest = newBTCPlanReplay
var WalkPlanForTest = (*IndexClient).walkBTCPlan
var MatchPlanRowsForTest = matchPlanAddress
var ErrPlanRefForTest = errPlanRefMissing
var ErrPlanRowsForTest = errPlanRows

// The coverage-advance case runs both fixture lengths in one process.
// Change only the locally authenticated prefix, never service responses.
func (c *IndexClient) RestoreShortForTest(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem) (*BTCMAccount, error) {
	return c.readPlanAccount(ctx, w, sys, 6, btcPlanTarget{})
}

func (r *btcPlanReplay) BlockForTest(ctx context.Context, point indexapi.Frontier, rows []indexapi.AccountEvent,
	coverage *m.RunCoverage, keys *PersonalKeys) (string, error) {
	if err := r.block(ctx, point, rows, coverage, keys); err != nil {
		return "", err
	}
	return indexapi.Hex(r.result.view.Ref), nil
}

func (r *btcPlanReplay) FinishForTest(binding account.MState) (m.RunView, m.RunView, map[string]*planBalance, error) {
	result, err := r.finish(binding)
	return result.view, result.lastOwned, result.byDeployment, err
}

func (b *planBalance) RowsForTest() (m.RunDebit, int, bool, []m.PlanReceipt) {
	return b.debit, b.covered, b.waitDebit, b.receipts
}
