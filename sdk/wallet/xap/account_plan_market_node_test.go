//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"reflect"
	"testing"

	common "github.com/sat20-labs/indexer/common"
	indexdb "github.com/sat20-labs/indexer/indexer/db"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/contract"
	fw "github.com/sat20-labs/satoshinet/contract/framework"
	node "github.com/sat20-labs/satoshinet/contract/node"
	idx "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/indexer/indexer/base"
	history "github.com/sat20-labs/satoshinet/indexer/indexer/contract"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func newPlanBase(t *testing.T, params *chaincfg.Params) *base.BaseIndexer {
	t.Helper()
	kv := indexdb.NewKVDBWithCache(t.TempDir(), 32)
	t.Cleanup(func() { kv.Close() })
	idx := base.NewBaseIndexer(kv, params, 0, 100)
	idx.Init()
	idx.SetBlockCallback(history.NewIndexer(kv, params).ProcessBlock)
	planOK(t, idx.SyncBlock(params.GenesisBlock, 0, 0, false))
	return idx
}

// Rebuild the node's public UTXOs from the accepted branch and the
// persisted spend journal. No SDK payment layout is supplied to the index.
func checkPlanProjection(t *testing.T, n *planNativeHost) {
	t.Helper()
	old := common.CHAIN
	common.CHAIN = common.ChainRegtest
	defer func() { common.CHAIN = old }()
	idx := newPlanBase(t, &chaincfg.RegressionNetParams)
	tip := n.node.BestSnapshot()
	var points []wire.OutPoint
	for h := int32(1); h <= tip.Height; h++ {
		b, err := n.node.BlockByHeight(h)
		planOK(t, err)
		planOK(t, idx.SyncPlanBlock(b.MsgBlock(), int(h), int(tip.Height), n.node.PlanPrivateInputs))
		for _, tx := range b.MsgBlock().Transactions[1:] {
			id := tx.TxHash()
			for i, out := range tx.TxOut {
				if len(out.Assets) > 0 {
					points = append(points, wire.OutPoint{Hash: id, Index: uint32(i)})
				}
			}
		}
	}
	if h, hash := idx.GetInternalTip(); h != int(tip.Height) || hash != tip.Hash.String() || len(points) == 0 {
		t.Fatalf("native public index at %d/%s after %d asset outputs, expected %d/%s", h, hash, len(points), tip.Height, tip.Hash)
	}
	open := 0
	for _, op := range points {
		entry, err := n.node.FetchUtxoEntry(op)
		planOK(t, err)
		if entry == nil || entry.IsSpent() || !entry.IsNativeXAPTransparent() {
			continue
		}
		got, err := idx.GetUtxoInfo(op.String())
		planOK(t, err)
		if got == nil || !got.Assets.Equal(entry.TxAssets()) || !bytes.Equal(got.PkScript, entry.PkScript()) || got.Value != entry.Amount() {
			t.Fatalf("public output %s disagrees with the accepted native UTXO", op)
		}
		open++
	}
	t.Logf("node public replay checked %d asset outputs and %d live native UTXOs at height %d", len(points), open, tip.Height)
}

// Feed the ordinary contract services from the UTXOs of blocks actually
// accepted by this host. No result, balance or price comes from XAP replay.
type planMarketNode struct {
	build  mining.ContractResultBuilder
	index  *base.BaseIndexer
	coins  map[wire.OutPoint]node.ContractUTXO
	owners map[wire.OutPoint]string
}

func (p *planMarketNode) builder() mining.ContractResultBuilder {
	if p == nil {
		return nil
	}
	return p.build
}
func (p *planMarketNode) record(t *testing.T, chain *sn.BlockChain, b *wire.MsgBlock, h int64) {
	t.Helper()
	planOK(t, p.index.SyncPlanBlock(b, int(h), int(h), chain.PlanPrivateInputs))
	for _, tx := range b.Transactions {
		for _, in := range tx.TxIn {
			delete(p.coins, in.PreviousOutPoint)
			delete(p.owners, in.PreviousOutPoint)
		}
		for i, out := range tx.TxOut {
			if !xwire.TemplateFunding(out) {
				continue
			}
			rows, err := fw.ContractUTXOsFromTx(tx, contract.TestnetContractPrefix, contract.ContractTypeTemplate, h)
			planOK(t, err)
			op := wire.OutPoint{Hash: tx.TxHash(), Index: uint32(i)}
			for _, u := range rows {
				if u.OutPoint.Vout == op.Index {
					p.owners[op] = u.Contract.EncodeAddress()
				}
			}
			if p.owners[op] == "" {
				t.Fatal("missing CT owner")
			}
			p.coins[op] = node.ContractUTXO{OutPoint: op, Value: out.Value, Assets: out.Assets.Clone(), Height: h}
		}
	}
}
func (p *planMarketNode) configure(t *testing.T, cfg *sn.Config) {
	t.Helper()
	if p.coins == nil {
		p.index = newPlanBase(t, cfg.ChainParams)
		p.coins = make(map[wire.OutPoint]node.ContractUTXO)
		p.owners = make(map[wire.OutPoint]string)
	}
	funds := func(a contract.ContractAddress) ([]node.ContractUTXO, error) {
		// Exercise the node index used by templateContractUTXOProvider.
		// Compare each row with custody outputs from accepted blocks.
		address := a.EncodeAddress()
		count := 0
		for _, owner := range p.owners {
			if owner == address {
				count++
			}
		}
		ids, err := p.index.GetUTXOs(address)
		if err != nil && count != 0 {
			return nil, err
		}
		if len(ids) != count {
			return nil, fmt.Errorf("indexed contract %s has %d outputs, expected %d", address, len(ids), count)
		}
		rows := make([]node.ContractUTXO, 0, len(ids))
		for uid := range ids {
			point, err := p.index.GetUtxoByID(uid)
			if err != nil {
				return nil, err
			}
			op, err := wire.NewOutPointFromString(point)
			if err != nil {
				return nil, err
			}
			info, err := p.index.GetUtxoInfo(point)
			if err != nil {
				return nil, err
			}
			height, _, _ := common.FromUtxoId(uid)
			u := node.ContractUTXO{OutPoint: *op, Value: info.Value, Assets: info.Assets.Clone(), Height: int64(height)}
			if p.owners[*op] != address || !reflect.DeepEqual(u, p.coins[*op]) {
				return nil, fmt.Errorf("unexpected contract custody row %s at %d", point, height)
			}
			rows = append(rows, u)
		}
		return rows, nil
	}
	resolve := func(script []byte) (string, bool, error) {
		a, err := fw.PreviousOutputAddress(script, cfg.ChainParams)
		return a, err == nil && a != "", err
	}
	pub, err := hex.DecodeString(common.GetBootstrapPubKeyForChain("regtest"))
	planOK(t, err)
	bootstrap, err := idx.PubKeyBytesToP2TRAddress(pub, cfg.ChainParams)
	planOK(t, err)
	services, err := node.NewServices(node.Config{DB: cfg.DB, ChainParams: cfg.ChainParams, GasConfig: node.DefaultGasConfig(), BootstrapAddress: bootstrap,
		TemplateContractUTXOs: funds, EVMContractUTXOs: funds, AgentContractUTXOs: funds,
		TemplateResolveRecipient: resolve, EVMResolveRecipient: resolve, AgentResolveRecipient: resolve,
		AssetPrecision: func(name string) (int, bool) {
			asset := wire.NewAssetNameFromString(name)
			if asset == nil {
				return 0, false
			}
			v := p.index.GetInternalTickerInfo(asset)
			if v == nil {
				return 0, false
			}
			return v.Divisibility, true
		}})
	planOK(t, err)
	cfg.ContractBlockValidator = services.BlockValidator
	cfg.ContractStateManager = services.ContractStateManager
	p.build = services.ResultBuilder
}
func (p *planMarketNode) commit(t *testing.T, n *planNativeHost, leaves []*btcutil.Tx, h int32) {
	t.Helper()
	r, err := p.build(mining.ContractBuildRequest{Height: h, PrevHash: n.tip().Hash, Txs: leaves[1:], CoinbaseTx: leaves[0], UtxoView: n.node.PlanTemplateView()})
	planOK(t, err)
	if len(r.ResultTxs) != 0 {
		t.Fatal("a contract result needs the normal template builder")
	}
	planOK(t, contract.UpsertCoinbaseStateRoot(leaves[0].MsgTx(), r.StateRoot))
	leaves[0].ClearHashCache()
}
