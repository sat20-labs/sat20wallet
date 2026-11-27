//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	snanchor "github.com/sat20-labs/satoshinet/anchortx"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	snecdsa "github.com/sat20-labs/satoshinet/btcec/ecdsa"
	snutil "github.com/sat20-labs/satoshinet/btcutil"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

const (
	btcETHFRegistrationHeight = 35
	btcETHFChildHeight        = 36
	btcETHFPlainCap           = 4096
	btcETHFSignedPlainCap     = 2 + sncommon.MaxPOSApprovalSignatureSize + btcETHFPlainCap
	btcETHFFinalPlainCap      = 1 + sncommon.MaxPOSApprovalSignatureSize + btcETHFPlainCap
)

// Stock host helpers only. The future named launcher must independently
// enroll its actual private source before handing these helpers the two
// node roles and owned, already-connected XBR1 descriptors.
type btcETHFStock struct {
	owner                 *compactLive
	boot, core            *nativeMNode
	bootstrap, coreSigner snbtcec.SerializedKey
}

type btcETHFStockPrefix struct {
	h32, h33, h34 snhash.Hash
}

type btcETHFStockRegistration struct {
	id, parent, block snhash.Hash
}

func (x btcETHFStock) tip(n *nativeMNode, h int, b snhash.Hash) {
	c := x.owner
	c.t.Helper()
	compactOK(c.t, c.ctx.Err())
	var height, peers int
	var best, at string
	var mining bool
	regtestRPC(c.t, n.endpoint, "getblockhash", []any{h}, false, &at)
	regtestRPC(c.t, n.endpoint, "getconnectioncount", []any{}, false, &peers)
	regtestRPC(c.t, n.endpoint, "getgenerate", []any{}, false, &mining)
	regtestRPC(c.t, n.endpoint, "getblockcount", []any{}, false, &height)
	regtestRPC(c.t, n.endpoint, "getbestblockhash", []any{}, false, &best)
	if b == (snhash.Hash{}) || at != b.String() || best != at || height != h || peers != 0 || mining {
		c.t.Fatal("BTC→ETH F node is not at the exact isolated stock cut", h, n.logPath)
	}
}

// A refusal is accepted only for a well-framed h35 proposal, with the
// actual status-1 reply and no coordinates. Transport/EOF is never refusal.
func (x btcETHFStock) control(n *nativeMNode, op byte, h int, parent, r, b snhash.Hash, body []byte, reject bool) (snhash.Hash, []byte) {
	c := x.owner
	c.t.Helper()
	compactOK(c.t, c.ctx.Err())
	var zero snhash.Hash
	bootstrapPhase := (h == 33 && r == zero) || (h == btcETHFRegistrationHeight && r != zero)
	corePhase := ((h == 32 || h == 34) && r == zero) || (h == btcETHFChildHeight && r != zero)
	deliveryCap := snwire.MaxBlockPayload
	if h == 33 {
		deliveryCap = btcETHFFinalPlainCap
	}
	valid := bootstrapPhase && (op == 1 && n == x.boot && b == zero && (r == zero) == (len(body) == 0) && len(body) <= snchain.MaxBlockBaseSize ||
		op == 2 && n == x.core && b != zero && len(body) > 0 && len(body) <= deliveryCap) ||
		corePhase && (op == 3 && n == x.core && b == zero && len(body) == 0 ||
			op == 4 && n == x.boot && b != zero && len(body) > 2 && len(body) <= btcETHFSignedPlainCap)
	if !valid || n == nil || x.boot == nil || x.core == nil || x.boot == x.core || parent == zero ||
		reject && (op != 1 || h != btcETHFRegistrationHeight) {
		c.t.Fatal("invalid BTC→ETH F XBR1 operation, role, or stock phase")
	}
	conn, ok := n.conn.(*net.UnixConn)
	if !ok || conn == nil {
		c.t.Fatal("BTC→ETH F requires the owned inherited Unix control descriptor")
	}
	for _, a := range []net.Addr{conn.LocalAddr(), conn.RemoteAddr()} {
		u, ok := a.(*net.UnixAddr)
		if !ok || u == nil || u.Net != "unix" || u.Name != "" {
			c.t.Fatal("BTC→ETH F control must be an anonymous Unix socketpair")
		}
	}
	var header [105]byte
	copy(header[:4], "XBR1")
	header[4] = op
	copy(header[5:37], parent[:])
	copy(header[37:69], r[:])
	copy(header[69:101], b[:])
	binary.BigEndian.PutUint32(header[101:], uint32(len(body)))
	deadline := time.Now().Add(65 * time.Second)
	if end, ok := c.ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	compactOK(c.t, conn.SetDeadline(deadline))
	nw, err := conn.Write(append(header[:], body...))
	compactOK(c.t, err)
	if nw != len(header)+len(body) {
		c.t.Fatal("incomplete BTC→ETH F XBR1 request")
	}
	var reply [77]byte
	width, magic := 73, "XBA1"
	if op == 3 {
		width, magic = len(reply), "XBP1"
	}
	_, err = io.ReadFull(conn, reply[:width])
	compactOK(c.t, err)
	if string(reply[:4]) != magic {
		c.t.Fatal("unexpected BTC→ETH F controller reply framing")
	}
	if reject {
		var empty [77]byte
		if reply[4] != 1 || !bytes.Equal(reply[5:width], empty[5:width]) {
			c.t.Fatal("unconfirmed H did not receive an empty protocol rejection", n.logPath)
		}
		compactOK(c.t, conn.SetDeadline(time.Time{}))
		return zero, nil
	}
	got, ref := snhash.Hash(reply[9:41]), snhash.Hash(reply[41:73])
	if reply[4] != 0 || binary.BigEndian.Uint32(reply[5:9]) != uint32(h) || got == zero || ref != r || b != zero && got != b {
		c.t.Fatalf("BTC→ETH F XBR1 op %d did not acknowledge the exact height %d; see %s", op, h, n.logPath)
	}
	var proposal []byte
	if op == 3 {
		size := binary.BigEndian.Uint32(reply[73:])
		if size <= 2 || size > btcETHFSignedPlainCap {
			c.t.Fatal("invalid bounded BTC→ETH F signed Core proposal")
		}
		proposal = make([]byte, size)
		_, err = io.ReadFull(conn, proposal)
		compactOK(c.t, err)
	}
	compactOK(c.t, conn.SetDeadline(time.Time{}))
	return got, proposal
}

func btcETHFEmptyCoinbase(tx *snwire.MsgTx) bool {
	if tx == nil || tx.IsNativeXAP() || !snchain.IsCoinBaseTx(tx) || len(tx.TxOut) != 3 {
		return false
	}
	for _, o := range tx.TxOut {
		if o == nil || o.Value != 0 || len(o.Assets) != 0 || o.SAssets != nil {
			return false
		}
	}
	return true
}

func (x btcETHFStock) approved(n *nativeMNode, h int, parent, b, r snhash.Hash, host envelope.TxID, member []byte) (*snwire.MsgBlock, []byte) {
	c := x.owner
	c.t.Helper()
	x.tip(n, h, b)
	_, _, raw := nativeMSNBlock(c.t, n, h, b.String())
	msg, err := chainreader.VerifySatoshiNetRegtestFinalPOSV2(raw, uint64(h), *snparams.RegressionNetParams.GenesisHash, b, parent, x.bootstrap)
	compactOK(c.t, err)
	count := 1
	if h == btcETHFRegistrationHeight {
		count = 2
	}
	if len(msg.Transactions) != count || !btcETHFEmptyCoinbase(msg.Transactions[0]) {
		c.t.Fatal("actual BTC→ETH F stock block has extra work or a native fee", h)
	}
	if count == 2 {
		tx := msg.Transactions[1]
		got, ok := snchain.DevBTCETHFullStockMember(tx)
		var literal bytes.Buffer
		if !ok || got.String() != host.String() || tx.TxHash() != r || tx.WitnessHash() != r ||
			tx.Serialize(&literal) != nil || !bytes.Equal(literal.Bytes(), member) {
			c.t.Fatal("actual h35 does not contain the identical legacy R=W_R at slot one")
		}
	}
	return msg, raw
}

func (x btcETHFStock) plain(h int, parent, r snhash.Hash) snhash.Hash {
	c := x.owner
	c.t.Helper()
	x.tip(x.boot, h-1, parent)
	x.tip(x.core, h-1, parent)
	b, frame := x.control(x.core, 3, h, parent, r, snhash.Hash{}, nil, false)
	n := int(binary.BigEndian.Uint16(frame[:2]))
	if n <= 0 || n > sncommon.MaxPOSApprovalSignatureSize || 2+n >= len(frame) || len(frame)-2-n > btcETHFPlainCap {
		c.t.Fatal("invalid exact BTC→ETH F Core signature/stock proposal boundary")
	}
	der, unsigned := frame[2:2+n], frame[2+n:]
	pub, err := x.coreSigner.ToPubKey()
	compactOK(c.t, err)
	sig, err := snecdsa.ParseDERSignature(der)
	compactOK(c.t, err)
	if !bytes.Equal(sig.Serialize(), der) || !snanchor.VerifyMessage(pub, unsigned, sig) {
		c.t.Fatal("stock proposal lacks its independently pinned Core signature")
	}
	var proposed snwire.MsgBlock
	rd := bytes.NewReader(unsigned)
	compactOK(c.t, proposed.BtcDecodeLegacy(rd, 0, snwire.WitnessEncoding))
	var literal bytes.Buffer
	if rd.Len() != 0 || proposed.BlockHash() != b || proposed.Header.PrevBlock != parent ||
		len(proposed.Transactions) != 1 || !btcETHFEmptyCoinbase(proposed.Transactions[0]) ||
		proposed.Serialize(&literal) != nil || !bytes.Equal(literal.Bytes(), unsigned) {
		c.t.Fatal("Core did not propose the literal plain stock block with the actual parent")
	}
	compactOK(c.t, snchain.ValidatePOSWitnessCommitment(snutil.NewBlock(&proposed), true))
	x.control(x.boot, 4, h, parent, r, b, frame, false)
	msg, raw := x.approved(x.boot, h, parent, b, snhash.Hash{}, envelope.TxID{}, nil)
	msg.Transactions[0].TxIn[0].Witness = msg.Transactions[0].TxIn[0].Witness[:1]
	literal.Reset()
	compactOK(c.t, msg.Serialize(&literal))
	if !bytes.Equal(literal.Bytes(), unsigned) {
		c.t.Fatal("Bootstrap did not preserve the exact Core block while adding its approval")
	}
	nativeMSubmitPlain(c.t, x.core, h, b, raw)
	x.tip(x.core, h, b)
	return b
}

func (x btcETHFStock) bridge(warm snhash.Hash) btcETHFStockPrefix {
	c := x.owner
	c.t.Helper()
	var zero snhash.Hash
	var noKey snbtcec.SerializedKey
	if x.boot == nil || x.core == nil || x.boot == x.core || c.sn != x.boot.endpoint ||
		x.bootstrap == noKey || x.coreSigner == noKey || x.bootstrap == x.coreSigner ||
		compactFLocal(c.t, x.boot.endpoint, true) == compactFLocal(c.t, x.core.endpoint, true) {
		c.t.Fatal("BTC→ETH F needs distinct owned node roles and independently pinned public signers")
	}
	for _, n := range []*nativeMNode{x.boot, x.core} {
		var genesis string
		regtestRPC(c.t, n.endpoint, "getblockhash", []any{0}, false, &genesis)
		if genesis != snparams.RegressionNetParams.GenesisHash.String() {
			c.t.Fatal("BTC→ETH F requires the actual stock SatoshiNet genesis")
		}
	}
	p := btcETHFStockPrefix{h32: x.plain(32, warm, zero)}
	x.tip(x.boot, 32, p.h32)
	x.tip(x.core, 32, p.h32)
	p.h33, _ = x.control(x.boot, 1, 33, p.h32, zero, zero, nil, false)
	_, raw := x.approved(x.boot, 33, p.h32, p.h33, zero, envelope.TxID{}, nil)
	x.control(x.core, 2, 33, p.h32, zero, p.h33, raw, false)
	_, core := x.approved(x.core, 33, p.h32, p.h33, zero, envelope.TxID{}, nil)
	if !bytes.Equal(core, raw) {
		c.t.Fatal("Core did not retain the exact stock Bootstrap bridge")
	}
	p.h34 = x.plain(34, p.h33, zero)
	return p
}

// Build only R's physical grammar from the exact signed candidate's H, in
// display order. Neither this stock ASCEND/D3 metadata nor its hash is an
// Ethereum authorization, a new source fee, or a spendable R:0.
func (x btcETHFStock) member(d btcETHFSourceDraft) (snhash.Hash, []byte) {
	c := x.owner
	c.t.Helper()
	if d.host == (envelope.TxID{}) || d.witness == (envelope.TxID{}) || d.host == d.witness || len(d.raw) == 0 {
		c.t.Fatal("BTC→ETH F stock registration needs an exact signed original H/W")
	}
	h, err := hex.DecodeString(d.host.String())
	compactOK(c.t, err)
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{byte(envelope.Bitcoin), byte(envelope.Regtest)}, h...))
	compactOK(c.t, err)
	descend, err := sncommon.DescendD3Script(sncommon.DescendD3Payload{Kind: sncommon.DescendD3XAP, Destination: sncommon.DevXAPETHChain})
	compactOK(c.t, err)
	r := snwire.NewMsgTx(snwire.TxVersion)
	in := snwire.NewTxIn(&snwire.OutPoint{Index: snwire.AnchorTxOutIndex}, ascend, nil)
	in.Sequence = snwire.AnchorTxOutIndex
	r.AddTxIn(in)
	r.AddTxOut(snwire.NewTxOut(0, nil, descend))
	var raw bytes.Buffer
	compactOK(c.t, r.Serialize(&raw))
	id := r.TxHash()
	got, ok := snchain.DevBTCETHFullStockMember(r)
	if !ok || got.String() != d.host.String() || id == (snhash.Hash{}) || r.WitnessHash() != id {
		c.t.Fatal("BTC→ETH F lost the exact witness-free legacy registration grammar")
	}
	return id, raw.Bytes()
}

func (x btcETHFStock) nodeArchive(n *nativeMNode, d btcETHFSourceDraft, h int, b snhash.Hash) *snchain.DevBTCETHFullArchiveRecord {
	c := x.owner
	c.t.Helper()
	rpc, err := rpcclient.New(n.endpoint)
	compactOK(c.t, err)
	btc := btcparams.RegressionNetParams.GenesisHash.String()
	universe := indexapi.Hex(d.terms.Context.Universe)
	raw, err := rpc.ReadBTCETHFullCombinedArchive(c.ctx, rpcclient.NativeFArchiveQuery{HostTxID: d.host.String(),
		SourceInstance: c.instance, SourceGenesis: btc, Universe: universe})
	compactOK(c.t, err)
	var a snchain.DevBTCETHFullArchiveRead
	compactOK(c.t, json.Unmarshal(raw, &a))
	canonical, err := json.Marshal(a)
	compactOK(c.t, err)
	if !bytes.Equal(canonical, raw) || a.Mode != snchain.DevBTCETHFullArchiveMode ||
		int(a.TipHeight) != h || a.TipHash != b.String() || a.SourceInstance != c.instance || a.SourceGenesis != btc ||
		a.Universe != universe || a.SatoshiNetGenesis != snparams.RegressionNetParams.GenesisHash.String() ||
		a.EthereumGenesis != strings.TrimPrefix(c.ethID.Genesis, "0x") {
		c.t.Fatal("BTC→ETH F node archive escaped its explicit scope or actual tip")
	}
	return a.Registration
}

// Hold the candidate in the real Bitcoin mempool. Later admission of the
// identical member at the same h34 parent is the positive differential.
func (x btcETHFStock) rejectUnconfirmed(p btcETHFStockPrefix, d btcETHFSourceDraft) {
	c := x.owner
	c.t.Helper()
	r, raw := x.member(d)
	inPool := func() {
		var mempool []string
		regtestRPC(c.t, c.btc, "getrawmempool", []any{}, false, &mempool)
		if !slices.Contains(mempool, d.host.String()) || !bytes.Equal(c.etRawBitcoin(d.host.String()), d.raw) {
			c.t.Fatal("BTC→ETH F rejection is not testing the literal unconfirmed signed H")
		}
	}
	inPool()
	x.tip(x.boot, 34, p.h34)
	x.tip(x.core, 34, p.h34)
	x.control(x.boot, 1, btcETHFRegistrationHeight, p.h34, r, snhash.Hash{}, raw, true)
	inPool()
	for _, n := range []*nativeMNode{x.boot, x.core} {
		x.tip(n, 34, p.h34)
		if x.nodeArchive(n, d, 34, p.h34) != nil {
			c.t.Fatal("unconfirmed H created a node registration")
		}
	}
}

func (x btcETHFStock) checkArchives(src btcETHFSourceRead, r btcETHFStockRegistration, child snhash.Hash) {
	c := x.owner
	c.t.Helper()
	d, at := src.draft, src.at
	tip, h, confirmation := r.block, btcETHFRegistrationHeight, ""
	if child != (snhash.Hash{}) {
		tip, h, confirmation = child, btcETHFChildHeight, child.String()
	}
	var origin string
	regtestRPC(c.t, c.btc, "getblockhash", []any{at.Height}, false, &origin)
	if origin != at.BlockHash {
		c.t.Fatal("BTC→ETH F node archive must still link to the same actual Bitcoin H")
	}
	rawSHA, proofSHA := indexapi.Hex(sha256.Sum256(d.raw)), indexapi.Hex(sha256.Sum256(src.inner))
	bond := d.previous.Record.ID
	for _, n := range []*nativeMNode{x.boot, x.core} {
		x.tip(n, h, tip)
		a := x.nodeArchive(n, d, h, tip)
		if a == nil || uint32(a.OriginChain) != btcETHFOriginChain || a.OriginHostTxID != d.host.String() ||
			a.OriginWTxID != d.witness.String() || a.OriginBlockHash != at.BlockHash || a.OriginParentHash != src.block.ParentHash ||
			uint64(a.OriginHeight) != at.Height || a.OriginTxIndex != at.TxIndex || a.OriginCarrierIndex != at.CarrierIndex ||
			a.OriginRawTxSHA256 != rawSHA || a.ProofCarrierSHA256 != proofSHA ||
			a.XAPTxID != d.original.Hash.String() || a.XAPVout != d.original.Index || uint32(a.DestinationChain) != btcETHFSpendChain ||
			a.SourceSpend.TxID != bond.Hash.String() || a.SourceSpend.Vout != bond.Index ||
			a.SourceReplayEpoch != d.before.ReplayEpoch || uint64(a.SourceTipHeight) != at.Height || a.SourceTipHash != at.BlockHash ||
			a.RegistrationTxID != r.id.String() || a.RegistrationWTxID != r.id.String() || a.RegistrationHeight != btcETHFRegistrationHeight ||
			a.RegistrationTxIndex != 1 || a.RegistrationBlockHash != r.block.String() ||
			a.RegistrationParentHash != r.parent.String() || a.ConfirmationBlockHash != confirmation {
			c.t.Fatal("node archive changed original H/W, byte digests, bond, P:1 or actual stock registration custody")
		}
		var placeholder *json.RawMessage
		regtestRPC(c.t, n.endpoint, "gettxout", []any{r.id.String(), 0, false}, false, &placeholder)
		if placeholder != nil {
			c.t.Fatal("stock BTC→ETH F metadata must not create a spendable SatoshiNet R:0")
		}
		x.tip(n, h, tip)
	}
}

// Caller supplies the already authenticated BTC inclusion and waits until
// the named source really processes H and h34. h35 is not H+6, a fee,
// or an effective ETH output. This helper reads only the actual node archive.
func (x btcETHFStock) register(p btcETHFStockPrefix, src btcETHFSourceRead) btcETHFStockRegistration {
	c := x.owner
	c.t.Helper()
	d, at := src.draft, src.at
	if c.client == nil || at.Height != src.block.Height || at.BlockHash != src.block.Hash ||
		at.TxIndex != 1 || at.CarrierIndex != btcETHFCarrier || len(src.inner) == 0 || !bytes.Equal(src.inner, d.proofBody) ||
		at.Height == 0 || d.original.Index != 1 {
		c.t.Fatal("BTC→ETH F h35 requires the independently authenticated actual BTC source")
	}
	wantBTC := indexapi.Frontier{Height: int64(at.Height), Hash: at.BlockHash}
	wantETH := etD3Head(c, 2)
	view := c.etQuery().ExpectedView
	btc, btcOK := view.Tip(btcETHFOriginChain)
	sn, snOK := view.Tip(c.chain(1))
	eth, ethOK := view.Tip(btcETHFSpendChain)
	if !btcOK || !snOK || !ethOK || btc != wantBTC || eth != wantETH || etD3Head(c, 0) != wantBTC ||
		sn != (indexapi.Frontier{Height: 34, Hash: p.h34.String()}) || view.ReplayEpoch != d.before.ReplayEpoch {
		c.t.Fatal("BTC→ETH F enrollment must see the actual processed H and h34 before independent node authorization")
	}
	x.tip(x.boot, 34, p.h34)
	x.tip(x.core, 34, p.h34)
	r, member := x.member(d)
	b, _ := x.control(x.boot, 1, btcETHFRegistrationHeight, p.h34, r, snhash.Hash{}, member, false)
	_, boot := x.approved(x.boot, btcETHFRegistrationHeight, p.h34, b, r, d.host, member)
	// Observe the committed h35 on the actual Bootstrap reader before
	// Core reauthenticates h34. The source can prove that retained parent
	// and its exact R at h35 without Core or the eventual accepted P:1.
	etD3Wait(c, wantBTC, wantETH, btcETHFRegistrationHeight, b, func(q indexapi.Query) bool {
		if q.ExpectedView.ReplayEpoch != d.before.ReplayEpoch {
			c.t.Fatal("BTC→ETH F source epoch changed between independent node approvals")
		}
		return true
	})
	x.tip(x.core, 34, p.h34)
	x.control(x.core, 2, btcETHFRegistrationHeight, p.h34, r, b, boot, false)
	_, core := x.approved(x.core, btcETHFRegistrationHeight, p.h34, b, r, d.host, member)
	if !bytes.Equal(boot, core) {
		c.t.Fatal("Core did not independently retain the identical approved h35 registration block")
	}
	state := btcETHFStockRegistration{id: r, parent: p.h34, block: b}
	x.checkArchives(src, state, snhash.Hash{})
	return state
}

func (x btcETHFStock) child(src btcETHFSourceRead, r btcETHFStockRegistration) snhash.Hash {
	x.checkArchives(src, r, snhash.Hash{})
	b := x.plain(btcETHFChildHeight, r.block, r.id)
	x.checkArchives(src, r, b)
	return b
}
