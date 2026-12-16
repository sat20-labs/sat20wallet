.PHONY: all wallet-wasm pwa-wallet-wasm clean

WASM_DIR ?= html/wasm
PWA_WASM_DIR ?= ../../pwa/public/wasm
export WASM_DIR PWA_WASM_DIR

all: wallet-wasm
	cp "$$WASM_DIR/sat20wallet.wasm" ../../client/public/wasm/sat20wallet.wasm
	$(MAKE) pwa-wallet-wasm

wallet-wasm:
	mkdir -p "$$WASM_DIR"
	GOOS=js GOARCH=wasm go build -ldflags="-s -w" -o "$$WASM_DIR/sat20wallet.wasm" .
	if command -v wasm-opt >/dev/null; then wasm-opt -Oz "$$WASM_DIR/sat20wallet.wasm" -o "$$WASM_DIR/sat20wallet.wasm" --enable-bulk-memory; fi
	cp "$$(go env GOROOT)/lib/wasm/wasm_exec.js" "$$WASM_DIR/wasm_exec.js"

pwa-wallet-wasm:
	mkdir -p "$$PWA_WASM_DIR"
	GOOS=js GOARCH=wasm go build -tags=pwa_wallet -ldflags="-s -w" -o "$$PWA_WASM_DIR/sat20wallet.wasm" .
	if command -v wasm-opt >/dev/null; then wasm-opt -Oz "$$PWA_WASM_DIR/sat20wallet.wasm" -o "$$PWA_WASM_DIR/sat20wallet.wasm" --enable-bulk-memory; fi
	cp "$$(go env GOROOT)/lib/wasm/wasm_exec.js" "$$PWA_WASM_DIR/wasm_exec.js"
