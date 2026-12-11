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
	"os"
	"slices"
	"strconv"
	"strings"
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
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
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
	anchor                    *snwire.NativeXAPFrame
	carrier                   uint32
	bonded, change, original  envelope.OutPoint
	fee, exportGas, changeGas *big.Int
	precision                 uint8
	feeSat                    int64
}

type nativeTMintTarget struct {
	terms asset.PublicDeployTerms
	host  string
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
	ctx := c.network.Policy.Instance()
	funding := []xapsdk.BitcoinFeeInput{mint}
	var status indexapi.Status
	var facts xapsdk.BitcoinPublicDeployInputFacts
	// The actual source may publish a new effective revision between these
	// read-only calls. Reacquire one complete cut before creating any bytes.
	c.boundaryWait(func() bool {
		status, err = c.client.Status(c.ctx)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if !status.Ready {
			return false
		}
		if status.Identity.Instance != c.instance || len(status.Identity.Hosts) != 2 {
			c.t.Fatal("native T funding needs the actual pinned two-host indexer identity")
		}
		facts, err = c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView},
			c.network, base, funding, []envelope.OutPoint{id}, c.signer)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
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
	body := txcore.TieredTransfer{Context: ctx, Inputs: []envelope.TxIn{{PreviousOutPoint: id, Sequence: base.TxIn[0].Sequence}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: c.chain(0), PublicCondition: senderLock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: changeGas}}},
			{Tier: txcore.TierTransparent, SpendChain: c.chain(1), PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: exportGas}}},
		}, Fee: fee, ExtraFee: new(big.Int)}
	const carrier = 1
	signed, walletTerms, err := c.client.SignBitcoinGasExport(c.ctx, indexapi.Query{Scope: indexapi.Live, ExpectedView: &facts.Snapshot}, c.network,
		c.signer, base, body, []uint64{1, 0}, funding, feeSat)
	compactOK(c.t, err)
	h, w := signed.TxHash(), signed.WitnessHash()
	mixed, err := txcore.ReadBTCMixedTransfer(signed, carrier, ctx, h, c.network.Budget.Bytes)
	compactOK(c.t, err)
	baseBefore, idBefore, routesBefore, err := mixed.ReconstructTransparentBase(nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(baseBefore) == 0 || idBefore == (envelope.TxID{}) || idBefore != mixed.TxID() || len(routesBefore) != 2 {
		c.t.Fatal("signed BTC host must independently reconstruct the canonical shared Base and P")
	}
	terms, err := mixed.VerifyTransparentSource(view, []txcore.BTCMixedTransparentPrevious{{Record: input, PkScript: senderLock, Physical: true}},
		map[envelope.OutPoint]bool{id: true}, c.network.Budget)
	compactOK(c.t, err)
	if walletTerms.TxID != terms.TxID || !bytes.Equal(walletTerms.Base, terms.Base) || idBefore != terms.TxID || !bytes.Equal(baseBefore, terms.Base) || routesBefore[1].ID != terms.Outputs[1].ID {
		c.t.Fatal("source validation changed the intrinsic transaction identity")
	}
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
	anchor, err := xapsdk.BitcoinSatoshiNetAnchor(terms, c.network.Budget.Bytes)
	compactOK(c.t, err)
	return compactTOriginal{instance: c.instance, universe: universe, raw: raw.Bytes(), payload: terms.Payload, lock: lock,
		host: h, witness: w, anchor: anchor, carrier: carrier, bonded: id, change: change, original: original,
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
	request, ack, proposalMagic := "XTR1", "XTA1", "XTP1"
	if os.Getenv(compactNativeMMode) == "1" {
		request, ack, proposalMagic = "XMR1", "XMA1", "XMP1"
	}
	copy(header[:4], request)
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
	width, magic := 73, ack
	if op == 3 || op == 15 {
		width, magic = 77, proposalMagic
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
	if op == 3 || op == 15 {
		size := binary.BigEndian.Uint32(reply[73:77])
		limit := uint32(4096 + sncommon.MaxPOSApprovalSignatureSize + 2)
		if op == 15 {
			limit = snwire.MaxBlockPayload
		}
		if size <= 2 || size > limit {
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
	_, p, outs, err := mixed.ReconstructTransparentBase(map[string]uint8{"gas": o.precision}, budget)
	compactOK(c.t, err)
	if p != o.original.Hash || len(outs) != 2 || !outs[0].Physical || outs[0].ID != o.change || outs[1].Physical || outs[1].ID != o.original ||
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
	frame := o.anchor
	if frame == nil || frame.TxID() == (snhash.Hash{}) || frame.TxID() != frame.WitnessID() || frame.TxID().String() == o.original.Hash.String() {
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
		x.RegistrationVout == nil || *x.RegistrationVout != 0 || x.RegistrationBlockHash != block.String() || x.RegistrationParentHash != parent.String() ||
		x.RegistrationHeight != nativeMRegister || x.RegistrationTxIndex != 1 || x.ConfirmationBlockHash != confirm ||
		len(x.SourceSpends) != 1 || x.SourceSpends[0].TxID != o.bonded.Hash.String() || x.SourceSpends[0].Vout != o.bonded.Index ||
		uint64(x.SourceTipHeight) != e.Height || x.SourceTipHash != e.Hash {
		c.t.Fatal("actual T receipt changed H/W, P:1, R:0, exact bond or approved child")
	}
}

func nativeTSourcePublications(c *compactLive, q indexapi.Query, o compactTOriginal, block indexapi.TransactionBlock, base []byte) bool {
	c.t.Helper()
	ids := []string{o.change.String(), o.original.String()}
	for i, id := range ids {
		p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if !p.Current || p.Chain != c.chain(0) || p.Block != block || p.HostTxID != o.host.String() ||
			p.TxID != o.original.Hash.String() || p.Output != uint32(i) || !slices.Equal(p.SUTXOIDs, ids) ||
			!bytes.Equal(p.Envelope, o.payload) || !bytes.Equal(p.Base, base) {
			c.t.Fatalf("BTC output %s differs from its original publication", id)
		}
	}
	return true
}

func nativeTSettlement(c *compactLive, o compactTOriginal, e chainindex.Evidence, btc indexapi.Frontier,
	r, block snhash.Hash, sn indexapi.Frontier) bool {
	c.t.Helper()
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	b, bok := status.LiveView.Tip(c.chain(0))
	s, sok := status.LiveView.Tip(c.chain(1))
	if !status.Ready || status.Identity.Instance != o.instance || !bok || !sok || b != btc || s != sn {
		return false
	}
	stableBTC, _ := status.StableView.Tip(c.chain(0))
	if btc.Height >= int64(e.Height)+nativeMBTCDepth && stableBTC.Height < int64(e.Height) {
		return false
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	retry := func(err error) bool {
		return errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady)
	}
	held, err := c.client.TransactionStatus(c.ctx, e.Chain, o.host.String())
	if retry(err) || err == nil && (held.View == nil || !held.View.Equal(status.LiveView)) {
		return false
	}
	compactOK(c.t, err)
	ids := []string{o.change.String(), o.original.String()}
	if held.HostState != "mined" || held.XAPState != "accepted" || held.Block == nil || held.Block.Hash != e.Hash ||
		held.Block.Height != e.Height || len(held.Actions) != 1 {
		c.t.Fatalf("BTC original at H: host=%s action=%s block=%v", held.HostState, held.XAPState, held.Block)
	}
	a := held.Actions[0]
	if a.State != "accepted" || a.Index != o.carrier || a.TxID != o.original.Hash.String() ||
		!bytes.Equal(a.Envelope, o.payload) || !slices.Equal(a.Inputs, []string{o.bonded.String()}) || !slices.Equal(a.SUTXOIDs, ids) {
		c.t.Fatal("BTC source links differ from the signed original")
	}
	if !nativeTSourcePublications(c, q, o, *held.Block, a.Base) {
		return false
	}
	page, ok := nativeTD3Page(c, q, e.Chain, e.Height, e.Hash)
	if !ok {
		return false
	}
	pos, err := sutxo.BirthPosition(e.Height, 1)
	compactOK(c.t, err)
	if len(page.Actions) != 1 || page.Actions[0].TxID != a.TxID || page.Actions[0].Position != fmt.Sprint(pos) ||
		!bytes.Equal(page.Actions[0].Envelope, o.payload) || page.Fee != nil || page.TotalFee != o.fee.String() {
		c.t.Fatalf("BTC original block has %d actions and fee %s, want one action and fee %s", len(page.Actions), page.TotalFee, o.fee)
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: e.Chain, IDs: []string{o.bonded.String()}})
	if retry(err) {
		return false
	}
	compactOK(c.t, err)
	if len(spent.Items) != 1 || spent.Items[0].ID != o.bonded.String() || !spent.Items[0].Spent ||
		stableBTC.Height >= int64(e.Height) && !spent.Items[0].StableSpent {
		c.t.Fatal("BTC original did not debit its input at H")
	}
	for h := int64(nativeMRegister); h <= sn.Height; h++ {
		hash := block.String()
		if h == nativeMChild {
			hash = sn.Hash
		}
		p, ok := nativeTD3Page(c, q, c.chain(1), uint64(h), hash)
		if !ok {
			return false
		}
		if len(p.Actions) != 0 || p.Fee != nil || p.TotalFee != "0" {
			c.t.Fatal("registration or child charged a second protocol fee or published a legacy action")
		}
	}
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: r.String()})
	if retry(err) {
		return false
	}
	registered := block != (snhash.Hash{})
	if registered {
		compactOK(c.t, err)
		if origin.Chain != c.chain(1) || origin.HostTxID != r.String() || origin.Block.Hash != block.String() || origin.Block.Height != nativeMRegister {
			c.t.Fatal("wallet resolved a registration outside its actual source block")
		}
	} else if !errors.Is(err, indexapi.ErrNotFound) {
		c.t.Fatalf("registration before R: %v", err)
	}
	out, err := c.client.AnchorOutput(c.ctx, q, e.Chain, o.host.String(), snwire.OutPoint{Hash: r})
	if errors.Is(err, indexapi.ErrChanged) {
		return false
	}
	if !registered {
		if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("wallet output before R: %v", err)
		}
		return true
	}
	if btc.Height < int64(e.Height)+nativeMBTCDepth || sn.Height < nativeMChild {
		if !errors.Is(err, indexapi.ErrNotReady) {
			c.t.Fatalf("wallet output before both H+6 and R+1: %v", err)
		}
		return true
	}
	compactOK(c.t, err)
	if out == nil || out.Value != 0 || !bytes.Equal(out.PkScript, o.lock) || len(out.Assets) != 1 ||
		out.Assets[0].Name != (snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"}) ||
		out.Assets[0].Amount.Precision != int(o.precision) || out.Assets[0].Amount.Value.Cmp(o.exportGas) != 0 {
		c.t.Fatal("mature R:0 differs from the signed BTC payee or GAS amount")
	}
	return true
}

func (c *compactLive) nativeTWrongBTCDeploy(f xapsdk.BitcoinFeeInput) (string, string, string) {
	c.t.Helper()
	wrong := asset.PublicDeployTerms{Ticker: "snwrong", Precision: 3, Supply: big.NewInt(12345),
		MintAmount: big.NewInt(12345), MintChain: c.chain(1)}
	valid := wrong
	valid.MintChain = c.chain(0)
	base, previous, id := c.etFundedBase(f)
	inputs := []xapsdk.BitcoinFeeInput{f}
	ids := []envelope.OutPoint{id}
	q := c.etQuery()
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, q, c.network, base, inputs, ids, c.signer)
	compactOK(c.t, err)
	p := facts.Previous[0]
	fee, err := facts.TermsView.Policy.QuoteTiered(envelope.Deploy, c.chain(0), facts.TermsView.Height, ids,
		compactBTCETHFeeInput(p), []txcore.TieredFeeRecord{{Tier: p.Output.Tier, SpendChain: p.Output.SpendChain, Entries: 1}}, new(big.Int))
	compactOK(c.t, err)
	change := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: c.chain(0), PublicCondition: p.Output.PublicCondition,
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: new(big.Int).Sub(p.Output.PublicAssets[0].Amount, fee)}}}
	vout := uint32(0)
	if _, err := xapsdk.BuildRegtestBitcoinPublicDeploy(base, wrong, facts.TermsView, c.network.Budget, facts.Previous,
		&change, &vout, c.signer, inputs, facts.Snapshot, facts.HostFacts, compactETFeeSat); err == nil ||
		!strings.Contains(err.Error(), "mint chain must be Bitcoin or Ethereum") {
		c.t.Fatalf("normal BTC DEPLOY builder did not refuse SatoshiNet MintChain: %v", err)
	}
	draft, err := xapsdk.BuildRegtestBitcoinPublicDeploy(base, valid, facts.TermsView, c.network.Budget, facts.Previous,
		&change, &vout, c.signer, inputs, facts.Snapshot, facts.HostFacts, compactETFeeSat)
	compactOK(c.t, err)
	carrier := -1
	for i, out := range draft.TxOut {
		if out == nil {
			c.t.Fatal("normal BTC DEPLOY template has a nil output")
		}
		pushes, pushErr := btcscript.PushedData(out.PkScript)
		if pushErr != nil || len(pushes) != 1 || !envelope.Recognized(pushes[0]) {
			continue
		}
		if carrier >= 0 {
			c.t.Fatal("normal deploy template has multiple XAP carriers")
		}
		carrier = i
		e, err := envelope.Decode(pushes[0], c.network.Budget.Bytes)
		compactOK(c.t, err)
		if e.Operation != envelope.Deploy || len(e.Authorization) != 0 || len(e.Proofs) != 0 {
			c.t.Fatal("wrong-chain test must begin with an ordinary BTC DEPLOY carrier")
		}
		inner, routes, err := envelope.DecodeTransactionPrefix(e.Data, c.network.Budget.Bytes)
		compactOK(c.t, err)
		if inner.Context.Chain != c.chain(0) || inner.LockTime != 0 || len(inner.Data) < 2 ||
			!bytes.Equal(inner.Data[len(inner.Data)-2:], []byte{0, 2}) {
			c.t.Fatal("valid BTC DEPLOY terms lack the expected final Bitcoin MintChain tag")
		}
		inner.Data[len(inner.Data)-2], inner.Data[len(inner.Data)-1] = 1, 2
		body, err := inner.Bytes(c.network.Budget.Bytes)
		compactOK(c.t, err)
		body = append(body, routes...)
		e.Data = body
		payload, err := envelope.Encode(e, c.network.Budget.Bytes)
		compactOK(c.t, err)
		if _, err := txcore.ParseBTCPublicDeploy(e, c.network.Budget.Bytes); err == nil ||
			!strings.Contains(err.Error(), "mint chain must be Bitcoin or Ethereum") {
			c.t.Fatalf("mutated carrier did not encode an invalid SatoshiNet MintChain: %v", err)
		}
		script, err := btcscript.NewScriptBuilder().AddOp(btcscript.OP_RETURN).AddFullData(payload).Script()
		compactOK(c.t, err)
		out.PkScript = script
	}
	if carrier < 0 {
		c.t.Fatal("normal BTC DEPLOY template lacks its XAP carrier")
	}
	signed := c.signETFunder(draft, previous, id)
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	if q.ExpectedView == nil || !q.ExpectedView.Equal(facts.Snapshot) {
		c.t.Fatal("wrong-chain DEPLOY funding view changed before broadcast")
	}
	host := signed.TxHash().String()
	c.etBroadcast(c.chain(0), raw.Bytes(), host)
	block := c.mineBTC(host)
	c.waitHeads()
	if !bytes.Equal(c.etRawBitcoin(host), raw.Bytes()) {
		c.t.Fatal("Bitcoin did not retain the exact signed wrong-chain DEPLOY bytes")
	}
	return host, id.String(), block
}

func (c *compactLive) nativeTCheckWrongBTCDeploy(host, input, block string) {
	c.t.Helper()
	result, err := c.client.TransactionStatus(c.ctx, c.chain(0), host)
	compactOK(c.t, err)
	if result.HostState != "mined" || result.Block == nil || result.Block.Hash != block || result.XAPState != "rejected" ||
		len(result.Actions) != 1 || result.Actions[0].State != "rejected" || len(result.Actions[0].SUTXOIDs) != 0 {
		c.t.Fatalf("wrong-chain BTC DEPLOY was not mined and rejected without XAP outputs: %+v", result)
	}
	btc := c.chain(0)
	_, err = c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: c.etQuery(), Name: "snwrong", TickerOnly: true, Chain: &btc}, c.network)
	if !errors.Is(err, indexapi.ErrNotFound) {
		c.t.Fatalf("wrong-chain BTC DEPLOY became a public definition: %v", err)
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: c.etQuery(), Chain: btc, IDs: []string{input}})
	compactOK(c.t, err)
	if len(spent.Items) != 1 || spent.Items[0].ID != input || !spent.Items[0].Spent || !spent.Items[0].StableSpent {
		c.t.Fatalf("rejected BTC DEPLOY did not stably burn its actual XAP GAS input: %+v", spent.Items)
	}
	var coin any
	id, err := indexapi.ParseOutPoint(input)
	compactOK(c.t, err)
	regtestRPC(c.t, c.btc, "gettxout", []any{id.Hash.String(), id.Index, true}, false, &coin)
	if coin != nil {
		c.t.Fatal("rejected BTC DEPLOY's actual Bitcoin GAS input remains physically unspent")
	}
	c.t.Logf("XAP_NATIVE_T_BAD_BTC_DEPLOY_REJECTED host=%s gas_input=%s block=%s physical_input_spent=true", host, input, block)
}

func (c *compactLive) runCompactNativeT(boot, core *nativeMNode, warm snhash.Hash, bootstrap snbtcec.SerializedKey,
	btcGenesis string, universe [32]byte, d3 string, observe nativeTD3Read, rollback func(snhash.Hash, snhash.Hash, int) (*nativeMNode, *nativeMNode), peer *compactLive) map[string]any {
	// Keep setup failures at their orchestration stage in the owned log.
	c.t.Log("XAP_NATIVE_T_STAGE: source_setup")
	_, _, a := nativeMSNBlock(c.t, boot, nativeMWarmHeight, warm.String())
	_, _, b := nativeMSNBlock(c.t, core, nativeMWarmHeight, warm.String())
	if !bytes.Equal(a, b) {
		c.t.Fatal("native T stock nodes do not share the exact h31 warm-up block")
	}
	p, err := chainreader.NewSatoshiNetNativeTProfile(chainreader.HostConfig{Chain: c.chain(1), Network: "regtest",
		Genesis: snparams.RegressionNetParams.GenesisHash.String(), ActivationHeight: 0}, nativeMBridge, snwire.TxVersion, bootstrap, universe)
	compactOK(c.t, err)
	bridge := nativeTPlain(c, boot, core, p, nativeMBridge, warm, snhash.Hash{})
	c.waitHeads()
	var funds []nativeTD3Coin
	if d3 != "" && d3 != "local" {
		if observe == nil {
			c.t.Fatal("native T D3 has no actual typed binding observer")
		}
		funds = nativeTD3Fund(c, btcGenesis, true)
	}
	c.t.Log("XAP_NATIVE_T_STAGE: fixed_gas")
	var mint xapsdk.BitcoinFeeInput
	var gasRef string
	var mintTarget nativeTMintTarget
	if d3 == "" || d3 == "local" {
		mints, ref := nativeMFixedGasBatches(c, 3)
		mint, gasRef = mints[0], ref
		badHost, badInput, badBlock := c.nativeTWrongBTCDeploy(mints[1])
		mintTarget.terms = asset.PublicDeployTerms{Ticker: "mintctl", Precision: 3, Supply: big.NewInt(12345),
			MintAmount: big.NewInt(12345), MintChain: c.chain(0)}
		mintTarget.host = c.etDeployBusiness(mints[2], mintTarget.terms, false)
		c.nativeTCheckWrongBTCDeploy(badHost, badInput, badBlock)
	} else {
		mint, gasRef = nativeMFixedGas(c)
	}
	c.t.Log("XAP_NATIVE_T_STAGE: source_original")
	o := c.prepareNativeTOriginal(mint, universe)
	c.etBroadcast(c.chain(0), o.raw, o.host.String())
	hash := c.mineBTC(o.host.String())
	c.waitHeads()
	origin, txs := nativeMBTCBlock(c, btcGenesis, c.tip(0), hash)
	c.t.Log("XAP_NATIVE_T_STAGE: source_anchor")
	r, expected := nativeTAnchor(c, o, origin, txs)
	birth := indexapi.Frontier{Height: int64(origin.Height), Hash: hash}
	c.boundaryWait(func() bool {
		return nativeTSettlement(c, o, origin, birth, r, snhash.Hash{}, indexapi.Frontier{Height: nativeMBridge, Hash: bridge.String()})
	})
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
		return nativeTSettlement(c, o, origin, birth, r, block, indexapi.Frontier{Height: nativeMRegister, Hash: block.String()})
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
	mature := indexapi.Frontier{Height: int64(origin.Height) + nativeMBTCDepth, Hash: btcParent}
	c.boundaryWait(func() bool {
		return nativeTSettlement(c, o, origin, mature, r, block, indexapi.Frontier{Height: nativeMRegister, Hash: block.String()})
	})
	child := nativeTPlain(c, boot, core, p, nativeMChild, block, r)
	for _, n := range nodes {
		nativeTReceipt(c, n, o, origin, r, block, bridge, child)
	}
	c.boundaryWait(func() bool {
		return nativeTSettlement(c, o, origin, mature, r, block, indexapi.Frontier{Height: nativeMChild, Hash: child.String()})
	})
	report := map[string]any{"instance": o.instance, "bitcoin_host": o.host.String(), "bitcoin_witness": o.witness.String(),
		"bitcoin_block": origin.Hash, "bitcoin_h_plus_6": btcParent, "original": o.original.String(), "bitcoin_bond": o.bonded.String(),
		"satoshinet_bridge": bridge.String(), "satoshinet_registration": r.String() + ":0", "satoshinet_r_block": block.String(),
		"satoshinet_r_plus_1": child.String(), "btc_xap_fee": o.fee.String(), "btc_miner_fee_sat": o.feeSat,
		"btc_physical_change": o.change.String(), "btc_original_change_gas": o.changeGas.String(),
		"source_debit_at_h_before_registration": true, "wallet_waits_for_both_maturities": true}
	if d3 != "" && d3 != "local" {
		nativeTD3Run(c, d3, observe, boot, core, p, o, origin, gasRef, anchor, bridge, block, child, funds, report)
	} else {
		c.nativeTLocalPoolSpend(boot, core, anchor, o, gasRef, child, report, rollback, mintTarget, peer)
		report["d3_profile_enabled"] = d3 == "local"
	}
	return report
}

// Submit a signed canonical MINT to both nodes as a policy denial case.
func (c *compactLive) nativeTRejectMint(boot, core *nativeMNode, prev *snwire.TxOut, id snwire.OutPoint,
	o compactTOriginal, target nativeTMintTarget, gasFact snscript.NativeXAPRegisteredAsset,
	ctx snwire.NativeXAPContext, report map[string]any) {
	c.t.Helper()
	if target.host == "" || target.terms.Ticker == "" || target.terms.MintChain != c.chain(0) {
		c.t.Fatal("native mint denial needs the actual accepted BTC deployment")
	}
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	btc := c.chain(0)
	deploy, err := c.client.ResolvePublicDeployment(c.ctx,
		indexapi.NameRequest{Query: q, Name: target.terms.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	if deploy.Origin.HostTxID != target.host || deploy.Issued == nil || deploy.Issued.Sign() != 0 ||
		deploy.Terms.MintChain != btc || deploy.Terms.MintAmount.Cmp(target.terms.MintAmount) != 0 {
		c.t.Fatal("native mint target is not the accepted, unissued BTC definition")
	}
	height := uint64(nativeMChild + 1)
	rates, err := amount.FeeRatesAt(c.chain(1), height)
	compactOK(c.t, err)
	quote := rates.NewFee()
	compactOK(c.t, quote.Add(amount.FeeTransparent, true))
	compactOK(c.t, quote.Add(amount.FeeTransparent, false))
	fee, err := quote.Quote(o.precision, rates.Mint, new(big.Int))
	compactOK(c.t, err)
	change := prev.Assets.Clone()
	if len(change) != 1 || change[0].Name.Ticker != "gas" || change[0].Amount.Value == nil {
		c.t.Fatal("native mint candidate requires the actual single GAS R:0 input")
	}
	change[0].Amount.Value = new(big.Int).Sub(change[0].Amount.Value, fee)
	if change[0].Amount.Value.Sign() <= 0 {
		c.t.Fatal("native mint candidate has insufficient actual GAS")
	}
	recipient, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(nativeMRecvSub + 1))
	compactOK(c.t, err)
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: {Output: prev,
		Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{prev.Assets[0].Name: gasFact}}}
	inputs := []*snwire.TxIn{snwire.NewTxIn(&id, nil, nil)}
	const cap = indexapi.MaxSignedTransactionBytes
	ref, err := asset.NewRef(0, deploy.Origin.Block.Height, deploy.TxIndex)
	compactOK(c.t, err)
	keys, err := xapsdk.DerivePersonalKeys(c.root, nativeMRecvSub, ctx.Universe)
	compactOK(c.t, err)
	defer keys.Clear()
	mint := xapsdk.MintRequest{Query: q, Ref: ref, Chain: c.chain(1)}
	if _, err := c.client.PrepareMint(c.ctx, keys, mint, c.network, nil, nil); !errors.Is(err, asset.ErrMintChain) {
		c.t.Fatalf("wallet accepted or misclassified SatoshiNet mint: %v", err)
	}
	mintName := snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: deploy.Terms.Ticker}
	basket := append(change.Clone(), snwire.AssetInfo{Name: mintName,
		Amount: assetcommon.Decimal{Precision: int(deploy.Terms.Precision), Value: new(big.Int).Set(deploy.Terms.MintAmount)}})
	base, err := snwire.NewNativeXAPTransparentSpendBase(ctx, snwire.TxVersion, inputs,
		[]*snwire.TxOut{snwire.NewTxOut(0, basket, recipient)}, []byte(deploy.Terms.Ticker), 0, cap)
	compactOK(c.t, err)
	owner, err := xapsdk.NewHostWallet(c.root, nativeMRecvSub)
	compactOK(c.t, err)
	full, err := owner.SignNativeXAPTransparent(base, ctx, previous, snscript.SigHashDefault, cap)
	compactOK(c.t, err)
	if full.TxID() == id.Hash {
		c.t.Fatal("signed native MINT candidate reused its input identity")
	}
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, cap)
	compactOK(c.t, err)
	_, data, native := tx.NativeXAPFields()
	if !native || string(data) != deploy.Terms.Ticker {
		c.t.Fatal("signed candidate does not carry the canonical native MINT ticker")
	}
	const rejectionMessage = "TX rejected: native XAP minting is not allowed on SatoshiNet"
	for _, node := range []*nativeMNode{boot, core} {
		var accepted string
		failure := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction",
			[]any{hex.EncodeToString(full.FullBytes())}, false, &accepted)
		if failure == nil || accepted != "" || failure.Code != -25 || failure.Message != rejectionMessage {
			c.t.Fatalf("node did not reject canonical MINT by policy: code=%v message=%v result=%s", failure, accepted, node.endpoint)
		}
		var pool []string
		regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pool)
		if slices.Contains(pool, full.TxID().String()) {
			c.t.Fatal("rejected native MINT entered a node mempool")
		}
		nativeTD3CheckR(c, node, id.Hash, true)
		nativeTD3CheckR(c, node, full.TxID(), false)
	}
	after, err := c.client.ResolvePublicDeployment(c.ctx,
		indexapi.NameRequest{Query: q, Name: target.terms.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	if after.Issued == nil || after.Issued.Cmp(deploy.Issued) != 0 || after.Issued.Sign() != 0 {
		c.t.Fatal("rejected native MINT changed the accepted BTC deployment's cumulative issuance")
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(1),
		IDs: []string{id.Hash.String() + ":0", full.TxID().String() + ":0"}})
	compactOK(c.t, err)
	if len(spent.Items) != 2 || spent.Items[0].ID != id.Hash.String()+":0" || spent.Items[0].Spent ||
		spent.Items[1].ID != full.TxID().String()+":0" || spent.Items[1].Spent {
		c.t.Fatal("rejected native MINT changed the indexed R:0 or created a spent candidate output")
	}
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: full.TxID().String()})
	if !errors.Is(err, indexapi.ErrNotFound) {
		c.t.Fatalf("rejected native MINT acquired an accepted Indexer origin: %+v %v", origin, err)
	}
	report["native_mint_rejected_txid"] = full.TxID().String()
	report["native_mint_rejected_code"] = -25
	report["native_mint_rejected_message"] = rejectionMessage
	report["native_mint_target_host"] = target.host
	report["native_mint_target_issued_before"] = deploy.Issued.String()
	report["native_mint_target_issued_after"] = after.Issued.String()
	report["native_mint_input_unspent"] = true
	report["native_mint_absent_from_both_pools"] = true
	c.t.Logf("XAP_NATIVE_T_MINT_REJECTED txid=%s code=-25 target=%s issued=0", full.TxID(), target.terms.Ticker)
}

// The ordinary miner is triggered separately; normal transfers use RPC/indexer submission.
func (c *compactLive) nativeTLocalPoolSpend(boot, core *nativeMNode, anchor *snwire.MsgTx, o compactTOriginal, gasRef string, parent snhash.Hash, report map[string]any, rollback func(snhash.Hash, snhash.Hash, int) (*nativeMNode, *nativeMNode), target nativeTMintTarget, peer *compactLive) {
	c.waitNativeFPeer(peer)
	c.t.Helper()
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	ref, err := indexapi.DecimalUint(gasRef)
	compactOK(c.t, err)
	terms, reply, err := c.client.CompactPublicDeploymentView(c.ctx, q, c.chain(0), []asset.Ref{asset.Ref(ref)}, c.network)
	compactOK(c.t, err)
	dep, ok := terms.NativeDeployments["gas"]
	if !ok || !reply.View.Equal(status.LiveView) {
		c.t.Fatal("missing actual GAS deployment")
	}
	gasFact := snscript.NativeXAPRegisteredAsset{Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: dep.HostTxID}, Precision: o.precision}
	id := snwire.OutPoint{Hash: anchor.TxHash()}
	prev, err := c.client.AnchorOutput(c.ctx, q, c.chain(0), o.host.String(), id)
	compactOK(c.t, err)
	actual := anchor.TxOut[0]
	if prev == nil || prev.Value != actual.Value || prev.SAssets != nil || !prev.Assets.Equal(actual.Assets) ||
		!bytes.Equal(prev.PkScript, actual.PkScript) {
		c.t.Fatal("wallet funding differs from the confirmed registration output")
	}
	ctx := snwire.NativeXAPContext{Universe: o.universe, ExecChain: [2]byte{1, 2}}
	const cap = indexapi.MaxSignedTransactionBytes
	if target.host == "" {
		c.t.Fatal("native T local transfer fixture lacks the real BTC deployment target")
	}
	c.nativeTRejectMint(boot, core, prev, id, o, target, gasFact, ctx, report)
	// The second transaction spends the actual first transaction's output,
	// and therefore exercises indexed local birth authority, not Anchor replay.
	for step := 0; step < 2; step++ {
		c.t.Log("XAP_NATIVE_T_STAGE: construct")
		height := nativeMChild + 1 + step
		rates, err := amount.FeeRatesAt(c.chain(1), uint64(height))
		compactOK(c.t, err)
		quote := rates.NewFee()
		compactOK(c.t, quote.Add(amount.FeeTransparent, true))
		compactOK(c.t, quote.Add(amount.FeeTransparent, false))
		fee, err := quote.Quote(o.precision, 0, new(big.Int))
		compactOK(c.t, err)
		out := prev.Assets.Clone()
		out[0].Amount.Value = new(big.Int).Sub(prev.Assets[0].Amount.Value, fee)
		if out[0].Amount.Value.Sign() <= 0 {
			c.t.Fatal("insufficient GAS")
		}
		recipient, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(nativeMRecvSub + uint32(step) + 1))
		compactOK(c.t, err)
		previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: {Output: prev,
			Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{prev.Assets[0].Name: gasFact}}}
		inputs := []*snwire.TxIn{snwire.NewTxIn(&id, nil, nil)}
		base, err := xapsdk.PrepareNativeTransfer(ctx, uint64(height), inputs,
			[]*snwire.TxOut{snwire.NewTxOut(0, out, recipient)}, previous, &gasFact, fee, new(big.Int), 0, cap)
		compactOK(c.t, err)
		owner, err := xapsdk.NewHostWallet(c.root, nativeMRecvSub+uint32(step))
		compactOK(c.t, err)
		full, err := owner.SignNativeXAPTransparent(base, ctx, previous, snscript.SigHashDefault, cap)
		compactOK(c.t, err)
		if step == 0 {
			c.checkNativeSourceReconfirmation("T", []*nativeMNode{boot, core}, o.original.Hash, o.host,
				o.raw, full.FullBytes(), full.TxID(), id.Hash, parent, peer)
		}
		c.t.Log("XAP_NATIVE_T_STAGE: submit_pool")
		var accepted string
		if step == 0 {
			if boot.endpoint != c.sn {
				c.t.Fatal("Indexer-published SatoshiNet endpoint differs from the Bootstrap producer")
			}
			broadcast, err := c.client.BroadcastRaw(c.ctx, c.chain(1), full.FullBytes(), full.TxID().String())
			compactOK(c.t, err)
			if broadcast.Result != "submitted" || broadcast.HostTxID != full.TxID().String() || broadcast.Chain != c.chain(1) {
				c.t.Fatalf("Indexer broadcast changed or did not submit the signed native transfer: %+v", broadcast)
			}
			accepted = broadcast.HostTxID
			var pool []string
			regtestRPC(c.t, boot.endpoint, "getrawmempool", []any{false}, false, &pool)
			if !slices.Contains(pool, full.TxID().String()) {
				c.t.Fatal("Indexer did not submit the exact native transfer to its configured Bootstrap host")
			}
			report["ordinary_native_t_first_broadcast"] = "xap-indexer-to-bootstrap"
		} else {
			regtestRPC(c.t, core.endpoint, "sendrawtransaction", []any{hex.EncodeToString(full.FullBytes())}, false, &accepted)
		}
		if accepted != full.TxID().String() {
			c.t.Fatal("ordinary submission returned wrong TxID")
		}
		c.t.Log("XAP_NATIVE_T_STAGE: mine_pool")
		var block snhash.Hash
		if step == 0 {
			block, _ = nativeTControlFrame(c, boot, 14, height, parent, full.TxID(), snhash.Hash{}, nil)
		} else {
			hash, proposal := nativeTControlFrame(c, core, 15, height, parent, full.TxID(), snhash.Hash{}, nil)
			block, _ = nativeTControlFrame(c, boot, 16, height, parent, full.TxID(), hash, proposal)
		}
		_, msg, raw := nativeMSNBlock(c.t, boot, height, block.String())
		if len(msg.Transactions) != 2 || msg.Transactions[1].TxHash() != full.TxID() || msg.Transactions[1].WitnessHash() != full.WitnessID() {
			c.t.Fatal("ordinary template changed signed transaction")
		}
		c.checkNativeFeePayout(msg, int32(height), 0, fee)
		c.t.Log("XAP_NATIVE_T_STAGE: core_submit")
		var result any
		regtestRPC(c.t, core.endpoint, "submitblock", []any{hex.EncodeToString(raw)}, false, &result)
		if result != nil {
			c.t.Fatalf("Core ordinary submitblock rejected: %v", result)
		}
		_, _, owned := nativeMSNBlock(c.t, core, height, block.String())
		if !bytes.Equal(owned, raw) {
			c.t.Fatal("Core accepted different bytes")
		}
		c.t.Log("XAP_NATIVE_T_STAGE: utxo_check")
		for _, node := range []*nativeMNode{boot, core} {
			nativeTD3CheckR(c, node, id.Hash, false)
			nativeTD3CheckR(c, node, full.TxID(), true)
		}
		c.t.Log("XAP_NATIVE_T_STAGE: indexer")
		c.waitHeads()
		c.waitNativeFPeer(peer)
		status, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
		origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: full.TxID().String()})
		compactOK(c.t, err)
		if origin.Chain != c.chain(1) || origin.Block.Height != uint64(height) || origin.Block.Hash != block.String() || origin.HostTxID != full.TxID().String() {
			c.t.Fatal("indexer did not accept the actual native successor")
		}
		inputID := id.Hash.String() + ":0"
		outputID := full.TxID().String() + ":0"
		spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(1), IDs: []string{inputID, outputID}})
		compactOK(c.t, err)
		if len(spent.Items) != 2 || spent.Items[0].ID != inputID || !spent.Items[0].Spent || spent.Items[1].ID != outputID || spent.Items[1].Spent {
			c.t.Fatal("indexer did not atomically consume previous and create successor")
		}
		prefix := "ordinary_native_t"
		if step != 0 {
			prefix += "_respend"
		}
		report[prefix+"_txid"] = full.TxID().String()
		report[prefix+"_block"] = block.String()
		report[prefix+"_network_gas"] = fee.String()
		if step == 1 {
			// Roll back the actual second native spend on both independently
			// validating nodes. The original R and first spend remain committed.
			c.t.Log("XAP_NATIVE_T_STAGE: rollback")
			if rollback == nil {
				c.t.Fatal("missing owned native T rollback/reopen capability")
			}
			boot, core = rollback(block, parent, height-1)
			for _, node := range []*nativeMNode{core, boot} {
				var best string
				regtestRPC(c.t, node.endpoint, "getbestblockhash", nil, false, &best)
				if best != parent.String() {
					c.t.Fatalf("native rollback returned wrong parent: %s want %s", best, parent)
				}
				nativeTD3CheckR(c, node, id.Hash, true)
				nativeTD3CheckR(c, node, full.TxID(), false)
			}
			// A shortened head alone is not proof of a conflicting canonical
			// suffix. Commit a different real Core/Bootstrap block at the same
			// height before requiring the Indexer to publish the rollback.
			proposed, proposal := nativeTControl(c, core, 3, height, parent, snhash.Hash{}, snhash.Hash{}, nil)
			replacement, _ := nativeTControl(c, boot, 4, height, parent, snhash.Hash{}, proposed, proposal)
			_, plain, replacementRaw := nativeMSNBlock(c.t, boot, height, replacement.String())
			if replacement == block || plain.Header.PrevBlock != parent || len(plain.Transactions) != 1 || !snchain.IsCoinBaseTx(plain.Transactions[0]) || plain.HasNativeXAPTransactions() {
				c.t.Fatal("native T rollback replacement is not a distinct ordinary child")
			}
			nativeMSubmitPlain(c.t, core, height, replacement, replacementRaw)
			c.waitNativeFPeer(peer)
			c.boundaryWait(func() bool {
				status, err := c.client.Status(c.ctx)
				if err != nil || !status.Ready {
					return false
				}
				tip, ok := status.LiveView.Tip(c.chain(1))
				if !ok || tip.Height != int64(height) || tip.Hash != replacement.String() {
					return false
				}
				q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
				_, err = c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: full.TxID().String()})
				if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
					return false
				}
				if !errors.Is(err, indexapi.ErrNotFound) {
					c.t.Fatalf("rolled-back native successor still has an accepted origin: %v", err)
				}
				spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(1), IDs: []string{inputID}})
				if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
					return false
				}
				compactOK(c.t, err)
				if len(spent.Items) != 1 || spent.Items[0].ID != inputID || spent.Items[0].Spent {
					c.t.Fatal("native rollback did not restore indexed predecessor")
				}
				return true
			})
			report["ordinary_native_t_rollback_parent"] = parent.String()
			report["ordinary_native_t_rollback_replacement"] = replacement.String()
			report["ordinary_native_t_rollback_verified"] = true
			// Re-admit the exact same signed bytes, unless the normal
			// disconnect notification already returned them to the mempool.
			var pool []string
			regtestRPC(c.t, core.endpoint, "getrawmempool", []any{false}, false, &pool)
			if !slices.Contains(pool, full.TxID().String()) {
				var accepted string
				c.boundaryWait(func() bool {
					failure := regtestRPCOutcome(c.t, core.endpoint, "sendrawtransaction", []any{hex.EncodeToString(full.FullBytes())}, false, &accepted)
					if failure == nil {
						return true
					}
					// Indexer publication can advance between the last query and
					// the node's pinned parent checks. Retry only that typed
					// availability rejection; do not ignore a validation error.
					if failure.Code == -25 && strings.Contains(failure.Message, "xap_index_view_changed") {
						return false
					}
					c.t.Fatalf("native rollback re-admission rejected: %d %s", failure.Code, failure.Message)
					return false
				})
				if accepted != full.TxID().String() {
					c.t.Fatal("native rollback re-admission changed TxID")
				}
			}
			var raw string
			regtestRPC(c.t, core.endpoint, "getrawtransaction", []any{full.TxID().String(), 0}, false, &raw)
			if raw != hex.EncodeToString(full.FullBytes()) {
				c.t.Fatal("native rollback re-admission changed signed Full")
			}
			report["ordinary_native_t_rollback_readmitted"] = true
			c.t.Log("XAP_NATIVE_T_STAGE: rollback_complete")
		}
		parent = block
		id = snwire.OutPoint{Hash: full.TxID()}
		prev = msg.Transactions[1].TxOut[0]
		c.t.Log("XAP_NATIVE_T_STAGE: complete")
	}
}
