package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// MintRequest has no quantity or anticipated global mint sequence. The normal
// wallet flow receives one complete batch at its own address unless Recipient
// is supplied. Change contains the separately reviewed ordinary input change.
// Call PrepareCompact for explicit multi-recipient/basket output allocation.
type MintRequest struct {
	Query      indexapi.Query
	Ref        asset.Ref
	Chain      uint32
	SpendChain *uint32
	Recipient  string
	Inputs     []CompactSpend
	Change     []txcore.OutputWitness
	Parents    []*PreparedAction
	ExtraFee   *big.Int
}

// PrepareMint builds an ordinary fixed-amount output from the authenticated
// deployment. It does not reserve inputs, sign a carrier, persist or broadcast.
// Fees come from the separately supplied inputs/change in this convenience
// path; the lower-level API also supports paying GAS mint fees from issuance.
func (c *IndexClient) PrepareMint(ctx context.Context, keys *PersonalKeys, r MintRequest, n CompactNetwork, p *txcore.Prover, verifier *txcore.Verifier) (*PreparedAction, error) {
	if err := asset.ValidateMintChain(r.Chain); err != nil {
		return nil, err
	}
	if keys == nil || n.Policy == nil || keys.Universe != n.Policy.Instance().Universe || r.Ref.Validate() != nil {
		return nil, indexapi.ErrRequest
	}
	q, status, _, err := c.beginPersonal(ctx, r.Query, r.Chain)
	if err != nil {
		return nil, err
	}
	if err = checkNetwork(status, n); err != nil {
		return nil, err
	}
	v, _, err := c.CompactSnapshot(ctx, indexapi.CompactRequest{Query: q, Chain: r.Chain, Refs: []string{indexapi.RefText(r.Ref)}, MintRef: indexapi.RefText(r.Ref)}, n)
	if err != nil {
		return nil, err
	}
	if v.Issuance == nil || v.Issuance.Ref != r.Ref {
		return nil, indexapi.ErrRequest
	}
	amount, err := v.Issuance.Definition.MintQuantity(v.Issuance.Issued)
	if err != nil {
		return nil, err
	}
	recipient, err := CompactRecipient(keys)
	if err != nil {
		return nil, err
	}
	if r.Recipient != "" {
		recipient, err = txcore.DecodeAddress(r.Recipient, byte(r.Chain))
		if err != nil {
			return nil, err
		}
	}
	chain := r.Chain
	if r.SpendChain != nil {
		chain = *r.SpendChain
	}
	extra := r.ExtraFee
	if extra == nil {
		extra = new(big.Int)
	}
	request := CompactRequest{Query: q, Chain: r.Chain, Parents: r.Parents, Inputs: r.Inputs,
		Mint: &txcore.MintData{Ref: r.Ref}, ExtraFee: extra, Sender: keys.SenderRecovery}
	if v.Issuance.Definition.SelfMint {
		request.Authority = keys.SpendSecret
	}
	request.Outputs = append([]txcore.OutputWitness{{SpendChain: chain, Recipient: recipient,
		Assets: []txcore.Entry{{Ref: r.Ref, Asset: v.Assets[r.Ref], Amount: amount}}}}, r.Change...)
	return c.PrepareCompact(ctx, request, n, p, verifier)
}
