//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
	"strings"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func (x *ethSNStock) runETHBTCT(seed ethSNSeed, route assetRoute, independent *compactLive, reopen func()) map[string]any {
	c := x.owner
	c.t.Helper()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	coin := c.fundETHBTCTarget(seed.btc.Genesis, nativeTD3Sub)
	q := c.etQuery()
	view := etD3GasView(c, q, eth, seed.gas, c.network.Policy.Precision())
	sender := etD3Actor(c, 4)
	prev := route.finalETH.out
	if prev.owner != sender.addr || len(prev.basket) != 2 || prev.basket[0].Ticker != "gas" {
		c.t.Fatal("ETH direct departure requires the actually received asset and the actual owner's GAS")
	}
	ids := []envelope.OutPoint{prev.id}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, eth, view.Height, ids, etLocalTFeeInputs{
		prev.id: {Tier: txcore.TierTransparent, SpendChain: eth, Entries: 2},
	}, []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 2},
		{Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1},
	}, new(big.Int))
	compactOK(c.t, err)
	lock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(sender.addr))
	compactOK(c.t, err)
	basket := slices.Clone(prev.basket)
	change := txcore.TieredPublicAsset{Ticker: "gas", Precision: basket[0].Precision, Amount: c.etFixtureGas(100)}
	basket[0].Amount = new(big.Int).Sub(basket[0].Amount, new(big.Int).Add(change.Amount, fee))
	transfer := txcore.TieredTransfer{Context: view.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: prev.id, Sequence: ^uint32(0)}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: xwire.AppendOutPoint(nil, coin.id), PublicAssets: basket},
			{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{change}},
		}}
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{sender.addr.Hex(), "pending"}, false, &nonce)
	intent, err := xapsdk.BuildETHTransparent(transfer, sender.addr, big.NewInt(1337), xapsdk.EthereumFeeBudget{
		Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxFeePerGas: big.NewInt(20e9),
		MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, 4)
	compactOK(c.t, err)
	signed, err := wallet.SignEthereumIntent(c.ctx, intent, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	host := strings.TrimPrefix(signed.HostTxID(), "0x")
	e, err := envelope.Decode(intent.Data(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	_, p, err := txcore.ReconstructEthereumBTCTransparentBase(e, view.Context, host, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	note := envelope.OutPoint{Hash: p}
	c.etBroadcast(eth, signed.Bytes(), signed.HostTxID())
	ethBlock, _, _, _ := c.etLocalTNative(signed.HostTxID(), signed.Bytes())
	for _, side := range []*compactLive{c, x.coreIndex, independent} {
		side.waitHeads()
		checkETHBTCOrigin(side, p, host, ethBlock)
		side.etLocalTSpent(side.etQuery(), ids, []bool{true})
	}
	reg, err := signed.BitcoinRegistration(view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if !sncommon.IsDevETHBTCCombinedMetadata(reg) || len(reg.TxOut) != 1 || len(reg.TxOut[0].Assets) != 0 || reg.TxOut[0].SAssets != nil {
		c.t.Fatal("the combined registration created an intermediate SatoshiNet asset output")
	}
	var raw bytes.Buffer
	compactOK(c.t, reg.Serialize(&raw))
	height, tip := x.tip()
	registered := x.member(height+1, tip, reg.TxHash(), raw.Bytes())
	child := x.plain(int(registered.height)+1, registered.hash)
	depth, err := asset.MintDepth(eth)
	compactOK(c.t, err)
	c.advanceWithdrawETH(sender.addr, ethBlock.Height+depth)
	for _, side := range []*compactLive{c, x.coreIndex, independent} {
		side.waitHeads()
		checkETHBTCOrigin(side, envelope.TxID(registered.txid), registered.txid.String(), indexapi.TransactionBlock{Height: registered.height, Hash: registered.hash.String()})
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: side.etQuery(), Chain: eth, From: ethBlock.Height, To: ethBlock.Height})
		compactOK(side.t, err)
		if fees.Mature != fee.String() || fees.Immature != "0" {
			side.t.Fatalf("source fee did not settle once at its original ETH height: %+v", fees)
		}
	}
	btcDepth, err := asset.MintDepth(btc)
	compactOK(c.t, err)
	c.reorgEmptyBTC(uint64(coin.birth.Height) + btcDepth)
	c.waitHeads()
	c.requireStable(sn, registered.height)
	reopen()
	c.waitHeads()
	checkETHBTCOrigin(c, envelope.TxID(registered.txid), registered.txid.String(), indexapi.TransactionBlock{Height: registered.height, Hash: registered.hash.String()})
	projection, err := txcore.ParseEthereumTransparentTransfer(e, view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	common, err := projection.ReconstructTransaction(nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	paid := c.routeBTCSpend(seed, route.deploy, coin, common.TxOut[0])
	if paid.in != coin.id || paid.in.Index != 2 || paid.in == note || paid.basket[1].Amount.Cmp(prev.basket[1].Amount) != 0 {
		c.t.Fatal("actual Bitcoin successor changed its receiving outpoint or business asset")
	}
	for _, side := range []*compactLive{c, x.coreIndex, independent} {
		side.waitHeads()
		if !paid.check(side, side.etQuery()) {
			side.t.Fatal("independent Indexer did not verify the Bitcoin recipient spend")
		}
	}
	var untouched any
	regtestRPC(c.t, c.btc, "gettxout", []any{coin.id.Hash.String(), 0, false}, false, &untouched)
	if untouched == nil {
		c.t.Fatal("the plain BTC vout 0 was consumed in place of vout 2")
	}
	original := paid.block
	oldSpend := paid.report()
	if etD3Head(c, 0).Hash != original.Hash {
		c.t.Fatal("Bitcoin spend reorg requires the actual spend at the active tip")
	}
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{original.Hash}, false, &ignored)
	c.reorgEmptyBTC(original.Height + 1)
	for _, side := range []*compactLive{c, x.coreIndex, independent} {
		side.waitHeads()
		q := side.etQuery()
		_, err := side.client.ActionOrigin(side.ctx, indexapi.ActionOriginRequest{Query: q, TxID: paid.p.String()})
		if !errors.Is(err, indexapi.ErrNotFound) || !nativeTD3InputOnChain(side, q, btc, []string{coin.id.String()}, []bool{false}) {
			side.t.Fatalf("Bitcoin reorg retained the orphaned action or spent target: %v", err)
		}
	}
	raw.Reset()
	compactOK(c.t, paid.tx.Serialize(&raw))
	paid.block = c.remineBTCSource(seed.btc.Genesis, paid.tx.TxHash().String(), paid.tx.WitnessHash().String(), raw.Bytes(), etD3Head(c, 0))
	paid.slot = 1
	for _, side := range []*compactLive{c, x.coreIndex, independent} {
		side.waitHeads()
		if !paid.check(side, side.etQuery()) {
			side.t.Fatal("independent Indexer did not replay the real Bitcoin spend after reorg")
		}
	}
	return map[string]any{"ethereum_host": host, "ethereum_output": note.String(), "ethereum_block": ethBlock,
		"ethereum_fee": fee.String(), "satoshinet_registration": registered.txid.String(), "satoshinet_child": child.hash.String(),
		"bitcoin_target": coin.id.String(), "bitcoin_local": oldSpend, "bitcoin_replacement": paid.report()}
}
