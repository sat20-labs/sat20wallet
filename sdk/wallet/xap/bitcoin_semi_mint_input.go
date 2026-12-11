package xap

import (
	"bytes"
	"context"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// PrepareRegtestBitcoinSemiMintInput recovers an explicitly selected, current
// M MINT H:vout and its accepted DEPLOY for local T/M proof construction.
// The two XAP transaction IDs are public locators chosen before recovery.
// Bitcoin original bytes only supply the exact prevout and carrier committed
// by the accepted H; they cannot substitute for acceptance in the pinned view.
// The opening is local proof material, not a balance response or a reservation.
// The deployment supplies immutable identity and precision only (Issued is nil).
// The caller must still reserve/recheck the coin and get native authorization
// before spending; neither local recovery nor gettxout guarantees a later spend.
func (c *IndexClient) PrepareRegtestBitcoinSemiMintInput(ctx context.Context, q indexapi.Query,
	mintID, deployID envelope.TxID, id envelope.OutPoint, original []byte, n CompactNetwork,
	w *HostWallet) (txcore.SemiPrevious, *txcore.SemiOpening, txcore.BTCPublicMintDeployment, error) {
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	fail := func(err error) (txcore.SemiPrevious, *txcore.SemiOpening, txcore.BTCPublicMintDeployment, error) {
		return txcore.SemiPrevious{}, nil, txcore.BTCPublicMintDeployment{}, err
	}
	if q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live || w == nil || nilWallet(w.backend) ||
		id.Hash == (envelope.TxID{}) || mintID == (envelope.TxID{}) || deployID == (envelope.TxID{}) || mintID == deployID {
		return fail(indexapi.ErrRequest)
	}
	source, ok := w.backend.(common.XAPKeySource)
	if !ok {
		return fail(indexapi.ErrUnsupported)
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return fail(err)
	}
	fund, err := readBTCFees([]BitcoinFeeInput{{PreviousTransaction: original, OutputIndex: id.Index}}, script)
	if err != nil {
		return fail(err)
	}
	if fund.points[0] != id {
		return fail(indexapi.ErrRequest)
	}
	q, err = c.beginBTCGas(ctx, q, n)
	if err != nil {
		return fail(err)
	}
	xctx := n.Policy.Instance()
	origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: mintID.String()})
	if err != nil {
		return fail(err)
	}
	if origin.System || origin.Chain != btc || origin.HostTxID != id.Hash.String() {
		return fail(indexapi.ErrNotFound)
	}
	// Same-domain M has no extra maturity at birth. Its accepted mint already
	// checks inherited input maturity at inclusion.
	block, err := c.ScanBlock(ctx, indexapi.ScanRequest{Query: q, Chain: btc, Height: origin.Block.Height,
		BlockHash: origin.Block.Hash, Limit: indexapi.MaxItems})
	if err != nil {
		return fail(err)
	}
	var record *indexapi.Action
	for i := range block.Actions {
		if block.Actions[i].TxID == origin.TxID {
			if record != nil {
				return fail(indexapi.ErrChanged)
			}
			record = &block.Actions[i]
		}
	}
	if record == nil {
		return fail(indexapi.ErrChanged)
	}
	position, err := indexapi.DecimalUint(record.Position)
	if err != nil {
		return fail(err)
	}
	_, slot, err := sutxo.SplitBirthPosition(position)
	if err != nil || slot == 0 || slot >= sutxo.SystemTxIndex {
		return fail(indexapi.ErrRequest)
	}
	base, out, err := bindAcceptedBTCSemiMintInput(xctx, mintID, id, fund.txs[0], record.Envelope, record.Base, n.Slots, map[string]uint8{"gas": n.Policy.Precision()}, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	deployment, err := c.ReadBTCPublicDeployment(ctx, q, deployID, n)
	if err != nil {
		return fail(err)
	}
	ready, err := asset.MintMature(deployment.Origin.Chain, deployment.Origin.Block.Height, origin.Block.Height)
	if err != nil || !ready {
		return fail(ErrPersonalImmature)
	}
	dep := txcore.BTCPublicMintDeployment{Host: txcore.NativeDeployment{HostChain: deployment.Origin.Chain,
		HostTxID: deployment.Origin.HostTxID}, Terms: deployment.Terms, Height: deployment.Origin.Block.Height}

	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: []string{id.String()}}); err != nil {
		return fail(err)
	}
	// An XAP-unspent output may already have been spent in Bitcoin by a
	// rejected directive. Reuse the same instance's existing native check.
	// Only send the public, H-committed non-witness bytes, never the candidate
	// witness or anything obtained after decrypting the private opening.
	var parent bytes.Buffer
	if err = fund.txs[0].SerializeNoWitness(&parent); err != nil {
		return fail(err)
	}
	facts, err := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Chain: btc},
		Inputs: []indexapi.FeeInput{{PreviousTransaction: parent.Bytes(), OutputIndex: id.Index}}})
	if err != nil {
		return fail(err)
	}
	head, ok := q.ExpectedView.Tip(btc)
	if !ok || facts.Head != head {
		return fail(indexapi.ErrChanged)
	}
	if !facts.Inputs[0].Unspent {
		return fail(indexapi.ErrNotFound)
	}
	if facts.Inputs[0].Coinbase || facts.Inputs[0].Confirmations != uint64(head.Height)-origin.Block.Height+1 {
		return fail(indexapi.ErrChanged)
	}
	if err = c.current(ctx, *q.ExpectedView); err != nil {
		return fail(err)
	}
	// No further queries are chosen by a recovered ticker or possession of
	// the viewing key. Recheck the pinned payment subaccount before deriving.
	pk := w.backend.GetPubKey()
	if pk == nil || !bytes.Equal(pk.SerializeCompressed(), w.publicKey) || w.backend.GetAddress() != w.address ||
		w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
		return fail(indexapi.ErrInstance)
	}
	keys, err := DerivePersonalKeys(source, w.id.SubAccountId, xctx.Universe)
	if err != nil {
		return fail(err)
	}
	defer keys.Clear()
	v := txcore.View{Context: xctx, Enabled: map[uint32]bool{btc: true}}
	opening, err := txcore.OpenBTCSemiMintOutput(v, dep, base, n.Budget.Bytes, fund.outs[0].PkScript, keys.ViewSecret)
	if err != nil {
		return fail(err)
	}
	return txcore.SemiPrevious{ID: id, Context: xctx, Num: 0, Output: out}, &opening, dep, nil
}

// This binding is not a host inclusion or witness verifier. It only proves
// that the outputs and exact accepted carrier are committed by the same H.
func bindAcceptedBTCSemiMintInput(ctx envelope.Context, p envelope.TxID, id envelope.OutPoint,
	host *wire.MsgTx, raw, acceptedBase []byte, slots map[byte]uint32, precisions map[string]uint8, maxBytes int) ([]byte, txcore.TieredTransferOutput, error) {
	var zero txcore.TieredTransferOutput
	if host == nil || host.TxHash() != id.Hash {
		return nil, zero, indexapi.ErrChanged
	}
	mint, err := txcore.ParseBTCPrivateMint(raw, ctx, maxBytes)
	if err != nil {
		return nil, zero, err
	}
	if mint.Tier() != txcore.TierAssetHidden {
		return nil, zero, indexapi.ErrUnsupported
	}
	var carrier uint32
	found := false
	for i, out := range host.TxOut {
		payload, ok, err := chainindex.OPReturn(out.PkScript, maxBytes)
		if err != nil || !ok || !bytes.Equal(payload, raw) {
			continue
		}
		if found {
			return nil, zero, indexapi.ErrRequest
		}
		carrier, found = uint32(i), true
	}
	if !found {
		return nil, zero, indexapi.ErrChanged
	}
	canonical, derived, outs, err := mint.CanonicalBase(host, carrier, id.Hash, slots, precisions, maxBytes)
	if err != nil || !bytes.Equal(canonical, acceptedBase) || derived != p || len(outs) == 0 || outs[0].ID != id || !outs[0].Physical {
		return nil, zero, indexapi.ErrChanged
	}
	base := mint.BodyBytes()
	body, err := txcore.DecodePrivateMintBody(base, ctx, maxBytes)
	if err != nil {
		return nil, zero, err
	}
	vouts := make([]uint32, len(outs))
	for i, out := range outs {
		if !out.Physical {
			return nil, zero, indexapi.ErrUnsupported
		}
		vouts[i] = out.ID.Index
	}
	if _, err = txcore.MatchBTCTransferVouts(host, carrier, body.TieredTransfer, vouts); err != nil {
		return nil, zero, err
	}
	return base, body.Outputs[0], nil
}
