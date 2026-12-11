package xap

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"math/big"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// btcGasNoPrivate recognizes accepted, native BTC Gas entries in the pinned
// compact scan. These exact carriers cannot encode a private output. This
// does not resolve their host payout, recipient, value or spendability; it
// merely keeps the existing private wallet scan independent of those records.
func btcGasNoPrivate(a indexapi.Action, e envelope.Envelope, ctx envelope.Context, n CompactNetwork) (bool, error) {
	if ctx.Chain != 2 {
		return false, nil
	}
	mint := txcore.BTCMintFrame(e)
	deploy := txcore.BTCGasDeployFrame(e)
	if !mint && !deploy {
		return false, nil
	}
	id, err := indexapi.ParseTxID(a.TxID)
	pos, posErr := indexapi.DecimalUint(a.Position)
	_, tx, splitErr := sutxo.SplitBirthPosition(pos)
	if err != nil || id == (envelope.TxID{}) || posErr != nil || splitErr != nil || tx == 0 || tx == sutxo.SystemTxIndex {
		return false, indexapi.ErrRequest // not a published, accepted action row
	}
	if mint {
		mint, err := txcore.ParseBTCMint(e)
		if err != nil || mint.Ticker != "gas" || len(a.Base) == 0 {
			return false, indexapi.ErrRequest
		}
		return true, nil
	}
	if len(a.Base) == 0 {
		return false, indexapi.ErrRequest
	}
	b, err := txcore.Parse(e.Data, n.Budget)
	if err != nil || b.Context != ctx || b.Deployment == nil || b.Deployment.Ticker != "gas" ||
		b.LockTime != 0 || len(b.Inputs) != 0 || len(b.Outputs) != 0 || b.ExtraFee.Sign() != 0 {
		return false, indexapi.ErrRequest
	}
	key, err := b.Deployment.Key(ctx, n.Budget.Bytes)
	if err != nil || key != n.Policy.AssetKey() {
		return false, indexapi.ErrInstance
	}
	return true, nil
}

// PrepareBitcoinGasDeploy appends the fixed proof-free Gas deployment to an
// already chosen, unsigned Bitcoin regtest funding transaction. This pins
// the indexer view and uses its existing complete Gas terms. It supplies no
// deployer identity or asset-vout; the actual Bitcoin payer is authenticated
// separately at admission. BTC outputs, including change, are unchanged.
func (c *IndexClient) PrepareBitcoinGasDeploy(ctx context.Context, q indexapi.Query,
	n CompactNetwork, base *wire.MsgTx) (*wire.MsgTx, error) {
	if base == nil {
		return nil, indexapi.ErrRequest
	}
	q, err := c.beginBTCGas(ctx, q, n)
	if err != nil {
		return nil, err
	}
	v, _, err := c.CompactSnapshot(ctx, indexapi.CompactRequest{Query: q, Chain: 2}, n)
	if err != nil {
		return nil, err
	}
	raw, err := txcore.EncodeBTCGasDeploy(v, n.Budget)
	if err != nil {
		return nil, err
	}
	return appendBTCGasCarrier(base, raw, n.Budget.Bytes)
}

// PrepareBitcoinGasMint builds the common one-recipient form for the local
// Bitcoin regtest. MINT supplies the ticker; the BTC carrier separately routes
// the full batch to the selected real vout. The fixed deployment and current
// state determine the amount written into the carrier and public TxOut.
// Each new draft has a fresh random nonce. This is an unsigned draft,
// not a payer authorization or promise of admission at another block height.
func (c *IndexClient) PrepareBitcoinGasMint(ctx context.Context, q indexapi.Query,
	n CompactNetwork, base *wire.MsgTx, vout uint32) (*wire.MsgTx, error) {
	var rawNonce [8]byte
	if _, err := rand.Read(rawNonce[:]); err != nil {
		return nil, err
	}
	return c.prepareBitcoinGasMint(ctx, q, n, base, vout, binary.LittleEndian.Uint64(rawNonce[:]))
}

// Rebuilding an approved draft during signing must retain its original nonce.
func (c *IndexClient) prepareBitcoinGasMint(ctx context.Context, q indexapi.Query,
	n CompactNetwork, base *wire.MsgTx, vout uint32, nonce uint64) (*wire.MsgTx, error) {
	if base == nil || uint64(vout) >= uint64(len(base.TxOut)) || base.TxOut[vout] == nil {
		return nil, indexapi.ErrRequest
	}
	q, err := c.beginBTCGas(ctx, q, n)
	if err != nil {
		return nil, err
	}
	chain := uint32(2)
	gas, err := c.ResolveName(ctx, indexapi.NameRequest{Query: q, Name: "xap:f:gas", Chain: &chain})
	if err != nil {
		return nil, err
	}
	if gas.Naming == nil || gas.ID != indexapi.Hex(n.Policy.AssetKey()) {
		return nil, indexapi.ErrInstance
	}
	ref := gas.Naming.Ref
	v, _, err := c.CompactSnapshot(ctx, indexapi.CompactRequest{Query: q, Chain: chain, Refs: []string{ref}, MintRef: ref}, n)
	if err != nil {
		return nil, err
	}
	if v.Issuance == nil || v.Issuance.Ref != v.Policy.GasRef {
		return nil, indexapi.ErrNotReady
	}
	batch, _, err := txcore.GasMintBatch(v, "gas")
	if err != nil {
		return nil, err
	}
	tx, err := BuildBitcoinGasMint(base, vout, batch, v.Policy.Gas.Precision, nonce, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	// Check that the actual planned output and registered batch form the
	// same shared Base that will be reconstructed after host authorization.
	commonTx, err := txcore.ReconstructBTCGasMintTransaction(v.Context, tx.TxOut, uint32(len(base.TxOut)), n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	out := commonTx.TxOut[0].Assets[0]
	if out.Amount.Precision != int(v.Policy.Gas.Precision) || out.Amount.Value.Cmp(batch) != 0 {
		return nil, indexapi.ErrRequest
	}
	return tx, nil
}

func (c *IndexClient) beginBTCGas(ctx context.Context, q indexapi.Query, n CompactNetwork) (indexapi.Query, error) {
	if c == nil || ctx == nil || n.Policy == nil || n.Policy.Instance().Chain != 2 {
		return q, indexapi.ErrRequest
	}
	q, status, _, err := c.beginPersonal(ctx, q, 2)
	if err != nil {
		return q, err
	}
	if err := checkNetwork(status, n); err != nil {
		return q, err
	}
	for _, host := range status.Identity.Hosts {
		if host.Chain == 2 && host.Network == "regtest" && host.Genesis == chaincfg.RegressionNetParams.GenesisHash.String() {
			return q, nil
		}
	}
	return q, indexapi.ErrInstance
}

// BuildBitcoinGasMint appends a zero-sat OP_RETURN to an unsigned BTC funding
// plan the caller has already reviewed, including all BTC amounts and change.
// vout is the single actual destination for the entire Gas batch. The carrier
// contains the actual canonical issuance amount/precision and nonce, but no
// duplicate payout script, split count, fee, XAP change or second MINT tag.
// Other wallets may place the carrier anywhere. Inputs remain unsigned; check
// current issuance, actual spender, safe funding and approved BTC fees before
// signing. Use the final host TxHash():vout for output identity.
func BuildBitcoinGasMint(base *wire.MsgTx, vout uint32, batch *big.Int, precision uint8, nonce uint64, maxBytes int) (*wire.MsgTx, error) {
	raw, err := txcore.PackBTCMint("gas", vout, batch, precision, nonce, maxBytes)
	if err != nil {
		return nil, err
	}
	tx, err := appendBTCGasCarrier(base, raw, maxBytes)
	if err != nil {
		return nil, err
	}
	p, err := txcore.ReadBTCMint(tx.TxOut, uint32(len(base.TxOut)), maxBytes)
	if err != nil || p.Ticker != "gas" || p.Vout != vout || p.Nonce != nonce ||
		p.Amount.Precision != int(precision) || p.Amount.Value.Cmp(batch) != 0 {
		return nil, indexapi.ErrRequest
	}
	return tx, nil
}

// One wallet convention for both BTC Gas operations: do not move an existing
// physical output or modify an already signed native transaction.
func appendBTCGasCarrier(base *wire.MsgTx, raw []byte, maxBytes int) (*wire.MsgTx, error) {
	if base == nil || len(base.TxIn) == 0 || len(base.TxOut) == 0 ||
		uint64(len(base.TxOut)) >= uint64(^uint32(0)) {
		return nil, indexapi.ErrRequest
	}
	for _, in := range base.TxIn {
		if in == nil || len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return nil, indexapi.ErrRequest // never change a signed transaction
		}
	}
	var sats int64
	for _, out := range base.TxOut {
		if out == nil || out.Value < 0 || out.Value > btcutil.MaxSatoshi-sats {
			return nil, indexapi.ErrRequest
		}
		sats += out.Value // once per physical output, not once per asset
		if _, found, _ := chainindex.OPReturn(out.PkScript, maxBytes); found {
			return nil, indexapi.ErrRequest // do not compete with an existing XAP candidate
		}
	}
	if base.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	tx := base.Copy()
	script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(raw).Script()
	if err != nil {
		return nil, err
	}
	decoded, found, err := chainindex.OPReturn(script, maxBytes)
	if err != nil || !found || !bytes.Equal(decoded, raw) {
		return nil, indexapi.ErrRequest
	}
	tx.AddTxOut(wire.NewTxOut(0, script))
	if tx.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	return tx, nil
}
