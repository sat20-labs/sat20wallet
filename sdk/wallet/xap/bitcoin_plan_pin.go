//go:build xap_account_regtest && (xap_plan_chain || (xap_m_account_research && xap_m_compact && xap_m_plan_a))

package xap

import (
	"context"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The account head does not identify a replay after a restart. Use the
// existing live fee view as the read fence for all the account endpoints.
func (c *IndexClient) pinBTCPlan(ctx context.Context, s indexapi.AccountStatus) (indexapi.FeeRangeRequest, error) {
	if !s.Ready || s.Head.Height < 0 || uint64(s.Head.Height) < s.StartHeight {
		return indexapi.FeeRangeRequest{}, indexapi.ErrNotReady
	}
	h := uint64(s.Head.Height)
	q := indexapi.FeeRangeRequest{Query: indexapi.Query{Scope: indexapi.Live}, Chain: s.Chain, From: h, To: h}
	f, err := c.FeeRange(ctx, q)
	if err != nil {
		return q, err
	}
	if tip, ok := f.View.Tip(s.Chain); !ok || tip != s.Head {
		return q, indexapi.ErrChanged
	}
	q.ExpectedView = &f.View
	return q, nil
}
