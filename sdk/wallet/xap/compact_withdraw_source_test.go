//go:build darwin && xapnative

package xap_test

import (
	"fmt"
	"strings"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
)

func (c *compactLive) advanceWithdrawETH(who ethcommon.Address, target uint64) indexapi.Frontier {
	c.t.Helper()
	head := etD3Head(c, 2)
	for uint64(head.Height) < target {
		parent := ethSNHost{block: indexapi.TransactionBlock{Height: uint64(head.Height), Hash: head.Hash}}
		head = ethSNDepth(c, who, parent, head, uint64(head.Height)+1)
	}
	return head
}

// replaceWithdrawCut changes the actual cutoff hash while keeping the host
// prefix that funded the old pool claim. Both test hosts follow their normal
// canonical block read and production paths after the operator changes head.
func (c *compactLive) replaceWithdrawCut(chain uint32, old indexapi.Frontier) indexapi.Frontier {
	c.t.Helper()
	if old.Height <= 0 {
		c.t.Fatal("withdrawal cutoff must have a real parent")
	}
	height := uint64(old.Height)
	depth, err := asset.MintDepth(chain)
	compactOK(c.t, err)
	var ignored any
	switch chain {
	case c.chain(0):
		before := etD3Head(c, 0)
		if before.Height < int64(height+depth) {
			c.t.Fatal("BTC cutoff never matured on the original branch")
		}
		c.requireCoinbaseOnly(old.Hash)
		var canon, parent string
		regtestRPC(c.t, c.btc, "getblockhash", []any{height}, false, &canon)
		regtestRPC(c.t, c.btc, "getblockhash", []any{height - 1}, false, &parent)
		if canon != old.Hash {
			c.t.Fatal("BTC cutoff was already noncanonical")
		}
		regtestRPC(c.t, c.btc, "invalidateblock", []any{old.Hash}, false, &ignored)
		if got := etD3Head(c, 0); got != (indexapi.Frontier{Height: old.Height - 1, Hash: parent}) {
			c.t.Fatalf("Bitcoin Core did not detach to the cutoff parent: %+v", got)
		}
		c.reorgEmptyBTC(uint64(before.Height) + 1)
		regtestRPC(c.t, c.btc, "getblockhash", []any{height}, false, &canon)
		if canon == old.Hash || canon == "" {
			c.t.Fatal("Bitcoin Core did not replace the cutoff on its actual canonical branch")
		}
		c.requireCoinbaseOnly(canon)
		return indexapi.Frontier{Height: old.Height, Hash: canon}
	case c.chain(2):
		before := etD3Head(c, 2)
		if before.Height < int64(height+depth) {
			c.t.Fatal("ETH cutoff never matured on the original branch")
		}
		var block struct {
			Hash, ParentHash string
			Transactions     []string
		}
		regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", height), false}, false, &block)
		if block.Hash != "0x"+old.Hash || len(block.Transactions) != 0 || !strings.HasPrefix(block.ParentHash, "0x") {
			c.t.Fatalf("withdrawal ETH cutoff is not the expected empty canonical block: %+v", block)
		}
		regtestRPC(c.t, c.eth, "debug_setHead", []any{fmt.Sprintf("0x%x", height-1)}, false, &ignored)
		parent := indexapi.Frontier{Height: old.Height - 1, Hash: strings.TrimPrefix(block.ParentHash, "0x")}
		if got := etD3Head(c, 2); got != parent {
			c.t.Fatalf("Geth did not detach to the cutoff parent: %+v", got)
		}
		marker := etD3Actor(c, 7).addr
		cut := c.advanceWithdrawETH(marker, height)
		if cut == old {
			c.t.Fatal("Geth reproduced the old cutoff hash")
		}
		c.advanceWithdrawETH(marker, height+depth)
		return cut
	default:
		c.t.Fatalf("unsupported withdrawal fixture source chain %d", chain)
		return indexapi.Frontier{}
	}
}
