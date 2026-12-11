package xap

import (
	"bytes"
	"context"
	"errors"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// RecoverRegtestBitcoinSemiOpening opens one explicitly selected H:vout of a
// currently accepted ordinary BTC regtest M transfer. The publication preserves
// H:vout, the logical ordinal, P, and exact original carrier including its
// proof. The opening is private local material, not a CompactCoin, an
// independent verification of the host/proof, or evidence of spendability.
//
// publicRefs must be selected independently of any decrypted holdings. A gap
// in that registry fails closed, without returning a hidden ticker or querying
// the indexer again. The viewing key comes from the pinned payment subaccount.
func (c *IndexClient) RecoverRegtestBitcoinSemiOpening(ctx context.Context, q indexapi.Query, id envelope.OutPoint,
	publicRefs []asset.Ref, n CompactNetwork, w *HostWallet) (*txcore.SemiOpening, indexapi.PublicationResponse, error) {
	const regtest = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	fail := func(err error) (*txcore.SemiOpening, indexapi.PublicationResponse, error) {
		return nil, indexapi.PublicationResponse{}, err
	}
	if w == nil || nilWallet(w.backend) || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live ||
		id.Hash == (envelope.TxID{}) || len(publicRefs) == 0 {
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
	payment, err := txcore.BTCSemiPayment(script)
	if err != nil {
		return fail(err)
	}
	// Reuse the SDK's exact Bitcoin regtest identity and network-policy checks.
	q, err = c.beginBTCGas(ctx, q, n)
	if err != nil {
		return fail(err)
	}
	v, _, err := c.CompactPublicDeploymentView(ctx, q, regtest, publicRefs, n)
	if err != nil {
		return fail(err)
	}
	pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id.String()})
	if err != nil {
		return fail(err)
	}
	if !pub.Current {
		return fail(indexapi.ErrNotFound)
	}
	if pub.System || pub.Chain != regtest || pub.HostTxID != id.Hash.String() {
		return fail(indexapi.ErrUnsupported)
	}
	env, err := envelope.Decode(pub.Envelope, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	routed, err := txcore.ParseBTCTransfer(env, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	if routed.Body.Context != v.Context || len(env.Proofs) == 0 ||
		uint64(pub.Output) >= uint64(len(routed.Vouts)) || routed.Vouts[pub.Output] != id.Index {
		return fail(indexapi.ErrRequest)
	}
	out := routed.Body.Outputs[pub.Output]
	if out.Tier != txcore.TierAssetHidden || out.SpendChain != regtest {
		return fail(indexapi.ErrUnsupported)
	}

	// Check the canonical accepted block, not just a reverse lookup or caller
	// bytes. Match the full original envelope, including routing and proof.
	block, err := c.ScanBlock(ctx, indexapi.ScanRequest{
		Query: q, Chain: regtest, Height: pub.Block.Height, BlockHash: pub.Block.Hash, Limit: indexapi.MaxItems,
	})
	if err != nil {
		return fail(err)
	}
	accepted := false
	for _, action := range block.Actions {
		if action.Position == pub.Position {
			accepted = action.TxID == pub.TxID && bytes.Equal(action.Envelope, pub.Envelope) && bytes.Equal(action.Base, pub.Base)
			break
		}
	}
	if !accepted {
		return fail(indexapi.ErrChanged)
	}
	if out.PaymentCommitment != payment {
		return fail(indexapi.ErrNotFound)
	}
	// The structural Publication check cannot authenticate its claimed
	// ChainSlot. For migrated carriers pin it to our configured instance
	// and the actual selected wallet lock before opening any receiver data.
	if routed.RequiresCanonicalBase() {
		precisions := make(map[string]uint8, len(v.NativeAssets))
		for ticker, definition := range v.NativeAssets {
			precisions[ticker] = definition.Precision
		}
		p, ids, err := routed.CheckCanonicalRegistry(v.Context, id.Hash, pub.Base, n.Slots, precisions, n.Budget.Bytes)
		if err != nil || p.String() != pub.TxID || uint64(pub.Output) >= uint64(len(ids)) || ids[pub.Output] != id {
			return fail(indexapi.ErrRequest)
		}
		tx, err := xwire.ParseBase(pub.Base, n.Budget.Bytes, false)
		if err != nil || uint64(pub.Output) >= uint64(len(tx.TxOut)) {
			return fail(indexapi.ErrRequest)
		}
		slot, err := xwire.ResolveChainSlot(n.Slots, regtest)
		if err != nil {
			return fail(indexapi.ErrInstance)
		}
		selected := tx.TxOut[pub.Output]
		if selected.SAssets == nil || selected.SAssets.Mode != xwire.PrivacyModeSemi ||
			selected.SAssets.SpendChain != uint32(slot) || !bytes.Equal(selected.PkScript, script) {
			return fail(indexapi.ErrRequest)
		}
	}

	// No more queries. Compare the committed script to the selected local
	// P2TR wallet and derive the independent XAP key only on that subaccount.
	pk := w.backend.GetPubKey()
	if pk == nil || !bytes.Equal(pk.SerializeCompressed(), w.publicKey) || w.backend.GetAddress() != w.address ||
		w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
		return fail(indexapi.ErrInstance)
	}
	keys, err := DerivePersonalKeys(source, w.id.SubAccountId, v.Context.Universe)
	if err != nil {
		return fail(err)
	}
	defer keys.Clear()
	recipient, err := keys.Recipient()
	if err != nil {
		return fail(err)
	}
	if recipient.ViewPublicKey != out.EncryptionKey {
		return fail(indexapi.ErrNotFound)
	}
	openings, err := txcore.OpenSemiGroup(v, routed.BodyBytes, n.Budget.Bytes, out.Group, keys.ViewSecret)
	var missing *txcore.MissingTicker
	if errors.As(err, &missing) {
		return fail(txcore.ErrUnavailable)
	}
	if err != nil {
		return fail(err)
	}
	for i := range openings {
		if openings[i].Index == pub.Output {
			opening := openings[i]
			return &opening, pub, nil
		}
	}
	return fail(indexapi.ErrRequest)
}
