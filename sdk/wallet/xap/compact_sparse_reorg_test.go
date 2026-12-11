//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/sat20-labs/indexer/indexer/db"
	"github.com/sat20-labs/xap-indexer/chainreader"
	xapmanager "github.com/sat20-labs/xap-indexer/indexer"
	btcraw "github.com/sat20-labs/xap-indexer/indexer/bitcoin"
	"github.com/sat20-labs/xaplib/indexapi"
)

const sparsePrefix = "xap-effective/"

type sparseLedger struct {
	rows     map[string][]byte
	blocks   map[uint64][]byte
	heights  map[string][]byte
	points   map[string]uint64
	progress map[uint16][]byte
	tail     []byte
	tailSeq  uint64
}

func sparseHeightKey(chain uint32, height uint64) []byte {
	key := append([]byte(sparsePrefix+"height/"), binary.BigEndian.AppendUint16(nil, uint16(chain))...)
	return binary.BigEndian.AppendUint32(key, uint32(height))
}

func readSparseLedger(c *compactLive) sparseLedger {
	c.t.Helper()
	path := filepath.Join(c.dir, ethSNLiveData, "effective-btc-public-regtest")
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		c.t.Fatalf("sparse-ledger checkpoint directory unavailable: %s: %v", path, err)
	}
	opts := badger.DefaultOptions(path).WithReadOnly(true).WithLogger(nil).
		WithBlockCacheSize(8 << 20).WithIndexCacheSize(8 << 20)
	store, err := badger.Open(opts)
	compactOK(c.t, err)
	defer func() { compactOK(c.t, store.Close()) }()
	result := sparseLedger{rows: make(map[string][]byte), blocks: make(map[uint64][]byte),
		heights: make(map[string][]byte), points: make(map[string]uint64), progress: make(map[uint16][]byte)}
	err = store.View(func(tx *badger.Txn) error {
		iterOpts := badger.DefaultIteratorOptions
		iterOpts.Prefix = []byte(sparsePrefix)
		iter := tx.NewIterator(iterOpts)
		defer iter.Close()
		for iter.Rewind(); iter.Valid(); iter.Next() {
			item := iter.Item()
			key := item.KeyCopy(nil)
			value, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}
			result.rows[string(key)] = value
			text := string(key)
			switch {
			case text == sparsePrefix+"tail":
				result.tail = bytes.Clone(value)
			case bytes.HasPrefix(key, []byte(sparsePrefix+"block/")):
				suffix := key[len(sparsePrefix+"block/"):]
				if len(suffix) != 8 {
					return fmt.Errorf("bad sparse block key length: %d", len(suffix))
				}
				seq := binary.BigEndian.Uint64(suffix)
				result.blocks[seq] = bytes.Clone(value)
			case bytes.HasPrefix(key, []byte(sparsePrefix+"height/")):
				suffix := key[len(sparsePrefix+"height/"):]
				if len(suffix) != 6 || len(value) != 8 {
					return fmt.Errorf("bad sparse height row: key=%d value=%d", len(suffix), len(value))
				}
				result.heights[string(key)] = bytes.Clone(value)
			case bytes.HasPrefix(key, []byte(sparsePrefix+"progress/")):
				suffix := key[len(sparsePrefix+"progress/"):]
				if len(suffix) != 2 || len(value) != 68 {
					return fmt.Errorf("bad sparse progress row: key=%d value=%d", len(suffix), len(value))
				}
				chain := binary.BigEndian.Uint16(suffix)
				result.progress[chain] = bytes.Clone(value)
			}
		}
		return nil
	})
	compactOK(c.t, err)
	if len(result.tail) < 34 || result.tail[0] != 1 {
		c.t.Fatal("effective ledger tail is missing or malformed")
	}
	digest := sha256.Sum256(result.tail[33:])
	if !bytes.Equal(digest[:], result.tail[1:33]) || gob.NewDecoder(bytes.NewReader(result.tail[33:])).Decode(&result.tailSeq) != nil {
		c.t.Fatal("effective ledger tail checksum or sequence is invalid")
	}
	if result.tailSeq != uint64(len(result.blocks)) || len(result.heights) != len(result.blocks) {
		c.t.Fatalf("sparse effective rows are not contiguous: tail=%d blocks=%d heights=%d", result.tailSeq, len(result.blocks), len(result.heights))
	}
	for seq := uint64(1); seq <= result.tailSeq; seq++ {
		raw, ok := result.blocks[seq]
		if !ok || len(raw) < 34 || raw[0] != 1 {
			c.t.Fatalf("sparse effective block row %d is missing or malformed", seq)
		}
		digest := sha256.Sum256(raw[33:])
		if !bytes.Equal(digest[:], raw[1:33]) {
			c.t.Fatalf("sparse effective block row %d checksum mismatch", seq)
		}
		var block struct {
			Sequence uint64
			Point    struct {
				Chain  uint32
				Height uint64
				Hash   string
			}
		}
		if gob.NewDecoder(bytes.NewReader(raw[33:])).Decode(&block) != nil || block.Sequence != seq {
			c.t.Fatalf("sparse effective block row %d failed decode", seq)
		}
		pointKey := string(sparseHeightKey(block.Point.Chain, block.Point.Height))
		if _, exists := result.points[pointKey]; exists {
			c.t.Fatalf("duplicate effective block at chain %d height %d", block.Point.Chain, block.Point.Height)
		}
		ptr, ok := result.heights[pointKey]
		if !ok || binary.BigEndian.Uint64(ptr) != seq {
			c.t.Fatalf("effective block %d has no exact height locator", seq)
		}
		result.points[pointKey] = seq
	}
	if len(result.progress) != len(c.network.Slots) {
		c.t.Fatalf("effective progress row count=%d want one per host=%d", len(result.progress), len(c.network.Slots))
	}
	for _, slot := range []byte{0, 1, 2} {
		chain := uint16(c.chain(slot))
		if len(result.progress[chain]) != 68 {
			c.t.Fatalf("missing 68-byte progress row for chain %d", chain)
		}
	}
	return result
}

func sparseBusinessRows(v sparseLedger) map[string][]byte {
	rows := make(map[string][]byte, len(v.rows)-len(v.progress))
	for key, value := range v.rows {
		if !bytes.HasPrefix([]byte(key), []byte(sparsePrefix+"progress/")) {
			rows[key] = value
		}
	}
	return rows
}

func sparseRowsEqual(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if !bytes.Equal(value, b[key]) {
			return false
		}
	}
	return true
}

func (c *compactLive) rawBTCRewind(genesis string, ancestor uint64, ancestorHash, oldForkHash string) indexapi.Frontier {
	c.t.Helper()
	path := filepath.Join(c.dir, ethSNLiveData, "raw-2")
	db := db.NewKVDBWithOptions(path, db.OpenOptions{BlockCacheMB: 8, IndexCacheMB: 8, NumCompactors: 2})
	raw, err := btcraw.New(db, btcraw.Config{Chain: c.chain(0), Network: "regtest", Genesis: genesis,
		StartHeight: 0, ConfirmationLag: 6})
	compactOK(c.t, err)
	defer func() { compactOK(c.t, db.Close()) }()
	config := chainreader.HostConfig{Chain: c.chain(0), Network: "regtest", Genesis: genesis, ActivationHeight: 0}
	source, err := xapmanager.NewUTXONodeSource(c.btc, config, raw, 256)
	compactOK(c.t, err)
	ctx, cancel := context.WithTimeout(c.ctx, 60*time.Second)
	defer cancel()
	durable, _ := raw.DurableTip()
	if durable < int64(ancestor+1) {
		c.t.Fatalf("raw BTC tip %d does not contain the forked empty height %d", durable, ancestor+1)
	}
	oldHash, err := raw.RecoveryHash(ctx, ancestor+1)
	compactOK(c.t, err)
	if oldHash != oldForkHash {
		c.t.Fatalf("raw BTC fork source is %s, want the exact indexed old hash %s", oldHash, oldForkHash)
	}
	compactOK(c.t, source.RecoverStable(ctx))
	height, hash := raw.DurableTip()
	if height != int64(ancestor) || hash != ancestorHash {
		c.t.Fatalf("raw BTC recovery ended at %d/%s, want common ancestor %d/%s", height, hash, ancestor, ancestorHash)
	}
	compactOK(c.t, source.Close())
	return indexapi.Frontier{Height: height, Hash: hash}
}

func (r assetRoute) sparseEmptyFork(c *compactLive, genesis string, reopen func()) map[string]any {
	c.t.Helper()
	btc := c.chain(0)
	c.waitHeads()
	start := c.tip(0)
	for range 13 {
		c.mineBTC()
	}
	c.waitHeads()
	checkedThrough := start + 7
	c.requireStable(btc, checkedThrough)
	query := c.etQuery()
	oldHashes := make(map[uint64]string, 7)
	for h := start + 1; h <= checkedThrough; h++ {
		var hash string
		regtestRPC(c.t, c.btc, "getblockhash", []any{h}, false, &hash)
		c.requireCoinbaseOnly(hash)
		page, ok := nativeTD3Page(c, query, btc, h, hash)
		if !ok || len(page.Actions) != 0 || page.TotalFee != "0" || page.Fee != nil {
			c.t.Fatalf("pre-fork empty BTC block %d was not a zero-fee, no-action page", h)
		}
		oldHashes[h] = hash
	}
	c.stop()
	before := readSparseLedger(c)
	for h := start + 1; h <= checkedThrough; h++ {
		if _, ok := before.heights[string(sparseHeightKey(btc, h))]; ok {
			c.t.Fatalf("empty BTC height %d unexpectedly has a height row", h)
		}
		if _, ok := before.points[string(sparseHeightKey(btc, h))]; ok {
			c.t.Fatalf("empty BTC height %d unexpectedly has a block row", h)
		}
	}
	btcProgress := before.progress[uint16(btc)]
	progressHeight := uint64(binary.BigEndian.Uint32(btcProgress[:4]))
	if progressHeight < checkedThrough {
		c.t.Fatalf("persisted BTC progress stopped at %d before checked empty interval %d", progressHeight, checkedThrough)
	}
	var progressHash string
	regtestRPC(c.t, c.btc, "getblockhash", []any{progressHeight}, false, &progressHash)
	progressHashBytes, err := hex.DecodeString(progressHash)
	compactOK(c.t, err)
	if !bytes.Equal(btcProgress[4:36], progressHashBytes) {
		c.t.Fatal("pre-fork persisted BTC progress does not match the actual old canonical hash")
	}
	oldTip := c.tip(0)
	forkHeight := start + 4
	oldForkHash := oldHashes[forkHeight]
	var ancestorHash string
	regtestRPC(c.t, c.btc, "getblockhash", []any{forkHeight - 1}, false, &ancestorHash)
	if ancestorHash == "" {
		c.t.Fatal("missing authenticated common ancestor before the empty-block fork")
	}
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{oldForkHash}, false, &ignored)
	if c.tip(0) != forkHeight-1 {
		c.t.Fatalf("empty-block fork detached to height %d, want common ancestor %d", c.tip(0), forkHeight-1)
	}
	c.reorgEmptyBTC(oldTip + 1)
	newTip := c.tip(0)
	var checkedAncestor string
	regtestRPC(c.t, c.btc, "getblockhash", []any{forkHeight - 1}, false, &checkedAncestor)
	var newForkHash string
	regtestRPC(c.t, c.btc, "getblockhash", []any{forkHeight}, false, &newForkHash)
	if checkedAncestor != ancestorHash || newForkHash == oldForkHash || newTip != oldTip+1 {
		c.t.Fatal("replacement empty branch did not retain the proven common ancestor or replace the fork block")
	}
	ancestor := forkHeight - 1
	common := c.rawBTCRewind(genesis, ancestor, ancestorHash, oldForkHash)
	afterRaw := readSparseLedger(c)
	if !sparseRowsEqual(before.rows, afterRaw.rows) || !bytes.Equal(before.tail, afterRaw.tail) {
		c.t.Fatal("raw-only recovery changed the effective ledger before manager restart")
	}
	if binary.BigEndian.Uint32(afterRaw.progress[uint16(btc)][:4]) != uint32(progressHeight) ||
		!bytes.Equal(afterRaw.progress[uint16(btc)], btcProgress) {
		c.t.Fatal("effective BTC progress did not remain at the old branch across the raw-only breakpoint")
	}
	var nowProgressHash string
	regtestRPC(c.t, c.btc, "getblockhash", []any{progressHeight}, false, &nowProgressHash)
	if nowProgressHash == hex.EncodeToString(afterRaw.progress[uint16(btc)][4:36]) {
		c.t.Fatal("the raw-only breakpoint did not expose the old effective frontier ahead of the replacement raw chain")
	}
	reopen()
	c.waitHeads()
	replacementStable := newTip - 6
	c.requireStable(btc, replacementStable)
	query = c.etQuery()
	if _, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: query, Chain: btc, Height: forkHeight,
		BlockHash: oldForkHash, Limit: 1}); !errors.Is(err, indexapi.ErrChanged) {
		c.t.Fatalf("old empty BTC fork hash was not rejected after recovery: %v", err)
	}
	for h := forkHeight; h <= replacementStable; h++ {
		var hash string
		regtestRPC(c.t, c.btc, "getblockhash", []any{h}, false, &hash)
		c.requireCoinbaseOnly(hash)
		page, ok := nativeTD3Page(c, query, btc, h, hash)
		if !ok || len(page.Actions) != 0 || page.TotalFee != "0" || page.Fee != nil {
			c.t.Fatalf("replacement empty BTC block %d was not zero fee and effect free", h)
		}
	}
	c.boundaryWait(func() bool {
		current := c.etQuery()
		if !r.check(c, current, true) {
			return false
		}
		return true
	})
	c.stop()
	after := readSparseLedger(c)
	if !bytes.Equal(before.tail, after.tail) || !sparseRowsEqual(sparseBusinessRows(before), sparseBusinessRows(after)) {
		c.t.Fatal("empty-block fork changed the effective business tail or non-progress rows")
	}
	for chain, prior := range before.progress {
		next := after.progress[chain]
		if len(next) != 68 || !bytes.Equal(prior[36:68], next[36:68]) {
			c.t.Fatalf("empty-block fork changed chain %d's effective state root", chain)
		}
	}
	btcProgress = after.progress[uint16(btc)]
	stableHeight := uint64(binary.BigEndian.Uint32(btcProgress[:4]))
	if stableHeight < replacementStable {
		c.t.Fatalf("replacement BTC progress stopped at %d, want at least %d", stableHeight, replacementStable)
	}
	regtestRPC(c.t, c.btc, "getblockhash", []any{stableHeight}, false, &progressHash)
	if hex.EncodeToString(btcProgress[4:36]) != progressHash {
		c.t.Fatal("replacement BTC progress hash does not match the current canonical host")
	}
	for h := forkHeight; h <= replacementStable; h++ {
		if _, ok := after.heights[string(sparseHeightKey(btc, h))]; ok {
			c.t.Fatalf("replacement empty BTC height %d unexpectedly has a height row", h)
		}
		if _, ok := after.points[string(sparseHeightKey(btc, h))]; ok {
			c.t.Fatalf("replacement empty BTC height %d unexpectedly has a block row", h)
		}
	}
	reopen()
	c.waitHeads()
	return map[string]any{"start_height": start, "checked_original_empty_through": checkedThrough,
		"fork_height": forkHeight, "old_hash": oldForkHash, "common_ancestor": common,
		"replacement_hash": newForkHash, "replacement_tip": newTip, "replacement_stable": replacementStable,
		"raw_only_tip": common, "raw_only_hash": ancestorHash, "old_effective_progress": progressHeight,
		"empty_interval_effective_tail": after.tailSeq, "no_effective_rows_for_empty_heights": true,
		"cross_chain_route_retained": true, "progress_format_bytes": 68}
}

func (c *compactLive) requireCoinbaseOnly(hash string) {
	c.t.Helper()
	var block struct {
		Tx []string `json:"tx"`
	}
	regtestRPC(c.t, c.btc, "getblock", []any{hash, 1}, false, &block)
	if len(block.Tx) != 1 {
		c.t.Fatalf("empty-block fixture contains %d host transactions, want coinbase only", len(block.Tx))
	}
}
