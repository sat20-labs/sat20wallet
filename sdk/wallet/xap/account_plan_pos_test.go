//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/mempool"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
)

// One scheduled Bootstrap in this disposable network. The follower gets
// only its public identity and advances its own sorter from accepted blocks.
type planPOS struct {
	market *planMarketNode
	key    *btcec.PrivateKey
	pub    string
	seq    *sncommon.MiningSequenceMgr
	reward btcutil.Address
	height int
	hash   chainhash.Hash
}

func newPlanPOS(t *testing.T) *planPOS {
	t.Helper()
	key, err := btcec.NewPrivateKey()
	planOK(t, err)
	t.Cleanup(key.Zero)
	return &planPOS{key: key, pub: hex.EncodeToString(key.PubKey().SerializeCompressed())}
}

func (p *planPOS) bind(t *testing.T, params *chaincfg.Params) {
	t.Helper()
	p.hash = *params.GenesisHash
	p.seq = sncommon.NewMiningSequenceMgr(params)
	planOK(t, p.seq.Init(map[string]*sncommon.CoreNodeInfo{p.pub: sncommon.NewCoreNodeInfo(nil)}, 0, ""))
	addr, err := btcutil.DecodeAddress(p.seq.GetCurrentMiningAddr(), params)
	planOK(t, err)
	p.reward = addr
}

func (p *planPOS) GetSeqMgr() *sncommon.MiningSequenceMgr { return p.seq }

func (p *planPOS) GetInternalTip() (int, chainhash.Hash, bool) {
	return p.height, p.hash, p.seq != nil
}

func (p *planPOS) InternalTipReady(h int, hash *chainhash.Hash) bool {
	return hash != nil && p.seq != nil && h == p.height && p.hash == *hash
}

func (p *planPOS) EnsureInternalTip(h int, hash *chainhash.Hash, _ int) error {
	if !p.InternalTipReady(h, hash) {
		return chainview.ErrNotReady
	}
	return nil
}

func (p *planPOS) WaitForInternalTip(h int, hash *chainhash.Hash, _ <-chan struct{}) error {
	return p.EnsureInternalTip(h, hash, h)
}

func (p *planPOS) sign(data []byte) ([]byte, error) {
	if p.key == nil {
		return nil, chainview.ErrNotReady
	}
	return ecdsa.Sign(p.key, chainhash.HashB(data)).Serialize(), nil
}

func (p *planPOS) coinbase(t *testing.T, height int32) ([]byte, []byte) {
	t.Helper()
	script, err := txscript.PayToAddrScript(p.reward)
	planOK(t, err)
	sig, err := p.sign(sncommon.GetScriptSignData(int(height), 0))
	planOK(t, err)
	return script, sig
}

func (n *planNativeHost) advanceSorter(t *testing.T, h int32) {
	t.Helper()
	p := n.pos
	if p == nil {
		return
	}
	stored, err := n.node.BlockByHeight(h)
	planOK(t, err)
	block := stored.MsgBlock()
	if int(h) != p.height+1 || block.Header.PrevBlock != p.hash || *stored.Hash() != n.tip().Hash {
		t.Fatalf("sorter cannot follow block %d", h)
	}
	params := n.node.ChainParams()
	addr := sncommon.GetMiningAddress(block, params)
	if params.POSV2Active(h) {
		planOK(t, sn.ValidatePOSWitnessCommitment(stored, false))
		miner, approver, reward, err := p.seq.POSMiningInfo(block.Transactions[0], int(h))
		planOK(t, err)
		if miner != p.pub || approver != p.pub || reward != addr {
			t.Fatalf("unexpected PoS identities at %d", h)
		}
		key, err := hex.DecodeString(approver)
		planOK(t, err)
		pub, err := btcec.ParsePubKey(key)
		planOK(t, err)
		sig, err := ecdsa.ParseDERSignature(block.Transactions[0].TxIn[0].Witness[1])
		planOK(t, err)
		if !sncommon.VerifyMessage(pub, sncommon.POSApprovalMessage(params.Net, h, *stored.Hash()), sig) {
			t.Fatalf("invalid stored approval at %d", h)
		}
	}
	planOK(t, p.seq.MoveMiningAddr(int(h), addr))
	p.height, p.hash = int(h), *stored.Hash()
	if p.market != nil {
		p.market.record(t, n.node, block, int64(h))
	}
}

func (n *planNativeHost) refuseApproval(t *testing.T, proposal *wire.MsgBlock, want func(error) bool) {
	t.Helper()
	before := n.tip()
	b, err := n.node.ApprovePOSBlock(proposal, n.pos.pub, func([]byte) ([]byte, error) {
		t.Fatal("invalid or incomplete proposal reached the Bootstrap signer")
		return nil, chainview.ErrNotReady
	})
	if !want(err) || b != nil || n.tip() != before {
		t.Fatalf("PoS refusal at parent %d: %v", before.Height, err)
	}
}

func (n *planNativeHost) approve(t *testing.T, proposal *wire.MsgBlock, height int32) {
	t.Helper()
	planOK(t, sn.ValidatePOSWitnessCommitment(btcutil.NewBlock(proposal), true))
	expected := sncommon.POSApprovalMessage(n.node.ChainParams().Net, height, proposal.BlockHash())
	calls := 0
	block, err := n.node.ApprovePOSBlock(proposal, n.pos.pub, func(data []byte) ([]byte, error) {
		calls++
		if !bytes.Equal(data, expected) {
			t.Fatal("Bootstrap signer received a different proposal")
		}
		return n.pos.sign(data)
	})
	planOK(t, err)
	if calls != 1 || block == nil || block.Height() != height || *block.Hash() != proposal.BlockHash() ||
		n.tip().Hash != *block.Hash() || len(proposal.Transactions[0].TxIn[0].Witness) != 1 {
		t.Fatalf("PoS approval at %d: signatures=%d", height, calls)
	}
	raw, err := block.Bytes()
	planOK(t, err)
	stored, err := n.node.BlockByHeight(height)
	planOK(t, err)
	got, err := stored.Bytes()
	planOK(t, err)
	if !bytes.Equal(raw, got) {
		t.Fatalf("approved and stored bytes differed at %d", height)
	}
	t.Logf("PoS %d: signed once and stored %d non-coinbase transactions, %d bytes", height, len(proposal.Transactions)-1, len(raw))
}

// Re-reading a committed approval is independent of the next proposal's
// source view. It must never consume a second source or invoke a signer.
func (n *planNativeHost) checkStoredAck(t *testing.T, proposal *wire.MsgBlock) {
	t.Helper()
	before := n.tip()
	original, err := n.node.BlockByHeight(int32(before.Height))
	planOK(t, err)
	want, err := original.Bytes()
	planOK(t, err)
	n.incomplete = true
	defer func() { n.incomplete = false }()
	reads := n.sourceReads.Load()
	noSign := func([]byte) ([]byte, error) {
		t.Fatal("stored registration requested another signature")
		return nil, chainview.ErrNotReady
	}
	for _, retry := range []*wire.MsgBlock{proposal, original.MsgBlock()} {
		ack, err := n.node.ApprovePOSBlock(retry, n.pos.pub, noSign)
		if err != nil || ack == nil {
			t.Fatalf("stored registration acknowledgement at %d: %v", before.Height, err)
		}
		raw, err := ack.Bytes()
		planOK(t, err)
		if !bytes.Equal(raw, want) || n.tip() != before {
			t.Fatal("acknowledgement changed the registration or canonical block")
		}
	}
	for i := range 2 {
		changed := original.MsgBlock().Copy()
		changed.Transactions[0].TxIn[0].Witness[i][0] ^= 1
		if changed.BlockHash() != proposal.BlockHash() {
			t.Fatal("witness variant changed the header")
		}
		n.refuseApproval(t, changed, func(err error) bool {
			var rule sn.RuleError
			return errors.As(err, &rule) && rule.ErrorCode == sn.ErrDevXAPCombinedInvalid
		})
	}
	if n.sourceReads.Load() != reads {
		t.Fatal("stored registration requested source evidence again")
	}
	t.Logf("PoS %d: unsigned and signed retries returned canonical bytes, both witness variants refused", before.Height)
}

func (n *planNativeHost) templates(t *testing.T, pool *mempool.TxPool) func(...*wire.MsgTx) *wire.MsgBlock {
	t.Helper()
	return n.templateFee(t, pool, 0)
}

func (n *planNativeHost) templateFee(t *testing.T, pool *mempool.TxPool, sats int64) func(...*wire.MsgTx) *wire.MsgBlock {
	t.Helper()
	g, err := mining.NewPlanTestGenerator(n.node, pool, n.pos.sign, n.pos.market.builder())
	planOK(t, err)
	return func(want ...*wire.MsgTx) *wire.MsgBlock {
		t.Helper()
		tmpl, err := g.NewBlockTemplate(n.pos.reward)
		planOK(t, err)
		if len(want) == 1 && want[0] == nil {
			want = nil
		}
		size := len(want) + 1
		b := tmpl.Block
		if len(b.Transactions) != size || len(tmpl.Fees) != size || tmpl.Fees[0] != -sats ||
			b.Header.PrevBlock != n.tip().Hash || tmpl.Height != int32(n.tip().Height)+1 ||
			b.Transactions[0].TxOut[0].Value != sn.CalcBlockSubsidy(tmpl.Height, n.node.ChainParams())+sats {
			t.Fatalf("unexpected template at %d: members=%d fees=%v", tmpl.Height, len(b.Transactions), tmpl.Fees)
		}
		// Equal-fee registrations can be selected in either order.
		if len(want) > 1 && sats != 0 {
			t.Fatal("only registration batches are expected here")
		}
		remaining := make(map[string]*wire.MsgTx, len(want))
		for _, tx := range want {
			remaining[tx.TxHash().String()] = tx
		}
		for i, tx := range b.Transactions[1:] {
			id := tx.TxHash().String()
			expected := remaining[id]
			if expected == nil || tmpl.Fees[i+1] != sats || tx.WitnessHash() != expected.WitnessHash() {
				t.Fatal("miner altered a transaction or charged an unexpected sat fee")
			}
			delete(remaining, id)
		}
		planOK(t, sn.ValidatePOSWitnessCommitment(btcutil.NewBlock(b), true))
		return b
	}
}
