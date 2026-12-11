package xap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math/big"
	"strings"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// AuthorizeNaming endorses a DEPLOY with the selected host identity. It neither
// authorizes an XAP Note nor broadcasts; a different account may pay fees.
// All wallet checks and message signing are local to the already pinned clone.
func (w *HostWallet) AuthorizeNaming(ctx envelope.Context, r asset.Registration) (asset.Registration, error) {
	bad := func() (asset.Registration, error) {
		return asset.Registration{}, errors.New("naming signer identity changed or unsupported")
	}
	if w == nil || nilWallet(w.backend) || w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId || len(r.Naming.Signature) != 0 {
		return bad()
	}
	if r.Naming.Kind > asset.NameAddress {
		return asset.Registration{}, asset.ErrNamingHistory
	}
	if err := asset.ValidateTicker(r.Ticker); err != nil {
		return asset.Registration{}, err
	}
	requested := r.Clone()
	requested.Naming = asset.NameAuthorization{Kind: asset.NameAddress}
	var result asset.Registration
	if ctx.Chain>>8 == 2 {
		address, err := w.EthereumAddress()
		if err != nil {
			return asset.Registration{}, err
		}
		signer, ok := w.backend.(common.EthereumNamingWallet)
		if !ok {
			return bad()
		}
		result, err = signer.SignXAPNaming(ctx, requested, address)
		if err != nil {
			return asset.Registration{}, err
		}
		actual, err := asset.NamingAddress(ctx.Chain, result.Naming.PublicKey)
		if err != nil || actual != strings.ToLower(address) {
			return bad()
		}
		if current, err := w.EthereumAddress(); err != nil || current != address {
			return bad()
		}
	} else {
		if len(w.publicKey) != 33 || w.backend.GetPubKey() == nil || !bytes.Equal(w.backend.GetPubKey().SerializeCompressed(), w.publicKey) {
			return bad()
		}
		copy(requested.Naming.PublicKey[:], w.publicKey)
		address, err := asset.NamingAddress(ctx.Chain, requested.Naming.PublicKey)
		if err != nil || address != w.address || w.backend.GetAddress() != w.address {
			return bad()
		}
		message, err := requested.NamingMessage(ctx)
		if err != nil {
			return asset.Registration{}, err
		}
		sig, err := w.SignHostMessage(message)
		if err != nil {
			return asset.Registration{}, err
		}
		result = requested
		result.Naming.Signature = sig
	}
	// A custom backend may not change ticker, nonce, issuer or definition while
	// returning a valid signature for its own substituted request.
	expected := r.Clone()
	expected.Naming = result.Naming.Clone()
	want, err := expected.Encode(10000)
	if err != nil {
		return asset.Registration{}, err
	}
	got, err := result.Encode(10000)
	if err != nil || !bytes.Equal(got, want) {
		return bad()
	}
	if w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
		return bad()
	}
	if err = result.VerifyNaming(ctx); err != nil {
		return asset.Registration{}, err
	}
	return result.Clone(), nil
}

func (c *IndexClient) Names(ctx context.Context, q indexapi.NameRequest) (indexapi.NamesResponse, error) {
	if err := q.Validate(); err != nil {
		return indexapi.NamesResponse{}, err
	}
	status, err := c.Status(ctx)
	if err != nil {
		return indexapi.NamesResponse{}, err
	}
	if !status.Ready {
		return indexapi.NamesResponse{}, indexapi.ErrNotReady
	}
	universe, err := indexapi.ParseID(status.Identity.Universe)
	if err != nil {
		return indexapi.NamesResponse{}, err
	}
	var response indexapi.NamesResponse
	if err = c.call(ctx, "/v1/xap/names/query", q, &response); err != nil {
		return response, err
	}
	if err = c.checkView(q.Query, response.View); err != nil {
		return response, err
	}
	if response.Name != q.Name || len(response.Items) > indexapi.MaxItems || response.Ambiguous != (len(response.Items) > 1) {
		return response, indexapi.ErrRequest
	}
	if response.Public != nil {
		if response.Public.Validate() != nil || len(response.Items) != 0 || response.Ambiguous ||
			q.Chain != nil && response.Public.Chain != *q.Chain {
			return response, indexapi.ErrRequest
		}
		return response, nil
	}
	previous := ""
	for _, a := range response.Items {
		key, err := indexapi.ParseID(a.ID)
		if err != nil || a.Naming == nil || (previous != "" && previous >= a.ID) {
			return response, indexapi.ErrRequest
		}
		previous = a.ID
		if _, err := definition(a); err != nil {
			return response, err
		}
		if _, err = a.Naming.Validate(universe, key, a.Definition); err != nil {
			return response, err
		}
		if q.Chain != nil && a.Naming.IssuanceChain != *q.Chain {
			return response, indexapi.ErrRequest
		}
		match := a.Naming.AssetName
		if q.TickerOnly {
			match = a.Naming.Ticker
		}
		if match != q.Name {
			return response, indexapi.ErrRequest
		}
	}
	return response, nil
}
func (c *IndexClient) ResolveName(ctx context.Context, q indexapi.NameRequest) (indexapi.Asset, error) {
	r, err := c.Names(ctx, q)
	if err != nil {
		return indexapi.Asset{}, err
	}
	if r.Public != nil {
		return indexapi.Asset{}, indexapi.ErrUnsupported // no legacy AssetKey for public definitions
	}
	if len(r.Items) == 0 {
		return indexapi.Asset{}, indexapi.ErrNotFound
	}
	if r.Ambiguous {
		return indexapi.Asset{}, indexapi.ErrAmbiguousName
	}
	return r.Items[0], nil
}

// ReviewPSXT returns verified immutable identities/metadata and exact integer
// quantities for explicit UI confirmation. The caller must pass Digest back
// as ConfirmedOffer; ticker text or a stale short locator is not consent.
type PSXTReview struct {
	Digest                 [32]byte
	Chain                  uint32
	Expiry                 uint64
	Sell, Want             indexapi.Asset
	SellAmount, WantAmount *big.Int
}

var ErrPSXTConfirmation = errors.New("PSXT requires confirmation of this exact offer and full asset identities")

func (c *IndexClient) ReviewPSXT(ctx context.Context, packet []byte, q indexapi.Query, network CompactNetwork, maker *txcore.Verifier) (PSXTReview, error) {
	fail := func(err error) (PSXTReview, error) { return PSXTReview{}, err }
	offer, err := txcore.DecodePSXTOffer(packet, network.Budget)
	if err != nil {
		return fail(err)
	}
	pinned, status, xctx, err := c.beginPersonal(ctx, q, offer.Context.Chain)
	if err != nil {
		return fail(err)
	}
	if offer.Context != xctx {
		return fail(indexapi.ErrInstance)
	}
	view, body, err := c.psxtMakerView(ctx, pinned, offer, network)
	if err != nil {
		return fail(err)
	}
	if err = checkNetwork(status, network); err != nil {
		return fail(err)
	}
	shape, err := txcore.ShapeFor(view, body)
	if err != nil {
		return fail(err)
	}
	if err = checkedProfile(status, maker, shape, network); err != nil {
		return fail(err)
	}
	if _, _, err = maker.VerifyOffer(view, offer); err != nil {
		return fail(err)
	}
	keys := []string{indexapi.Hex(offer.Terms.Sell.Record.Key), indexapi.Hex(offer.Terms.Want.Record.Key)}
	records, err := c.Assets(ctx, indexapi.IDsRequest{Query: pinned, IDs: keys})
	if err != nil {
		return fail(err)
	}
	var chosen [2]indexapi.Asset
	for i, item := range records.Items {
		if item.Error != nil || item.Asset == nil || item.Asset.Naming == nil {
			return fail(indexapi.ErrNotFound)
		}
		chosen[i] = *item.Asset
		ref := offer.Terms.Sell.Ref
		if i == 1 {
			ref = offer.Terms.Want.Ref
		}
		if chosen[i].Naming.Ref != indexapi.RefText(ref) {
			return fail(indexapi.ErrChanged)
		}
	}
	if err = c.current(ctx, *pinned.ExpectedView); err != nil {
		return fail(err)
	}
	return PSXTReview{Digest: sha256.Sum256(packet), Chain: xctx.Chain, Expiry: offer.Expiry, Sell: chosen[0], Want: chosen[1], SellAmount: new(big.Int).Set(offer.Terms.Sell.Amount), WantAmount: new(big.Int).Set(offer.Terms.Want.Amount)}, nil
}
