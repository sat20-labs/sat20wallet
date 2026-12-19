//go:build js && wasm && (!xap_plan_chain || !xap_account_regtest || !xapnative || !xap_rules_20261216)

package main

import "syscall/js"

func registerXAPDev(js.Value) {}
