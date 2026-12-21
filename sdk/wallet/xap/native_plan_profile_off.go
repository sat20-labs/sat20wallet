//go:build !xap_plan_chain || !xap_account_regtest

package xap

type nativePlanProfile struct{}

const planSingleExit = false
const singlePrivateMode = false

func newPlanProfile() nativePlanProfile { return nativePlanProfile{} }
