package xap

import (
	"bytes"
	"context"
	"io"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// readAcceptedRegtestBitcoinFullMint binds an already accepted F P:0 to its
// original Bitcoin transaction, including witness, in the configured live
// view. The caller selects P and supplies untrusted public raw block bytes,
// never the expected H, W, host position or carrier. Only the pinned index
// establishes accepted XAP history. This does not establish new consensus,
// proof validity, maturity, ownership or current spendability.
func (c *IndexClient) readAcceptedRegtestBitcoinFullMint(ctx context.Context, q indexapi.Query, n CompactNetwork,
	p envelope.TxID, rawBlock []byte) (txcore.BTCPrivateMint, error) {
	var zero txcore.BTCPrivateMint
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live ||
		p == (envelope.TxID{}) || len(rawBlock) == 0 {
		return zero, indexapi.ErrRequest
	}
	if len(rawBlock) > wire.MaxBlockPayload {
		return zero, indexapi.ErrTooLarge
	}
	q, err := c.beginBTCGas(ctx, q, n)
	if err != nil {
		return zero, err
	}
	origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: p.String()})
	if err != nil {
		return zero, err // an unaccepted or still-pending carrier is not an origin
	}
	if origin.System || origin.Chain != btc {
		return zero, indexapi.ErrUnsupported
	}
	h, err := indexapi.ParseTxID(origin.HostTxID)
	if err != nil {
		return zero, err
	}
	scan, err := c.ScanBlock(ctx, indexapi.ScanRequest{Query: q, Chain: btc, Height: origin.Block.Height,
		BlockHash: origin.Block.Hash, Limit: indexapi.MaxItems})
	if err != nil {
		return zero, err
	}
	var record *indexapi.Action
	for i := range scan.Actions {
		if scan.Actions[i].TxID != origin.TxID {
			continue
		}
		if record != nil {
			return zero, indexapi.ErrChanged
		}
		record = &scan.Actions[i]
	}
	if record == nil {
		return zero, indexapi.ErrChanged
	}
	position, err := indexapi.DecimalUint(record.Position)
	if err != nil {
		return zero, err
	}
	height, slot, err := sutxo.SplitBirthPosition(position)
	if err != nil || height != origin.Block.Height || slot == 0 || slot >= sutxo.SystemTxIndex {
		return zero, indexapi.ErrRequest
	}
	host, err := readBitcoinFullMintSlot(rawBlock, origin.Block.Hash, slot, h)
	if err != nil {
		return zero, err
	}

	// Scan returns the complete accepted envelope, not a trusted vout.
	// Reject ambiguity rather than letting another output select the proof.
	var carrier uint32
	found := false
	for i, out := range host.TxOut {
		raw, ok, err := chainindex.OPReturn(out.PkScript, n.Budget.Bytes)
		if err != nil || !ok || !bytes.Equal(raw, record.Envelope) {
			continue
		}
		if found {
			return zero, chainindex.ErrEvidence
		}
		carrier, found = uint32(i), true
	}
	if !found {
		return zero, chainindex.ErrEvidence
	}
	mint, raw, err := txcore.ReadBTCPrivateMint(host, carrier, n.Policy.Instance(), h, host.WitnessHash(), n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	if mint.Tier() != txcore.TierFullyHidden {
		return zero, indexapi.ErrUnsupported
	}
	outs := mint.Outputs()
	if !bytes.Equal(raw, record.Envelope) || mint.TxID() != p || len(outs) == 0 || outs[0].Physical ||
		outs[0].ID != (envelope.OutPoint{Hash: p, Index: 0}) || len(outs[0].PkScript) != 0 {
		return zero, chainindex.ErrEvidence
	}
	if err := c.current(ctx, *q.ExpectedView); err != nil {
		return zero, err
	}
	return mint, nil
}

// The expected block hash and actual slot come from accepted history. Both
// commitments must pass before using the transaction's W. Neither doing
// that nor decoding its coinbase validates chain work or script consensus.
func readBitcoinFullMintSlot(raw []byte, blockHash string, slot uint64, h envelope.TxID) (*wire.MsgTx, error) {
	if len(raw) > wire.MaxBlockPayload {
		return nil, indexapi.ErrTooLarge
	}
	// Verify framing and deserialize the same owned bytes. The caller cannot
	// change any declared lengths or counts between the two passes.
	raw = bytes.Clone(raw)
	if err := checkBitcoinFullMintBlockFrame(raw, blockHash, slot); err != nil {
		return nil, err
	}
	var msg wire.MsgBlock
	r := bytes.NewReader(raw)
	if err := msg.Deserialize(r); err != nil || r.Len() != 0 || msg.BlockHash().String() != blockHash ||
		slot == 0 || slot >= uint64(len(msg.Transactions)) {
		return nil, chainindex.ErrEvidence
	}
	var canonical bytes.Buffer
	if err := msg.Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), raw) {
		return nil, chainindex.ErrEvidence
	}
	block := btcutil.NewBlock(&msg)
	txs := block.Transactions()
	seen := make(map[envelope.TxID]struct{}, len(txs))
	for i, tx := range txs {
		if blockchain.IsCoinBase(tx) != (i == 0) {
			return nil, chainindex.ErrEvidence
		}
		id := *tx.Hash()
		if _, duplicate := seen[id]; duplicate {
			return nil, chainindex.ErrEvidence // reject mutation by duplicate transaction leaves
		}
		seen[id] = struct{}{}
	}
	if blockchain.CalcMerkleRoot(txs, false) != msg.Header.MerkleRoot || blockchain.ValidateWitnessCommitment(block) != nil {
		return nil, chainindex.ErrEvidence
	}
	host := txs[slot]
	if *host.Hash() != h || !host.MsgTx().HasWitness() {
		return nil, chainindex.ErrEvidence
	}
	return host.MsgTx(), nil
}

// Local resource limit for this opt-in SDK intake, not a Bitcoin validity
// rule: aggregate transactions, inputs, outputs and witness stack entries.
const btcFullMintBlockObjects = 1 << 16

// Only checks framing and decoder resource bounds. Consensus, transaction
// identities and commitments still use the stock decoder and verifiers.
func checkBitcoinFullMintBlockFrame(raw []byte, blockHash string, slot uint64) error {
	const minTxIn = 36 + 1 + 4 // outpoint, empty script prefix, sequence
	const minTx = 4 + 1 + minTxIn + 1 + wire.MinTxOutPayload + 4
	p := bitcoinFullMintFrame{r: bytes.NewReader(raw), objectsLeft: btcFullMintBlockObjects}
	var header wire.BlockHeader
	if err := header.Deserialize(p.r); err != nil || header.BlockHash().String() != blockHash {
		return chainindex.ErrEvidence
	}
	count, err := p.count(minTx)
	if err != nil {
		return err
	}
	if slot == 0 || slot >= count {
		return chainindex.ErrEvidence
	}
	for range count {
		if !p.skip(4) { // Version
			return chainindex.ErrEvidence
		}
		inputs, err := p.count(minTxIn)
		if err != nil {
			return err
		}
		segwit := inputs == wire.TxFlagMarker
		if segwit {
			flag, err := p.r.ReadByte()
			if err != nil || flag != wire.WitnessFlag {
				return chainindex.ErrEvidence
			}
			inputs, err = p.count(minTxIn)
			if err != nil {
				return err
			}
		}
		if inputs == 0 {
			return chainindex.ErrEvidence
		}
		// The pinned btcd decoder reuses one scratch slab per transaction.
		// Its 4 MiB capacity exceeds MaxBlockPayload; charge all actual
		// scriptSig, PkScript and witness item bytes against this single cap.
		p.scriptsLeft = wire.MaxBlockPayload
		for range inputs {
			if !p.skip(36) || !p.script() || !p.skip(4) {
				return chainindex.ErrEvidence
			}
		}
		outputs, err := p.count(wire.MinTxOutPayload)
		if err != nil {
			return err
		}
		if outputs == 0 {
			return chainindex.ErrEvidence
		}
		for range outputs {
			if !p.skip(8) || !p.script() { // Value and PkScript
				return chainindex.ErrEvidence
			}
		}
		if segwit {
			hasWitness := false
			for range inputs {
				items, err := p.count(1) // each item has at least a length prefix
				if err != nil {
					return err
				}
				hasWitness = hasWitness || items > 0
				for range items {
					if !p.script() {
						return chainindex.ErrEvidence
					}
				}
			}
			if !hasWitness {
				return chainindex.ErrEvidence
			}
		}
		if !p.skip(4) { // LockTime
			return chainindex.ErrEvidence
		}
	}
	if p.r.Len() != 0 {
		return chainindex.ErrEvidence
	}
	return nil
}

type bitcoinFullMintFrame struct {
	r           *bytes.Reader
	compact     [8]byte
	objectsLeft uint64
	scriptsLeft uint64
}

func (p *bitcoinFullMintFrame) count(minBytes int) (uint64, error) {
	n, err := wire.ReadVarIntBuf(p.r, 0, p.compact[:])
	if err != nil || n > uint64(p.r.Len()/minBytes) {
		return 0, chainindex.ErrEvidence
	}
	if n > p.objectsLeft {
		return 0, indexapi.ErrTooLarge
	}
	p.objectsLeft -= n
	return n, nil
}

func (p *bitcoinFullMintFrame) script() bool {
	n, err := wire.ReadVarIntBuf(p.r, 0, p.compact[:])
	if err != nil || n > p.scriptsLeft || !p.skip(n) {
		return false
	}
	p.scriptsLeft -= n
	return true
}

func (p *bitcoinFullMintFrame) skip(n uint64) bool {
	if n > uint64(p.r.Len()) {
		return false
	}
	_, err := p.r.Seek(int64(n), io.SeekCurrent)
	return err == nil
}
