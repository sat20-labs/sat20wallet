//go:build xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap_test

// Independent expectations for the disposable chain after BTC 115.
const (
	wantCrossFee = 1000
	wantMInput   = 50
	wantMOutput  = 25
)
