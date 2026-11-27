package xap_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"path/filepath"
	"strings"

	"github.com/btcsuite/btcd/btcutil/psbt"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	ethcommon "github.com/ethereum/go-ethereum/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// compactBTCETHOriginal is the signed Bitcoin transaction, not proof that it
// was mined or registered. The ETH leg keeps the original virtual P:n; the
// optional BTC change in this fixture is a separate physical H:0.
type compactBTCETHOriginal struct {
	instance        string
	universe        [32]byte
	raw, payload    []byte
	hostID, witness envelope.TxID
	carrier         uint32
	local, imported envelope.OutPoint
	predecessor     envelope.OutPoint
	ethLock         []byte
	ethGas          *big.Int
}

// compactBTCETHFeeInput carries the one input already authenticated by the
// SDK's mature, unspent short-Gas-MINT check, not an invented ledger record.
type compactBTCETHFeeInput txcore.SemiPrevious

func (p compactBTCETHFeeInput) ResolveTieredFeeInput(id envelope.OutPoint) (txcore.TieredFeeRecord, error) {
	if p.ID != id {
		return txcore.TieredFeeRecord{}, indexapi.ErrRequest
	}
	return txcore.TieredFeeRecord{Tier: p.Output.Tier, SpendChain: p.Output.SpendChain, Entries: len(p.Output.PublicAssets)}, nil
}

// prepareBTCETHCombinedOriginal uses an existing actual fixed Gas MINT from
// this session. Its caller owns the earlier funding, issuance and confirmations;
// this step only prepares and signs H, without broadcasting or advancing a tip.
func (c *compactLive) prepareBTCETHCombinedOriginal(mint xapsdk.BitcoinFeeInput, feeSat int64, ethGas *big.Int) compactBTCETHOriginal {
	c.t.Helper()
	btc, eth := uint32(sncommon.DevXAPBTCChain), uint32(sncommon.DevXAPETHChain)
	if c.client == nil || c.signer == nil || c.network.Policy == nil || c.chain(0) != btc || c.chain(1) != uint32(sncommon.DevXAPSNChain) ||
		c.chain(2) != eth || c.ethID.ChainID != "0x539" || !ethcommon.IsHexAddress(c.ethAddress) ||
		ethGas == nil || ethGas.Sign() <= 0 || feeSat <= 0 || len(mint.PreviousTransaction) > indexapi.MaxBytes {
		c.t.Fatal("combined fixture requires an owned BTC/SN/Geth regtest session and positive reviewed amounts")
	}
	previous := btcwire.NewMsgTx(2)
	r := bytes.NewReader(mint.PreviousTransaction)
	compactOK(c.t, previous.Deserialize(r))
	if r.Len() != 0 || uint64(mint.OutputIndex) >= uint64(len(previous.TxOut)) {
		c.t.Fatal("fixed Gas MINT original or native vout missing")
	}
	prev := previous.TxOut[mint.OutputIndex]
	if prev.Value <= feeSat || !btcscript.IsPayToTaproot(prev.PkScript) {
		c.t.Fatal("fixed Gas MINT cannot fund this native P2TR change and fee")
	}
	id := envelope.OutPoint{Hash: previous.TxHash(), Index: mint.OutputIndex}
	base := btcwire.NewMsgTx(2)
	base.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
	base.AddTxOut(btcwire.NewTxOut(prev.Value-feeSat, bytes.Clone(prev.PkScript)))
	funding := []xapsdk.BitcoinFeeInput{mint}
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	if !status.Ready || status.Identity.Instance != c.instance {
		c.t.Fatal("fixed Gas history is not ready in this session")
	}
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}, c.network,
		base, funding, []envelope.OutPoint{id}, c.signer)
	compactOK(c.t, err)
	input := facts.Previous[0]
	ctx := c.network.Policy.Instance()
	fee, err := facts.TermsView.Policy.QuoteTiered(envelope.Transfer, btc, facts.TermsView.Height, []envelope.OutPoint{id}, compactBTCETHFeeInput(input), []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1},
	}, new(big.Int))
	compactOK(c.t, err)
	ethLock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(ethcommon.HexToAddress(c.ethAddress)))
	compactOK(c.t, err)
	change := new(big.Int).Sub(input.Output.PublicAssets[0].Amount, fee)
	change.Sub(change, ethGas)
	if change.Sign() <= 0 {
		c.t.Fatal("fixed Gas batch must cover the ETH leg, BTC Gas change and quoted XAP fee separately from sats")
	}
	body := txcore.TieredTransfer{Context: ctx, Inputs: []envelope.TxIn{{PreviousOutPoint: envelope.NewLongRef(id), Sequence: base.TxIn[0].Sequence}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: prev.PkScript, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: change}}},
			{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: ethLock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: new(big.Int).Set(ethGas)}}},
		}, Fee: fee, ExtraFee: new(big.Int)}
	unsigned, err := xapsdk.BuildRegtestBitcoinMixedTransparentTransfer(base, ctx, body, []uint64{1, 0}, facts.TermsView.Enabled, c.signer, funding, feeSat, c.network.Budget.Bytes)
	compactOK(c.t, err)
	host := c.signETFunder(unsigned, previous, id)

	h := host.TxHash()
	carrier := uint32(len(base.TxOut))
	parsed, err := txcore.ReadBTCMixedTransfer(host, carrier, ctx, h, c.network.Budget.Bytes)
	compactOK(c.t, err)
	terms, err := parsed.VerifyTransparentSource(facts.TermsView, []txcore.BTCMixedTransparentPrevious{{Record: input, PkScript: prev.PkScript, Physical: true}},
		map[envelope.OutPoint]bool{id: true}, c.network.Budget)
	compactOK(c.t, err)
	physical, virtual := envelope.OutPoint{Hash: h, Index: 0}, envelope.OutPoint{Hash: terms.TxID, Index: 1}
	if terms.HostTxID != h || terms.TxID == h || len(terms.Outputs) != 2 || !terms.Outputs[0].Physical || terms.Outputs[0].ID != physical ||
		terms.Outputs[1].Physical || terms.Outputs[1].ID != virtual || terms.Outputs[1].Descriptor.SpendChain != eth ||
		!bytes.Equal(terms.Outputs[1].Descriptor.PublicCondition, ethLock) || terms.Fee.Cmp(fee) != 0 {
		c.t.Fatal("signed H does not contain the exact H:0 and original P:1 Gas routes")
	}
	for i, want := range []*big.Int{change, ethGas} {
		basket := terms.Outputs[i].Descriptor.PublicAssets
		if len(basket) != 1 || basket[0].Ticker != "gas" || basket[0].Amount.Cmp(want) != 0 {
			c.t.Fatal("signed original has a different Gas amount", i)
		}
	}
	after, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	if !after.Ready || !after.LiveView.Equal(facts.Snapshot) {
		c.t.Fatal("fixed Gas input view changed while signing H")
	}
	var raw bytes.Buffer
	compactOK(c.t, host.Serialize(&raw))
	return compactBTCETHOriginal{instance: c.instance, universe: ctx.Universe, raw: raw.Bytes(), payload: terms.Payload,
		hostID: h, witness: host.WitnessHash(), carrier: carrier, local: terms.Outputs[0].ID, imported: terms.Outputs[1].ID,
		predecessor: terms.Inputs[0], ethLock: terms.Outputs[1].Descriptor.PublicCondition, ethGas: terms.Outputs[1].Descriptor.PublicAssets[0].Amount}
}

// The two external fixture builders do not expose SDK's internal signer.
// Use the existing wallet PSBT signing API and verify the full exact intent.
func (c *compactLive) signETFunder(unsigned, previous *btcwire.MsgTx, id envelope.OutPoint) *btcwire.MsgTx {
	c.t.Helper()
	prev := previous.TxOut[id.Index]
	if len(unsigned.TxIn) != 1 || unsigned.TxIn[0].PreviousOutPoint != id || previous.TxHash() != id.Hash {
		c.t.Fatal("invalid E-T signed funding intent")
	}
	var approved bytes.Buffer
	compactOK(c.t, unsigned.SerializeNoWitness(&approved))
	packet, err := psbt.NewFromUnsignedTx(unsigned)
	compactOK(c.t, err)
	packet.Inputs[0].NonWitnessUtxo, packet.Inputs[0].WitnessUtxo = previous, prev
	signed, err := c.signer.SignBitcoinPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(signed))
	host, err := psbt.Extract(signed)
	compactOK(c.t, err)
	var stripped bytes.Buffer
	compactOK(c.t, host.SerializeNoWitness(&stripped))
	if !bytes.Equal(approved.Bytes(), stripped.Bytes()) || len(host.TxIn[0].Witness) != 1 || len(host.TxIn[0].Witness[0]) != 64 {
		c.t.Fatal("wallet changed the approved Bitcoin intent or lacked a full P2TR DEFAULT witness")
	}
	fetch := btcscript.NewMultiPrevOutFetcher(map[btcwire.OutPoint]*btcwire.TxOut{id: prev})
	vm, err := btcscript.NewEngine(prev.PkScript, host, 0, btcscript.StandardVerifyFlags, nil, btcscript.NewTxSigHashes(host, fetch), prev.Value, fetch)
	compactOK(c.t, err)
	compactOK(c.t, vm.Execute())
	return host
}

// compactBTCETHSourceEnv is a pure binding for the existing two child processes.
// The same session must supply the authenticated indexer identity (or its exact
// offline manifest) and a short socket inside its private 0700 directory. No
// listener, new daemon, release flag, mock source or global env change is made.
func (c *compactLive) compactBTCETHSourceEnv(id indexapi.Identity, socket string) (indexerEnv, nodeEnv string) {
	c.t.Helper()
	compactOK(c.t, id.Validate())
	btc, sn, eth := uint32(sncommon.DevXAPBTCChain), uint32(sncommon.DevXAPSNChain), uint32(sncommon.DevXAPETHChain)
	genesis := btcparams.RegressionNetParams.GenesisHash.String()
	want := []string{genesis, snparams.RegressionNetParams.GenesisHash.String(), strings.TrimPrefix(c.ethID.Genesis, "0x")}
	budget, slots, fp, _, err := id.Binding()
	compactOK(c.t, err)
	if c.network.Policy == nil || c.ethID.ChainID != "0x539" || len(id.Hosts) != 3 || len(slots) != 3 ||
		id.IssuanceChain != btc || id.Universe != indexapi.Hex(c.network.Policy.Instance().Universe) ||
		(c.instance != "" && id.Instance != c.instance) || budget != c.network.Budget ||
		!filepath.IsAbs(socket) || filepath.Clean(socket) != socket || filepath.Dir(socket) == socket {
		c.t.Fatal("combined source identity does not match this isolated fixture")
	}
	policyFP, err := c.network.Policy.Fingerprint()
	compactOK(c.t, err)
	if fp != policyFP {
		c.t.Fatal("combined source Gas policy differs from this fixture")
	}
	for n, chain := range []uint32{btc, sn, eth} {
		if host := id.Hosts[n]; host.Chain != chain || host.Network != "regtest" || host.Genesis != want[n] || slots[byte(n)] != chain || c.chain(byte(n)) != chain {
			c.t.Fatal("combined source chain/genesis differs from this fixture", chain)
		}
	}
	bind, err := json.Marshal(struct {
		Socket         string `json:"socket"`
		Instance       string `json:"instance"`
		BitcoinGenesis string `json:"bitcoin_genesis"`
		Universe       string `json:"universe"`
	}{socket, id.Instance, genesis, id.Universe})
	compactOK(c.t, err)
	return "XAP_DEV_ASCEND_SOCKET=" + socket, "SATOSHINET_RPCTEST_XAP_COMBINED=" + string(bind)
}

// registration is deliberately constructible before confirmation, for the
// negative no-source case. Constructing the stock metadata does not admit it.
func (o compactBTCETHOriginal) registration() (*snwire.MsgTx, error) {
	if o.hostID == (envelope.TxID{}) || len(o.ethLock) != 21 || o.ethLock[0] != 1 {
		return nil, fmt.Errorf("missing original BTC host or Ethereum EOA lock")
	}
	locator, err := hex.DecodeString(o.hostID.String()) // stock locator uses display order
	if err != nil {
		return nil, err
	}
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{0, byte(sncommon.DevXAPBTCChain)}, locator...))
	if err != nil {
		return nil, err
	}
	descend, err := sncommon.DescendD3Script(sncommon.DescendD3Payload{Destination: sncommon.DevXAPETHChain, Kind: sncommon.DescendD3XAP, PayScript: o.ethLock})
	if err != nil {
		return nil, err
	}
	r := snwire.NewMsgTx(snwire.TxVersion)
	in := snwire.NewTxIn(&snwire.OutPoint{Index: snwire.AnchorTxOutIndex}, ascend, nil)
	in.Sequence = snwire.AnchorTxOutIndex
	r.AddTxIn(in)
	r.AddTxOut(snwire.NewTxOut(0, nil, descend))
	if !sncommon.IsDevBTCETHCombinedMetadata(r) {
		return nil, fmt.Errorf("R differs from the stock zero-fee ASCEND/D3 profile")
	}
	return r, nil
}

// submitBTCETHCombinedRegistration is called after the existing BTC control
// has mined H and the actual XAP indexer observes it waiting for R. It verifies
// H/W and the original slot against Bitcoin Core and submits R through the
// existing authenticated SatoshiNet mempool RPC; it does not mine or credit it.
// The caller uses the returned original BTC slot when checking the receipt.
func (c *compactLive) submitBTCETHCombinedRegistration(o compactBTCETHOriginal, height uint64, hash string) (*snwire.MsgTx, uint32) {
	c.t.Helper()
	if height == 0 || c.client == nil || c.network.Policy == nil || o.instance != c.instance || o.universe != c.network.Policy.Instance().Universe {
		c.t.Fatal("BTC original belongs to a different session or is not confirmed")
	}
	var atHeight, blockHex string
	regtestRPC(c.t, c.btc, "getblockhash", []any{height}, false, &atHeight)
	if atHeight != hash {
		c.t.Fatal("BTC source block has left the owned canonical chain")
	}
	regtestRPC(c.t, c.btc, "getblock", []any{hash, 0}, false, &blockHex)
	blockRaw, err := hex.DecodeString(blockHex)
	compactOK(c.t, err)
	reader := bytes.NewReader(blockRaw)
	var block btcwire.MsgBlock
	compactOK(c.t, block.Deserialize(reader))
	if reader.Len() != 0 || block.BlockHash().String() != hash {
		c.t.Fatal("BTC block does not match the observed canonical block")
	}
	var slot uint32
	for i, tx := range block.Transactions {
		if tx.TxHash() != o.hostID {
			continue
		}
		var actual bytes.Buffer
		compactOK(c.t, tx.Serialize(&actual))
		if i == 0 || slot != 0 || tx.WitnessHash() != o.witness || !bytes.Equal(actual.Bytes(), o.raw) {
			c.t.Fatal("canonical BTC slot does not contain the exact signed H/W")
		}
		slot = uint32(i)
	}
	if slot == 0 {
		c.t.Fatal("exact H/W is missing from the canonical BTC block")
	}
	view, err := c.etBTCMixedStatus(o)
	compactOK(c.t, err)
	if view.HostState != "mined" || view.Block == nil || view.Block.Height != height || view.Block.Hash != hash || view.XAPState != "pending" || len(view.Actions) != 1 {
		c.t.Fatal("expected the actual mined original to await registration, without applying effects")
	}
	a := view.Actions[0]
	if a.Index != o.carrier || a.State != "pending" || a.Reason != "awaiting_source" || a.TxID != "" || len(a.SUTXOIDs) != 0 || !bytes.Equal(a.Envelope, o.payload) {
		c.t.Fatal("pending XAP projection does not match the signed H or has premature output IDs")
	}
	regtestRPC(c.t, c.btc, "getblockhash", []any{height}, false, &atHeight)
	if atHeight != hash {
		c.t.Fatal("BTC original detached before SatoshiNet submission")
	}
	r, err := o.registration()
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, r.Serialize(&raw))
	var regID string
	regtestRPC(c.t, c.sn, "sendrawtransaction", []any{hex.EncodeToString(raw.Bytes()), false}, false, &regID)
	if regID != r.TxHash().String() || r.WitnessHash() != r.TxHash() {
		c.t.Fatal("SatoshiNet did not return the exact zero-witness R")
	}
	return r, slot
}
