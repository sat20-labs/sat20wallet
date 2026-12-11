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
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	nativeMWarmHeight = 31
	nativeMBridge     = 32
	nativeMRegister   = 33
	nativeMChild      = 34
	nativeMSpendBlock = 35
	nativeMBTCDepth   = 6
)

type nativeMNode struct {
	endpoint, logPath string
	cmd               *exec.Cmd
	conn              net.Conn
	done              chan struct{}
	err               error // read only after done closes
}

func nativeMChildEnv() []string {
	var env []string
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "XAP_NATIVE_M_") && !strings.HasPrefix(value, "SATOSHINET_") {
			env = append(env, value)
		}
	}
	return env
}

func nativeMLoopback(t *testing.T, endpoint string) string {
	t.Helper()
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("native M endpoint is not the runner's exact loopback RPC")
	}
	return u.Host
}

func nativeMSpawn(t *testing.T, root, role, endpoint, l1, key, mnemonic, binding string) *nativeMNode {
	t.Helper()
	directory := filepath.Join(root, "satoshinet", role)
	listen := nativeMLoopback(t, endpoint)
	cmd := exec.Command(filepath.Join(directory, "satoshinet-rpctest"), "--regtest", "--notls", "--nolisten", "--nodnsseed",
		"--maxpeers=0", "--txindex", "--generate", "--homedir="+filepath.Join(directory, "data"),
		"--datadir="+filepath.Join(directory, "data"), "--logdir="+filepath.Join(directory, "logs"),
		"--rpclisten="+listen, "--rpcuser=user", "--rpcpass=pass", "--miningpubkey="+key,
		"--indexerscheme=http", "--indexerhost="+l1, "--indexerproxy=btc/regtest")
	cmd.Dir = directory
	cmd.Env = append(nativeMChildEnv(), "SATOSHINET_RPCTEST_STP_MNEMONIC="+mnemonic, "SATOSHINET_RPCTEST_STP_PASSWORD=rpctest",
		"SATOSHINET_RPCTEST_XAP_NATIVE_M="+binding, "SATOSHINET_RPCTEST_XAP_NATIVE_M_FD=3")
	// Prevent another fork from inheriting a socketpair copy. Only the child
	// end passed in ExtraFiles survives in the selected node, as descriptor 3.
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	compactOK(t, err)
	parent := os.NewFile(uintptr(fds[0]), "xap-native-m-owner")
	child := os.NewFile(uintptr(fds[1]), "xap-native-m-node")
	defer child.Close() // also closes the parent's child copy after Start or failure
	conn, err := net.FileConn(parent)
	_ = parent.Close()
	compactOK(t, err)
	keep := false
	defer func() {
		if !keep {
			_ = conn.Close()
		}
	}()
	logPath := filepath.Join(directory, "native-m.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	compactOK(t, err)
	defer log.Close()
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = log, log, []*os.File{child}
	compactOK(t, cmd.Start())
	n := &nativeMNode{endpoint: endpoint, logPath: logPath, cmd: cmd, conn: conn, done: make(chan struct{})}
	go func() { n.err = cmd.Wait(); close(n.done) }()
	keep = true
	return n
}

func nativeMDrain(t *testing.T, nodes ...*nativeMNode) {
	t.Helper()
	for _, n := range nodes {
		if n != nil {
			_ = n.conn.Close() // ask both to drain while the source remains serving
		}
	}
	deadline := time.Now().Add(35 * time.Second)
	for _, n := range nodes {
		if n == nil {
			continue
		}
		select {
		case <-n.done:
			if n.err != nil {
				t.Error("owned native M node did not shut down cleanly:", n.err, n.logPath)
			}
		case <-time.After(time.Until(deadline)):
			_ = n.cmd.Process.Kill()
			<-n.done
			t.Error("owned native M node did not drain after FD closure:", n.logPath)
		}
	}
}

func nativeMWaitNode(t *testing.T, ctx context.Context, n *nativeMNode, genesis string, bootstrap bool) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for !strings.Contains(serviceLog(n.logPath), "StartWalletMgr completed") {
		if time.Now().After(deadline) {
			t.Fatal("actual native M wallet/indexer startup deadline", n.logPath)
		}
		select {
		case <-n.done:
			t.Fatal("owned native M node exited before wallet readiness", n.err, n.logPath)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	var got string
	var height, peers int
	var generating bool
	var node struct {
		IsBootstrap bool `json:"isbootstrap"`
	}
	regtestRPC(t, n.endpoint, "getblockhash", []any{0}, false, &got)
	regtestRPC(t, n.endpoint, "getblockcount", []any{}, false, &height)
	regtestRPC(t, n.endpoint, "getconnectioncount", []any{}, false, &peers)
	regtestRPC(t, n.endpoint, "getgenerate", []any{}, false, &generating)
	regtestRPC(t, n.endpoint, "getnodestats", []any{}, false, &node)
	if got != genesis || height != 0 || peers != 0 || generating || node.IsBootstrap != bootstrap {
		t.Fatal("owned native M node is not on its fresh stock role and genesis")
	}
}

func nativeMControl(t *testing.T, ctx context.Context, n *nativeMNode, op byte, height int,
	parent, registration, block snhash.Hash, body []byte) (snhash.Hash, []byte) {

	t.Helper()
	compactOK(t, ctx.Err())
	if op < 1 || op > 6 || op > 4 && !compactM2Enabled() || len(body) > snwire.MaxBlockPayload {
		t.Fatal("fixture attempted an invalid native M control request")
	}
	var header [105]byte
	copy(header[:4], "XMR1")
	header[4] = op
	copy(header[5:37], parent[:])
	copy(header[37:69], registration[:])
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
		t.Fatal("incomplete native M control request")
	}
	var reply [77]byte
	length, magic := 73, "XMA1"
	if op == 3 {
		length, magic = 77, "XMP1"
	}
	_, err = io.ReadFull(n.conn, reply[:length])
	compactOK(t, err)
	var got, r snhash.Hash
	copy(got[:], reply[9:41])
	copy(r[:], reply[41:73])
	if string(reply[:4]) != magic || reply[4] != 0 || int(binary.BigEndian.Uint32(reply[5:9])) != height ||
		got == (snhash.Hash{}) || r != registration || block != (snhash.Hash{}) && got != block {
		t.Fatalf("native M op %d did not acknowledge its exact expected phase at height %d; see %s", op, height, n.logPath)
	}
	var proposal []byte
	if op == 3 {
		size := binary.BigEndian.Uint32(reply[73:77])
		if size <= 2 || size > 4096+72+2 {
			t.Fatal("native M Core returned an invalid proposal frame")
		}
		proposal = make([]byte, size)
		_, err := io.ReadFull(n.conn, proposal)
		compactOK(t, err)
	}
	compactOK(t, n.conn.SetDeadline(time.Time{}))
	return got, proposal
}

func nativeMSNBlock(t *testing.T, n *nativeMNode, height int, want string) (snhash.Hash, *snwire.MsgBlock, []byte) {
	t.Helper()
	var hash, rawHex string
	regtestRPC(t, n.endpoint, "getblockhash", []any{height}, false, &hash)
	regtestRPC(t, n.endpoint, "getblock", []any{hash, 0}, false, &rawHex)
	raw, err := hex.DecodeString(rawHex)
	compactOK(t, err)
	var msg snwire.MsgBlock
	rd := bytes.NewReader(raw)
	compactOK(t, msg.Deserialize(rd))
	actual := msg.BlockHash()
	var same string
	regtestRPC(t, n.endpoint, "getblockhash", []any{height}, false, &same)
	if rd.Len() != 0 || actual.String() != hash || same != hash || want != "" && want != hash {
		t.Fatal("owned SatoshiNet canonical raw block mismatch")
	}
	return actual, &msg, raw
}

func nativeMSubmitPlain(t *testing.T, core *nativeMNode, height int, block snhash.Hash, raw []byte) {
	t.Helper()
	var result *string
	regtestRPC(t, core.endpoint, "submitblock", []any{hex.EncodeToString(raw)}, false, &result)
	if result != nil {
		t.Fatal("actual Core did not accept the ordinary signed block", *result)
	}
	_, _, stored := nativeMSNBlock(t, core, height, block.String())
	if !bytes.Equal(stored, raw) {
		t.Fatal("actual Core did not retain the full signed canonical block")
	}
}

func nativeMPlain(t *testing.T, ctx context.Context, boot, core *nativeMNode, height int, parent, r snhash.Hash) snhash.Hash {
	t.Helper()
	got, proposal := nativeMControl(t, ctx, core, 3, height, parent, r, snhash.Hash{}, nil)
	approved, _ := nativeMControl(t, ctx, boot, 4, height, parent, r, got, proposal)
	_, msg, raw := nativeMSNBlock(t, boot, height, approved.String())
	if msg.Header.PrevBlock != parent || msg.HasNativeXAPTransactions() || len(msg.Transactions) != 1 ||
		!snchain.IsCoinBaseTx(msg.Transactions[0]) {
		t.Fatal("approved stock continuation is not the exact plain child")
	}
	nativeMSubmitPlain(t, core, height, approved, raw)
	return approved
}

type nativeM2Fund struct {
	id  snwire.OutPoint
	out *snwire.TxOut
}

func nativeMWarm(c *compactLive, boot, core *nativeMNode, genesis snhash.Hash, point string, feeScript []byte) (snhash.Hash, nativeM2Fund) {
	c.t.Helper()
	if _, err := indexapi.ParseOutPoint(point); err != nil {
		c.t.Fatal("missing actual indexed Bitcoin funding outpoint")
	}
	previous, parent := "", genesis
	var fund nativeM2Fund
	for h := 1; h <= nativeMWarmHeight; h++ {
		compactOK(c.t, c.ctx.Err())
		path := filepath.Join(c.dir, "satoshinet", "transactions", fmt.Sprintf("%d.bin", h))
		args := []string{"-mode", "anchor", "-outpoint", point, "-value", "1000000", "-output", path}
		if h != 1 {
			args = []string{"-mode", "spend", "-input", previous, "-output", path}
		}
		if h == nativeMWarmHeight && len(feeScript) != 0 {
			args = append(args, "-destination-script", hex.EncodeToString(feeScript))
		}
		cmd := exec.CommandContext(c.ctx, filepath.Join(c.dir, "tx-helper"), args...)
		cmd.Env = nativeMChildEnv()
		compactOK(c.t, cmd.Run())
		raw, err := os.ReadFile(path)
		compactOK(c.t, err)
		var tx snwire.MsgTx
		rd := bytes.NewReader(raw)
		compactOK(c.t, tx.Deserialize(rd))
		if rd.Len() != 0 {
			c.t.Fatal("warm-up is not an exact signed ordinary transaction")
		}
		var accepted string
		regtestRPC(c.t, boot.endpoint, "sendrawtransaction", []any{hex.EncodeToString(raw), false}, false, &accepted)
		if accepted != tx.TxHash().String() {
			c.t.Fatal("warm-up native host changed")
		}
		var mined []string
		regtestRPC(c.t, boot.endpoint, "generate", []any{1}, false, &mined)
		if len(mined) != 1 {
			c.t.Fatal("warm-up requires one actual nonempty ordinary block per height")
		}
		hash, msg, block := nativeMSNBlock(c.t, boot, h, mined[0])
		if msg.Header.PrevBlock != parent || msg.HasNativeXAPTransactions() || len(msg.Transactions) != 2 {
			c.t.Fatal("unexpected stock warm-up parent or transaction vector")
		}
		var signed bytes.Buffer
		compactOK(c.t, msg.Transactions[1].Serialize(&signed))
		if !bytes.Equal(signed.Bytes(), raw) {
			c.t.Fatal("stock warm-up did not include the exact real signed work")
		}
		nativeMSubmitPlain(c.t, core, h, hash, block)
		if h == nativeMWarmHeight && len(feeScript) != 0 {
			tx := msg.Transactions[1]
			if len(tx.TxOut) != 2 || tx.TxOut[1].Value <= 0 || !bytes.Equal(tx.TxOut[1].PkScript, feeScript) ||
				len(tx.TxOut[1].Assets) != 0 || tx.TxOut[1].SAssets != nil {
				c.t.Fatal("M2 host fee must use the actual ordinary signed h31 P2TR payout")
			}
			fund = nativeM2Fund{id: snwire.OutPoint{Hash: tx.TxHash(), Index: 1}, out: tx.TxOut[1]}
		}
		parent, previous = hash, path
	}
	return parent, fund
}

func nativeMFixedGas(c *compactLive) (xapsdk.BitcoinFeeInput, string) {
	c.t.Helper()
	mints, ref := nativeMFixedGasBatches(c, 1)
	return mints[0], ref
}

// Use the same actual Gas deployment and mint path for every isolated
// business scenario, provisioning only the batch count pinned in its manifest.
func nativeMFixedGasBatches(c *compactLive, batches int) ([]xapsdk.BitcoinFeeInput, string) {
	c.t.Helper()
	if batches < 1 || batches > 3 {
		c.t.Fatal("unsupported fixture Gas batch count")
	}
	script, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(3))
	compactOK(c.t, err)
	address, err := btcutil.NewAddressTaproot(script[2:], &btcparams.RegressionNetParams)
	compactOK(c.t, err)
	funding := make([]string, batches+1)
	for i := range funding {
		regtestRPC(c.t, c.btc, "sendtoaddress", []any{address.EncodeAddress(), 0.02}, true, &funding[i])
	}
	c.mineBTC(funding[:]...)
	c.waitHeads()
	mints := make([]xapsdk.BitcoinFeeInput, 0, batches)
	for i, h := range funding {
		raw := c.etRawBitcoin(h)
		rd := bytes.NewReader(raw)
		parent := btcwire.NewMsgTx(2)
		compactOK(c.t, parent.Deserialize(rd))
		vout := -1
		for j, out := range parent.TxOut {
			if out.Value == 2_000_000 && bytes.Equal(out.PkScript, script) {
				if vout >= 0 {
					c.t.Fatal("ambiguous native M fixture Gas funding")
				}
				vout = j
			}
		}
		if vout < 0 || rd.Len() != 0 || parent.TxHash().String() != h {
			c.t.Fatal("missing actual native M fixture Gas funding")
		}
		funding := xapsdk.BitcoinFeeInput{PreviousTransaction: raw, OutputIndex: uint32(vout)}
		base, _, _ := c.etFundedBase(funding)
		q := c.etQuery()
		var draft *btcwire.MsgTx
		if i == 0 {
			draft, err = c.client.PrepareBitcoinGasDeploy(c.ctx, q, c.network, base)
		} else {
			draft, err = c.client.PrepareBitcoinGasMint(c.ctx, q, c.network, base, 0)
		}
		compactOK(c.t, err)
		signed, err := c.client.SignRegtestBitcoinGas(c.ctx, q, c.network, c.signer, draft, []xapsdk.BitcoinFeeInput{funding},
			xapsdk.BitcoinFeeBudget{FeeSat: compactETFeeSat, MaxFeeSat: compactETFeeSat, MinChangeSat: 100_000})
		compactOK(c.t, err)
		c.etBroadcast(c.chain(0), signed.Bytes(), signed.HostTxID())
		c.mineBTC(signed.HostTxID())
		c.waitHeads()
		accepted := c.etAccepted(c.chain(0), signed.HostTxID())
		if i == 0 {
			c.checkFixedGasDeployBase(signed.Bytes(), accepted.Actions[0])
		} else {
			if len(accepted.Actions[0].SUTXOIDs) != 1 || accepted.Actions[0].SUTXOIDs[0] != signed.HostTxID()+":0" ||
				!bytes.Equal(c.etRawBitcoin(signed.HostTxID()), signed.Bytes()) {
				c.t.Fatal("mature fixed Gas MINT must be the actual signed BTC output")
			}
			c.checkFixedGasMintBase(signed.Bytes(), accepted.Actions[0])
			mints = append(mints, xapsdk.BitcoinFeeInput{PreviousTransaction: signed.Bytes(), OutputIndex: 0})
		}
		c.etGenerateBTC(nativeMBTCDepth, c.mining)
	}
	btc := c.chain(0)
	name, err := c.client.ResolveName(c.ctx, indexapi.NameRequest{Query: c.etQuery(), Name: "xap:f:gas", Chain: &btc})
	compactOK(c.t, err)
	if name.Naming == nil || name.ID != indexapi.Hex(c.network.Policy.AssetKey()) {
		c.t.Fatal("fixed Gas did not resolve in the owned instance")
	}
	return mints, name.Naming.Ref
}

func nativeMBTCBlock(c *compactLive, genesis string, height uint64, want string) (chainindex.Evidence, []*btcwire.MsgTx) {
	c.t.Helper()
	var hash, hexBlock, same string
	var info struct {
		Hash, PreviousBlockHash string
		Height                  uint64
	}
	regtestRPC(c.t, c.btc, "getblockhash", []any{height}, false, &hash)
	regtestRPC(c.t, c.btc, "getblock", []any{hash, 1}, false, &info)
	regtestRPC(c.t, c.btc, "getblock", []any{hash, 0}, false, &hexBlock)
	raw, err := hex.DecodeString(hexBlock)
	compactOK(c.t, err)
	e := chainindex.Evidence{Chain: c.chain(0), Genesis: genesis, Height: height, Hash: hash,
		ParentHash: info.PreviousBlockHash, Encoding: "bitcoin-wire", Block: raw}
	txs, err := chainreader.BitcoinBlockTxs(e)
	compactOK(c.t, err)
	regtestRPC(c.t, c.btc, "getblockhash", []any{height}, false, &same)
	if hash != want || same != hash || info.Hash != hash || info.Height != height {
		c.t.Fatal("owned Bitcoin canonical block changed")
	}
	return e, txs
}

// Resolve the receiving slot from the authenticated identity, never the tag's low byte.
func nativeReceivingSlot(slots map[byte]uint32, chain uint32) (byte, bool) {
	var found bool
	var receiving byte
	for slot, tag := range slots {
		if tag == chain {
			if found {
				return 0, false
			}
			found, receiving = true, slot
		}
	}
	return receiving, found
}

func nativeMAnchor(c *compactLive, o compactBTCNativeMOriginal, e chainindex.Evidence, txs []*btcwire.MsgTx, slot byte) (snhash.Hash, []byte) {
	c.t.Helper()
	if len(txs) != 2 || txs[1].TxHash() != o.host || txs[1].WitnessHash() != o.witness {
		c.t.Fatal("actual Bitcoin original is not the only native work at its confirmed slot")
	}
	var original bytes.Buffer
	compactOK(c.t, txs[1].Serialize(&original))
	if !bytes.Equal(original.Bytes(), o.raw) {
		c.t.Fatal("actual Bitcoin canonical H has different full witness bytes")
	}
	at := chainindex.CarrierQuery{Height: e.Height, BlockHash: e.Hash, TxIndex: 1, CarrierIndex: o.carrier}
	material, err := txcore.ReadBTCMixedSemiInboundCarrier(txs, at, o.host, o.witness,
		c.network.Policy.Instance(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	id, out := material.Output()
	if id.Hash != (envelope.TxID{}) || id.Index != o.original.Index || !bytes.Equal(material.Payload(), o.payload) || out.PaymentCommitment != o.descriptor.PaymentCommitment ||
		out.Commitment != o.descriptor.Commitment || out.EncryptionKey != o.descriptor.EncryptionKey || out.EntryCount != o.descriptor.EntryCount {
		c.t.Fatal("actual H does not contain the exact selected original P:n")
	}
	// The carrier yields an ordinal, not P. Reconstruct P from the actual mined H,
	// the chosen payment script and the independently pinned public terms.
	mixed, err := txcore.ReadBTCMixedTransfer(txs[1], o.carrier, o.terms.Context, o.host, c.network.Budget.Bytes)
	compactOK(c.t, err)
	precisions := make(map[string]uint8, len(o.terms.NativeAssets))
	for ticker, terms := range o.terms.NativeAssets {
		precisions[ticker] = terms.Precision
	}
	base, p, err := mixed.ReconstructSemiBase(o.target, c.network.Slots, precisions, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if p != o.original.Hash || !bytes.Equal(base, o.canonicalBase) {
		c.t.Fatal("mined BTC source reconstructed a different canonical M Base/P")
	}
	projection, err := envelope.Decode(material.ProofCarrier(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	body, err := txcore.DecodeTieredTransfer(projection.Data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(body.Recovery) != 1 || out.Group != 0 || body.Ephemeral != o.ephemeral ||
		body.Recovery[0].Tag != o.recovery.Tag || !bytes.Equal(body.Recovery[0].Ciphertext, o.recovery.Ciphertext) {
		c.t.Fatal("signed original recovery changed in canonical H")
	}
	commitment, err := txcore.BTCSemiPayment(o.target)
	compactOK(c.t, err)
	if commitment != out.PaymentCommitment {
		c.t.Fatal("actual SatoshiNet payment does not match original P:n")
	}
	host, err := hex.DecodeString(o.host.String()) // ASCEND uses H display order; the FD fields do not.
	compactOK(c.t, err)
	anchor, err := sncommon.EncodePureXAPAscendScript(append([]byte{0, byte(envelope.Regtest)}, host...))
	compactOK(c.t, err)
	_, frame, err := snwire.NewNativeXAPBTCInboundMSlottedBase(snwire.NativeXAPContext{Universe: o.universe, ExecChain: [2]byte{1, 2}},
		snwire.TxVersion, anchor, o.target, snwire.NativeXAPBTCInboundMOutput{EntryCount: uint64(out.EntryCount),
			Commitment: out.Commitment, EncryptionKey: out.EncryptionKey, Ephemeral: body.Ephemeral,
			Ciphertext: body.Recovery[0].Ciphertext, Tag: body.Recovery[0].Tag}, slot, snchain.MaxBlockBaseSize)
	compactOK(c.t, err)
	if frame.TxID() == (snhash.Hash{}) || frame.TxID() != frame.WitnessID() {
		c.t.Fatal("native registration is not its real witnessless R")
	}
	return frame.TxID(), frame.FullBytes()
}

func nativeMReceipt(t *testing.T, node *nativeMNode, o compactBTCNativeMOriginal, e chainindex.Evidence,
	r, registration, previous, child snhash.Hash) {

	t.Helper()
	var view snchain.DevBTCNativeMRegistrationRead
	regtestRPC(t, node.endpoint, "getxapbtcnativemregistration", []any{o.host.String()}, false, &view)
	height, tip, confirm := int32(nativeMRegister), registration.String(), ""
	if child != (snhash.Hash{}) {
		height, tip, confirm = nativeMChild, child.String(), child.String()
	}
	if view.TipHeight != height || view.TipHash != tip || view.SourceInstance != o.instance ||
		view.Universe != indexapi.Hex(o.universe) || view.SourceGenesis != e.Genesis || view.Registration == nil {
		t.Fatal("actual node does not have the scoped canonical native M receipt")
	}
	x := view.Registration
	if x.OriginChain != uint16(e.Chain) || x.OriginHostTxID != o.host.String() || x.OriginWTxID != o.witness.String() ||
		x.OriginBlockHash != e.Hash || x.OriginParentHash != e.ParentHash || uint64(x.OriginHeight) != e.Height ||
		x.OriginTxIndex != 1 || x.OriginCarrierIndex != o.carrier || x.XAPTxID != o.original.Hash.String() ||
		x.XAPVout != o.original.Index || x.DestinationChain != uint16(sncommon.DevXAPSNChain) ||
		x.RegistrationTxID != r.String() || x.RegistrationWTxID != r.String() || x.RegistrationVout == nil || *x.RegistrationVout != 0 ||
		x.RegistrationBlockHash != registration.String() || x.RegistrationParentHash != previous.String() ||
		x.RegistrationHeight != nativeMRegister || x.RegistrationTxIndex != 1 || x.ConfirmationBlockHash != confirm ||
		len(x.SourceSpends) != len(o.previous) {
		t.Fatal("actual durable receipt changed the authorized H, P:n, R:0, source spend or successor")
	}
	for i, id := range o.previous {
		if x.SourceSpends[i].TxID != id.Hash.String() || x.SourceSpends[i].Vout != id.Index {
			t.Fatal("actual native M receipt changed the ordered original source spends")
		}
	}
}

func nativeMSettlement(c *compactLive, o compactBTCNativeMOriginal, e chainindex.Evidence, btcHash string, btcHeight uint64,
	snHeight int64, snTip, registration, child string, r snhash.Hash) bool {

	c.t.Helper()
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	btc, btcOK := status.LiveView.Tip(c.chain(0))
	sn, snOK := status.LiveView.Tip(c.chain(1))
	if !status.Ready || status.Identity.Instance != o.instance || !btcOK || !snOK || btc.Height != int64(btcHeight) || btc.Hash != btcHash ||
		sn.Height != snHeight || sn.Hash != snTip {
		return false // never an assertion about an unapplied or stale cut
	}
	stable, _ := status.StableView.Tip(e.Chain)
	if btcHeight == e.Height+nativeMBTCDepth && stable.Height < int64(e.Height) {
		return false
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	btcBlock, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: e.Chain, Height: e.Height,
		BlockHash: e.Hash, Limit: indexapi.MaxItems})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	ids := make([]string, len(o.previous))
	for i, id := range o.previous {
		ids[i] = id.String()
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: e.Chain, IDs: ids})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if !btcBlock.Done || len(spent.Items) != len(ids) {
		c.t.Fatal("incomplete original BTC effects at the pinned cut")
	}
	var debitCount int
	for i, item := range spent.Items {
		if item.ID != ids[i] || !item.Spent || stable.Height >= int64(e.Height) && !item.StableSpent {
			c.t.Fatal("BTC source spent state differs from the original ordered outpoints and maturity boundary")
		}
		if item.Spent {
			debitCount++
		}
	}
	// The actual native receipt has a real SatoshiNet output, but does not
	// create a legacy indexer action or pay a second fee in either SN block.
	for h := int64(nativeMRegister); h <= min(snHeight, nativeMChild); h++ {
		blockHash := registration
		if h != nativeMRegister {
			blockHash = child
		}
		block, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: c.chain(1), Height: uint64(h),
			BlockHash: blockHash, Limit: indexapi.MaxItems})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if !block.Done || block.Fee != nil || block.TotalFee != "0" || len(block.Actions) != 0 {
			c.t.Fatal("native registration was projected as an additional legacy action or fee")
		}
	}
	pos, err := sutxo.BirthPosition(e.Height, 1)
	compactOK(c.t, err)
	outputs := []string{o.change.String(), o.original.String()}
	if len(btcBlock.Actions) != 1 || btcBlock.Actions[0].TxID != o.original.Hash.String() ||
		btcBlock.Actions[0].Position != fmt.Sprint(pos) || !bytes.Equal(btcBlock.Actions[0].Envelope, o.payload) ||
		!bytes.Equal(btcBlock.Actions[0].Base, o.canonicalBase) ||
		btcBlock.Fee != nil || btcBlock.TotalFee != o.fee.String() ||
		debitCount != len(ids) {
		c.t.Fatalf("M settlement mismatch: actions=%d totalFee=%s wantFee=%s syntheticFee=%t debits=%d want=%d", len(btcBlock.Actions), btcBlock.TotalFee, o.fee, btcBlock.Fee != nil, debitCount, len(ids))
	}
	// The BTC publication query selects the physical change. The virtual
	// output is authenticated in the original action and later binds to R:0.
	pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: o.change.String()})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	if err != nil {
		c.t.Fatalf("M physical change publication: %v", err)
	}
	if !pub.Current || pub.HostTxID != o.host.String() || pub.TxID != o.original.Hash.String() ||
		pub.Output != 0 || pub.Block.Height != e.Height || pub.Block.Hash != e.Hash ||
		!bytes.Equal(pub.Base, o.canonicalBase) || !slices.Equal(pub.SUTXOIDs, outputs) {
		c.t.Fatal("M physical change publication differs from the actual origin")
	}
	if !nativeFChangePresence(c, q, o.change, true) || !nativeFChangePresence(c, q, o.original, true) {
		return false
	}
	registered, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: r.String()})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	if registration == "" {
		if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("M registration appeared before actual R: %v", err)
		}
		return true
	}
	compactOK(c.t, err)
	if registered.Chain != c.chain(1) || registered.HostTxID != r.String() ||
		registered.Block.Height != nativeMRegister || registered.Block.Hash != registration {
		c.t.Fatal("M registration differs from the actual canonical R block")
	}
	return nativeFChangePresence(c, q, envelope.OutPoint{Hash: envelope.TxID(r)}, true)
}

func TestCompactBTCNativeMRegtest(t *testing.T) {
	if os.Getenv(compactNativeMMode) != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" {
		t.Skip("requires the explicit owned Darwin native M runner")
	}
	if compactETMode() {
		t.Fatal("native M and E-T fixtures must remain separate")
	}
	m2 := compactM2Enabled()
	dir := regtestRunDir(t)
	physical, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	info, err := os.Lstat(physical)
	compactOK(t, err)
	uid, owned := info.Sys().(*syscall.Stat_t)
	if !owned || !info.IsDir() || info.Mode().Perm() != 0700 || int(uid.Uid) != os.Geteuid() ||
		filepath.Dir(physical) != "/private/tmp" || !strings.HasPrefix(filepath.Base(physical), "xap-sdk-btc-sn.") {
		t.Fatal("native M requires a fresh owned physical /private/tmp directory")
	}
	scope, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(scope, 16*time.Minute)
	t.Cleanup(cancel)
	var report []byte
	t.Cleanup(func() {
		if !t.Failed() && len(report) != 0 {
			safetySave(t, filepath.Join(dir, "compact-native-m-report.json"), report)
		}
	})
	c := &compactLive{t: t, ctx: ctx, dir: dir, btc: os.Getenv("XAP_NETWORK_BTC_RPC"),
		sn: os.Getenv("XAP_NETWORK_SN_RPC"), eth: os.Getenv("XAP_NETWORK_ETH_RPC"), proofs: make(map[string]compactProof)}
	coreRPC, l1 := os.Getenv("XAP_NATIVE_M_CORE_RPC"), os.Getenv("XAP_NATIVE_M_L1_HOST")
	bootKey, coreKey := os.Getenv("XAP_NATIVE_M_BOOTSTRAP_PUBKEY"), os.Getenv("XAP_NATIVE_M_CORE_PUBKEY")
	bootWords, coreWords := os.Getenv("XAP_NATIVE_M_BOOTSTRAP_MNEMONIC"), os.Getenv("XAP_NATIVE_M_CORE_MNEMONIC")
	bootPort, corePort := nativeMLoopback(t, c.sn), nativeMLoopback(t, coreRPC)
	l1Host, l1Port, err := net.SplitHostPort(l1)
	compactOK(t, err)
	if l1Host != "127.0.0.1" || l1Port == "" || bootPort == corePort || bootWords == "" || coreWords == "" ||
		len(bootKey) != 66 || len(coreKey) != 66 || bootKey == coreKey {
		t.Fatal("native M requires independent real fixture wallets and local services")
	}
	nativeMLoopback(t, c.btc)
	nativeMLoopback(t, c.eth)
	params := filepath.Join(dir, "compact-params")
	c.manifest, err = config.ReadCompactManifest(params)
	compactOK(t, err)
	policy, err := gas.NewPolicy(c.manifest.Gas)
	compactOK(t, err)
	c.network = xapsdk.CompactNetwork{Policy: policy, Slots: c.manifest.Slots, Budget: c.manifest.Budget}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(t, err)
	layouts := []txcore.SemiLayout{compactNativeMSemiLayout(m2)}
	if m2 {
		layouts = append(layouts, compactNativeM2Layout())
	}
	if policy.Instance().Universe != u || len(c.manifest.Profiles) != 1 || len(c.manifest.SemiProfiles) != len(layouts) || len(c.manifest.FullNativeProfiles) != 0 {
		t.Fatal("native M requires exactly its owned Compact and Semi parameter pins")
	}
	cp := c.manifest.Profiles[0]
	p, v, err := config.LoadCompactProfile(params, cp, c.manifest.Budget)
	compactOK(t, err)
	c.proofs[cp.Shape.Relation()] = compactProof{p: p, v: v}
	set, err := config.LoadSemiProfiles(params, c.manifest.SemiProfiles, c.manifest.Budget)
	compactOK(t, err)
	var pins []indexapi.Relation
	for i, layout := range layouts {
		relation := layout.Relation()
		if c.manifest.SemiProfiles[i].Layout.Relation() != relation {
			t.Fatal("native M proof layout is not the exact owned fixture pin")
		}
		fp, err := set.Lookup(relation).Fingerprint()
		compactOK(t, err)
		pins = append(pins, indexapi.Relation{Name: relation, Fingerprint: indexapi.Hex(fp)})
	}

	var btcGenesis string
	regtestRPC(t, c.btc, "getblockhash", []any{0}, false, &btcGenesis)
	if btcGenesis != btcparams.RegressionNetParams.GenesisHash.String() {
		t.Fatal("native M fixture did not obtain the actual Bitcoin regtest genesis")
	}
	regtestRPC(t, c.eth, "eth_chainId", []any{}, false, &c.ethID.ChainID)
	var eth0 struct{ Hash string }
	regtestRPC(t, c.eth, "eth_getBlockByNumber", []any{"0x0", false}, false, &eth0)
	c.ethID.Genesis = eth0.Hash
	ethGenesis := strings.TrimPrefix(eth0.Hash, "0x")
	if c.ethID.ChainID != "0x539" || !chainindex.ValidHash(ethGenesis) {
		t.Fatal("native M fixture did not obtain actual Geth developer identity")
	}
	snGenesis := *snparams.RegressionNetParams.GenesisHash // only a pinned expectation until the child RPCs respond
	var cfg strings.Builder
	fmt.Fprintf(&cfg, "[regtest.bitcoin]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_BTC_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", btcGenesis)
	fmt.Fprintf(&cfg, "[regtest.satoshinet]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_SN_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", snGenesis.String())
	fmt.Fprintf(&cfg, "[regtest.ethereum]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_ETH_RPC\"\ngenesis = %q\nchain_id = \"0x539\"\n", eth0.Hash)
	safetySave(t, filepath.Join(dir, "compact-networks.toml"), []byte(cfg.String()))
	sockDir := filepath.Join(physical, "m")
	compactOK(t, os.Mkdir(sockDir, 0700))
	sock := filepath.Join(sockDir, "s")
	c.startWithProfile(boundaryService{data: "compact-native-m-data", partial: true, btcPublic: true, ascendSocket: sock},
		bootKey, pins...)
	status, err := c.client.Status(ctx)
	compactOK(t, err)
	bound, boundSlots, policyPin, _, err := status.Identity.Binding()
	compactOK(t, err)
	wantPin, err := policy.Fingerprint()
	compactOK(t, err)
	if status.Ready || status.Identity.Instance != c.instance || len(status.Identity.Hosts) != 3 ||
		status.Identity.Universe != indexapi.Hex(u) || status.Identity.IssuanceChain != c.chain(0) ||
		bound != c.network.Budget || len(boundSlots) != 3 || policyPin != wantPin {
		t.Fatal("actual indexer identity does not match the owned native M manifest")
	}
	for i, h := range status.Identity.Hosts {
		if h.Network != "regtest" || h.Chain != c.chain(byte(i)) || h.Chain != boundSlots[byte(i)] ||
			h.Genesis != []string{btcGenesis, snGenesis.String(), ethGenesis}[i] || h.StartHeight != 0 {
			t.Fatal("actual indexer host identity changed before binding")
		}
	}
	for _, view := range []indexapi.View{status.LiveView, status.StableView} {
		sn, ok := view.Tip(c.chain(1))
		if !ok || sn.Height != -1 || sn.Hash != "" {
			t.Fatal("SatoshiNet must have a true zero view before starting either node")
		}
	}
	socketInfo, err := os.Lstat(sock)
	compactOK(t, err)
	socketOwner, ok := socketInfo.Sys().(*syscall.Stat_t)
	if !ok || int(socketOwner.Uid) != os.Geteuid() || socketInfo.Mode().Type() != os.ModeSocket || socketInfo.Mode().Perm() != 0600 {
		t.Fatal("native M issuer did not bind the actual owned private Unix socket")
	}
	snSlot, found := nativeReceivingSlot(boundSlots, c.chain(1))
	if !found {
		t.Fatal("native M manifest has no receiving ChainSlot")
	}
	instanceManifest, err := status.Identity.Manifest()
	compactOK(t, err)
	indexedEndpoint, semiParameters := "", ""
	if m2 {
		indexedEndpoint, semiParameters = c.endpoint, params
	}
	binding, err := json.Marshal(struct {
		Socket           string `json:"socket"`
		Instance         string `json:"instance"`
		BitcoinGenesis   string `json:"bitcoin_genesis"`
		Universe         string `json:"universe"`
		BootstrapPubKey  string `json:"bootstrap_pubkey"`
		InstanceManifest []byte `json:"instance_manifest"`
		IndexerEndpoint  string `json:"indexer_endpoint,omitempty"`
		SemiParameters   string `json:"semi_parameters,omitempty"`
	}{sock, status.Identity.Instance, btcGenesis, status.Identity.Universe, bootKey, instanceManifest, indexedEndpoint, semiParameters})
	compactOK(t, err)
	var boot, core *nativeMNode
	// LIFO: close both FD authorities and drain their children before the indexer.
	t.Cleanup(func() { nativeMDrain(t, boot, core) })
	boot = nativeMSpawn(t, dir, "node", c.sn, l1, bootKey, bootWords, string(binding))
	core = nativeMSpawn(t, dir, "core", coreRPC, l1, coreKey, coreWords, string(binding))
	nativeMWaitNode(t, ctx, boot, snGenesis.String(), true)
	nativeMWaitNode(t, ctx, core, snGenesis.String(), false)
	c.root = satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	var feeScript []byte
	if m2 {
		feeScript, err = satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(nativeMRecvSub))
		compactOK(t, err)
	}
	parent, fund := nativeMWarm(c, boot, core, snGenesis, os.Getenv("XAP_NATIVE_M_L1_OUTPOINT"), feeScript)
	bridge := nativeMPlain(t, ctx, boot, core, nativeMBridge, parent, snhash.Hash{})
	c.waitHeads()

	c.signer, err = xapsdk.NewHostWallet(c.root, 3)
	compactOK(t, err)
	regtestRPC(t, c.btc, "getnewaddress", []any{}, true, &c.mining)
	batches := 1
	if m2 {
		batches = 2
	}
	mints, _ := nativeMFixedGasBatches(c, batches)
	mint := mints[0]
	var paid *nativeM2Mint
	var localT map[string]any
	if m2 {
		local := c.issueBTCPaidT(mints[0], "localtasset")
		localT = c.transferBTCPaidT(local)
		mint = mints[1]
		x := c.issueBTCPaidT(mint, "proofm2asset")
		paid = &x
	}
	// Fund the M2 successor in whole GAS rather than the old tiny raw
	// coefficient. Leave a positive asset balance after its candidate-height
	// M-to-T debit, even when the tariff or GAS precision changes.
	exportGas := big.NewInt(1000)
	if m2 {
		rates, err := amount.FeeRatesAt(c.chain(1), nativeMSpendBlock)
		compactOK(t, err)
		charge := rates.NewFee()
		compactOK(t, charge.Add(amount.FeeAssetHidden, true))
		compactOK(t, charge.Add(amount.FeeTransparent, false))
		exportGas, err = charge.Quote(policy.Precision(), 0, new(big.Int))
		compactOK(t, err)
		exportGas.Mul(exportGas, big.NewInt(2))
	}
	o := c.prepareBTCNativeMOriginal(mint, set.Lookup(pins[0].Name), compactETFeeSat, exportGas, paid)
	c.etBroadcast(c.chain(0), o.raw, o.host.String())
	hash := c.mineBTC(o.host.String())
	c.waitHeads()
	origin, txs := nativeMBTCBlock(c, btcGenesis, c.tip(0), hash)
	r, rawR := nativeMAnchor(c, o, origin, txs, snSlot)
	anchor, err := xapsdk.BitcoinSemiSNRegistration(o.terms.Context, txs[1], o.carrier, o.target, c.network)
	compactOK(t, err)
	if anchor.TxID() != r || !bytes.Equal(anchor.FullBytes(), rawR) {
		t.Fatal("wallet registration differs from the retained canonical BTC source")
	}
	c.boundaryWait(func() bool {
		return nativeMSettlement(c, o, origin, hash, origin.Height, nativeMBridge, bridge.String(), "", "", r)
	})
	c.etBroadcast(c.chain(1), anchor.FullBytes(), anchor.TxID().String())
	c.checkRegistrationInPool(boot, r)
	registration, _ := nativeTControlFrame(c, boot, 14, nativeMRegister, bridge, r, snhash.Hash{}, nil)
	_, rBlock, rawBlock := nativeMSNBlock(t, boot, nativeMRegister, registration.String())
	if rBlock.Header.PrevBlock != bridge || len(rBlock.Transactions) != 2 {
		t.Fatal("canonical R does not occupy its actual intended native slot")
	}
	frame, err := snwire.EncodeNativeXAPBTCInboundMSlottedBase(rBlock.Transactions[1], snwire.NativeXAPContext{Universe: u, ExecChain: [2]byte{1, 2}},
		snwire.TxVersion, snSlot, snchain.MaxBlockBaseSize)
	compactOK(t, err)
	if !bytes.Equal(frame.FullBytes(), rawR) {
		t.Fatal("canonical R does not preserve its exact native FE bytes")
	}
	c.submitRegistrationBlock(core, rawBlock)
	_, _, coreRaw := nativeMSNBlock(t, core, nativeMRegister, registration.String())
	if !bytes.Equal(coreRaw, rawBlock) {
		t.Fatal("Core independently stored a different native R block")
	}
	for _, node := range []*nativeMNode{boot, core} {
		nativeMReceipt(t, node, o, origin, r, registration, bridge, snhash.Hash{})
	}
	if c.tip(0) != origin.Height {
		t.Fatal("native registration unexpectedly advanced Bitcoin or waited for H+6")
	}
	c.boundaryWait(func() bool {
		return nativeMSettlement(c, o, origin, hash, origin.Height, nativeMRegister, registration.String(), registration.String(), "", r)
	})
	depth := c.etGenerateBTC(nativeMBTCDepth, c.mining)
	btcParent := hash
	for i, next := range depth {
		e, transactions := nativeMBTCBlock(c, btcGenesis, origin.Height+uint64(i)+1, next)
		if e.ParentHash != btcParent || len(transactions) != 1 {
			t.Fatal("Bitcoin H+6 did not extend the original exact branch with empty maturity blocks")
		}
		btcParent = next
	}
	for _, node := range []*nativeMNode{boot, core} {
		nativeMReceipt(t, node, o, origin, r, registration, bridge, snhash.Hash{})
	}
	c.boundaryWait(func() bool {
		return nativeMSettlement(c, o, origin, btcParent, origin.Height+nativeMBTCDepth, nativeMRegister, registration.String(), registration.String(), "", r)
	})
	child := nativeMPlain(t, ctx, boot, core, nativeMChild, registration, r)
	for _, node := range []*nativeMNode{boot, core} {
		nativeMReceipt(t, node, o, origin, r, registration, bridge, child)
	}
	c.waitHeads()
	c.boundaryWait(func() bool {
		return nativeMSettlement(c, o, origin, btcParent, origin.Height+nativeMBTCDepth, nativeMChild, child.String(), registration.String(), child.String(), r)
	})
	// Report only public locators and the independently checked original fee.
	// A native receipt and a fee settlement are not a wallet spendability claim.
	result := map[string]any{"instance": o.instance, "bitcoin_host": o.host.String(),
		"bitcoin_witness": o.witness.String(), "bitcoin_block": origin.Hash, "bitcoin_h_plus_6": btcParent,
		"original": o.original.String(), "satoshinet_registration": r.String() + ":0", "satoshinet_r_block": registration.String(),
		"satoshinet_r_plus_1": child.String(), "btc_xap_fee": o.fee.String(), "btc_source_effect_verified_at_h": true,
		"ordinary_registration_verified": true}
	if m2 {
		result["btc_local_t"] = localT
		nativeM2Spend(c, boot, core, o, origin, btcParent, rBlock.Transactions[1], child, fund, set, result, snSlot)
	}
	report, err = json.MarshalIndent(result, "", "  ")
	compactOK(t, err)
}
