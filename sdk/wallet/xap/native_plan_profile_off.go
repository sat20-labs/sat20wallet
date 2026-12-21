//go:build !xap_plan_chain || !xap_account_regtest

package xap

import (
	"context"
	"github.com/sat20-labs/xaplib/indexapi"
)

func (c *IndexClient) accountStatus(ctx context.Context) (indexapi.AccountStatus, error) {
	return c.client.AccountStatus(ctx)
}
func (c *IndexClient) accountPage(ctx context.Context, path string, q indexapi.AccountQuery) (indexapi.AccountPage, error) {
	return c.client.AccountRead(ctx, path, q)
}

func (c *IndexClient) paymentFees(ctx context.Context, q indexapi.FeeRequest) (indexapi.FeeResponse, error) {
	return c.readHostFees(ctx, q)
}
func (c *IndexClient) finishPayment(ctx context.Context, chain uint32) error { return ctx.Err() }

type nativePlanProfile struct{}

const planSingleExit = false
const singlePrivateMode = false

func newPlanProfile() nativePlanProfile { return nativePlanProfile{} }
