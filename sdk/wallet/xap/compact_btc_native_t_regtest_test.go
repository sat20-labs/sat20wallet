//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strconv"
	"time"

	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	assetcommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

type compactTOriginal struct {
	instance                  string
	universe                  [32]byte
	raw, payload, lock        []byte
	host, witness             envelope.TxID
	carrier                   uint32
	bonded, change, original  envelope.OutPoint
	fee, exportGas, changeGas *big.Int
	precision                 uint8
	feeSat                    int64
}

// Convert whole GAS units independently of the protocol fee quote.
func d3GasUnits(n int64, precision uint8) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(precision)), nil))
}

// Author and sign the actual proofless T original over one already-confirmed
// XAP bond, not a fixture balance or an unsigned host ID.
func (c *compactLive) prepareNativeTOriginal(mint xapsdk.BitcoinFeeInput, universe [32]byte) compactTOriginal {
	c.t.Helper()
	const feeSat = compactETFeeSat
	if !c.nativeT || c.client == nil || c.root == nil || c.signer == nil || c.instance == "" || c.network.Policy == nil ||
		c.chain(0) != 2 || c.chain(1) != 258 || len(c.network.Slots) != 2 || c.network.Policy.Instance() != (envelope.Context{Universe: universe, Chain: 2}) ||
		mint.OutputIndex != 0 || len(mint.PreviousTransaction) == 0 || len(mint.PreviousTransaction) > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("native T requires the owned two-host fixture and mature fixed Gas MINT")
	}
	var previous btcwire.MsgTx
	r := bytes.NewReader(mint.PreviousTransaction)
	compactOK(c.t, previous.Deserialize(r))
	if r.Len() != 0 || !previous.HasWitness() || len(previous.TxOut) == 0 || previous.TxOut[0] == nil {
		c.t.Fatal("missing literal witnessed Gas MINT:0")
	}
	id := envelope.OutPoint{Hash: previous.TxHash(), Index: mint.OutputIndex}
	if !bytes.Equal(c.etRawBitcoin(id.Hash.String()), mint.PreviousTransaction) {
		c.t.Fatal("the bonded prevout is not the exact Gas MINT read from Bitcoin")
	}
	prev := previous.TxOut[0]
	sender, receiver := c.root.GetPubKeyByIndex(3), c.root.GetPubKeyByIndex(4)
	if sender == nil || receiver == nil || !bytes.Equal(c.signer.PublicKey(), sender.SerializeCompressed()) || prev.Value < 100_000+feeSat {
		c.t.Fatal("native T original has no actual source wallet, recipient or positive Bitcoin change")
	}
	senderLock, err := satwallet.GetP2TRpkScript(sender)
	compactOK(c.t, err)
	lock, err := satwallet.GetP2TRpkScript(receiver)
	compactOK(c.t, err)
	if !bytes.Equal(prev.PkScript, senderLock) || !btcscript.IsPayToTaproot(lock) || bytes.Equal(lock, senderLock) {
		c.t.Fatal("native T requires the actual source lock and an independent SN P2TR recipient")
	}
	base := btcwire.NewMsgTx(2)
	base.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
	base.AddTxOut(btcwire.NewTxOut(prev.Value-feeSat, senderLock))
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	ctx := c.network.Policy.Instance()
	if !status.Ready || status.Identity.Instance != c.instance || len(status.Identity.Hosts) != 2 {
		c.t.Fatal("native T funding needs the actual pinned two-host indexer identity")
	}
	funding := []xapsdk.BitcoinFeeInput{mint}
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView},
		c.network, base, funding, []envelope.OutPoint{id}, c.signer)
	compactOK(c.t, err)
	view := facts.TermsView
	if !facts.Snapshot.Equal(status.LiveView) || view.Context != ctx || !view.GasReady || !view.Enabled[c.chain(1)] ||
		len(facts.Previous) != 1 || len(facts.HostFacts.Inputs) != 1 {
		c.t.Fatal("native T original lost the authenticated funding/registry cut")
	}
	input, actual := facts.Previous[0], facts.HostFacts.Inputs[0]
	dep, known := view.NativeDeployments["gas"]
	gasAsset, assetOK := view.NativeAssets["gas"]
	if !known || dep.HostChain != c.chain(0) || !assetOK || gasAsset.Key != c.network.Policy.AssetKey() ||
		input.ID != id || input.Context != ctx || input.Output.Tier != txcore.TierTransparent || input.Output.SpendChain != c.chain(0) ||
		!bytes.Equal(input.Output.PublicCondition, senderLock) || len(input.Output.PublicAssets) != 1 ||
		input.Output.PublicAssets[0].Ticker != "gas" || input.Output.PublicAssets[0].Amount == nil ||
		!actual.Unspent || !actual.MempoolSpendsChecked || actual.Coinbase || actual.HostTxID != id.Hash.String() || actual.OutputIndex != id.Index ||
		!bytes.Equal(actual.PkScript, senderLock) || actual.ValueSat != strconv.FormatInt(prev.Value, 10) {
		c.t.Fatal("native T requires its actual spendable physical T Gas predecessor")
	}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, c.chain(0), view.Height, []envelope.OutPoint{id}, compactBTCETHFeeInput(input), []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: c.chain(0), Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: c.chain(1), Entries: 1},
	}, new(big.Int))
	compactOK(c.t, err)
	exportGas := d3GasUnits(1000, gasAsset.Precision)
	changeGas := new(big.Int).Sub(input.Output.PublicAssets[0].Amount, fee)
	changeGas.Sub(changeGas, exportGas)
	if fee.Cmp(d3GasUnits(220, gasAsset.Precision)) != 0 || changeGas.Sign() <= 0 {
		c.t.Fatal("BTC original requires 10+5+5+200 GAS and positive BTC GAS change")
	}
	body := txcore.TieredTransfer{Context: ctx, Inputs: []envelope.TxIn{{PreviousOutPoint: envelope.NewLongRef(id), Sequence: base.TxIn[0].Sequence}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: c.chain(0), PublicCondition: senderLock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: changeGas}}},
			{Tier: txcore.TierTransparent, SpendChain: c.chain(1), PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: exportGas}}},
		}, Fee: fee, ExtraFee: new(big.Int)}
	const carrier = 1
	unsigned, err := xapsdk.BuildRegtestBitcoinMixedTransparentTransfer(base, ctx, body, []uint64{1, 0}, view.Enabled, c.signer, funding, feeSat, c.network.Budget.Bytes)
	compactOK(c.t, err)
	signed := c.signETFunder(unsigned, &previous, id)
	h, w := signed.TxHash(), signed.WitnessHash()
	mixed, err := txcore.ReadBTCMixedTransfer(signed, carrier, ctx, h, c.network.Budget.Bytes)
	compactOK(c.t, err)
	terms, err := mixed.VerifyTransparentSource(view, []txcore.BTCMixedTransparentPrevious{{Record: input, PkScript: senderLock, Physical: true}},
		map[envelope.OutPoint]bool{id: true}, c.network.Budget)
	compactOK(c.t, err)
	change, original := envelope.OutPoint{Hash: h, Index: 0}, envelope.OutPoint{Hash: terms.TxID, Index: 1}
	if h == (envelope.TxID{}) || w == h || w == (envelope.TxID{}) || terms.HostTxID != h || terms.TxID == h || terms.TxID == (envelope.TxID{}) ||
		len(terms.Inputs) != 1 || terms.Inputs[0] != id || len(terms.Outputs) != 2 || !terms.Outputs[0].Physical || terms.Outputs[0].ID != change ||
		terms.Outputs[1].Physical || terms.Outputs[1].ID != original || terms.Outputs[1].Descriptor.SpendChain != c.chain(1) ||
		!bytes.Equal(terms.Outputs[1].Descriptor.PublicCondition, lock) || terms.Fee.Cmp(fee) != 0 {
		c.t.Fatal("signed T original did not carry the exact bound H:0 and P:1 routes")
	}
	for i, want := range []*big.Int{changeGas, exportGas} {
		assets := terms.Outputs[i].Descriptor.PublicAssets
		if len(assets) != 1 || assets[0].Ticker != "gas" || assets[0].Amount.Cmp(want) != 0 {
			c.t.Fatal("signed T original differs from the actual Gas quote", i)
		}
	}
	after, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	if !after.Ready || !after.LiveView.Equal(facts.Snapshot) || !after.StableView.Equal(status.StableView) {
		c.t.Fatal("native T lost its exact source cut while signing")
	}
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	return compactTOriginal{instance: c.instance, universe: universe, raw: raw.Bytes(), payload: terms.Payload, lock: lock,
		host: h, witness: w, carrier: carrier, bonded: id, change: change, original: original,
		fee: fee, exportGas: exportGas, changeGas: changeGas, precision: gasAsset.Precision, feeSat: feeSat}
}

func nativeTControl(c *compactLive, n *nativeMNode, op byte, height int, parent, r, block snhash.Hash, body []byte) (snhash.Hash, []byte) {
	c.t.Helper()
	compactOK(c.t, c.ctx.Err())
	d3 := (op == 7 || op == 8) && height == nativeTD3At && nativeTD3Mode(c.t) != ""
	if n == nil || n.conn == nil || op < 1 || (op > 4 && !d3) || len(body) > snwire.MaxBlockPayload ||
		op == 7 && len(body) > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("invalid owned native T control request")
	}
	return nativeTControlFrame(c, n, op, height, parent, r, block, body)
}

// Only the already validated, separate owner scopes call the shared XTR1
// channel. This has no RPC alternative or new framing for ETH.
func nativeTControlFrame(c *compactLive, n *nativeMNode, op byte, height int, parent, r, block snhash.Hash, body []byte) (snhash.Hash, []byte) {
	c.t.Helper()
	var header [105]byte
	copy(header[:4], "XTR1")
	header[4] = op
	copy(header[5:37], parent[:])
	copy(header[37:69], r[:])
	copy(header[69:101], block[:])
	binary.BigEndian.PutUint32(header[101:], uint32(len(body)))
	deadline := time.Now().Add(65 * time.Second)
	if d, ok := c.ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	compactOK(c.t, n.conn.SetDeadline(deadline))
	written, err := n.conn.Write(append(header[:], body...))
	compactOK(c.t, err)
	if written != len(header)+len(body) {
		c.t.Fatal("incomplete native T control request")
	}
	var reply [77]byte
	width, magic := 73, "XTA1"
	if op == 3 {
		width, magic = 77, "XTP1"
	}
	_, err = io.ReadFull(n.conn, reply[:width])
	compactOK(c.t, err)
	var got, actualR snhash.Hash
	copy(got[:], reply[9:41])
	copy(actualR[:], reply[41:73])
	if string(reply[:4]) != magic || reply[4] != 0 || int(binary.BigEndian.Uint32(reply[5:9])) != height ||
		got == (snhash.Hash{}) || actualR != r || block != (snhash.Hash{}) && got != block {
		c.t.Fatalf("native T op %d did not acknowledge exact height %d; see %s", op, height, n.logPath)
	}
	var proposal []byte
	if op == 3 {
		size := binary.BigEndian.Uint32(reply[73:77])
		if size <= 2 || size > 4096+sncommon.MaxPOSApprovalSignatureSize+2 {
			c.t.Fatal("native T Core returned an invalid signed proposal frame")
		}
		proposal = make([]byte, size)
		_, err = io.ReadFull(n.conn, proposal)
		compactOK(c.t, err)
	}
	compactOK(c.t, n.conn.SetDeadline(time.Time{}))
	return got, proposal
}

func nativeTReadBlock(c *compactLive, n *nativeMNode, p *chainreader.SatoshiNetNativeTProfile, height int,
	parent, hash snhash.Hash, want []chainreader.SatoshiNetBTCMObservation) (*snwire.MsgBlock, []byte) {
	c.t.Helper()
	_, msg, raw := nativeMSNBlock(c.t, n, height, hash.String())
	if msg.Header.PrevBlock != parent {
		c.t.Fatal("native T stock block does not extend the exact parent")
	}
	_, rows, err := p.VerifyObservedHostEvidence(chainindex.Evidence{
		Chain: c.chain(1), Genesis: snparams.RegressionNetParams.GenesisHash.String(), Height: uint64(height), Hash: hash.String(),
		ParentHash: parent.String(), Encoding: "satoshinet-wire", Block: raw,
	})
	compactOK(c.t, err)
	if !slices.Equal(rows, want) {
		c.t.Fatal("approved raw T block did not contain the exact native registration vector")
	}
	return msg, raw
}

func nativeTPlain(c *compactLive, boot, core *nativeMNode, p *chainreader.SatoshiNetNativeTProfile,
	height int, parent, r snhash.Hash) snhash.Hash {
	c.t.Helper()
	proposed, proposal := nativeTControl(c, core, 3, height, parent, r, snhash.Hash{}, nil)
	approved, _ := nativeTControl(c, boot, 4, height, parent, r, proposed, proposal)
	msg, b := nativeTReadBlock(c, boot, p, height, parent, approved, nil)
	if len(msg.Transactions) != 1 || !snchain.IsCoinBaseTx(msg.Transactions[0]) || msg.HasNativeXAPTransactions() {
		c.t.Fatal("native T bridge/successor is not the exact approved ordinary block")
	}
	nativeMSubmitPlain(c.t, core, height, approved, b)
	_, other := nativeTReadBlock(c, core, p, height, parent, approved, nil)
	if !bytes.Equal(other, b) {
		c.t.Fatal("Core did not retain the same approved T fixture block")
	}
	return approved
}

func nativeTAnchor(c *compactLive, o compactTOriginal, e chainindex.Evidence, txs []*btcwire.MsgTx) (snhash.Hash, []byte) {
	c.t.Helper()
	if e.Chain != c.chain(0) || len(txs) != 2 || txs[1].TxHash() != o.host || txs[1].WitnessHash() != o.witness {
		c.t.Fatal("actual Bitcoin H/W is not at the exact confirmed slot")
	}
	var raw bytes.Buffer
	compactOK(c.t, txs[1].Serialize(&raw))
	if !bytes.Equal(raw.Bytes(), o.raw) {
		c.t.Fatal("actual confirmed H has different full witness bytes")
	}
	budget, ctx := c.network.Budget.Bytes, c.network.Policy.Instance()
	mixed, err := txcore.ReadBTCMixedTransfer(txs[1], o.carrier, ctx, o.host, budget)
	compactOK(c.t, err)
	outs := mixed.Outputs()
	if len(outs) != 2 || !outs[0].Physical || outs[0].ID != o.change || outs[1].Physical || outs[1].ID != o.original ||
		!bytes.Equal(mixed.Payload(), o.payload) {
		c.t.Fatal("confirmed original T did not preserve the exact local and virtual rows")
	}
	inner, err := envelope.Decode(mixed.ProofCarrier(), budget)
	compactOK(c.t, err)
	terms, err := txcore.DecodeTieredTransfer(inner.Data, budget)
	compactOK(c.t, err)
	if inner.Operation != envelope.Transfer || len(inner.Proofs) != 0 || len(inner.Authorization) != 0 || terms.Context != ctx || len(terms.Outputs) != 2 {
		c.t.Fatal("confirmed original T body is not the exact proofless tiered layout")
	}
	selected := terms.Outputs[1]
	if selected.Tier != txcore.TierTransparent || selected.SpendChain != c.chain(1) || !bytes.Equal(selected.PublicCondition, o.lock) {
		c.t.Fatal("confirmed original T did not preserve its exact public recipient")
	}
	assets := selected.PublicAssets
	if len(assets) != 1 || assets[0].Ticker != "gas" || assets[0].Amount == nil || assets[0].Amount.Cmp(o.exportGas) != 0 {
		c.t.Fatal("confirmed T carries different target Gas")
	}
	h, err := hex.DecodeString(o.host.String())
	compactOK(c.t, err)
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{byte(envelope.Bitcoin), byte(envelope.Regtest)}, h...))
	compactOK(c.t, err)
	basket := snwire.TxAssets{{Name: snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: assets[0].Ticker},
		Amount: assetcommon.Decimal{Precision: int(o.precision), Value: new(big.Int).Set(assets[0].Amount)}}}
	_, frame, err := snwire.NewNativeXAPBTCInboundTBase(snwire.NativeXAPContext{Universe: o.universe, ExecChain: [2]byte{1, 2}},
		snwire.TxVersion, ascend, selected.PublicCondition, basket, snchain.MaxBlockBaseSize)
	compactOK(c.t, err)
	if frame.TxID() == (snhash.Hash{}) || frame.TxID() != frame.WitnessID() || frame.TxID().String() == o.original.Hash.String() {
		c.t.Fatal("actual T R must be witnessless and distinct from P")
	}
	return frame.TxID(), frame.FullBytes()
}

func nativeTReceipt(c *compactLive, n *nativeMNode, o compactTOriginal, e chainindex.Evidence, r, block, parent, child snhash.Hash) {
	c.t.Helper()
	client, err := rpcclient.New(n.endpoint)
	compactOK(c.t, err)
	raw, err := client.ReadNativeTArchive(c.ctx, rpcclient.NativeFArchiveQuery{
		HostTxID: o.host.String(), SourceInstance: o.instance, SourceGenesis: e.Genesis, Universe: indexapi.Hex(o.universe),
	})
	compactOK(c.t, err)
	var reply snchain.DevBTCNativeTRegistrationRead
	compactOK(c.t, json.Unmarshal(raw, &reply))
	strict, err := json.Marshal(reply)
	compactOK(c.t, err)
	h, tip, confirm := int32(nativeMRegister), block.String(), ""
	if child != (snhash.Hash{}) {
		h, tip, confirm = nativeMChild, child.String(), child.String()
	}
	if !bytes.Equal(raw, strict) || reply.Mode != snchain.DevBTCNativeTRegistrationMode || reply.TipHeight != h || reply.TipHash != tip ||
		reply.SourceInstance != o.instance || reply.SourceGenesis != e.Genesis || reply.Universe != indexapi.Hex(o.universe) || reply.Registration == nil {
		c.t.Fatal("actual node did not return its scoped canonical T receipt")
	}
	x := reply.Registration
	epoch, err := indexapi.ParseID(x.SourceReplayEpoch)
	if err != nil || epoch == ([32]byte{}) || x.OriginChain != uint16(e.Chain) || x.OriginHostTxID != o.host.String() ||
		x.OriginWTxID != o.witness.String() || x.OriginBlockHash != e.Hash || x.OriginParentHash != e.ParentHash || uint64(x.OriginHeight) != e.Height ||
		x.OriginTxIndex != 1 || x.OriginCarrierIndex != o.carrier || x.XAPTxID != o.original.Hash.String() || x.XAPVout != o.original.Index ||
		x.DestinationChain != uint16(c.chain(1)) || x.RegistrationTxID != r.String() || x.RegistrationWTxID != r.String() ||
		x.RegistrationVout != 0 || x.RegistrationBlockHash != block.String() || x.RegistrationParentHash != parent.String() ||
		x.RegistrationHeight != nativeMRegister || x.RegistrationTxIndex != 1 || x.ConfirmationBlockHash != confirm ||
		len(x.SourceSpends) != 1 || x.SourceSpends[0].TxID != o.bonded.Hash.String() || x.SourceSpends[0].Vout != o.bonded.Index ||
		uint64(x.SourceTipHeight) != e.Height || x.SourceTipHash != e.Hash {
		c.t.Fatal("actual T receipt changed H/W, P:1, R:0, exact bond or approved child")
	}
}

func nativeTSettlement(c *compactLive, o compactTOriginal, e chainindex.Evidence, gasRef, btcHash string, btcHeight uint64,
	r, block, child snhash.Hash, settled bool) bool {
	c.t.Helper()
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	b, bok := status.LiveView.Tip(c.chain(0))
	s, sok := status.LiveView.Tip(c.chain(1))
	snHeight, snHash := uint64(nativeMRegister), block.String()
	if child != (snhash.Hash{}) {
		snHeight, snHash = nativeMChild, child.String()
	}
	if !status.Ready || status.Identity.Instance != o.instance || !bok || !sok || b.Height != int64(btcHeight) || b.Hash != btcHash ||
		s.Height != int64(snHeight) || s.Hash != snHash {
		return false
	}
	stableBTC, _ := status.StableView.Tip(c.chain(0))
	if btcHeight == e.Height+nativeMBTCDepth && stableBTC.Height < int64(e.Height) {
		return false // require a retained H, not just the node's height
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	page := func(chain uint32, height uint64, hash string) (indexapi.CompactBlock, bool) {
		res, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: chain, Height: height, BlockHash: hash, Limit: indexapi.MaxItems})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return res, false
		}
		compactOK(c.t, err)
		if !res.Done {
			c.t.Fatal("incomplete exact T block page")
		}
		return res, true
	}
	btcPage, ok := page(c.chain(0), e.Height, e.Hash)
	if !ok {
		return false
	}
	for h := uint64(nativeMRegister); h <= snHeight; h++ {
		hash := block.String()
		if h == nativeMChild {
			hash = snHash
		}
		snPage, ok := page(c.chain(1), h, hash)
		if !ok {
			return false
		}
		if len(snPage.Actions) != 0 || snPage.Fee != nil {
			c.t.Fatal("native T registration/successor emitted an SN fee or a legacy action")
		}
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: e.Chain, IDs: []string{o.bonded.String()}})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if len(spent.Items) != 1 || spent.Items[0].ID != o.bonded.String() {
		c.t.Fatal("missing exact T bond debit state")
	}
	empty := len(btcPage.Actions) == 0 && btcPage.Fee == nil && !spent.Items[0].Spent && !spent.Items[0].StableSpent
	if !settled {
		if !empty {
			c.t.Fatal("native T original settled before both H+6 and actual B+1")
		}
		// TransactionStatus is the legacy physical-only SDK projection. The
		// actual endpoint can describe this mixed wait; bind it to our exact
		// signed H/payload and current view without changing the public SDK.
		request := indexapi.TransactionRequest{HostQuery: indexapi.HostQuery{Instance: o.instance, Chain: e.Chain, Genesis: e.Genesis}, HostTxID: o.host.String()}
		var held indexapi.TransactionResponse
		err := c.etHostedRead("/v1/xap/transaction", request, &held)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		compactOK(c.t, held.Validate(request))
		if held.View == nil || !held.View.Equal(status.LiveView) {
			return false
		}
		if held.HostState != "mined" || held.Block == nil || held.Block.Height != e.Height || held.Block.Hash != e.Hash ||
			held.XAPState != "pending" || len(held.Actions) != 1 || held.Actions[0].Index != o.carrier ||
			held.Actions[0].State != "pending" || held.Actions[0].Reason != "awaiting_source" || !bytes.Equal(held.Actions[0].Envelope, o.payload) ||
			len(held.Actions[0].Inputs) != 0 && !slices.Equal(held.Actions[0].Inputs, []string{o.bonded.String()}) ||
			btcHeight == e.Height+nativeMBTCDepth && !held.Stable {
			c.t.Fatal("the exact native T carrier did not retain its owned source wait before the approved child")
		}
		return nativeFChangePresence(c, q, o.change, false)
	}
	if empty {
		return false
	}
	pos, err := sutxo.BirthPosition(e.Height, 1)
	compactOK(c.t, err)
	if len(btcPage.Actions) != 1 || btcPage.Actions[0].TxID != o.original.Hash.String() || btcPage.Actions[0].Position != fmt.Sprint(pos) ||
		!bytes.Equal(btcPage.Actions[0].Envelope, o.payload) || btcPage.Fee == nil || btcPage.Fee.Amount != o.fee.String() || btcPage.Fee.Ref != gasRef ||
		btcPage.Fee.OriginHeight != e.Height || btcPage.Fee.OriginHash != e.Hash || !spent.Items[0].Spent {
		c.t.Fatal("native T did not settle one exact original action, original fee and bond debit together")
	}
	if !spent.Items[0].StableSpent || !nativeFChangePresence(c, q, o.change, true) {
		return false
	}
	// T creates the actual native R:0; neither it nor original P:1 is an
	// extra note on this effective ledger. Verify against the same view.
	ids := []string{o.original.String(), r.String() + ":0"}
	notes, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{Query: q, IDs: ids})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if len(notes.Items) != 2 || notes.Items[0].ID != ids[0] || notes.Items[1].ID != ids[1] ||
		!errors.Is(notes.Items[0].Error, indexapi.ErrNotFound) || !errors.Is(notes.Items[1].Error, indexapi.ErrNotFound) {
		c.t.Fatal("native T created a virtual P:1 or R:0 legacy note")
	}
	return true
}

func (c *compactLive) runCompactNativeT(boot, core *nativeMNode, warm snhash.Hash, bootstrap snbtcec.SerializedKey,
	btcGenesis string, universe [32]byte, d3 string, observe nativeTD3Read) map[string]any {
	c.t.Helper()
	_, _, a := nativeMSNBlock(c.t, boot, nativeMWarmHeight, warm.String())
	_, _, b := nativeMSNBlock(c.t, core, nativeMWarmHeight, warm.String())
	if !bytes.Equal(a, b) {
		c.t.Fatal("native T stock nodes do not share the exact h31 warm-up block")
	}
	p, err := chainreader.NewSatoshiNetNativeTProfile(chainreader.HostConfig{Chain: c.chain(1), Network: "regtest",
		Genesis: snparams.RegressionNetParams.GenesisHash.String(), ActivationHeight: nativeMBridge}, nativeMBridge, snwire.TxVersion, bootstrap, universe)
	compactOK(c.t, err)
	bridge := nativeTPlain(c, boot, core, p, nativeMBridge, warm, snhash.Hash{})
	c.waitHeads()
	var funds []nativeTD3Coin
	if d3 != "" {
		if observe == nil {
			c.t.Fatal("native T D3 has no actual typed binding observer")
		}
		funds = nativeTD3Fund(c, btcGenesis, true)
	}
	mint, gasRef := nativeMFixedGas(c)
	o := c.prepareNativeTOriginal(mint, universe)
	c.etSendBTC(o.raw, o.host.String())
	hash := c.mineBTC(o.host.String())
	c.waitHeads()
	origin, txs := nativeMBTCBlock(c, btcGenesis, c.tip(0), hash)
	r, expected := nativeTAnchor(c, o, origin, txs)
	block, _ := nativeTControl(c, boot, 1, nativeMRegister, bridge, r, snhash.Hash{}, expected)
	id, err := indexapi.ParseTxID(r.String())
	compactOK(c.t, err)
	want := []chainreader.SatoshiNetBTCMObservation{{TxIndex: 1, Host: o.host, Registration: id}}
	reg, raw := nativeTReadBlock(c, boot, p, nativeMRegister, bridge, block, want)
	if len(reg.Transactions) != 2 || !snchain.IsCoinBaseTx(reg.Transactions[0]) {
		c.t.Fatal("native T R is not in the exact approved slot")
	}
	anchor := reg.Transactions[1]
	if len(anchor.TxOut) != 1 || anchor.TxOut[0] == nil || anchor.TxOut[0].Value != 0 || anchor.TxOut[0].SAssets != nil ||
		!bytes.Equal(anchor.TxOut[0].PkScript, o.lock) || len(anchor.TxOut[0].Assets) != 1 {
		c.t.Fatal("native T R:0 does not match the zero-sat public asset output")
	}
	var exact bytes.Buffer
	compactOK(c.t, anchor.Serialize(&exact))
	if !bytes.Equal(exact.Bytes(), expected) {
		c.t.Fatal("actual R did not preserve the exact T projection")
	}
	nativeTControl(c, core, 2, nativeMRegister, bridge, r, block, raw)
	_, coreB := nativeTReadBlock(c, core, p, nativeMRegister, bridge, block, want)
	if !bytes.Equal(coreB, raw) {
		c.t.Fatal("Core did not independently commit the same T B")
	}
	nodes := []*nativeMNode{boot, core}
	for _, n := range nodes {
		nativeTReceipt(c, n, o, origin, r, block, bridge, snhash.Hash{})
	}
	c.boundaryWait(func() bool {
		return nativeTSettlement(c, o, origin, gasRef, hash, origin.Height, r, block, snhash.Hash{}, false)
	})
	depth := c.etGenerateBTC(nativeMBTCDepth, c.mining)
	btcParent := hash
	for i, next := range depth {
		e, txs := nativeMBTCBlock(c, btcGenesis, origin.Height+uint64(i)+1, next)
		if e.ParentHash != btcParent || len(txs) != 1 {
			c.t.Fatal("H+6 does not extend the actual T Bitcoin original")
		}
		btcParent = next
	}
	for _, n := range nodes {
		nativeTReceipt(c, n, o, origin, r, block, bridge, snhash.Hash{})
	}
	c.boundaryWait(func() bool {
		return nativeTSettlement(c, o, origin, gasRef, btcParent, origin.Height+nativeMBTCDepth, r, block, snhash.Hash{}, false)
	})
	child := nativeTPlain(c, boot, core, p, nativeMChild, block, r)
	for _, n := range nodes {
		nativeTReceipt(c, n, o, origin, r, block, bridge, child)
	}
	c.boundaryWait(func() bool {
		return nativeTSettlement(c, o, origin, gasRef, btcParent, origin.Height+nativeMBTCDepth, r, block, child, true)
	})
	report := map[string]any{"instance": o.instance, "bitcoin_host": o.host.String(), "bitcoin_witness": o.witness.String(),
		"bitcoin_block": origin.Hash, "bitcoin_h_plus_6": btcParent, "original": o.original.String(), "bitcoin_bond": o.bonded.String(),
		"satoshinet_bridge": bridge.String(), "satoshinet_registration": r.String() + ":0", "satoshinet_r_block": block.String(),
		"satoshinet_r_plus_1": child.String(), "btc_xap_fee": o.fee.String(), "btc_miner_fee_sat": o.feeSat,
		"btc_physical_change": o.change.String(), "btc_original_change_gas": o.changeGas.String(),
		"no_btc_effect_at_h_plus_6_without_r_plus_1": true}
	if d3 != "" {
		nativeTD3Run(c, d3, observe, boot, core, p, o, origin, gasRef, anchor, bridge, block, child, funds, report)
	}
	return report
}
