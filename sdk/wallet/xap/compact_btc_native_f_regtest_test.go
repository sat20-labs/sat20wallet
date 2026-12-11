//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// The fixture launcher must supply the already running F sidecar and its two
// owned control connections, the previous real warm-up block, and the same
// caller-provided Creation and wallet capabilities. This layer creates no
// process, control connection, keys, parameter files, or alternative source.
type compactNativeFRun struct {
	rollback         func(block, parent snhash.Hash, height int) (*nativeMNode, *nativeMNode)
	boot, core       *nativeMNode
	coreIndex        *compactLive
	warm             snhash.Hash
	bootstrap        snbtcec.SerializedKey
	pins             *config.BTCFullSourcePins
	sender, receiver *xapsdk.PersonalKeys
	seed             [32]byte
	feeSat           int64
	exportGas        *big.Int
}

// The result contains public provenance only, not an R spendability claim.
type compactNativeFResult struct {
	original                compactBTCNativeFOriginal
	birth, depth            string
	bridge, block, r, child snhash.Hash
	moveProof               string
}

// Identical bounded request shape to the stock fixture transport, but the
// configured F capability must speak F magic. An M reply is never accepted.
func nativeFControl(t *testing.T, ctx context.Context, n *nativeMNode, op byte, height int,
	parent, r, block snhash.Hash, body []byte) (snhash.Hash, []byte) {
	t.Helper()
	compactOK(t, ctx.Err())
	if n == nil || n.conn == nil || (op < 1 || op > 4) && op != 13 && (op < 14 || op > 16) || len(body) > snwire.MaxBlockPayload {
		t.Fatal("invalid owned native F control request")
	}
	var header [105]byte
	copy(header[:4], "XFR1")
	header[4] = op
	copy(header[5:37], parent[:])
	copy(header[37:69], r[:])
	copy(header[69:101], block[:])
	binary.BigEndian.PutUint32(header[101:], uint32(len(body)))
	deadline := time.Now().Add(65 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	compactOK(t, n.conn.SetDeadline(deadline))
	written, err := n.conn.Write(append(header[:], body...))
	compactOK(t, err)
	if written != len(header)+len(body) {
		t.Fatal("incomplete native F request")
	}
	var reply [77]byte
	width, magic := 73, "XFA1"
	if op == 3 || op == 15 {
		width, magic = 77, "XFP1"
	}
	_, err = io.ReadFull(n.conn, reply[:width])
	compactOK(t, err)
	var actual, returnedR snhash.Hash
	copy(actual[:], reply[9:41])
	copy(returnedR[:], reply[41:73])
	if string(reply[:4]) != magic || reply[4] != 0 || int(binary.BigEndian.Uint32(reply[5:9])) != height ||
		actual == (snhash.Hash{}) || returnedR != r || block != (snhash.Hash{}) && actual != block {
		t.Fatalf("native F op %d did not acknowledge exact height %d; see %s", op, height, n.logPath)
	}
	var proposal []byte
	if op == 3 || op == 15 {
		size := binary.BigEndian.Uint32(reply[73:77])
		if size <= 2 || size > snwire.MaxBlockPayload {
			t.Fatal("native F Core returned an invalid signed proposal frame")
		}
		proposal = make([]byte, size)
		_, err = io.ReadFull(n.conn, proposal)
		compactOK(t, err)
	}
	compactOK(t, n.conn.SetDeadline(time.Time{}))
	return actual, proposal
}

// Authenticate the actual readback, including an empty native vector, with
// the independent stock Bootstrap pin and full canonical block bytes.
func nativeFReadBlock(t *testing.T, n *nativeMNode, profile *chainreader.SatoshiNetNativeFProfile,
	height int, parent, block snhash.Hash, want []chainreader.SatoshiNetBTCMObservation) (*snwire.MsgBlock, []byte) {
	t.Helper()
	_, msg, raw := nativeMSNBlock(t, n, height, block.String())
	if msg.Header.PrevBlock != parent {
		t.Fatal("native F stock block does not extend the exact parent")
	}
	_, observed, err := profile.VerifyObservedHostEvidence(chainindex.Evidence{
		Chain: uint32(sncommon.DevXAPSNChain), Genesis: snparams.RegressionNetParams.GenesisHash.String(),
		Height: uint64(height), Hash: block.String(), ParentHash: parent.String(), Encoding: "satoshinet-wire", Block: raw,
	})
	compactOK(t, err)
	if !slices.Equal(observed, want) {
		t.Fatal("approved stock block has a different typed F slot vector")
	}
	return msg, raw
}

func nativeFPlain(c *compactLive, boot, core *nativeMNode, profile *chainreader.SatoshiNetNativeFProfile,
	height int, parent, r snhash.Hash) snhash.Hash {
	c.t.Helper()
	proposed, proposal := nativeFControl(c.t, c.ctx, core, 3, height, parent, r, snhash.Hash{}, nil)
	approved, _ := nativeFControl(c.t, c.ctx, boot, 4, height, parent, r, proposed, proposal)
	msg, raw := nativeFReadBlock(c.t, boot, profile, height, parent, approved, nil)
	if msg.HasNativeXAPTransactions() || len(msg.Transactions) != 1 || !snchain.IsCoinBaseTx(msg.Transactions[0]) {
		c.t.Fatal("F stock bridge/successor is not the exact approved plain block")
	}
	nativeMSubmitPlain(c.t, core, height, approved, raw)
	nativeFReadBlock(c.t, core, profile, height, parent, approved, nil)
	return approved
}

func nativeFAnchor(c *compactLive, o compactBTCNativeFOriginal, e chainindex.Evidence, txs []*btcwire.MsgTx, slot byte) (snhash.Hash, []byte) {
	c.t.Helper()
	if e.Chain != c.chain(0) || len(txs) != 2 || txs[1].TxHash() != o.host || txs[1].WitnessHash() != o.witness {
		c.t.Fatal("real Bitcoin H/W is not present at the exact confirmed slot")
	}
	var signed bytes.Buffer
	compactOK(c.t, txs[1].Serialize(&signed))
	if !bytes.Equal(signed.Bytes(), o.raw) {
		c.t.Fatal("confirmed Bitcoin H has different full witness bytes")
	}
	budget, ctx := c.network.Budget.Bytes, c.network.Policy.Instance()
	mixed, err := txcore.ReadBTCFullCreation(txs[1], o.carrier, ctx, o.host, c.network.Slots, map[string]uint8{"gas": o.gasPrecision}, budget)
	compactOK(c.t, err)
	outs := mixed.Outputs()
	if len(outs) != 2 || !outs[0].Physical || outs[0].ID != o.change || outs[1].Physical || outs[1].ID != o.original ||
		!bytes.Equal(mixed.Payload(), o.payload) {
		c.t.Fatal("confirmed H lost its exact physical change and original P:1")
	}
	proof, err := envelope.Decode(mixed.ProofCarrier(), budget)
	compactOK(c.t, err)
	terms, err := txcore.DecodeTieredTransfer(proof.Data, budget)
	compactOK(c.t, err)
	if len(terms.Outputs) != 2 || len(terms.Recovery) != 1 || terms.Outputs[1].Tier != txcore.TierFullyHidden ||
		terms.Outputs[1].SpendChain != c.chain(1) || terms.Outputs[1].Commitment != o.commitment || terms.Ephemeral != o.ephemeral ||
		terms.Recovery[0].Tag != o.recovery.Tag || !bytes.Equal(terms.Recovery[0].Ciphertext, o.recovery.Ciphertext) {
		c.t.Fatal("confirmed H's original F recovery differs from the signed body")
	}
	h, err := hex.DecodeString(o.host.String()) // ASCEND uses display order, not the control header's order.
	compactOK(c.t, err)
	anchor, err := sncommon.EncodePureXAPAscendScript(append([]byte{0, byte(envelope.Regtest)}, h...))
	compactOK(c.t, err)
	frame, err := snwire.EncodeNativeXAPBTCFullLocalBase(snwire.NativeXAPContext{Universe: o.universe, ExecChain: [2]byte{1, 2}},
		snwire.TxVersion, slot, anchor, snwire.NativeXAPBTCFullOutput{Commitment: o.commitment, Ephemeral: o.ephemeral,
			Ciphertext: o.recovery.Ciphertext, Tag: o.recovery.Tag}, snchain.MaxBlockBaseSize)
	compactOK(c.t, err)
	if frame.TxID() == (snhash.Hash{}) || frame.TxID() != frame.WitnessID() || frame.TxID().String() == o.original.Hash.String() {
		c.t.Fatal("native F does not have a distinct witnessless registration R")
	}
	return frame.TxID(), frame.FullBytes()
}

func nativeFReceipt(c *compactLive, node *nativeMNode, o compactBTCNativeFOriginal, e chainindex.Evidence,
	r, block, parent, child snhash.Hash) {
	c.t.Helper()
	client, err := rpcclient.New(node.endpoint)
	compactOK(c.t, err)
	raw, err := client.ReadNativeFArchive(c.ctx, rpcclient.NativeFArchiveQuery{
		HostTxID: o.host.String(), SourceInstance: o.instance, SourceGenesis: e.Genesis, Universe: indexapi.Hex(o.universe),
	})
	compactOK(c.t, err)
	var reply snchain.DevBTCNativeFRegistrationRead
	compactOK(c.t, json.Unmarshal(raw, &reply))
	canonical, err := json.Marshal(reply)
	compactOK(c.t, err)
	height, tipHash, confirm := int32(nativeMRegister), block.String(), ""
	if child != (snhash.Hash{}) {
		height, tipHash, confirm = nativeMChild, child.String(), child.String()
	}
	if !bytes.Equal(raw, canonical) || reply.Mode != snchain.DevBTCNativeFRegistrationMode || reply.TipHeight != height ||
		reply.TipHash != tipHash || reply.SourceInstance != o.instance || reply.SourceGenesis != e.Genesis ||
		reply.Universe != indexapi.Hex(o.universe) || reply.Registration == nil {
		c.t.Fatal("actual node did not return its scoped canonical F receipt")
	}
	x := reply.Registration
	epoch, epochErr := indexapi.ParseID(x.SourceReplayEpoch)
	if x.OriginChain != uint16(e.Chain) || x.OriginHostTxID != o.host.String() || x.OriginWTxID != o.witness.String() ||
		x.OriginBlockHash != e.Hash || x.OriginParentHash != e.ParentHash || uint64(x.OriginHeight) != e.Height ||
		x.OriginTxIndex != 1 || x.OriginCarrierIndex != o.carrier || x.XAPTxID != o.original.Hash.String() || x.XAPVout != o.original.Index ||
		x.DestinationChain != uint16(sncommon.DevXAPSNChain) || x.RegistrationTxID != r.String() || x.RegistrationWTxID != r.String() ||
		x.RegistrationVout == nil || *x.RegistrationVout != 0 || x.RegistrationBlockHash != block.String() || x.RegistrationParentHash != parent.String() ||
		x.RegistrationHeight != nativeMRegister || x.RegistrationTxIndex != 1 || x.ConfirmationBlockHash != confirm ||
		len(x.SourceSpends) != 1 || x.SourceSpends[0].TxID != o.previous.Hash.String() || x.SourceSpends[0].Vout != o.previous.Index ||
		uint64(x.SourceTipHeight) != e.Height || x.SourceTipHash != e.Hash || epochErr != nil || epoch == ([32]byte{}) {
		c.t.Fatal("actual F receipt changed H/W, P:1, R:0, ordered bonds or its approved child")
	}
}

// The existing endpoint reports a known typed BTC output as unsupported by
// its legacy note schema, and an absent output as not_found. The SDK wrapper
// intentionally rejects the former; read this one exact scoped item directly.
func nativeFChangePresence(c *compactLive, q indexapi.Query, id envelope.OutPoint, settled bool) bool {
	c.t.Helper()
	body, err := json.Marshal(indexapi.IDsRequest{Query: q, IDs: []string{id.String()}})
	compactOK(c.t, err)
	endpoint := "http://" + nativeMLoopback(c.t, c.endpoint) + "/v1/xap/sutxos/query"
	req, err := http.NewRequestWithContext(c.ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	compactOK(c.t, err)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true, DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	compactOK(c.t, err)
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, indexapi.MaxBytes+1))
	compactOK(c.t, err)
	if len(raw) > indexapi.MaxBytes || res.Header.Get("Content-Type") != "application/json" {
		c.t.Fatal("bounded F change lookup did not return a scoped response")
	}
	if res.StatusCode != http.StatusOK {
		var problem indexapi.ErrorResponse
		compactOK(c.t, json.Unmarshal(raw, &problem))
		if res.StatusCode == http.StatusConflict && errors.Is(problem.Error, indexapi.ErrChanged) ||
			res.StatusCode == http.StatusServiceUnavailable && errors.Is(problem.Error, indexapi.ErrNotReady) {
			return false
		}
		c.t.Fatal("actual F change lookup did not observe the expected indexer")
	}
	var result indexapi.SUTXOsResponse
	compactOK(c.t, json.Unmarshal(raw, &result))
	want := indexapi.ErrNotFound
	if settled {
		want = indexapi.ErrUnsupported // actual typed H:0, not a fabricated legacy representation
	}
	if q.ExpectedView == nil || !result.View.Equal(*q.ExpectedView) || len(result.Items) != 1 || result.Items[0].ID != id.String() ||
		!errors.Is(result.Items[0].Error, want) || result.Items[0].SUTXO != nil {
		c.t.Fatal("physical BTC change did not transition at the exact original H:0")
	}
	return true
}

// Compare the accepted Bitcoin debit and both publications at every cut.
func nativeFSettlement(c *compactLive, o compactBTCNativeFOriginal, e chainindex.Evidence, btcHash string,
	btcHeight uint64, r, block, child snhash.Hash) bool {
	c.t.Helper()
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	snHeight, snHash := int64(nativeMBridge), ""
	if block != (snhash.Hash{}) {
		snHeight, snHash = nativeMRegister, block.String()
	}
	if child != (snhash.Hash{}) {
		snHeight, snHash = nativeMChild, child.String()
	}
	btc, btcOK := status.LiveView.Tip(c.chain(0))
	sn, snOK := status.LiveView.Tip(c.chain(1))
	if !status.Ready || status.Identity.Instance != o.instance || !btcOK || !snOK || btc.Height != int64(btcHeight) ||
		btc.Hash != btcHash || sn.Height != snHeight || snHash != "" && sn.Hash != snHash {
		return false
	}
	stableBTC, _ := status.StableView.Tip(c.chain(0))
	if btcHeight == e.Height+nativeMBTCDepth && stableBTC.Height < int64(e.Height) {
		return false
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	retry := func(err error) bool {
		return errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady)
	}
	page := func(chain uint32, height uint64, hash string) (indexapi.CompactBlock, bool) {
		out, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: chain, Height: height, BlockHash: hash, Limit: indexapi.MaxItems})
		if retry(err) {
			return out, false
		}
		compactOK(c.t, err)
		if !out.Done {
			c.t.Fatal("incomplete F compact block response")
		}
		return out, true
	}
	btcPage, ok := page(c.chain(0), e.Height, e.Hash)
	if !ok {
		return false
	}
	for h := int64(nativeMRegister); h <= snHeight; h++ {
		hash := block.String()
		if h == nativeMChild {
			hash = snHash
		}
		snPage, ok := page(c.chain(1), uint64(h), hash)
		if !ok {
			return false
		}
		if len(snPage.Actions) != 0 || snPage.Fee != nil || snPage.TotalFee != "0" {
			c.t.Fatal("native F registration or successor charged a second protocol fee")
		}
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: e.Chain, IDs: []string{o.previous.String()}})
	if retry(err) {
		return false
	}
	compactOK(c.t, err)
	if len(spent.Items) != 1 || spent.Items[0].ID != o.previous.String() || !spent.Items[0].Spent ||
		stableBTC.Height >= int64(e.Height) && !spent.Items[0].StableSpent {
		c.t.Fatal("F original did not debit the exact bonded BTC prevout at H")
	}
	pos, err := sutxo.BirthPosition(e.Height, 1)
	compactOK(c.t, err)
	if len(btcPage.Actions) != 1 || btcPage.Actions[0].TxID != o.original.Hash.String() || btcPage.Actions[0].Position != fmt.Sprint(pos) ||
		!bytes.Equal(btcPage.Actions[0].Envelope, o.payload) || !bytes.Equal(btcPage.Actions[0].Base, o.canonicalBase) ||
		btcPage.Fee != nil || btcPage.TotalFee != o.fee.String() {
		c.t.Fatalf("F original at H: actions=%d fee=%s want=%s", len(btcPage.Actions), btcPage.TotalFee, o.fee)
	}
	ids := []string{o.change.String(), o.original.String()}
	for i, id := range ids {
		publication, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id})
		if retry(err) {
			return false
		}
		compactOK(c.t, err)
		if !publication.Current || publication.TxID != o.original.Hash.String() || publication.HostTxID != o.host.String() ||
			publication.Output != uint32(i) || publication.Block.Height != e.Height || publication.Block.Hash != e.Hash ||
			!bytes.Equal(publication.Base, o.canonicalBase) || !slices.Equal(publication.SUTXOIDs, ids) {
			c.t.Fatalf("F publication differs from the original at H for %s", id)
		}
	}
	if !nativeFChangePresence(c, q, o.change, true) || !nativeFChangePresence(c, q, o.original, true) {
		return false
	}
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: r.String()})
	if retry(err) {
		return false
	}
	if block == (snhash.Hash{}) {
		if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("F registration appeared before actual R: %v", err)
		}
		return true
	}
	compactOK(c.t, err)
	if origin.Chain != c.chain(1) || origin.HostTxID != r.String() || origin.Block.Height != nativeMRegister || origin.Block.Hash != block.String() {
		c.t.Fatal("F registration differs from the actual canonical R block")
	}
	rID := envelope.OutPoint{Hash: envelope.TxID(r)}
	if !nativeFChangePresence(c, q, rID, true) {
		return false
	}
	nativeSpent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(1), IDs: []string{rID.String()}})
	if retry(err) {
		return false
	}
	compactOK(c.t, err)
	if len(nativeSpent.Items) != 1 || nativeSpent.Items[0].ID != rID.String() || nativeSpent.Items[0].Spent || nativeSpent.Items[0].StableSpent {
		c.t.Fatal("the actual F registration output must remain unspent until the real native move")
	}
	return true
}

// The future owned TestCompactBTCNativeFRegtest supplies the F-only startup
// and h31 warm-up before making this call. This file installs no test entry
// point, no key provisioning and no separate process-launch framework.
func (c *compactLive) runCompactNativeF(run compactNativeFRun) compactNativeFResult {
	// Keep this orchestration frame in Go's failure location. Marking
	// every stage as a helper hid the actual failing call in runner logs.
	defer clear(run.seed[:])
	if os.Getenv("XAP_SDK_COMPACT") != "1" || os.Getenv(compactNativeFMode) != "1" || os.Getenv(compactNativeMMode) == "1" || compactETMode() ||
		os.Getenv("XAP_DEPLOYMENT") == "1" || os.Getenv("XAP_GAS_MULTIBATCH") == "1" || os.Getenv("XAP_PSXT") == "1" || c.dir != regtestRunDir(c.t) ||
		run.boot == nil || run.core == nil || run.boot == run.core || run.boot.conn == nil || run.core.conn == nil ||
		run.warm == (snhash.Hash{}) || run.pins == nil || run.sender == nil || run.receiver == nil || run.seed == ([32]byte{}) ||
		run.feeSat <= 0 || run.exportGas == nil || run.exportGas.Sign() <= 0 || run.exportGas.BitLen() > 128 ||
		c.client == nil || c.root == nil || c.signer == nil || c.mining == "" || c.network.Policy == nil {
		c.t.Fatal("native F handoff needs the owned linked sidecar, warm stock nodes and pinned original proof")
	}
	if nativeMLoopback(c.t, run.boot.endpoint) == nativeMLoopback(c.t, run.core.endpoint) || c.sn != run.boot.endpoint {
		c.t.Fatal("native F requires separate actual Core and Bootstrap endpoints and correct observer")
	}
	nativeMLoopback(c.t, c.btc)
	nativeMLoopback(c.t, c.eth)
	nativeMLoopback(c.t, c.endpoint)
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	universe, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(c.t, err)
	pin := run.pins.Pin()
	if status.Identity.Instance != c.instance || status.Identity.Universe != indexapi.Hex(universe) ||
		c.network.Policy.Instance().Universe != universe || len(status.Identity.Hosts) != 3 ||
		c.ethID.ChainID != "0x539" || pin.Name == "" || run.pins.Budget() != c.network.Budget ||
		len(c.manifest.Profiles) != 1 || len(c.manifest.SemiProfiles) != 0 || len(c.manifest.FullNativeProfiles) != 2 ||
		len(status.Identity.Relations) != 3 || !slices.Contains(status.Identity.Relations, pin) {
		c.t.Fatal("native F handoff needs the actual running isolated Creation-pinned Instance")
	}
	shape, manifest := compactNativeFShape(), c.manifest.FullNativeProfiles[0]
	if manifest.Relation != pin.Name || manifest.FullIndex != 1 || manifest.Shape.Relation() != shape.Relation() || run.pins.Creation(shape, 1) == nil ||
		run.sender.Universe != universe || run.receiver.Universe != universe || run.sender == run.receiver {
		c.t.Fatal("native F handoff needs its exact original Creation shape and wallet universe")
	}
	_, _, warmBoot := nativeMSNBlock(c.t, run.boot, nativeMWarmHeight, run.warm.String())
	_, _, warmCore := nativeMSNBlock(c.t, run.core, nativeMWarmHeight, run.warm.String())
	if !bytes.Equal(warmBoot, warmCore) {
		c.t.Fatal("native F nodes do not share the actual h31 agreed bytes")
	}
	for _, view := range []indexapi.View{status.LiveView, status.StableView} {
		sn, ok := view.Tip(c.chain(1))
		if !ok || sn.Height < -1 || sn.Height > nativeMWarmHeight {
			c.t.Fatalf("native F sidecar exceeded the verified SatoshiNet warm-up prefix: %+v", sn)
		}
		var canonical string
		if sn.Height >= 0 {
			regtestRPC(c.t, run.boot.endpoint, "getblockhash", []any{sn.Height}, false, &canonical)
		}
		if sn.Hash != canonical || view.Scope == indexapi.Live && status.Ready && sn.Height != nativeMWarmHeight {
			c.t.Fatalf("native F sidecar reports a noncanonical or prematurely ready warm-up prefix: %+v", sn)
		}
	}
	var btcGenesis string
	regtestRPC(c.t, c.btc, "getblockhash", []any{0}, false, &btcGenesis)
	if btcGenesis != btcparams.RegressionNetParams.GenesisHash.String() {
		c.t.Fatal("native F requires its actual stock Bitcoin regtest genesis")
	}
	_, slots, _, _, err := status.Identity.Binding()
	compactOK(c.t, err)
	snSlot, found := nativeReceivingSlot(slots, c.chain(1))
	if !found {
		c.t.Fatal("native F manifest has no receiving ChainSlot")
	}
	profile, err := chainreader.NewSatoshiNetNativeFSlottedProfile(chainreader.HostConfig{Chain: c.chain(1), Network: "regtest",
		Genesis: snparams.RegressionNetParams.GenesisHash.String(), ActivationHeight: 0}, nativeMBridge, snwire.TxVersion, run.bootstrap, universe, status.Identity)
	compactOK(c.t, err)
	bridge := nativeFPlain(c, run.boot, run.core, profile, nativeMBridge, run.warm, snhash.Hash{})
	c.waitHeads()
	c.t.Log("native F: fixed GAS deployment/mint")
	mint, gasRef := nativeMFixedGas(c)
	c.t.Log("native F: construct and prove BTC original")
	o := c.prepareBTCNativeFOriginal(mint, run.pins, run.sender, run.receiver, run.seed, run.feeSat, run.exportGas)
	c.t.Log("native F: broadcast BTC original")
	c.etBroadcast(c.chain(0), o.raw, o.host.String())
	hash := c.mineBTC(o.host.String())
	c.waitHeads()
	origin, txs := nativeMBTCBlock(c, btcGenesis, c.tip(0), hash)
	c.t.Log("native F: construct Anchor from authenticated BTC original")
	r, rawR := nativeFAnchor(c, o, origin, txs, snSlot)
	anchorFrame, err := xapsdk.BitcoinFullSNRegistration(c.network.Policy.Instance(), txs[1], o.carrier,
		map[string]uint8{"gas": o.gasPrecision}, c.network)
	compactOK(c.t, err)
	if anchorFrame.TxID() != r || !bytes.Equal(anchorFrame.FullBytes(), rawR) {
		c.t.Fatal("wallet registration differs from the retained canonical BTC source")
	}
	c.boundaryWait(func() bool {
		return nativeFSettlement(c, o, origin, hash, origin.Height, r, snhash.Hash{}, snhash.Hash{})
	})
	c.etBroadcast(c.chain(1), anchorFrame.FullBytes(), anchorFrame.TxID().String())
	c.checkRegistrationInPool(run.boot, r)
	block, _ := nativeFControl(c.t, c.ctx, run.boot, 14, nativeMRegister, bridge, r, snhash.Hash{}, nil)
	regID, err := indexapi.ParseTxID(r.String())
	compactOK(c.t, err)
	want := []chainreader.SatoshiNetBTCMObservation{{TxIndex: 1, Host: o.host, Registration: regID}}
	registered, rawB := nativeFReadBlock(c.t, run.boot, profile, nativeMRegister, bridge, block, want)
	if len(registered.Transactions) != 2 || !snchain.IsCoinBaseTx(registered.Transactions[0]) {
		c.t.Fatal("native F did not occupy the distinct approved slot 1")
	}
	anchor := registered.Transactions[1]
	if len(anchor.TxOut) != 1 || anchor.TxOut[0] == nil || anchor.TxOut[0].Value != 0 || len(anchor.TxOut[0].Assets) != 0 ||
		anchor.TxOut[0].SAssets == nil || anchor.TxOut[0].SAssets.Mode != snwire.PrivacyModeFull ||
		anchor.TxOut[0].SAssets.SpendChain != uint32(snSlot) || anchor.TxOut[0].SAssets.Commitment != ([32]byte{}) {
		c.t.Fatal("the actual R:0 is not the zero-sat addressless F output")
	}
	commitment, err := snwire.ExtractNativeXAPFullLock(anchor.TxOut[0].PkScript)
	compactOK(c.t, err)
	if commitment != o.commitment {
		c.t.Fatal("canonical F commitment lock differs from the authenticated original")
	}
	var wireR bytes.Buffer
	compactOK(c.t, anchor.Serialize(&wireR))
	if !bytes.Equal(wireR.Bytes(), rawR) {
		c.t.Fatal("actual canonical R lost the exact full F bytes")
	}
	c.submitRegistrationBlock(run.core, rawB)
	_, coreB := nativeFReadBlock(c.t, run.core, profile, nativeMRegister, bridge, block, want)
	if !bytes.Equal(coreB, rawB) {
		c.t.Fatal("Core did not independently store the same approved full F B")
	}
	for _, node := range []*nativeMNode{run.boot, run.core} {
		nativeFReceipt(c, node, o, origin, r, block, bridge, snhash.Hash{})
	}
	if c.tip(0) != origin.Height {
		c.t.Fatal("registering F unexpectedly advanced the actual Bitcoin head")
	}
	c.boundaryWait(func() bool {
		return nativeFSettlement(c, o, origin, hash, origin.Height, r, block, snhash.Hash{})
	})
	depth := c.etGenerateBTC(nativeMBTCDepth, c.mining)
	if len(depth) != nativeMBTCDepth {
		c.t.Fatal("native F requires exactly six real Bitcoin successors")
	}
	btcParent := hash
	for i, next := range depth {
		e, txs := nativeMBTCBlock(c, btcGenesis, origin.Height+uint64(i)+1, next)
		if e.ParentHash != btcParent || len(txs) != 1 {
			c.t.Fatal("actual H+6 is not an empty extension of this exact Bitcoin original")
		}
		btcParent = next
	}
	for _, node := range []*nativeMNode{run.boot, run.core} {
		nativeFReceipt(c, node, o, origin, r, block, bridge, snhash.Hash{})
	}
	c.boundaryWait(func() bool {
		return nativeFSettlement(c, o, origin, btcParent, origin.Height+nativeMBTCDepth, r, block, snhash.Hash{})
	})
	child := nativeFPlain(c, run.boot, run.core, profile, nativeMChild, block, r)
	for _, node := range []*nativeMNode{run.boot, run.core} {
		nativeFReceipt(c, node, o, origin, r, block, bridge, child)
	}
	c.boundaryWait(func() bool {
		return nativeFSettlement(c, o, origin, btcParent, origin.Height+nativeMBTCDepth, r, block, child)
	})
	c.t.Log("native F: verify mature native spend proof")
	move := c.checkNativeFSpendProof(run, o, anchor.TxOut[0], snSlot, gasRef, r, block, child, btcGenesis)
	return compactNativeFResult{original: o, birth: hash, depth: btcParent, bridge: bridge, block: block, r: r, child: child, moveProof: move}
}
