//go:build js && wasm

package main

import "syscall/js"

func getAssetTickerCatalog(_ js.Value, args []js.Value) any {
	manager := _mgr
	if manager == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(args) != 1 || args[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "expected asset protocol")
	}
	protocol := args[0].String()
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		return accountViewResult(manager.ListAssetTickerCatalog(protocol))
	}))
}
