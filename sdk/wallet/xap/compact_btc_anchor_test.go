//go:build darwin && xapnative

package xap_test

import (
	"encoding/hex"
	"slices"

	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
)

func (c *compactLive) checkRegistrationInPool(node *nativeMNode, id snhash.Hash) {
	c.t.Helper()
	var pool []string
	regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pool)
	if !slices.Contains(pool, id.String()) {
		c.t.Fatal("normal wallet broadcast did not put the exact private BTC registration in the pool")
	}
	c.t.Logf("XAP_NATIVE_BTC_ANCHOR_MEMPOOL txid=%s", id)
}

func (c *compactLive) submitRegistrationBlock(core *nativeMNode, raw []byte) {
	c.t.Helper()
	var result any
	regtestRPC(c.t, core.endpoint, "submitblock", []any{hex.EncodeToString(raw)}, false, &result)
	if result != nil {
		c.t.Fatalf("Core rejected the ordinary template's BTC registration block: %v", result)
	}
}
