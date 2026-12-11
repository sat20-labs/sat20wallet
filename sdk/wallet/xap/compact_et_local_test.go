package xap_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"testing"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const etLocalTEnv = "XAP_SDK_ET_LOCAL_T"
const etLocalTMaxFee = int64(5_000_000_000_000_000)

func checkETLocalTMode(t *testing.T) bool {
	t.Helper()
	v, set := os.LookupEnv(etLocalTEnv)
	if !set || v == "0" {
		return false
	}
	if v != "1" || !compactETMode() || os.Getenv("XAP_SDK_COMPACT") != "1" || os.Getenv("XAP_SDK_ET_TOPOLOGY") != "1" ||
		os.Getenv(compactNativeMMode) == "1" || compactM2Enabled() || os.Getenv(compactNativeFMode) == "1" ||
		os.Getenv(compactNativeTMode) == "1" || os.Getenv("XAP_DEPLOYMENT") == "1" || os.Getenv("XAP_GAS_MULTIBATCH") == "1" || os.Getenv("XAP_PSXT") == "1" {
		t.Fatal("local ETH T requires XAP_SDK_ET_LOCAL_T=1 in the existing isolated E-T fixture")
	}
	return true
}

type etLocalTActor struct {
	wallet walletcommon.EthereumWallet
	addr   ethcommon.Address
}

type etLocalTNote struct {
	id     envelope.OutPoint
	owner  ethcommon.Address
	basket []txcore.TieredPublicAsset
}

type etLocalTAction struct {
	label, host, parent string // native host hash is 0x-prefixed, as required by Geth
	block               indexapi.TransactionBlock
	slot                uint32
	p                   envelope.TxID
	inputs              []envelope.OutPoint
	out                 etLocalTNote
	from                ethcommon.Address
	raw, data, base     []byte
	fee, nativeFee      *big.Int
}

type etLocalTFeeInputs map[envelope.OutPoint]txcore.TieredFeeRecord

func (f etLocalTFeeInputs) ResolveTieredFeeInput(id envelope.OutPoint) (txcore.TieredFeeRecord, error) {
	r, ok := f[id]
	if !ok {
		return r, indexapi.ErrRequest
	}
	return r, nil
}

func etLocalTIDs(ids []envelope.OutPoint) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

func (c *compactLive) etLocalTSpent(q indexapi.Query, ids []envelope.OutPoint, want []bool) {
	c.t.Helper()
	if !c.etLocalTSpentAt(q, ids, want) {
		c.t.Fatal("the held ETH debit view changed")
	}
}

func (c *compactLive) etLocalTSpentAt(q indexapi.Query, ids []envelope.OutPoint, want []bool) bool {
	c.t.Helper()
	err := c.checkETLocalTSpent(q, ids, want)
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	if err != nil {
		c.t.Fatalf("local ETH T Spent: %v", err)
	}
	return true
}

func (c *compactLive) checkETLocalTSpent(q indexapi.Query, ids []envelope.OutPoint, want []bool) error {
	c.t.Helper()
	if q.ExpectedView == nil || len(ids) != len(want) {
		c.t.Fatal("local ETH T Spent requires exact IDs and one pinned view")
	}
	texts := etLocalTIDs(ids)
	r, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(2), IDs: texts})
	if err != nil {
		return err
	}
	if len(r.Items) != len(want) || !r.View.Equal(*q.ExpectedView) {
		c.t.Fatal("local ETH T Spent returned a different view or item count")
	}
	for i, item := range r.Items {
		if item.ID != texts[i] || item.Spent != want[i] || !want[i] && item.StableSpent {
			c.t.Fatal("local ETH T Spent returned a wrong predecessor or terminal-output debit", texts[i], item.Spent, want[i])
		}
	}
	return nil
}

// The paid-MINT change is XAP Gas, not native ETH. Use the actual owned
// development faucet after its one-wei mint prestate check has completed.
func (c *compactLive) fundETLocalT(to ethcommon.Address) {
	c.t.Helper()
	c.fundETLocalNative(to)
	c.waitHeads()
}

func (c *compactLive) fundETLocalNative(to ethcommon.Address) {
	c.t.Helper()
	const value = uint64(10_000_000_000_000_000)
	var accounts []string
	regtestRPC(c.t, c.eth, "eth_accounts", []any{}, false, &accounts)
	if len(accounts) != 1 || !ethcommon.IsHexAddress(accounts[0]) || ethcommon.HexToAddress(accounts[0]) == to {
		c.t.Fatal("local ETH T requires the one independent owned dev faucet")
	}
	var h string
	regtestRPC(c.t, c.eth, "eth_sendTransaction", []any{map[string]any{"from": accounts[0], "to": to.Hex(), "value": fmt.Sprintf("0x%x", value), "gas": "0x5208"}}, false, &h)
	r := c.ethReceipt(h)
	var tx struct{ Hash, BlockHash, From, To, Value, Input string }
	regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{h}, false, &tx)
	var balance, code string
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{to.Hex(), r.BlockNumber}, false, &balance)
	regtestRPC(c.t, c.eth, "eth_getCode", []any{to.Hex(), r.BlockNumber}, false, &code)
	if tx.Hash != h || r.TransactionHash != h || tx.BlockHash != r.BlockHash || ethcommon.HexToAddress(tx.From) != ethcommon.HexToAddress(accounts[0]) ||
		ethcommon.HexToAddress(tx.To) != to || tx.Input != "0x" || ethQuantity(c.t, tx.Value) != value ||
		ethQuantity(c.t, balance) <= uint64(etLocalTMaxFee) || code != "0x" {
		c.t.Fatal("fixture account lacks the actual confirmed ordinary ETH fee funding")
	}
}

// The native type-2 self-send carries the signed local body in calldata.
// No Compact proof wrapper, contract call, personal-note seed, or native
// transfer to the XAP recipient is used.
func (c *compactLive) postETLocalT(label string, who etLocalTActor, to ethcommon.Address,
	inputs []etLocalTNote, ref asset.Ref, expectedFee int64) etLocalTAction {
	c.t.Helper()
	q := c.etQuery()
	ctx := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: c.chain(2)}
	feeView, sums := make(etLocalTFeeInputs, len(inputs)), make(map[string]*big.Int)
	precisions := make(map[string]uint8)
	refs, ids := make([]envelope.TxIn, len(inputs)), make([]envelope.OutPoint, len(inputs))
	addr, err := who.wallet.GetEthereumAddress()
	compactOK(c.t, err)
	if !ethcommon.IsHexAddress(addr) || ethcommon.HexToAddress(addr) != who.addr || who.addr == (ethcommon.Address{}) || to == (ethcommon.Address{}) {
		c.t.Fatal("local ETH T wallet identity drifted")
	}
	for i, n := range inputs {
		if n.owner != who.addr || len(n.basket) == 0 || feeView[n.id].Entries != 0 {
			c.t.Fatal("one actual Ethereum From must own every distinct input")
		}
		p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: n.id.String()})
		compactOK(c.t, err)
		if !p.Current || p.System || p.TxID != n.id.Hash.String() || p.Output != n.id.Index ||
			(p.Chain != ctx.Chain && p.Chain != c.chain(0)) {
			c.t.Fatal("unexpected transparent predecessor birth or output index")
		}
		carrier, err := envelope.Decode(p.Envelope, c.network.Budget.Bytes)
		compactOK(c.t, err)
		if txcore.EthereumLocalFullFrame(carrier, c.network.Budget.Bytes) {
			m, err := txcore.ParseEthereumLocalFull(carrier, ctx, c.network.Budget.Bytes)
			compactOK(c.t, err)
			id, outputs, err := m.CanonicalIDs(p.HostTxID, p.Base, c.network.Slots,
				map[string]uint8{"gas": c.network.Policy.Precision()}, c.network.Budget.Bytes)
			compactOK(c.t, err)
			if m.Kind() != txcore.EthereumLocalFullMint || id != n.id.Hash || int(p.Output) >= len(outputs) ||
				outputs[p.Output] != n.id || len(n.basket) != 1 || n.basket[0].Ticker != "gas" {
				c.t.Fatal("not a canonical F MINT GAS change")
			}
		}
		previousBase, err := xwire.ParseBase(p.Base, c.network.Budget.Bytes, false)
		compactOK(c.t, err)
		if int(p.Output) >= len(previousBase.TxOut) {
			c.t.Fatal("missing canonical predecessor output")
		}
		prev := txcore.TransparentOutputDescriptor(previousBase, int(p.Output))
		if p.Chain == c.chain(0) {
			certified, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q,
				SUTXOID: n.id.String(), RequireBTCImport: true})
			compactOK(c.t, err)
			if certified.Registration == nil || certified.HostTxID != p.HostTxID ||
				certified.Block != p.Block || !bytes.Equal(certified.Base, p.Base) {
				c.t.Fatal("BTC import must identify its original BTC block, Base and mature registration")
			}
			mixed, err := txcore.ParseBTCMixedTransfer(carrier, c.network.Budget.Bytes)
			compactOK(c.t, err)
			host, err := indexapi.ParseTxID(p.HostTxID)
			compactOK(c.t, err)
			id, outs, err := mixed.CheckTransparentBase(c.network.Policy.Instance(), host, p.Base, c.network.Budget.Bytes)
			compactOK(c.t, err)
			if id != n.id.Hash || int(n.id.Index) >= len(outs) || outs[n.id.Index].Physical || outs[n.id.Index].ID != n.id {
				c.t.Fatal("BTC import must use the registered virtual output")
			}
			prev = mixed.Body.Outputs[n.id.Index]
		}
		if owner, err := txcore.DecodeEthereumEOACondition(ctx.Chain, prev); err != nil || ethcommon.Address(owner) != n.owner || len(prev.PublicAssets) != len(n.basket) {
			c.t.Fatal("canonical predecessor does not match actual input")
		}
		for j, a := range previousBase.TxOut[p.Output].Assets {
			p := uint8(a.Amount.Precision)
			if a.Amount.Precision < 0 || a.Amount.Precision > 38 ||
				a.Name.Ticker != n.basket[j].Ticker || a.Amount.Value.Cmp(n.basket[j].Amount) != 0 ||
				a.Name.Ticker == "gas" && p != c.network.Policy.Precision() {
				c.t.Fatal("canonical predecessor amount or precision differs from input")
			}
			if old, found := precisions[a.Name.Ticker]; found && old != p {
				c.t.Fatal("conflicting authenticated predecessor precision")
			}
			precisions[a.Name.Ticker] = p
		}
		feeView[n.id] = txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: ctx.Chain, Entries: len(n.basket)}
		ids[i], refs[i] = n.id, envelope.TxIn{PreviousOutPoint: n.id, Sequence: ^uint32(0)}
		for _, a := range n.basket {
			if a.Amount == nil || a.Amount.Sign() <= 0 {
				c.t.Fatal("invalid verified public basket")
			}
			if sums[a.Ticker] == nil {
				sums[a.Ticker] = new(big.Int)
			}
			sums[a.Ticker].Add(sums[a.Ticker], a.Amount)
		}
	}
	c.etLocalTSpent(q, ids, make([]bool, len(ids)))
	fee, err := c.network.Policy.Fees(ref).QuoteTiered(envelope.Transfer, ctx.Chain, c.feeHeightIn(*q.ExpectedView, ctx.Chain), ids, feeView,
		[]txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: ctx.Chain, Entries: len(sums)}}, new(big.Int))
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(expectedFee)) != 0 || sums["gas"] == nil || sums["gas"].Cmp(fee) <= 0 {
		c.t.Fatal("local ETH T quote changed or the actual Gas basket cannot cover it", label, fee)
	}
	sums["gas"].Sub(sums["gas"], fee)
	basket := make([]txcore.TieredPublicAsset, 0, len(sums))
	for ticker, amount := range sums {
		basket = append(basket, txcore.TieredPublicAsset{Ticker: ticker, Amount: amount, Precision: precisions[ticker]})
	}
	slices.SortFunc(basket, func(a, b txcore.TieredPublicAsset) int { return strings.Compare(a.Ticker, b.Ticker) })
	lock, err := txcore.EncodeEthereumEOACondition(ctx.Chain, [20]byte(to))
	compactOK(c.t, err)
	budget := c.network.Budget.Bytes
	body, err := txcore.EncodeTieredTransfer(txcore.TieredTransfer{Context: ctx, Inputs: refs, Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: ctx.Chain, PublicCondition: lock, PublicAssets: basket}}}, budget)
	compactOK(c.t, err)
	frame := envelope.Envelope{Operation: envelope.Transfer, Data: body}
	data, err := envelope.Encode(frame, budget)
	compactOK(c.t, err)
	parsed, err := txcore.ParseEthereumTransparentTransfer(frame, ctx, budget)
	compactOK(c.t, err)
	decoded := parsed.Body()
	if !slices.Equal(parsed.Inputs(), ids) || len(decoded.Outputs) != 1 || decoded.Fee.Cmp(fee) != 0 || decoded.ExtraFee.Sign() != 0 ||
		!bytes.Equal(decoded.Outputs[0].PublicCondition, lock) || len(decoded.Outputs[0].PublicAssets) != len(basket) {
		c.t.Fatal("local ETH T body did not preserve ordered input/output intent")
	}
	for i, asset := range decoded.Outputs[0].PublicAssets {
		if asset.Ticker != basket[i].Ticker || asset.Amount.Cmp(basket[i].Amount) != 0 {
			c.t.Fatal("local ETH T encoding changed the actual asset amount")
		}
	}
	var nonce, balance, code string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{who.addr.Hex(), "pending"}, false, &nonce)
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{who.addr.Hex(), "pending"}, false, &balance)
	regtestRPC(c.t, c.eth, "eth_getCode", []any{who.addr.Hex(), "latest"}, false, &code)
	if code != "0x" || ethQuantity(c.t, balance) <= uint64(etLocalTMaxFee) {
		c.t.Fatal("local ETH T signer lacks ordinary native fee funds")
	}
	chainID := big.NewInt(1337)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: chainID, Nonce: ethQuantity(c.t, nonce), Gas: 250000,
		GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &who.addr, Value: new(big.Int), Data: data})
	raw := c.signETIntent(who.wallet, who.addr, unsigned, big.NewInt(etLocalTMaxFee))
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	signer := ethtypes.NewLondonSigner(chainID)
	from, err := ethtypes.Sender(signer, &signed)
	compactOK(c.t, err)
	canonical, err := signed.MarshalBinary()
	compactOK(c.t, err)
	if from != who.addr || signed.To() == nil || *signed.To() != who.addr || signed.Type() != ethtypes.DynamicFeeTxType ||
		signed.Value().Sign() != 0 || signer.Hash(&signed) != signer.Hash(unsigned) || signed.ChainId().Cmp(chainID) != 0 ||
		!bytes.Equal(raw, canonical) || !bytes.Equal(signed.Data(), data) || !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("local ETH T wallet or held view changed the exact signed self-send")
	}
	host := signed.Hash().Hex()
	c.etBroadcast(ctx.Chain, raw, host)
	baseTx, err := parsed.ReconstructTransaction(precisions, budget)
	compactOK(c.t, err)
	baseFrame, err := baseTx.BuildFrame(nil, budget, false)
	compactOK(c.t, err)
	base := baseFrame.BaseBytes()
	p, outs, err := parsed.CanonicalIDs(strings.TrimPrefix(host, "0x"), base, budget)
	compactOK(c.t, err)
	if len(outs) != 1 {
		c.t.Fatal("expected one dense original local ETH output")
	}
	point, parent, slot, nativeFee := c.etLocalTNative(host, raw)
	previous, ok := q.ExpectedView.Tip(ctx.Chain)
	if !ok || previous.Height < 0 || point.Height <= uint64(previous.Height) {
		c.t.Fatal("local ETH T was not included in a new actual Ethereum block")
	}
	c.waitHeads()
	return etLocalTAction{label: label, host: host, parent: parent, block: point, slot: slot, p: p, inputs: ids,
		out: etLocalTNote{id: outs[0], owner: to, basket: basket}, from: from, raw: raw, data: data, base: base, fee: fee, nativeFee: nativeFee}
}

// Match the successful receipt to the absolute native block slot and exact
// signed bytes. Use canonical block-by-number evidence, not a tx hint alone.
func (c *compactLive) etLocalTNative(host string, want []byte) (indexapi.TransactionBlock, string, uint32, *big.Int) {
	c.t.Helper()
	r := c.ethReceipt(host)
	var block struct {
		Hash, ParentHash, Number string
		Transactions             []json.RawMessage
	}
	regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{r.BlockNumber, true}, false, &block)
	i, height := ethQuantity(c.t, r.TransactionIndex), ethQuantity(c.t, r.BlockNumber)
	hash, parent := strings.TrimPrefix(block.Hash, "0x"), strings.TrimPrefix(block.ParentHash, "0x")
	if r.TransactionHash != host || block.Hash != r.BlockHash || block.Number != r.BlockNumber ||
		!chainindex.ValidHash(hash) || !chainindex.ValidHash(parent) || hash == parent || i >= uint64(len(block.Transactions)) || i >= chainindex.MaxTxIndex {
		c.t.Fatal("local ETH T receipt lacks its exact canonical host slot")
	}
	var tx ethtypes.Transaction
	compactOK(c.t, tx.UnmarshalJSON(block.Transactions[i]))
	actual, err := tx.MarshalBinary()
	compactOK(c.t, err)
	used, price := ethQuantity(c.t, r.GasUsed), ethQuantity(c.t, r.EffectiveGasPrice)
	paid := new(big.Int).Mul(new(big.Int).SetUint64(used), new(big.Int).SetUint64(price))
	if tx.Hash().Hex() != host || !bytes.Equal(actual, want) || used == 0 || price == 0 || paid.Cmp(big.NewInt(etLocalTMaxFee)) > 0 {
		c.t.Fatal("local ETH T did not have the exact signed host and approved native ETH fee")
	}
	return indexapi.TransactionBlock{Height: height, Hash: hash}, parent, uint32(i), paid
}

func (c *compactLive) readETLocalT(a etLocalTAction, _ asset.Ref) indexapi.Query {
	c.t.Helper()
	return c.readETLocalTWith(a, nil)
}

func (c *compactLive) readETLocalTWith(a etLocalTAction, check func(indexapi.Query) error) indexapi.Query {
	c.t.Helper()
	eth := c.chain(2)
	host := strings.TrimPrefix(a.host, "0x")
	ids, outputs := etLocalTIDs(a.inputs), []string{a.out.id.String()}
	pos, err := sutxo.BirthPosition(a.block.Height, uint64(a.slot))
	if err != nil {
		c.t.Fatalf("local ETH T BirthPosition H=%s (%s): %v", host, a.label, err)
	}
	position := fmt.Sprint(pos)
	var q indexapi.Query
	var last error
	defer func() {
		if last != nil {
			c.t.Logf("local ETH T H=%s (%s), last read: %v", host, a.label, last)
		}
	}()
	readOK := func(call string, err error) bool {
		c.t.Helper()
		last = nil
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			last = fmt.Errorf("%s: %w", call, err)
			return false
		}
		if err != nil {
			c.t.Fatalf("local ETH T %s H=%s (%s): %v", call, host, a.label, err)
		}
		return true
	}
	c.boundaryWait(func() bool {
		r, err := c.client.TransactionStatus(c.ctx, eth, a.host)
		if !readOK("TransactionStatus", err) {
			return false
		}
		switch r.XAPState {
		case "accepted":
		case "unobserved", "awaiting_index", "pending":
			last = fmt.Errorf("TransactionStatus: host=%s state=%s", r.HostState, r.XAPState)
			return false
		default:
			reason := ""
			if len(r.Actions) == 1 {
				reason = r.Actions[0].Reason
			}
			c.t.Fatalf("local ETH T TransactionStatus H=%s (%s): host=%s state=%s reason=%q",
				host, a.label, r.HostState, r.XAPState, reason)
		}
		if r.HostState != "mined" || r.Block == nil || *r.Block != a.block || r.View == nil || len(r.Actions) != 1 ||
			r.Actions[0].Index != 0 || r.Actions[0].State != "accepted" || r.Actions[0].TxID != a.p.String() ||
			!bytes.Equal(r.Actions[0].Envelope, a.data) || !bytes.Equal(r.Actions[0].Base, a.base) ||
			!slices.Equal(r.Actions[0].Inputs, ids) || !slices.Equal(r.Actions[0].SUTXOIDs, outputs) {
			c.t.Fatalf("local ETH T TransactionStatus H=%s (%s): wrong host block, original, ordered inputs or P:0", host, a.label)
		}
		held := indexapi.Query{Scope: indexapi.Live, ExpectedView: r.View}
		origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: held, TxID: a.p.String()})
		if !readOK("ActionOrigin", err) {
			return false
		}
		if origin.System || origin.Chain != eth || origin.Block != a.block || origin.HostTxID != host {
			c.t.Fatalf("local ETH T ActionOrigin H=%s (%s): wrong chain or original block locator", host, a.label)
		}
		p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: held, SUTXOID: a.out.id.String()})
		if !readOK("NotePublication", err) {
			return false
		}
		if !p.Current || p.System || p.Chain != eth || p.HostTxID != host || p.Block != a.block || p.TxID != a.p.String() ||
			p.Position != position || p.Output != 0 || !slices.Equal(p.Inputs, ids) || !slices.Equal(p.SUTXOIDs, outputs) ||
			!bytes.Equal(p.Envelope, a.data) || !bytes.Equal(p.Base, a.base) {
			c.t.Fatalf("local ETH T NotePublication H=%s (%s): wrong current publication or carrier locator", host, a.label)
		}
		// CompactBlock uses the same block scan as ScanActions and checks the fee projection.
		page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: held, Chain: eth, Height: a.block.Height, BlockHash: a.block.Hash, Limit: indexapi.MaxItems})
		if !readOK("CompactBlock", err) {
			return false
		}
		if !page.Done || len(page.Actions) != 1 || page.Actions[0].TxID != a.p.String() || page.Actions[0].Position != position ||
			!bytes.Equal(page.Actions[0].Envelope, a.data) || !bytes.Equal(page.Actions[0].Base, a.base) || page.Fee != nil || page.TotalFee != a.fee.String() {
			c.t.Fatalf("local ETH T CompactBlock H=%s (%s): wrong action or original block fee %s (want %s)", host, a.label, page.TotalFee, a.fee)
		}
		pool, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{Query: held, IDs: []string{a.block.Hash + ":0"}})
		if !readOK("SUTXOs", err) {
			return false
		}
		if len(pool.Items) != 1 || pool.Items[0].SUTXO != nil || pool.Items[0].Error == nil || pool.Items[0].Error.Code != indexapi.ErrNotFound.Code {
			c.t.Fatalf("local ETH T SUTXOs H=%s (%s): unexpected synthetic block fee output", host, a.label)
		}
		if check != nil && !readOK("return preparation", check(held)) {
			return false
		}
		q = held
		return true
	})
	return q
}

func (c *compactLive) runETLocalT(mint indexapi.TransactionResponse, terms asset.PublicDeployTerms,
	deployment string, ref asset.Ref) []etLocalTAction {
	c.t.Helper()
	if !checkETLocalTMode(c.t) || c.ethID.ChainID != "0x539" || c.chain(2) != 514 || mint.Block == nil || mint.View == nil ||
		mint.Chain != c.chain(2) || mint.XAPState != "accepted" || len(mint.Actions) != 1 || len(mint.Actions[0].SUTXOIDs) != 2 ||
		c.ethWallet == nil || !ethcommon.IsHexAddress(c.ethAddress) {
		c.t.Fatal("local ETH T requires the actual accepted E-T paid MINT and its two ETH-born outputs")
	}
	a3 := etLocalTActor{wallet: c.ethWallet, addr: ethcommon.HexToAddress(c.ethAddress)}
	w4 := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if w4 == nil {
		c.t.Fatal("missing distinct owned E-T subaccount 4")
	}
	w4.SetSubAccount(4)
	addr4, err := w4.GetEthereumAddress()
	compactOK(c.t, err)
	a4 := etLocalTActor{wallet: w4, addr: ethcommon.HexToAddress(addr4)}
	if !ethcommon.IsHexAddress(addr4) || a4.addr == a3.addr || a4.addr == (ethcommon.Address{}) || a3.addr == (ethcommon.Address{}) {
		c.t.Fatal("E-T subaccounts need distinct actual Ethereum addresses")
	}
	var nativeMint struct{ Hash, BlockHash, From, To, Input string }
	regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{"0x" + mint.HostTxID}, false, &nativeMint)
	a := mint.Actions[0]
	if nativeMint.Hash != "0x"+mint.HostTxID || nativeMint.BlockHash != "0x"+mint.Block.Hash ||
		ethcommon.HexToAddress(nativeMint.From) != a3.addr || ethcommon.HexToAddress(nativeMint.To) != a4.addr ||
		nativeMint.Input != "0x"+hex.EncodeToString(a.Envelope) {
		c.t.Fatal("actual paid MINT does not bind business to 4 and Gas change to 3")
	}
	m, err := txcore.ParseEthereumPaidMint(a.Envelope, c.chain(2), c.network.Budget.Bytes)
	compactOK(c.t, err)
	p, err := m.CanonicalID(envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: c.chain(2)}, mint.HostTxID, a.Base, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if p.String() != a.TxID || m.Ticker != terms.Ticker || m.Change == nil || len(m.Change.PublicAssets) != 1 || m.Change.PublicAssets[0].Ticker != "gas" {
		c.t.Fatal("the actual paid MINT has no exact business and Gas change vector")
	}
	changeOwner, err := txcore.DecodeEthereumEOACondition(c.chain(2), *m.Change)
	compactOK(c.t, err)
	if ethcommon.Address(changeOwner) != a3.addr {
		c.t.Fatal("minted Gas change does not belong to the real payer")
	}
	registered := c.etAccepted(c.chain(0), deployment)
	d, err := indexapi.ParseTxID(registered.Actions[0].TxID)
	compactOK(c.t, err)
	source, err := c.client.ReadBTCPublicDeployment(c.ctx, c.etQuery(), d, c.network)
	compactOK(c.t, err)
	if source.Origin.HostTxID != deployment || source.Origin.Block != *registered.Block || source.Terms.Ticker != m.Ticker ||
		source.Terms.SelfMint || source.Terms.MintChain != c.chain(2) || source.Terms.MintAmount.Cmp(terms.MintAmount) != 0 {
		c.t.Fatal("actual matured BTC public deployment does not authorize the ETH business batch")
	}
	baseTx, err := m.ReconstructTransaction(envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: c.chain(2)}, [20]byte(a4.addr), c.network.Budget.Bytes)
	compactOK(c.t, err)
	frame, err := baseTx.BuildFrame(nil, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	if !bytes.Equal(frame.BaseBytes(), a.Base) || m.MintAmount.Value.Cmp(source.Terms.MintAmount) != 0 ||
		m.MintAmount.Precision != int(source.Terms.Precision) || m.ChangePrecision != c.network.Policy.Precision() {
		c.t.Fatal("paid MINT Base or output terms do not match actual transaction and deployment")
	}
	business := etLocalTNote{id: envelope.OutPoint{Hash: p, Index: 0}, owner: a4.addr,
		basket: []txcore.TieredPublicAsset{{Ticker: m.Ticker, Amount: new(big.Int).Set(source.Terms.MintAmount), Precision: source.Terms.Precision}}}
	gas := etLocalTNote{id: envelope.OutPoint{Hash: p, Index: 1}, owner: a3.addr, basket: m.Change.PublicAssets}
	if !slices.Equal(a.SUTXOIDs, []string{business.id.String(), gas.id.String()}) || gas.basket[0].Amount.Cmp(c.etFixtureGas(880)) != 0 {
		c.t.Fatal("paid MINT did not produce the exact accepted ETH P:0 and P:1")
	}
	c.fundETLocalT(a4.addr)
	a1 := c.postETLocalT("gas_to_sub4", a3, a4.addr, []etLocalTNote{gas}, ref, 15)
	c.etLocalTSpent(c.readETLocalT(a1, ref), []envelope.OutPoint{gas.id, business.id, a1.out.id}, []bool{true, false, false})
	a2 := c.postETLocalT("basket_to_sub3", a4, a3.addr, []etLocalTNote{business, a1.out}, ref, 25)
	c.etLocalTSpent(c.readETLocalT(a2, ref), []envelope.OutPoint{business.id, a1.out.id, a2.out.id}, []bool{true, true, false})
	a3Spend := c.postETLocalT("basket_forward", a3, a4.addr, []etLocalTNote{a2.out}, ref, 15)
	c.etLocalTSpent(c.readETLocalT(a3Spend, ref), []envelope.OutPoint{a2.out.id, a3Spend.out.id}, []bool{true, false})
	b := a3Spend.out.basket
	if len(b) != 2 || b[0].Ticker != "gas" || b[0].Amount.Cmp(c.etFixtureGas(825)) != 0 ||
		b[1].Ticker != m.Ticker || b[1].Amount.Cmp(source.Terms.MintAmount) != 0 {
		c.t.Fatal("the actually spent and re-published basket did not conserve business and debit all three exact fees")
	}
	return []etLocalTAction{a1, a2, a3Spend}
}

// This re-reads unchanged real history with the new independently started
// fresh sidecar. It does not replay a command, reopen a store, or cause a reorg.
func (c *compactLive) proveETLocalTReplay(actions []etLocalTAction, ref asset.Ref, want int) {
	c.t.Helper()
	if len(actions) != want {
		c.t.Fatal("incomplete independent E-T local history")
	}
	var all []envelope.OutPoint
	var q indexapi.Query
	for _, a := range actions {
		block, parent, slot, fee := c.etLocalTNative(a.host, a.raw)
		if block != a.block || parent != a.parent || slot != a.slot || fee.Cmp(a.nativeFee) != 0 {
			c.t.Fatal("independent E-T replay no longer sees the exact canonical signed history", a.label)
		}
		q = c.readETLocalT(a, ref)
		all = append(all, a.inputs...)
	}
	spent := make([]bool, len(all)+1)
	for i := range all {
		spent[i] = true
	}
	c.etLocalTSpent(q, append(all, actions[len(actions)-1].out.id), spent)
}

func etLocalTReport(actions []etLocalTAction) map[string]any {
	var rows []map[string]any
	for _, a := range actions {
		rows = append(rows, map[string]any{"step": a.label, "ethereum_host": a.host, "block": a.block.Hash,
			"height": a.block.Height, "tx_index": a.slot, "xap_action": a.p.String(),
			"inputs": etLocalTIDs(a.inputs), "output": a.out.id.String(), "from": a.from.Hex(), "recipient": a.out.owner.Hex(),
			"xap_fee": a.fee.String(), "native_eth_fee_wei": a.nativeFee.String()})
	}
	terminal := make(map[string]string)
	for _, asset := range actions[len(actions)-1].out.basket {
		terminal[asset.Ticker] = asset.Amount.String()
	}
	return map[string]any{"replay": "independent fresh sidecar on the same canonical history", "actions": rows, "terminal_basket": terminal}
}

// Use the SDK's pinned host signer for each T/M/F fixture. Proof and source
// view checks remain in the individual scenario; the host signer only signs
// the exact reviewed native intent.
func (c *compactLive) signETIntent(wallet walletcommon.EthereumWallet, payer ethcommon.Address, unsigned *ethtypes.Transaction, maxFee *big.Int) []byte {
	c.t.Helper()
	backend, ok := wallet.(walletcommon.Wallet)
	if !ok {
		c.t.Fatal("missing SAT20 wallet for the Ethereum host signer")
	}
	w, err := xapsdk.NewHostWallet(backend, backend.GetSubAccount())
	compactOK(c.t, err)
	addr, err := w.EthereumAddress()
	compactOK(c.t, err)
	if ethcommon.HexToAddress(addr) != payer {
		c.t.Fatal("pinned Ethereum signer differs from the fixture payer")
	}
	signed, err := w.SignEthereumIntent(c.ctx, unsigned, maxFee)
	compactOK(c.t, err)
	if signed.TxID() != (envelope.TxID{}) {
		c.t.Fatal("host signing must not invent a virtual XAP identity")
	}
	return signed.Bytes()
}

// Both private issuance fixtures use the same SDK prepare/sign/identity path
// as T. The posting helpers independently reconstruct the native intent and
// hosted Base before accepting the returned signed bytes.
type etSignedMint struct {
	carrier *xapsdk.SignedEthereumCarrier
	base    []byte
}

func (c *compactLive) signETPublicMint(q indexapi.Query, v txcore.View, who etLocalTActor,
	deployment txcore.EthereumPublicMintDeployment, previous []txcore.FullNativePublicInput,
	recipient txcore.Recipient, seed, sender [32]byte,
	semi xapsdk.EthereumSemiMintProver, full *txcore.EthereumFullNativeMintProof) (txcore.PrivateMintBody, []byte, *etSignedMint) {
	c.t.Helper()
	backend, ok := who.wallet.(walletcommon.Wallet)
	if !ok {
		c.t.Fatal("missing SAT20 Ethereum signer")
	}
	w, err := xapsdk.NewHostWallet(backend, backend.GetSubAccount())
	compactOK(c.t, err)
	addr, err := w.EthereumAddress()
	compactOK(c.t, err)
	if ethcommon.HexToAddress(addr) != who.addr {
		c.t.Fatal("mint payer changed")
	}
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{who.addr.Hex(), "pending"}, false, &nonce)
	plan, signed, base, err := c.client.SignEthereumPublicMint(c.ctx, q, c.network, w,
		xapsdk.EthereumNetwork{ChainID: big.NewInt(1337), Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")},
		xapsdk.EthereumFeeBudget{Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)},
		v, deployment, previous, [20]byte(who.addr), recipient, seed, sender, true, new(big.Int), semi, full)
	compactOK(c.t, err)
	var native ethtypes.Transaction
	compactOK(c.t, native.UnmarshalBinary(signed.Bytes()))
	return plan, bytes.Clone(native.Data()), &etSignedMint{carrier: signed, base: base}
}
