//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"testing"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	xamount "github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

const ethSNFullTicker = "walletetfull"

type ethSNFullResult struct {
	host                 ethSNHost
	original, previous   envelope.OutPoint
	base, carrier        []byte
	fee                  *big.Int
	ticker               string
	mintHost, fundedHost string
	deployment           txcore.NativeDeployment
	asset                txcore.Asset
	gasRef               asset.Ref
	gasDeployment        txcore.NativeDeployment
	gasPrecision         uint8
	r, split, spent      ethSNBlock
	splitFee             *big.Int
	splitOuts            [2]snwire.OutPoint
	splitSource          txcore.FullNativePrevious
	splitPrior           [2]txcore.DevNativeFToFPrior
	splitOutputs         [2]*snwire.TxOut
	depth                indexapi.Frontier
	nativeStages         []ethSNFullNativeStage
	hostStages           []ethSNFullHostStage
	registrations        []ethSNFullRegStage
	finalOutputs         []ethSNFullOutput
}

type ethSNFullNativeStage struct {
	block, child ethSNBlock
	id           envelope.OutPoint
	input        envelope.OutPoint
	fee          *big.Int
	target       uint32
	business     *big.Int
	gas          *big.Int
}

type ethSNFullHostStage struct {
	chain, target     uint32
	carrier, slot     uint32
	host, txid        string
	block             indexapi.TransactionBlock
	fee, nativeFeeWei *big.Int
	input             envelope.OutPoint
	inputChain        uint32
	output            envelope.OutPoint
	business, gas     *big.Int
	raw, data, base   []byte
}

type ethSNFullRegStage struct {
	host         string
	id           string
	block        ethSNBlock
	nativeOutput bool
}

type ethSNFullOutput struct {
	chain         uint32
	id            envelope.OutPoint
	business, gas *big.Int
}

func ethSNFullNativeFee(t *testing.T, v txcore.View, outputs int) *big.Int {
	t.Helper()
	if outputs < 1 || outputs > 2 || v.Context.Chain != uint32(envelope.SatoshiNet)<<8|uint32(envelope.Regtest) {
		t.Fatal("native F fee quote needs the actual SatoshiNet view and output vector")
	}
	rates, err := xamount.FeeRatesAt(v.Context.Chain, v.Height)
	compactOK(t, err)
	fees := rates.NewFee()
	compactOK(t, fees.Add(xamount.FeeFullyHidden, true))
	for range outputs {
		compactOK(t, fees.Add(xamount.FeeFullyHidden, false))
	}
	fee, err := fees.Quote(v.Policy.Gas.Precision, 0, new(big.Int))
	compactOK(t, err)
	return fee
}

func ethSNFullAmount(t *testing.T, opening txcore.FullNativeOpening, ticker string) *big.Int {
	t.Helper()
	for _, a := range opening.Assets {
		if a.Name.Ticker == ticker && a.Amount != nil {
			return new(big.Int).Set(a.Amount)
		}
	}
	t.Fatal("actual full-private opening lacks the requested asset", ticker)
	return nil
}

func ethSNFullFields(ticker string, business, gas *big.Int) []txcore.FullNativeFields {
	field := func(name string, amount *big.Int) txcore.FullNativeFields {
		var out txcore.FullNativeFields
		copy(out.Ticker[:], name)
		amount.FillBytes(out.Amount[:])
		return out
	}
	if ticker < "gas" {
		return []txcore.FullNativeFields{field(ticker, business), field("gas", gas)}
	}
	return []txcore.FullNativeFields{field("gas", gas), field(ticker, business)}
}

func ethSNFullBasket(v txcore.View, opening txcore.FullNativeOpening, ticker string, business, gas *big.Int) bool {
	if len(opening.Assets) != 2 || business == nil || gas == nil {
		return false
	}
	want := map[string]*big.Int{"gas": gas, ticker: business}
	for _, a := range opening.Assets {
		meta, ok := v.NativeAssets[a.Name.Ticker]
		deploy, hasDeploy := v.NativeDeployments[a.Name.Ticker]
		amount := want[a.Name.Ticker]
		if amount == nil || a.Amount == nil || a.Amount.Cmp(amount) != 0 || !ok || !hasDeploy ||
			a.Deploy != deploy || a.Precision != meta.Precision {
			return false
		}
		delete(want, a.Name.Ticker)
	}
	return len(want) == 0
}

func ethSNFullView(c *compactLive, at indexapi.Query, chain uint32, r ethSNFullResult) txcore.View {
	c.t.Helper()
	var v txcore.View
	c.boundaryWait(func() bool {
		q := currentWalletCut(c, at)
		var err error
		v, err = etD3GasViewAt(c, q, chain, r.gasRef, c.network.Policy.Precision())
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	v.NativeDeployments[r.ticker] = r.deployment
	v.NativeAssets[r.ticker] = r.asset
	return v
}

func ethSNFullOpenNative(c *compactLive, v txcore.View, previous txcore.FullNativePrevious,
	owner *xapsdk.PersonalKeys) txcore.FullNativeOpening {
	c.t.Helper()
	if previous.Birth.Chain != c.chain(1) || previous.Birth.Universe != v.Context.Universe || owner == nil {
		c.t.Fatal("native F recovery requires its original SatoshiNet birth context and wallet")
	}
	fields, err := txcore.NativeFReceipt(previous, c.network.Budget.Bytes)
	compactOK(c.t, err)
	// Recovery is encrypted in the source transaction's birth domain. The
	// destination chain is only used by the subsequent spend/fee calculation.
	v.Context = previous.Birth
	recipient, err := xapsdk.CompactRecipient(owner)
	compactOK(c.t, err)
	opened, err := txcore.OpenDevNativeFToFReceived(v, fields, c.network.Budget.Bytes,
		owner.ViewSecret, recipient.OwnerRoot)
	compactOK(c.t, err)
	return opened
}

func ethSNFullOpenHost(c *compactLive, v txcore.View, raw []byte, owner *xapsdk.PersonalKeys) txcore.FullNativeOpening {
	c.t.Helper()
	e, err := envelope.Decode(raw, c.network.Budget.Bytes)
	compactOK(c.t, err)
	recipient, err := xapsdk.CompactRecipient(owner)
	compactOK(c.t, err)
	opened, err := txcore.OpenFullNativeOutput(v, e.Data, c.network.Budget.Bytes, owner.ViewSecret, recipient.OwnerRoot)
	compactOK(c.t, err)
	return opened
}

func ethSNFullGasAfter(c *compactLive, opening txcore.FullNativeOpening, ticker string, fee *big.Int) (*big.Int, *big.Int) {
	c.t.Helper()
	business := ethSNFullAmount(c.t, opening, ticker)
	gas := ethSNFullAmount(c.t, opening, "gas")
	left := new(big.Int).Sub(gas, fee)
	if left.Sign() <= 0 {
		c.t.Fatal("actual F basket cannot cover this exact proof fee")
	}
	return business, left
}

func ethSNFullMoveFee(c *compactLive, v txcore.View, previous txcore.FullNativePrevious, target uint32) *big.Int {
	c.t.Helper()
	if target != c.chain(0) && target != c.chain(1) && target != c.chain(2) {
		c.t.Fatal("F move target is not one of the authenticated regtest hosts")
	}
	input := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: v.Context.Chain, Entries: 2}
	output := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: target, Entries: 2}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height,
		[]envelope.OutPoint{previous.ID}, etLocalTFeeInputs{previous.ID: input}, []txcore.TieredFeeRecord{output}, new(big.Int))
	compactOK(c.t, err)
	want := c.etFixtureGas(etFullMove.shape().fee)
	if target != v.Context.Chain {
		want = c.etFixtureGas(350)
	}
	if fee.Cmp(want) != 0 {
		c.t.Fatalf("F route fee %s differs from the actual %d→%d tariff %s", fee, v.Context.Chain, target, want)
	}
	return fee
}

func ethSNFullMoveData(c *compactLive, view txcore.View, previous txcore.FullNativePrevious,
	opening txcore.FullNativeOpening, owner, receiver *xapsdk.PersonalKeys, target uint32) ([]byte, *big.Int, *big.Int, *big.Int) {
	c.t.Helper()
	if owner == nil || receiver == nil || owner == receiver || previous.ID.Hash == (envelope.TxID{}) {
		c.t.Fatal("F move proof needs the actual prior and two wallet capabilities")
	}
	fee := ethSNFullMoveFee(c, view, previous, target)
	business, nextGas := ethSNFullGasAfter(c, opening, ethSNFullTicker, fee)
	if business.Sign() <= 0 {
		c.t.Fatal("F route must preserve the actual business amount")
	}
	recipient, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	body := txcore.TieredTransfer{Context: view.Context, Inputs: etFullRefs([]envelope.OutPoint{previous.ID}),
		Fee: fee, ExtraFee: new(big.Int), Outputs: []txcore.TieredTransferOutput{{
			Tier: txcore.TierFullyHidden, SpendChain: target, Group: 0}}}
	proof := c.ethFull.Move()
	if proof == nil {
		c.t.Fatal("missing pinned F1→F1 move relation")
	}
	seed := etFullSeed(c.t)
	defer clear(seed[:])
	data, err := proof.Build(view, previous, body, opening, owner.SpendSecret, recipient, seed, owner.SenderRecovery)
	compactOK(c.t, err)
	return data, fee, business, nextGas
}

type ethSNFullETHMove struct {
	stage    ethSNFullHostStage
	previous txcore.FullNativePrevious
	signed   *xapsdk.SignedEthereumCarrier
}

func (x *ethSNStock) buildETHFullMove(q indexapi.Query, view txcore.View, previous txcore.FullNativePrevious,
	opening txcore.FullNativeOpening, owner, receiver *xapsdk.PersonalKeys, target uint32, seed ethSNSeed) ethSNFullETHMove {
	c := x.owner
	c.t.Helper()
	q = currentWalletCut(c, q)
	if view.Context.Chain != c.chain(2) ||
		previous.ID.Hash == (envelope.TxID{}) || owner == nil || receiver == nil || owner == receiver {
		c.t.Fatal("Ethereum F host move requires the exact held ETH view and distinct real owners")
	}
	data, fee, business, nextGas := ethSNFullMoveData(c, view, previous, opening, owner, receiver, target)
	h, signed := x.publishETHFull(q, data, previous.ID, seed)
	e, err := envelope.Decode(data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	projected, err := txcore.ParseEthereumLocalFull(e, view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, _, outputs, err := projected.CanonicalBase(h.hash, c.network.Slots, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(outputs) != 1 || outputs[0].Hash == (envelope.TxID{}) || outputs[0].Hash.String() == h.hash || h.wei.Sign() <= 0 {
		c.t.Fatal("ETH F move did not produce its exact distinct host-bound P:0")
	}
	previousOut := txcore.FullNativePrevious{ID: outputs[0], Birth: view.Context, HostTxID: h.hash,
		Carrier: bytes.Clone(data), Base: bytes.Clone(base), Slots: maps.Clone(c.network.Slots)}
	stage := ethSNFullHostStage{chain: c.chain(2), target: target, host: h.hash, txid: outputs[0].Hash.String(),
		block: h.block, fee: fee, nativeFeeWei: new(big.Int).Set(h.wei), input: previous.ID, inputChain: c.chain(2),
		output: outputs[0], slot: h.slot, raw: bytes.Clone(h.raw), data: bytes.Clone(data), base: bytes.Clone(base),
		business: business, gas: nextGas}
	return ethSNFullETHMove{stage: stage, previous: previousOut, signed: signed}
}

func (x *ethSNStock) publishETHFull(q indexapi.Query, data []byte, input envelope.OutPoint, seed ethSNSeed) (ethSNHost, *xapsdk.SignedEthereumCarrier) {
	c := x.owner
	c.t.Helper()
	actor := etFullActor(c.t, 4)
	backend, ok := actor.wallet.(walletcommon.Wallet)
	if !ok {
		c.t.Fatal("missing independently funded ordinary Ethereum signer")
	}
	wallet, err := xapsdk.NewHostWallet(backend, backend.GetSubAccount())
	compactOK(c.t, err)
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{actor.addr.Hex(), "pending"}, false, &nonce)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1337), Nonce: ethQuantity(c.t, nonce),
		Gas: 250000, GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &actor.addr,
		Value: new(big.Int), Data: data})
	signed, err := wallet.SignEthereumIntent(c.ctx, unsigned, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	c.boundaryWait(func() bool {
		q = currentWalletCut(c, q)
		return nativeTD3InputOnChain(c, q, c.chain(2), []string{input.String()}, []bool{false})
	})
	h := ethSNPublish(c, q, unsigned, actor.addr, signed.Bytes())
	ethSNHostProof(c, seed.src, h)
	return h, signed
}

func (x *ethSNStock) payNativeFull(view txcore.View, previous *snwire.TxOut, source txcore.FullNativePrevious,
	prior txcore.DevNativeFToFPrior, opening txcore.FullNativeOpening,
	owner, receiver *xapsdk.PersonalKeys, target uint32, exit bool) (ethSNFullNativeStage,
	txcore.FullNativePrevious, txcore.DevNativeFToFPrior, *snwire.TxOut) {
	c := x.owner
	c.t.Helper()
	if view.Context.Chain != c.chain(1) || previous == nil || prior.NativeOutput.Hash == (envelope.TxID{}) ||
		source.ID != prior.NativeOutput || source.Birth.Chain != c.chain(1) ||
		source.Birth.Universe != view.Context.Universe || source.HostTxID != prior.NativeOutput.Hash.String() ||
		owner == nil || receiver == nil || owner == receiver && !exit ||
		(target != c.chain(1) && target != c.chain(0) && target != c.chain(2)) {
		c.t.Fatal("native F route needs its actual SatoshiNet predecessor and selected target wallet")
	}
	if len(opening.Assets) != 2 {
		c.t.Fatal("native F spend needs the actual two-asset recipient opening")
	}
	business := ethSNFullAmount(c.t, opening, ethSNFullTicker)
	gasAvailable := ethSNFullAmount(c.t, opening, "gas")
	fee := new(big.Int)
	if !exit {
		fee = ethSNFullNativeFee(c.t, view, 1)
	}
	gasAfter := new(big.Int).Sub(gasAvailable, fee)
	if gasAfter.Sign() <= 0 {
		c.t.Fatal("native F route lacks positive GAS after its actual proof tariff")
	}
	recipient, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	proof := c.ethFull.NativeMove(1, exit)
	if proof == nil {
		c.t.Fatal("missing pinned native F move or exit relation")
	}
	fingerprint, err := proof.Fingerprint()
	compactOK(c.t, err)
	params, err := txcore.BindDevNativeFToFParameters(proof, fingerprint)
	compactOK(c.t, err)
	witnessSeed := etFullSeed(c.t)
	defer clear(witnessSeed[:])
	assets := ethSNFullFields(ethSNFullTicker, business, gasAfter)
	frame, paid, err := xapsdk.BuildNativeFPayment(params, view, prior, previous, c.network.Slots,
		opening, owner, []txcore.DevNativeFRecipient{{SpendChain: target, Recipient: recipient,
			Seed: witnessSeed, Assets: assets}})
	compactOK(c.t, err)
	if paid.Cmp(fee) != 0 || exit && paid.Sign() != 0 || frame.TxID() == frame.WitnessID() {
		c.t.Fatal("native F route did not match its exact local/exit tariff or signed frame")
	}
	verifiedFee, verified, err := xapsdk.NativeFSuccessors(params, view, prior, previous, c.network.Slots, frame)
	compactOK(c.t, err)
	if verifiedFee.Cmp(fee) != 0 || len(verified) != 1 {
		c.t.Fatal("native F route proof did not verify the exact successor and fee")
	}
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(frame.FullBytes()))
	if len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint.Hash.String() != prior.NativeOutput.Hash.String() ||
		tx.TxIn[0].PreviousOutPoint.Index != prior.NativeOutput.Index || len(tx.TxOut) != 1 || tx.TxOut[0].SAssets == nil {
		c.t.Fatal("native F route does not spend its declared actual predecessor into one full output")
	}
	before, parent := x.tip()
	c.etBroadcast(c.chain(1), frame.FullBytes(), frame.TxID().String())
	block := x.mine(tx, before, parent)
	child := x.plain(int(block.height+1), block.hash)
	id := envelope.OutPoint{Hash: envelope.TxID(frame.TxID()), Index: 0}
	next := txcore.FullNativePrevious{ID: id, Birth: view.Context, HostTxID: id.Hash.String(),
		Carrier: bytes.Clone(frame.FullBytes()), Base: bytes.Clone(frame.BaseBytes()), Slots: maps.Clone(c.network.Slots)}
	var nextPrior txcore.DevNativeFToFPrior
	if target == c.chain(1) {
		nextPrior, err = verified[0].DetachedSuccessorAt(id)
		compactOK(c.t, err)
		received := ethSNFullOpenNative(c, view, next, receiver)
		defer clear(received.Seed[:])
		if !ethSNFullBasket(view, received, ethSNFullTicker, business, gasAfter) {
			c.t.Fatal("native F recipient did not recover the exact output basket after its actual fee")
		}
	} else if _, err := txcore.NativeFReceipt(next, c.network.Budget.Bytes); err != nil {
		c.t.Fatal("native D3 output lost its actual full recovery and target binding", err)
	}
	stage := ethSNFullNativeStage{block: block, child: child, id: id, input: prior.NativeOutput,
		fee: fee, target: target, business: business, gas: gasAfter}
	return stage, next, nextPrior, tx.TxOut[0]
}

func ethSNFullActionAt(c *compactLive, q indexapi.Query, chain uint32, txid string, block ethSNBlock) bool {
	c.t.Helper()
	return ethSNFullOriginAt(c, q, chain, txid, txid,
		indexapi.TransactionBlock{Height: block.height, Hash: block.hash.String()})
}

func ethSNFullOriginAt(c *compactLive, q indexapi.Query, chain uint32, txid, host string,
	block indexapi.TransactionBlock) bool {
	c.t.Helper()
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: txid})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
		return false
	}
	compactOK(c.t, err)
	if !origin.View.Equal(*q.ExpectedView) {
		return false
	}
	if origin.System || origin.Chain != chain || origin.HostTxID != host || origin.TxID != txid ||
		origin.Block != block {
		c.t.Fatalf("XAP F action %s moved from host %s or its actual block %+v", txid, host, block)
	}
	return true
}

func ethSNFullWaitNative(c *compactLive, stock *ethSNStock, stage ethSNFullNativeStage) indexapi.Query {
	c.t.Helper()
	if stage.block.height == 0 || stage.id.Hash == (envelope.TxID{}) || stage.input.Hash == (envelope.TxID{}) {
		c.t.Fatal("native F wait needs the actual transaction, predecessor and block")
	}
	height, hash := stock.tip()
	var result indexapi.Query
	for _, side := range []*compactLive{c, stock.coreIndex} {
		btc, eth := etD3Head(side, 0), etD3Head(side, 2)
		q := etD3Wait(side, btc, eth, uint64(height), hash, func(q indexapi.Query) bool {
			return ethSNFullActionAt(side, q, side.chain(1), stage.id.Hash.String(), stage.block) &&
				nativeTD3InputOnChain(side, q, side.chain(1), []string{stage.input.String()}, []bool{true})
		})
		if side == c {
			result = q
		}
	}
	return result
}

func ethSNFullWaitHost(c *compactLive, stock *ethSNStock, stage ethSNFullHostStage) indexapi.Query {
	c.t.Helper()
	if stage.chain != c.chain(2) || stage.block.Height == 0 || stage.txid == "" || stage.host == "" {
		c.t.Fatal("Ethereum F wait needs actual H/P and its Ethereum block")
	}
	height, hash := stock.tip()
	var result indexapi.Query
	for _, side := range []*compactLive{c, stock.coreIndex} {
		btc := etD3Head(side, 0)
		nativeTD3Wait(side, btc, height, hash, func(q indexapi.Query) bool {
			eth, ok := q.ExpectedView.Tip(stage.chain)
			if !ok || !ethSNFrontierIncludes(eth, stage.block) {
				return false
			}
			status, err := side.client.TransactionStatus(side.ctx, stage.chain, stage.host)
			if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
				return false
			}
			compactOK(side.t, err)
			// TransactionStatus takes its own view. Repeat the whole observation
			// if a frontier advanced between the two reads.
			if status.View != nil && !status.View.Equal(*q.ExpectedView) {
				return false
			}
			if status.XAPState == "pending" || status.XAPState == "awaiting_index" {
				return false
			}
			if status.XAPState != "accepted" || status.View == nil || status.Block == nil || *status.Block != stage.block {
				side.t.Fatalf("Ethereum F H=%s was not accepted in its actual block: state=%s block=%+v", stage.host, status.XAPState, status.Block)
			}
			if !ethSNFullOriginAt(side, q, stage.chain, stage.txid, stage.host, stage.block) ||
				!nativeTD3InputOnChain(side, q, stage.inputChain, []string{stage.input.String()}, []bool{true}) {
				return false
			}
			if side == c {
				result = q
			}
			return true
		})
	}
	return result
}

func snhashFromString(t *testing.T, value string) snhash.Hash {
	t.Helper()
	h, err := snhash.NewHashFromStr(value)
	compactOK(t, err)
	return *h
}

func ethSNFullNoAnchor(c *compactLive, q indexapi.Query, host string, id snwire.OutPoint, want error) bool {
	c.t.Helper()
	out, err := c.client.AnchorOutput(c.ctx, q, c.chain(2), host, id)
	if errors.Is(err, indexapi.ErrChanged) {
		return false
	}
	if out != nil || !errors.Is(err, want) {
		c.t.Fatalf("ETH F anchor %s for %s: got output=%t error=%v, want %v", id, host, out != nil, err, want)
	}
	return true
}

type ethSNFullAnchorOut struct {
	previous txcore.FullNativePrevious
	prior    txcore.DevNativeFToFPrior
	output   *snwire.TxOut
	reg      ethSNFullRegStage
	child    ethSNBlock
	depth    indexapi.Frontier
	query    indexapi.Query
}

func (x *ethSNStock) anchorETHFull(r *ethSNFullResult, seed ethSNSeed, move ethSNFullETHMove) ethSNFullAnchorOut {
	c := x.owner
	c.t.Helper()
	ctx := envelope.Context{Chain: c.chain(1), Universe: c.network.Policy.Instance().Universe}
	eth := envelope.Context{Chain: c.chain(2), Universe: ctx.Universe}
	e, err := envelope.Decode(move.stage.data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	p, err := txcore.ParseEthereumLocalFull(e, eth, c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, _, outputs, err := p.CanonicalBase(move.stage.host, c.network.Slots, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(outputs) == 0 || outputs[0] != move.stage.output || !bytes.Equal(base, move.stage.base) {
		c.t.Fatal("ETH F return H/P does not match the authenticated R predecessor")
	}
	frame, err := move.signed.SatoshiNetFullAnchor(eth, c.network)
	compactOK(c.t, err)
	before, parent := x.tip()
	reg := x.member(before+1, parent, frame.TxID(), frame.BaseBytes())
	regTx := new(snwire.MsgTx)
	compactOK(c.t, regTx.DeserializeBytes(frame.BaseBytes()))
	want := 1
	if p.ExportsToBTC() {
		want = 2
	}
	if len(regTx.TxOut) != want || regTx.TxOut[0].SAssets == nil || regTx.TxOut[0].Value != 0 ||
		want == 2 && (!sncommon.IsDevETHBTCCombined(regTx) || !snwire.IsEmptyBTCXAPD3(regTx.TxOut[1])) {
		c.t.Fatal("Ethereum F anchor did not reconstruct exactly one actual native F receipt")
	}
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		side.boundaryWait(func() bool {
			return ethSNFullNoAnchor(side, side.etQuery(), move.stage.host, snwire.OutPoint{Hash: frame.TxID()}, indexapi.ErrNotReady)
		})
	}
	child := x.plain(int(reg.height+1), reg.hash)
	c.t.Logf("XAP lifecycle F: ETH return H=%s P=%s fee=%s, R=%s at SN %d/%s, child %d/%s",
		move.stage.host, move.stage.output, move.stage.fee, reg.txid, reg.height, reg.hash, child.height, child.hash)
	tick := ethcommon.HexToAddress(c.ethAddress)
	origin := ethSNHost{block: move.stage.block}
	behind := ethSNDepth(c, tick, origin, etD3Head(c, 2), origin.block.Height+127)
	for _, side := range []*compactLive{c, x.coreIndex} {
		b, e := etD3Head(side, 0), indexapi.Frontier{Height: behind.Height, Hash: behind.Hash}
		etD3Wait(side, b, e, child.height, child.hash, func(q indexapi.Query) bool {
			if !ethSNFullOriginAt(side, q, move.stage.chain, move.stage.txid, move.stage.host, move.stage.block) {
				return false
			}
			if q.ExpectedView.MatureBlock(side.chain(2), move.stage.block) ||
				!q.ExpectedView.MatureBlock(side.chain(1), indexapi.TransactionBlock{Height: reg.height, Hash: reg.hash.String()}) {
				side.t.Fatal("ETH F R H+127 requires the SN child and one missing ETH confirmation")
			}
			if want == 2 && !checkFullBTCPending(side, q, outputs[1], true) {
				return false
			}
			return ethSNFullNoAnchor(side, q, move.stage.host, snwire.OutPoint{Hash: frame.TxID()}, indexapi.ErrNotReady)
		})
	}
	depth := ethSNDepth(c, tick, origin, behind, origin.block.Height+128)
	var bootOut, coreOut *snwire.TxOut
	var held indexapi.Query
	for i, side := range []*compactLive{c, x.coreIndex} {
		b, e := etD3Head(side, 0), depth
		var got *snwire.TxOut
		q := etD3Wait(side, b, e, child.height, child.hash, func(q indexapi.Query) bool {
			if !ethSNFullOriginAt(side, q, move.stage.chain, move.stage.txid, move.stage.host, move.stage.block) ||
				!q.ExpectedView.MatureBlock(side.chain(2), move.stage.block) ||
				!q.ExpectedView.MatureBlock(side.chain(1), indexapi.TransactionBlock{Height: reg.height, Hash: reg.hash.String()}) {
				return false
			}
			out, err := side.client.AnchorOutput(side.ctx, q, side.chain(2), move.stage.host, snwire.OutPoint{Hash: frame.TxID()})
			if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrChanged) {
				return false
			}
			compactOK(side.t, err)
			got = out
			return true
		})
		if got == nil || !reflect.DeepEqual(got, regTx.TxOut[0]) {
			side.t.Fatal("mature ETH F AnchorOutput differs from the actual signed source reconstruction")
		}
		if i == 0 {
			bootOut = got
			held = q
		} else {
			coreOut = got
		}
		if !q.ExpectedView.MatureBlock(side.chain(2), move.stage.block) ||
			!q.ExpectedView.MatureBlock(side.chain(1), indexapi.TransactionBlock{Height: reg.height, Hash: reg.hash.String()}) {
			side.t.Fatal("ETH F anchor did not reach both exact maturity frontiers")
		}
	}
	if !reflect.DeepEqual(bootOut, coreOut) {
		c.t.Fatal("independent Indexers returned different authenticated ETH F R:0 outputs")
	}
	commitment, _, rho, count, err := p.ETHFullAnchorOpening(move.stage.host, outputs[0], base, c.network.Slots, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if count != 2 {
		c.t.Fatal("ETH F anchor changed its two-entry private basket")
	}
	previous := txcore.FullNativePrevious{ID: envelope.OutPoint{Hash: envelope.TxID(frame.TxID()), Index: 0},
		Birth: ctx, HostTxID: frame.TxID().String(), Carrier: bytes.Clone(frame.FullBytes()),
		Base: bytes.Clone(frame.BaseBytes()), Slots: maps.Clone(c.network.Slots)}
	prior := txcore.DevNativeFToFPrior{NativeOutput: previous.ID,
		Creation: txcore.BTCMixedFullCreationPriorFacts{OriginalOutput: outputs[0], Commitment: commitment,
			Rho: rho, EntryCount: count, GasDeployment: r.gasDeployment, GasPrecision: r.gasPrecision}}
	return ethSNFullAnchorOut{previous: previous, prior: prior, output: bootOut,
		reg:   ethSNFullRegStage{host: move.stage.host, id: reg.txid.String(), block: reg, nativeOutput: true},
		child: child, depth: depth, query: held}
}

func (x *ethSNStock) runFullRoutes(r *ethSNFullResult, seed ethSNSeed) {
	c := x.owner
	c.t.Helper()
	if r == nil || r.split.height == 0 || r.splitOuts[0].Hash == (snhash.Hash{}) || r.splitOuts[1].Hash == (snhash.Hash{}) ||
		r.ticker != ethSNFullTicker || r.asset.Precision == 0 || r.gasDeployment.HostTxID == "" {
		c.t.Fatal("F branches require the accepted 50/75 native split and authenticated deployment basket")
	}
	splitChild := x.plain(int(r.split.height+1), r.split.hash)
	r.nativeStages[0].child = splitChild
	r.spent = splitChild
	q := ethSNFullWaitNative(c, x, r.nativeStages[0])

	// Branch A: the first recipient exits to BTC and makes one ordinary local F move.
	aOwner := compactHDIn(c.t, 13, c.network.Policy.Instance().Universe)
	aReceiver := compactHDIn(c.t, 22, c.network.Policy.Instance().Universe)
	aSource := r.splitSource
	aSource.ID = envelope.OutPoint{Hash: envelope.TxID(r.splitOuts[0].Hash), Index: r.splitOuts[0].Index}
	vSN := ethSNFullView(c, q, c.chain(1), *r)
	aExitOpening := ethSNFullOpenNative(c, vSN, aSource, aOwner)
	aExit, aBTCPrevious, _, _ := x.payNativeFull(vSN, r.splitOutputs[0], aSource, r.splitPrior[0], aExitOpening,
		aOwner, aOwner, c.chain(0), true)
	clear(aExitOpening.Seed[:])
	r.nativeStages = append(r.nativeStages, aExit)
	r.spent = aExit.child
	q = ethSNFullWaitNative(c, x, aExit)
	vBTC := ethSNFullView(c, q, c.chain(0), *r)
	aOpening := ethSNFullOpenNative(c, vBTC, aBTCPrevious, aOwner)
	aData, aFee, aBusiness, aGas := ethSNFullMoveData(c, vBTC, aBTCPrevious, aOpening,
		aOwner, aReceiver, c.chain(0))
	clear(aOpening.Seed[:])
	aStage, aPrevious, _, _ := x.publishBTCFullMove(aData, c.chain(0))
	aStage.business, aStage.gas = aBusiness, aGas
	r.hostStages = append(r.hostStages, aStage)
	aOpened := ethSNFullOpenHost(c, vBTC, aData, aReceiver)
	if !ethSNFullBasket(vBTC, aOpened, r.ticker, aBusiness, aGas) || aStage.fee.Cmp(aFee) != 0 {
		c.t.Fatal("BTC local A did not preserve the actual 50-unit basket and its exact GAS fee")
	}
	clear(aOpened.Seed[:])
	r.finalOutputs = append(r.finalOutputs, ethSNFullOutput{chain: c.chain(0), id: aPrevious.ID,
		business: aBusiness, gas: aGas})
	c.t.Logf("XAP lifecycle F: branch A SN:%s → BTC H=%s P=%s fee=%s; final=%s", aExit.id,
		aStage.host, aStage.output, aStage.fee, aPrevious.ID)

	// Branch B starts at the independent 75-unit split output and moves through ETH.
	q = ethSNFullWaitNative(c, x, r.nativeStages[0])
	vSN = ethSNFullView(c, q, c.chain(1), *r)
	bOwner := compactHDIn(c.t, 14, c.network.Policy.Instance().Universe)
	bSource := r.splitSource
	bSource.ID = envelope.OutPoint{Hash: envelope.TxID(r.splitOuts[1].Hash), Index: r.splitOuts[1].Index}
	bExitOpening := ethSNFullOpenNative(c, vSN, bSource, bOwner)
	bExit, bETHPrevious, _, _ := x.payNativeFull(vSN, r.splitOutputs[1], bSource, r.splitPrior[1],
		bExitOpening, bOwner, bOwner, c.chain(2), true)
	clear(bExitOpening.Seed[:])
	r.nativeStages = append(r.nativeStages, bExit)
	r.spent = bExit.child
	q = ethSNFullWaitNative(c, x, bExit)
	vETH := ethSNFullView(c, q, c.chain(2), *r)
	bETHOpening := ethSNFullOpenNative(c, vETH, bETHPrevious, bOwner)
	bETHReceiver := compactHDIn(c.t, 15, c.network.Policy.Instance().Universe)
	bETHMove := x.buildETHFullMove(q, vETH, bETHPrevious, bETHOpening, bOwner, bETHReceiver, c.chain(2), seed)
	clear(bETHOpening.Seed[:])
	r.hostStages = append(r.hostStages, bETHMove.stage)
	c.t.Logf("XAP lifecycle F: B ETH local H=%s P=%s fee=%s", bETHMove.stage.host, bETHMove.stage.output, bETHMove.stage.fee)
	bETHOut := ethSNFullOpenHost(c, vETH, bETHMove.stage.data, bETHReceiver)
	if !ethSNFullBasket(vETH, bETHOut, r.ticker, big.NewInt(75), bETHMove.stage.gas) {
		c.t.Fatal("ETH local B did not preserve the actual 75-unit business basket")
	}
	clear(bETHOut.Seed[:])
	q = ethSNFullWaitHost(c, x, bETHMove.stage)
	vETH = ethSNFullView(c, q, c.chain(2), *r)
	bReturnOwner := bETHReceiver
	bReturnReceiver := compactHDIn(c.t, 16, c.network.Policy.Instance().Universe)
	bReturnOpening := ethSNFullOpenHost(c, vETH, bETHMove.stage.data, bReturnOwner)
	bReturn := x.buildETHFullMove(q, vETH, bETHMove.previous, bReturnOpening,
		bReturnOwner, bReturnReceiver, c.chain(1), seed)
	clear(bReturnOpening.Seed[:])
	r.hostStages = append(r.hostStages, bReturn.stage)
	c.t.Logf("XAP lifecycle F: B ETH→SN H=%s P=%s fee=%s", bReturn.stage.host, bReturn.stage.output, bReturn.stage.fee)
	q = ethSNFullWaitHost(c, x, bReturn.stage)
	bAnchor := x.anchorETHFull(r, seed, bReturn)
	r.registrations = append(r.registrations, bAnchor.reg)
	r.spent, r.depth = bAnchor.child, bAnchor.depth
	vETH = ethSNFullView(c, bAnchor.query, c.chain(2), *r)
	bSNOpening := ethSNFullOpenHost(c, vETH, bReturn.stage.data, bReturnReceiver)
	if !ethSNFullBasket(vETH, bSNOpening, r.ticker, big.NewInt(75), bReturn.stage.gas) {
		c.t.Fatal("ETH source H did not recover the exact private basket represented by its mature R:0")
	}
	vSN = ethSNFullView(c, bAnchor.query, c.chain(1), *r)
	bSNReceiver := compactHDIn(c.t, 17, c.network.Policy.Instance().Universe)
	bSNMove, bSNPrevious, bSNPrior, bSNOutput := x.payNativeFull(vSN, bAnchor.output, bAnchor.previous,
		bAnchor.prior, bSNOpening, bReturnReceiver, bSNReceiver, c.chain(1), false)
	clear(bSNOpening.Seed[:])
	r.nativeStages = append(r.nativeStages, bSNMove)
	r.spent = bSNMove.child
	c.t.Logf("XAP lifecycle F: B SN local P=%s fee=%s business=%s GAS=%s block=%d/%s",
		bSNPrevious.ID, bSNMove.fee, bSNMove.business, bSNMove.gas, bSNMove.block.height, bSNMove.block.hash)
	q = ethSNFullWaitNative(c, x, bSNMove)
	vSN = ethSNFullView(c, q, c.chain(1), *r)
	bBTCExitOpening := ethSNFullOpenNative(c, vSN, bSNPrevious, bSNReceiver)
	bBTCExit, bBTCPrevious, _, _ := x.payNativeFull(vSN, bSNOutput, bSNPrevious, bSNPrior,
		bBTCExitOpening, bSNReceiver, bSNReceiver, c.chain(0), true)
	clear(bBTCExitOpening.Seed[:])
	r.nativeStages = append(r.nativeStages, bBTCExit)
	r.spent = bBTCExit.child
	c.t.Logf("XAP lifecycle F: B SN→BTC D3=%s fee=%s; block=%d/%s", bBTCExit.id,
		bBTCExit.fee, bBTCExit.block.height, bBTCExit.block.hash)
	q = ethSNFullWaitNative(c, x, bBTCExit)
	vBTC = ethSNFullView(c, q, c.chain(0), *r)
	bBTCReceiver := compactHDIn(c.t, 18, c.network.Policy.Instance().Universe)
	bBTCOpening := ethSNFullOpenNative(c, vBTC, bBTCPrevious, bSNReceiver)
	bBTCData, bBTCFee, bBusiness, bGas := ethSNFullMoveData(c, vBTC, bBTCPrevious, bBTCOpening,
		bSNReceiver, bBTCReceiver, c.chain(0))
	clear(bBTCOpening.Seed[:])
	bBTCStage, bBTCPrevious, _, _ := x.publishBTCFullMove(bBTCData, c.chain(0))
	bBTCStage.business, bBTCStage.gas = bBusiness, bGas
	r.hostStages = append(r.hostStages, bBTCStage)
	c.t.Logf("XAP lifecycle F: B BTC local H=%s P=%s fee=%s GAS=%s", bBTCStage.host, bBTCStage.output,
		bBTCStage.fee, bGas)
	bBTCOut := ethSNFullOpenHost(c, vBTC, bBTCData, bBTCReceiver)
	if !ethSNFullBasket(vBTC, bBTCOut, r.ticker, bBusiness, bGas) || bBTCStage.fee.Cmp(bBTCFee) != 0 {
		c.t.Fatal("BTC local B did not preserve the actual 75-unit basket and exact GAS fee")
	}
	clear(bBTCOut.Seed[:])

	// Return B through a normal BTC F H/R to ETH and an ordinary ETH F transfer.
	q = c.etQuery()
	vBTC = ethSNFullView(c, q, c.chain(0), *r)
	bETHPayer := compactHDIn(c.t, 19, c.network.Policy.Instance().Universe)
	bETHCrossOpening := ethSNFullOpenHost(c, vBTC, bBTCData, bBTCReceiver)
	bETHData, bETHFee, _, bETHGas := ethSNFullMoveData(c, vBTC, bBTCPrevious, bETHCrossOpening,
		bBTCReceiver, bETHPayer, c.chain(2))
	clear(bETHCrossOpening.Seed[:])
	bETHStage, bETHPrevious, bETHReg, bETHChild := x.publishBTCFullMove(bETHData, c.chain(2))
	bETHStage.business, bETHStage.gas = bBusiness, bETHGas
	bETHReg.host = bETHStage.host
	r.hostStages = append(r.hostStages, bETHStage)
	c.t.Logf("XAP lifecycle F: B BTC→ETH H=%s P=%s fee=%s R=%s child=%d/%s",
		bETHStage.host, bETHStage.output, bETHStage.fee, bETHReg.id, bETHChild.height, bETHChild.hash)
	if bETHReg.id == "" || bETHChild.height == 0 || bETHStage.fee.Cmp(bETHFee) != 0 {
		c.t.Fatal("BTC→ETH F B requires its actual H, combined R and direct R+1 child")
	}
	r.registrations = append(r.registrations, bETHReg)
	r.spent = bETHChild
	btcHead, ethHead := etD3Head(c, 0), etD3Head(c, 2)
	q = etD3Wait(c, btcHead, ethHead, bETHChild.height, bETHChild.hash, func(q indexapi.Query) bool {
		pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q,
			SUTXOID: bETHStage.output.String(), RequireBTCImport: true})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
			return false
		}
		compactOK(c.t, err)
		return pub.Current && pub.View.Equal(*q.ExpectedView) && pub.Registration != nil &&
			pub.Registration.Height == bETHReg.block.height && pub.Registration.Hash == bETHReg.block.hash.String()
	})
	vBTC = ethSNFullView(c, q, c.chain(0), *r)
	bETHCrossOut := ethSNFullOpenHost(c, vBTC, bETHData, bETHPayer)
	bETHFinal := compactHDIn(c.t, 20, c.network.Policy.Instance().Universe)
	vETH = ethSNFullView(c, q, c.chain(2), *r)
	bFinalMove := x.buildETHFullMove(q, vETH, bETHPrevious, bETHCrossOut,
		bETHPayer, bETHFinal, c.chain(2), seed)
	clear(bETHCrossOut.Seed[:])
	r.hostStages = append(r.hostStages, bFinalMove.stage)
	bFinalOut := ethSNFullOpenHost(c, vETH, bFinalMove.stage.data, bETHFinal)
	finalGas := new(big.Int).Sub(bETHGas, bFinalMove.stage.fee)
	if !ethSNFullBasket(vETH, bFinalOut, r.ticker, big.NewInt(75), finalGas) ||
		bFinalMove.stage.fee.Cmp(c.etFixtureGas(etFullMove.shape().fee)) != 0 {
		c.t.Fatal("final ETH B transfer did not preserve its actual business amount and fee-adjusted GAS")
	}
	clear(bFinalOut.Seed[:])
	q = ethSNFullWaitHost(c, x, bFinalMove.stage)
	r.finalOutputs = append(r.finalOutputs, ethSNFullOutput{chain: c.chain(2), id: bFinalMove.previous.ID,
		business: big.NewInt(75), gas: bFinalMove.stage.gas})
	c.t.Logf("XAP lifecycle F: final B ETH H=%s P=%s business=75 GAS=%s", bFinalMove.stage.host,
		bFinalMove.previous.ID, bFinalMove.stage.gas)
	r.depth = etD3Head(c, 2)
	if len(r.finalOutputs) != 2 || new(big.Int).Add(r.finalOutputs[0].business, r.finalOutputs[1].business).Cmp(big.NewInt(125)) != 0 ||
		r.depth.Height < 0 || uint64(r.depth.Height) < bFinalMove.stage.block.Height {
		c.t.Fatal("F business supply was not conserved across the two actual final recipient outputs")
	}
	c.t.Logf("XAP lifecycle F: branch B h=%s p=%s → ETH → SN → BTC → ETH; final=%s",
		bETHMove.stage.host, bETHMove.stage.output, bFinalMove.previous.ID)
}

func fundETHSNFull(c *compactLive, seed ethSNSeed) (asset.PublicDeployTerms, *etFullTrace) {
	c.t.Helper()
	payer := ethSNCheckSeed(c, seed)
	terms := asset.PublicDeployTerms{Ticker: ethSNFullTicker, Precision: 2, Supply: big.NewInt(125),
		MintAmount: big.NewInt(125), MintChain: c.chain(2), MintMode: txcore.TierFullyHidden}
	deploy := c.etDeployBusiness(seed.direct, terms, false)
	q := c.etQuery()
	plain := ethSNDeploy(c, seed, q)
	mint, _, _ := ethSNMint(c, seed, q, payer, plain, etD3GasView(c, q, ethSNChain, seed.gas, 2))
	c.waitHeads()
	first := c.etAccepted(c.chain(2), mint.hash)
	return terms, c.fundETFull(first, terms, deploy, seed.gas, c.etFixtureGas(ethSNFullGas))
}

func ethSNFullRun(c *compactLive, seed ethSNSeed, stock *ethSNStock) ethSNFullResult {
	c.t.Helper()
	terms, trace := fundETHSNFull(c, seed)
	pins := etFullProofPins(c.t, c.ethFull)
	q := c.etFullPins(pins)
	view := c.etFullView(q, trace.deploy, seed.gas)
	prev := c.etFullPrevious(q, trace.f[1])
	opening := c.openETFullTransfer(q, trace.f[1], view, trace.keys[2], trace.keys[1], terms.Ticker, terms.MintAmount, c.etFixtureGas(ethSNFullGas))
	defer clear(opening.Seed[:])
	owner := compactHDIn(c.t, 12, view.Context.Universe)
	receiver, err := xapsdk.CompactRecipient(owner)
	compactOK(c.t, err)
	ids := []envelope.OutPoint{prev.ID}
	in := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: view.Context.Chain, Entries: 2}
	out := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: c.chain(1), Entries: 2}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, view.Context.Chain, view.Height, ids, etLocalTFeeInputs{prev.ID: in}, []txcore.TieredFeeRecord{out}, new(big.Int))
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(350)) != 0 {
		c.t.Fatal("ETH F export must pay 100 + 50 + 200 GAS exactly once")
	}
	witnessSeed := etFullSeed(c.t)
	defer clear(witnessSeed[:])
	data, err := c.ethFull.Move().Build(view, prev, txcore.TieredTransfer{Context: view.Context, Inputs: etFullRefs(ids),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierFullyHidden, SpendChain: c.chain(1)}}, Fee: fee,
		ExtraFee: new(big.Int)}, opening, trace.keys[2].SpendSecret, receiver, witnessSeed, trace.keys[2].SenderRecovery)
	compactOK(c.t, err)
	actor := etFullActor(c.t, 4)
	backend, ok := actor.wallet.(walletcommon.Wallet)
	if !ok {
		c.t.Fatal("missing independent funded ETH F signer")
	}
	wallet, err := xapsdk.NewHostWallet(backend, backend.GetSubAccount())
	compactOK(c.t, err)
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{actor.addr.Hex(), "pending"}, false, &nonce)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1337), Nonce: ethQuantity(c.t, nonce), Gas: 250000,
		GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &actor.addr, Value: new(big.Int), Data: data})
	signed, err := wallet.SignEthereumIntent(c.ctx, unsigned, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	h := ethSNPublish(c, q, unsigned, actor.addr, signed.Bytes())
	ethSNHostProof(c, seed.src, h)
	env, err := envelope.Decode(data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	p, err := txcore.ParseEthereumLocalFull(env, view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, id, outputs, err := p.CanonicalBase(h.hash, c.network.Slots, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(outputs) != 1 || id.String() == h.hash || h.wei.Sign() <= 0 {
		c.t.Fatal("ETH F source lost its distinct P or native fee")
	}
	r, err := signed.SatoshiNetFullAnchor(view.Context, c.network)
	compactOK(c.t, err)
	native := snwire.OutPoint{Hash: r.TxID(), Index: 0}
	result := ethSNFullResult{host: h, original: outputs[0], previous: prev.ID, base: base, carrier: bytes.Clone(data), fee: fee,
		ticker: terms.Ticker, mintHost: trace.f[0].host, fundedHost: trace.f[1].host, deployment: view.NativeDeployments[terms.Ticker], asset: view.NativeAssets[terms.Ticker], gasRef: seed.gas,
		gasDeployment: view.NativeDeployments["gas"], gasPrecision: view.Policy.Gas.Precision}
	c.waitHeads()
	checkSource := func(side *compactLive, cut indexapi.Query) bool {
		page, ok := nativeTD3Page(side, cut, side.chain(2), h.block.Height, h.block.Hash)
		if !ok || page.TotalFee != fee.String() || len(page.Actions) != 1 || page.Actions[0].TxID != id.String() ||
			!bytes.Equal(page.Actions[0].Base, base) || !bytes.Equal(page.Actions[0].Envelope, data) {
			return false
		}
		return nativeTD3InputOnChain(side, cut, side.chain(2), []string{prev.ID.String()}, []bool{true})
	}
	c.boundaryWait(func() bool {
		q := c.etQuery()
		return checkSource(c, q) && ethSNFullNoAnchor(c, q, h.hash, native, indexapi.ErrNotFound)
	})
	height, parent := stock.tip()
	result.r = stock.member(height+1, parent, r.TxID(), r.BaseBytes())
	child := stock.plain(int(result.r.height+1), result.r.hash)
	tick := ethcommon.HexToAddress(c.ethAddress)
	btc := etD3Head(c, 0)
	depth := ethSNDepth(c, tick, h, etD3Head(c, 2), h.block.Height+127)
	etD3Wait(c, btc, depth, child.height, child.hash, func(q indexapi.Query) bool {
		if !checkSource(c, q) {
			return false
		}
		if q.ExpectedView.MatureBlock(ethSNChain, h.block) ||
			!q.ExpectedView.MatureBlock(c.chain(1), indexapi.TransactionBlock{Height: result.r.height, Hash: result.r.hash.String()}) {
			c.t.Fatal("ETH F H+127 check requires the confirmed SatoshiNet registration and one missing ETH confirmation")
		}
		return ethSNFullNoAnchor(c, q, h.hash, native, indexapi.ErrNotReady)
	})
	result.depth = ethSNDepth(c, tick, h, depth, h.block.Height+128)
	readMature := func(side *compactLive, cut indexapi.Query, output **snwire.TxOut) bool {
		if !cut.ExpectedView.MatureBlock(ethSNChain, h.block) || !checkSource(side, cut) {
			return false
		}
		got, err := side.client.AnchorOutput(side.ctx, cut, ethSNChain, h.hash, native)
		if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrChanged) {
			return false
		}
		compactOK(side.t, err)
		*output = got
		return true
	}
	var outpoint, core *snwire.TxOut
	var nv txcore.View
	etD3Wait(c, btc, result.depth, child.height, child.hash, func(q indexapi.Query) bool {
		if !readMature(c, q, &outpoint) {
			return false
		}
		v, err := etD3GasViewAt(c, q, c.chain(1), seed.gas, 2)
		if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrChanged) {
			return false
		}
		compactOK(c.t, err)
		nv = v
		return true
	})
	etD3Wait(stock.coreIndex, btc, result.depth, child.height, child.hash, func(q indexapi.Query) bool {
		return readMature(stock.coreIndex, q, &core)
	})
	if outpoint == nil || !reflect.DeepEqual(core, outpoint) || outpoint.Value != 0 || outpoint.SAssets == nil {
		c.t.Fatal("independent nodes' Indexers did not authenticate the same actual private R:0")
	}
	commitment, recovery, rho, count, err := p.ETHFullAnchorOpening(h.hash, outputs[0], base, c.network.Slots, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if count != 2 || !bytes.Equal(outpoint.SAssets.Recovery, recovery) {
		c.t.Fatal("authenticated R failed to preserve exact F2 recovery")
	}
	received, err := txcore.OpenFullNativeOutput(view, env.Data, c.network.Budget.Bytes, owner.ViewSecret, receiver.OwnerRoot)
	compactOK(c.t, err)
	defer clear(received.Seed[:])
	nv.NativeDeployments[terms.Ticker], nv.NativeAssets[terms.Ticker] = view.NativeDeployments[terms.Ticker], view.NativeAssets[terms.Ticker]
	prior := txcore.DevNativeFToFPrior{NativeOutput: envelope.OutPoint{Hash: envelope.TxID(native.Hash), Index: native.Index},
		Creation: txcore.BTCMixedFullCreationPriorFacts{OriginalOutput: outputs[0], Commitment: commitment,
			Rho: rho, EntryCount: count, GasDeployment: nv.NativeDeployments["gas"], GasPrecision: nv.Policy.Gas.Precision}}
	proof := c.ethFull.NativeMove(2, false)
	if proof == nil {
		c.t.Fatal("missing pinned F2→F2/F2 split relation")
	}
	fp, err := proof.Fingerprint()
	compactOK(c.t, err)
	params, err := txcore.BindDevNativeFToFParameters(proof, fp)
	compactOK(c.t, err)
	firstKeys, secondKeys := compactHDIn(c.t, 13, view.Context.Universe), compactHDIn(c.t, 14, view.Context.Universe)
	firstRecipient, err := xapsdk.CompactRecipient(firstKeys)
	compactOK(c.t, err)
	secondRecipient, err := xapsdk.CompactRecipient(secondKeys)
	compactOK(c.t, err)
	if firstRecipient.OwnerRoot == secondRecipient.OwnerRoot || firstRecipient.View == secondRecipient.View {
		c.t.Fatal("F split recipients must be distinct wallets")
	}
	splitFee := ethSNFullNativeFee(c.t, nv, 2)
	gasAvailable := ethSNFullAmount(c.t, received, "gas")
	gasRemaining := new(big.Int).Sub(gasAvailable, splitFee)
	if gasRemaining.Cmp(big.NewInt(2)) < 0 {
		c.t.Fatal("actual ETH F source does not cover the real two-recipient SatoshiNet fee")
	}
	// Branch A later pays for the separate BTC four-recipient F export.
	gasFirst := c.etFixtureGas(1800)
	if gasFirst.Cmp(gasRemaining) >= 0 {
		c.t.Fatal("actual ETH F source cannot fund both route-specific GAS baskets")
	}
	gasSecond := new(big.Int).Sub(gasRemaining, gasFirst)
	firstSeed, secondSeed := etFullSeed(c.t), etFullSeed(c.t)
	defer clear(firstSeed[:])
	defer clear(secondSeed[:])
	frame, gas, err := xapsdk.BuildNativeFPayment(params, nv, prior, outpoint, c.network.Slots, received, owner,
		[]txcore.DevNativeFRecipient{
			{SpendChain: c.chain(1), Recipient: firstRecipient, Seed: firstSeed,
				Assets: ethSNFullFields(terms.Ticker, big.NewInt(50), gasFirst)},
			{SpendChain: c.chain(1), Recipient: secondRecipient, Seed: secondSeed,
				Assets: ethSNFullFields(terms.Ticker, big.NewInt(75), gasSecond)},
		})
	compactOK(c.t, err)
	if gas.Cmp(splitFee) != 0 || frame.TxID() == frame.WitnessID() {
		c.t.Fatal("native F split did not carry its exact SatoshiNet fee and actual proof")
	}
	verifiedFee, verified, err := xapsdk.NativeFSuccessors(params, nv, prior, outpoint, c.network.Slots, frame)
	compactOK(c.t, err)
	if verifiedFee.Cmp(splitFee) != 0 || len(verified) != 2 {
		c.t.Fatal("native F split proof did not verify both recipients at the actual fee")
	}
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(frame.FullBytes()))
	if len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != native {
		c.t.Fatal("native F split must consume the actual mature R:0")
	}
	if len(tx.TxOut) != 2 || tx.TxOut[0].SAssets == nil || tx.TxOut[1].SAssets == nil {
		c.t.Fatal("native F split failed to create both actual private outputs")
	}
	_, fields, ok := tx.NativeXAPFields()
	if !ok {
		c.t.Fatal("native F split lost its signed transparent header")
	}
	result.splitFee = splitFee
	result.splitOuts = [2]snwire.OutPoint{{Hash: frame.TxID(), Index: 0}, {Hash: frame.TxID(), Index: 1}}
	result.splitSource = txcore.FullNativePrevious{ID: envelope.OutPoint{Hash: envelope.TxID(frame.TxID()), Index: 0},
		Birth: nv.Context, HostTxID: envelope.TxID(frame.TxID()).String(), Carrier: bytes.Clone(frame.FullBytes()),
		Base: bytes.Clone(frame.BaseBytes()), Slots: maps.Clone(c.network.Slots)}
	result.splitOutputs = [2]*snwire.TxOut{tx.TxOut[0], tx.TxOut[1]}
	for i, test := range []struct {
		key, wrong *xapsdk.PersonalKeys
		to         txcore.Recipient
		business   int64
		gas        *big.Int
	}{{firstKeys, secondKeys, firstRecipient, 50, gasFirst}, {secondKeys, firstKeys, secondRecipient, 75, gasSecond}} {
		lock, err := snwire.ExtractNativeXAPFullLock(tx.TxOut[i].PkScript)
		compactOK(c.t, err)
		recovery := txcore.DevNativeFToFRecoveryFields{Previous: prior.NativeOutput, Index: uint32(i),
			Output: txcore.DevNativeFToFOutput{Commitment: lock, Recovery: tx.TxOut[i].SAssets.Recovery, SpendChain: c.chain(1)}, TxData: fields}
		if _, err := txcore.OpenDevNativeFToFReceived(nv, recovery, c.network.Budget.Bytes,
			test.wrong.ViewSecret, test.to.OwnerRoot); err == nil {
			c.t.Fatal("unrelated wallet opened the native F split output", i)
		}
		opened, err := txcore.OpenDevNativeFToFReceived(nv, recovery, c.network.Budget.Bytes,
			test.key.ViewSecret, test.to.OwnerRoot)
		compactOK(c.t, err)
		if opened.Index != uint32(i) || opened.Recipient != test.to || len(opened.Assets) != 2 ||
			!ethSNFullBasket(nv, opened, terms.Ticker, big.NewInt(test.business), test.gas) {
			c.t.Fatal("native F split recipient did not decrypt its exact business and GAS allocation", i)
		}
		defer clear(opened.Seed[:])
		result.splitPrior[i], err = verified[i].DetachedSuccessorAt(envelope.OutPoint{Hash: envelope.TxID(frame.TxID()), Index: uint32(i)})
		if err != nil {
			c.t.Fatal("native F split output was not bound to its actual physical successor", i, err)
		}
	}
	mintFrame, mintCtx := nativeMintDraft(c, tx, terms.Ticker)
	mintTx, _, err := snwire.ParseNativeXAPSpendBase(mintFrame.BaseBytes(), mintCtx, snwire.TxVersion, c.network.Budget.Bytes)
	compactOK(c.t, err)
	// Preserve the Full witness shape so the candidate reaches the explicit
	// mint prohibition before the transfer proof is even considered.
	mintTx.TxIn[0].Witness = tx.TxIn[0].Witness
	rejected, err := snwire.EncodeNativeXAPSpendFull(mintTx, mintCtx, snwire.TxVersion, c.network.Budget.Bytes)
	compactOK(c.t, err)
	stock.rejectNativeMint(rejected.FullBytes(), terms.Ticker, snwire.PrivacyModeFull)
	c.t.Logf("XAP lifecycle F: source, registration and 50/75 split checked at ETH H+128, broadcasting %s fee=%s GAS_A=%s GAS_B=%s", frame.TxID(), gas, gasFirst, gasSecond)
	c.etBroadcast(c.chain(1), frame.FullBytes(), frame.TxID().String())
	result.split = stock.mine(tx, int(child.height), child.hash)
	result.spent = result.split
	result.nativeStages = append(result.nativeStages, ethSNFullNativeStage{block: result.split,
		id: envelope.OutPoint{Hash: envelope.TxID(frame.TxID()), Index: 0}, input: envelope.OutPoint{Hash: envelope.TxID(native.Hash), Index: native.Index},
		fee: splitFee, target: c.chain(1), business: big.NewInt(125), gas: gasRemaining})
	result.splitOuts = [2]snwire.OutPoint{{Hash: frame.TxID(), Index: 0}, {Hash: frame.TxID(), Index: 1}}
	stock.runFullRoutes(&result, seed)
	return result
}

func (r ethSNFullResult) check(c *compactLive, cut indexapi.Query, finalSpent bool) error {
	btc := c.chain(0)
	d, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: cut, Name: r.ticker, TickerOnly: true, Chain: &btc}, c.network)
	if err != nil {
		return err
	}
	if d.Origin.HostTxID != r.deployment.HostTxID || d.Issued == nil || d.Issued.Cmp(big.NewInt(125)) != 0 {
		return fmt.Errorf("F issuance for %s changed at final cut: %v", r.ticker, d.Issued)
	}

	if cut.ExpectedView == nil || r.fee == nil || len(r.nativeStages) != 5 || len(r.hostStages) != 6 ||
		len(r.finalOutputs) != 2 || len(r.registrations) != 2 || len(r.carrier) == 0 {
		return errors.New("F final ledger cut lacks the complete two-branch route evidence")
	}
	page, ok := nativeTD3Page(c, cut, c.chain(2), r.host.block.Height, r.host.block.Hash)
	if !ok {
		return indexapi.ErrChanged
	}
	if page.TotalFee != r.fee.String() || page.Fee != nil || len(page.Actions) != 1 ||
		page.Actions[0].TxID != r.original.Hash.String() || !bytes.Equal(page.Actions[0].Base, r.base) ||
		!bytes.Equal(page.Actions[0].Envelope, r.carrier) {
		return fmt.Errorf("initial ETH F H=%s P=%s changed its source action or exact fee", r.host.hash, r.original)
	}
	if !ethSNFullOriginAt(c, cut, c.chain(2), r.original.Hash.String(), r.host.hash, r.host.block) {
		return indexapi.ErrChanged
	}
	if !nativeTD3InputOnChain(c, cut, c.chain(2), []string{r.previous.String()}, []bool{true}) {
		return indexapi.ErrChanged
	}
	if !ethSNFullActionAt(c, cut, c.chain(1), r.r.txid.String(), r.r) {
		return indexapi.ErrChanged
	}
	initial, err := c.client.TransactionStatus(c.ctx, c.chain(2), r.host.hash)
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
		return err
	}
	if err != nil {
		return fmt.Errorf("initial ETH F H=%s status: %w", r.host.hash, err)
	}
	if initial.View == nil || !initial.View.Equal(*cut.ExpectedView) || initial.HostState != "mined" ||
		initial.XAPState != "accepted" || initial.Block == nil || *initial.Block != r.host.block ||
		len(initial.Actions) != 1 || initial.Actions[0].State != "accepted" || initial.Actions[0].Index != 0 ||
		initial.Actions[0].TxID != r.original.Hash.String() || !bytes.Equal(initial.Actions[0].Base, r.base) ||
		!bytes.Equal(initial.Actions[0].Envelope, r.carrier) ||
		!slices.Equal(initial.Actions[0].Inputs, []string{r.previous.String()}) ||
		!slices.Equal(initial.Actions[0].SUTXOIDs, []string{r.original.String()}) {
		return fmt.Errorf("initial ETH F H=%s did not preserve its exact accepted H/P/input/output", r.host.hash)
	}
	position, err := sutxo.BirthPosition(r.host.block.Height, uint64(r.host.slot))
	if err != nil {
		return err
	}
	if page.Actions[0].Position != strconv.FormatUint(position, 10) {
		return fmt.Errorf("initial ETH F P=%s moved from its actual host slot %d", r.original, r.host.slot)
	}

	for _, stage := range r.nativeStages {
		if !ethSNFullActionAt(c, cut, c.chain(1), stage.id.Hash.String(), stage.block) {
			return indexapi.ErrChanged
		}
		p, ready := nativeTD3Page(c, cut, c.chain(1), stage.block.height, stage.block.hash.String())
		if !ready {
			return indexapi.ErrChanged
		}
		if p.Fee != nil || p.TotalFee != "0" || len(p.Actions) != 0 {
			return fmt.Errorf("native F action %s leaked a second compact action or protocol fee", stage.id)
		}
		if !nativeTD3InputOnChain(c, cut, c.chain(1), []string{stage.input.String()}, []bool{true}) {
			return indexapi.ErrChanged
		}
	}

	for _, reg := range r.registrations {
		if reg.host == "" || reg.id == "" || reg.block.height == 0 {
			return errors.New("F route registration lost its exact source H or SatoshiNet coordinates")
		}
		p, ready := nativeTD3Page(c, cut, c.chain(1), reg.block.height, reg.block.hash.String())
		if !ready {
			return indexapi.ErrChanged
		}
		if p.Fee != nil || p.TotalFee != "0" || len(p.Actions) != 0 {
			return fmt.Errorf("F registration R=%s created a compact action or protocol fee", reg.id)
		}
		if reg.nativeOutput && !ethSNFullActionAt(c, cut, c.chain(1), reg.id, reg.block) {
			return indexapi.ErrChanged
		}
	}

	for _, stage := range r.hostStages {
		status, err := c.client.TransactionStatus(c.ctx, stage.chain, stage.host)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
			return err
		}
		if err != nil {
			return fmt.Errorf("host F H=%s status: %w", stage.host, err)
		}
		if status.View == nil || !status.View.Equal(*cut.ExpectedView) || status.HostState != "mined" ||
			status.XAPState != "accepted" || status.Block == nil || *status.Block != stage.block ||
			len(status.Actions) != 1 || status.Actions[0].State != "accepted" || status.Actions[0].Index != stage.carrier ||
			status.Actions[0].TxID != stage.txid || !bytes.Equal(status.Actions[0].Base, stage.base) ||
			!bytes.Equal(status.Actions[0].Envelope, stage.data) ||
			!slices.Equal(status.Actions[0].Inputs, []string{stage.input.String()}) ||
			!slices.Equal(status.Actions[0].SUTXOIDs, []string{stage.output.String()}) {
			return fmt.Errorf("host F H=%s did not preserve its exact accepted H/P/input/output", stage.host)
		}
		if !ethSNFullOriginAt(c, cut, stage.chain, stage.txid, stage.host, stage.block) {
			return indexapi.ErrChanged
		}
		p, ready := nativeTD3Page(c, cut, stage.chain, stage.block.Height, stage.block.Hash)
		if !ready {
			return indexapi.ErrChanged
		}
		pos, err := sutxo.BirthPosition(stage.block.Height, uint64(stage.slot))
		if err != nil {
			return err
		}
		if p.Fee != nil || p.TotalFee != stage.fee.String() || len(p.Actions) != 1 ||
			p.Actions[0].TxID != stage.txid || p.Actions[0].Position != strconv.FormatUint(pos, 10) ||
			!bytes.Equal(p.Actions[0].Base, stage.base) || !bytes.Equal(p.Actions[0].Envelope, stage.data) {
			return fmt.Errorf("host F H=%s P=%s changed its exact block action or fee", stage.host, stage.output)
		}
		if !nativeTD3InputOnChain(c, cut, stage.inputChain, []string{stage.input.String()}, []bool{true}) {
			return indexapi.ErrChanged
		}
		var reg ethSNFullRegStage
		hasReg := false
		for _, candidate := range r.registrations {
			if candidate.host == stage.host {
				reg, hasReg = candidate, true
				break
			}
		}
		needsReg := stage.target == c.chain(1) || stage.chain == c.chain(0) && stage.target == c.chain(2)
		if needsReg != hasReg || hasReg && reg.nativeOutput != (stage.target == c.chain(1)) {
			return fmt.Errorf("host F H=%s has unexpected registration presence for target chain %d", stage.host, stage.target)
		}
		if stage.chain == c.chain(0) {
			if _, err := checkBTCFullReceipts(c, cut, stage, reg); err != nil {
				return fmt.Errorf("BTC F H=%s public receipt: %w", stage.host, err)
			}
		} else if stage.chain != c.chain(2) {
			return fmt.Errorf("unsupported F host chain %d", stage.chain)
		}
		if stage.inputChain != c.chain(0) && stage.inputChain != c.chain(2) {
			return fmt.Errorf("host F H=%s has invalid input execution chain %d", stage.host, stage.inputChain)
		}
	}

	var businessTotal, gasTotal, feeTotal big.Int
	feeTotal.Set(r.fee)
	for _, stage := range r.nativeStages {
		if stage.fee == nil || stage.business == nil || stage.gas == nil {
			return errors.New("native F route omitted its verified fee or basket amounts")
		}
		feeTotal.Add(&feeTotal, stage.fee)
	}
	for _, stage := range r.hostStages {
		if stage.fee == nil || stage.business == nil || stage.gas == nil {
			return errors.New("host F route omitted its verified fee or basket amounts")
		}
		feeTotal.Add(&feeTotal, stage.fee)
	}
	if r.finalOutputs[0].chain != c.chain(0) || r.finalOutputs[1].chain != c.chain(2) ||
		r.finalOutputs[0].business.Cmp(big.NewInt(50)) != 0 || r.finalOutputs[1].business.Cmp(big.NewInt(75)) != 0 {
		return errors.New("F route final recipients do not retain the exact 50/75 business split")
	}
	for _, out := range r.finalOutputs {
		businessTotal.Add(&businessTotal, out.business)
		gasTotal.Add(&gasTotal, out.gas)
		if !nativeTD3InputOnChain(c, cut, out.chain, []string{out.id.String()}, []bool{finalSpent}) {
			return indexapi.ErrChanged
		}
	}
	if businessTotal.Cmp(big.NewInt(125)) != 0 || gasTotal.Cmp(new(big.Int).Sub(c.etFixtureGas(ethSNFullGas), &feeTotal)) != 0 {
		return fmt.Errorf("F route final balances business=%s GAS=%s; fees=%s", &businessTotal, &gasTotal, &feeTotal)
	}
	c.t.Logf("XAP lifecycle F final: BTC P=%s business=%s GAS=%s; ETH P=%s business=%s GAS=%s; total GAS=%s fees=%s",
		r.finalOutputs[0].id, r.finalOutputs[0].business, r.finalOutputs[0].gas,
		r.finalOutputs[1].id, r.finalOutputs[1].business, r.finalOutputs[1].gas, &gasTotal, &feeTotal)
	return nil
}
