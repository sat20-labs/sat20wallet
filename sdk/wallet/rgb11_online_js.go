//go:build js && wasm

package wallet

import "syscall/js"

func rgb11BrowserOffline() bool {
	navigator := js.Global().Get("navigator")
	if navigator.Type() != js.TypeObject {
		return false
	}
	online := navigator.Get("onLine")
	return online.Type() == js.TypeBoolean && !online.Bool()
}
