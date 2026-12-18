//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && !xap_m_long_prefix

package xap

// Local confirmed prefix for the disposable BTC setup, never read from HTTP.
const btcPlanConfirmed = 6
