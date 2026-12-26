.PHONY: all wallet-wasm pwa-wallet-wasm clean

WASM_DIR ?= html/wasm
PWA_WASM_DIR ?= ../../pwa/public/wasm
XAP_PROOF_DIR ?= ../../../xap-indexer/data/plan/proofs
export WASM_DIR PWA_WASM_DIR

all: wallet-wasm
	cp "$$WASM_DIR/sat20wallet.wasm" ../../client/public/wasm/sat20wallet.wasm
	$(MAKE) pwa-wallet-wasm

wallet-wasm:
	mkdir -p "$$WASM_DIR"
	GOOS=js GOARCH=wasm go build -ldflags="-s -w" -o "$$WASM_DIR/sat20wallet.wasm" .
	if command -v wasm-opt >/dev/null; then wasm-opt -Oz "$$WASM_DIR/sat20wallet.wasm" -o "$$WASM_DIR/sat20wallet.wasm" --enable-bulk-memory; fi
	cp "$$(go env GOROOT)/lib/wasm/wasm_exec.js" "$$WASM_DIR/wasm_exec.js"

.PHONY: pwa-xap-wasm pwa-xap-testnet
pwa-xap-testnet: xap_network := ,xap_testnet
pwa-xap-testnet: pwa-xap-wasm
pwa-xap-wasm: xap_profile := yes
pwa-xap-wasm: wallet_pin := -X github.com/sat20-labs/xaplib/txcore.webCatalog=$(XAP_PROOFS)
pwa-xap-wasm: wallet_tags = pwa_wallet,xapnative,xap_plan_chain,xap_account_regtest,xap_rules_20261216$(xap_network)
pwa-xap-wasm: pwa-wallet-wasm
xap_profile := no
wallet_tags := pwa_wallet
pwa-wallet-wasm:
	mkdir -p "$$PWA_WASM_DIR"
	@set -eu; set --; \
	if [ "$(xap_profile)" = yes ]; then \
		tmp=$$(mktemp -d "$$(cd "$$PWA_WASM_DIR" && pwd -P)/.xap-pgo.XXXXXXXX"); \
		trap 'rm -rf -- "$$tmp"' EXIT; \
		trap 'exit 1' HUP INT TERM; \
		go run -mod=readonly ../scripts/xap-wasm-pgo.go > "$$tmp/xap.pgo"; \
		prover=$$(go list -mod=readonly -m -f '{{.Dir}}' github.com/sat20-labs/xaplib)/research/wasmprover; \
		(cd .. && node "$$prover/overlay.mjs" "$$tmp" wallet "$(XAP_PROOFS)" "$(abspath $(XAP_PROOF_DIR))"); \
		set -- -mod=readonly -trimpath -pgo="$$tmp/xap.pgo" -modfile="$$tmp/browser.mod" -overlay="$$tmp/prover.json"; \
	fi; \
	GOOS=js GOARCH=wasm go build "$$@" -tags=$(wallet_tags) -ldflags="-s -w $(wallet_pin)" -o "$$PWA_WASM_DIR/sat20wallet.wasm" .
	if command -v wasm-opt >/dev/null; then wasm-opt -Oz "$$PWA_WASM_DIR/sat20wallet.wasm" -o "$$PWA_WASM_DIR/sat20wallet.wasm" --enable-bulk-memory; fi
	cp "$$(go env GOROOT)/lib/wasm/wasm_exec.js" "$$PWA_WASM_DIR/wasm_exec.js"
