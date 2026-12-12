package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

// These are scratch materials inside the existing initiating reservation.
// Neither the service's external validator nor restored journal/settlement
// verification obtains this construction-only authority.
type ownSpliceRoot struct {
	source  rgb11wallet.ChannelFunding
	receipt string
	allocs  []rgb11wallet.ValidatedAllocation
}

type ownSpliceMaterial struct {
	roots      map[string]ownSpliceRoot
	candidates map[[32]byte]struct{}
}

func (m *ownSpliceMaterial) clone() *ownSpliceMaterial {
	if m == nil {
		return nil
	}
	return &ownSpliceMaterial{roots: maps.Clone(m.roots), candidates: maps.Clone(m.candidates)}
}

func (m *ownSpliceMaterial) funding(source rgb11wallet.ChannelFunding) ([]rgb11wallet.ValidatedAllocation, error) {
	saved, ok := m.roots[source.OutPoint]
	if !ok {
		return nil, nil
	}
	if !sameSTPRGB11Funding(saved.source, source) {
		return nil, ErrRGB11AssetPreservation
	}
	return saved.allocs, nil
}

func (p *rgb11Manager) ownSpliceRoot(source rgb11wallet.ChannelFunding) (ownSpliceRoot, error) {
	release := p.beginRGB11ReservationRead()
	defer release()
	if err := p.projectionStore.AssertConsistent(source.OutPoint, source.AssetName); err != nil {
		return ownSpliceRoot{}, err
	}
	proof, err := p.projectionStore.LoadProof(source.OutPoint, source.AssetName)
	if err != nil || proof == nil {
		return ownSpliceRoot{}, errSTPRGBEvidenceMissing
	}
	out, err := p.projectionStore.LoadOutput(source.OutPoint)
	if err != nil || out == nil || out.Value() != source.Value || !bytes.Equal(out.OutValue.PkScript, source.PkScript) ||
		HasMultiAsset(out, &source.AssetName) {
		return ownSpliceRoot{}, ErrRGB11AssetPreservation
	}
	amount := out.GetAsset(&source.AssetName)
	if _, standard := p.rgb11StandardSpliceKey(proof, out); !standard || amount == nil ||
		amount.Precision != source.Amount.Precision || amount.Cmp(&source.Amount) != 0 {
		return ownSpliceRoot{}, ErrRGB11AssetPreservation
	}
	receipt, err := p.projectionStore.LoadValidationReceipt(proof.ConsignmentHash)
	if err != nil || receipt == nil {
		return ownSpliceRoot{}, errSTPRGBEvidenceMissing
	}
	hash, err := receipt.Hash()
	if err != nil || hash != proof.ValidationHash {
		return ownSpliceRoot{}, rgb11wallet.ErrValidationReceipt
	}
	material, err := p.projectionStore.LoadObject(proof.ConsignmentHash)
	if err != nil {
		return ownSpliceRoot{}, err
	}
	objectHash := sha256.Sum256(material)
	if hex.EncodeToString(objectHash[:]) != proof.ConsignmentHash {
		return ownSpliceRoot{}, rgb11wallet.ErrValidationReceipt
	}
	var reveals [][]byte
	var allocs []rgb11wallet.ValidatedAllocation
	for _, allocation := range receipt.Allocations {
		if len(allocation.SealDisclosure) != 0 {
			reveals = append(reveals, allocation.SealDisclosure)
		}
		if allocation.OutPoint == source.OutPoint {
			allocs = append(allocs, allocation)
		}
	}
	normalized, err := nativeproof.BuildRGB11(material, reveals)
	if err != nil {
		return ownSpliceRoot{}, err
	}
	candidate, err := source.RGB11Proof()
	if err != nil || !bytes.Equal(normalized, candidate) || len(allocs) == 0 {
		return ownSpliceRoot{}, rgb11wallet.ErrValidationReceipt
	}
	return ownSpliceRoot{source: source, receipt: hash, allocs: allocs}, nil
}

func (protocol rgb11STPProtocol) ownSplice() *ownSpliceMaterial {
	if protocol.view == nil || protocol.view.facts == nil {
		return nil
	}
	return protocol.view.facts.ownSplice
}

func (protocol rgb11STPProtocol) buildCandidate(ctx context.Context, sources []rgb11wallet.ChannelFunding,
	tx *wire.MsgTx, dbc uint32, assignments []rgb11wallet.ChannelAssignment, channel rgb11wallet.ChannelContext,
	evidence rgb11wallet.BitcoinEvidenceProvider) (*rgb11wallet.ChannelStep, error) {
	if local := protocol.ownSplice(); local != nil {
		return rgb11wallet.LocalChannelFunding(local.funding).Build(ctx, sources, tx, dbc, assignments, channel, evidence)
	}
	if protocol.view != nil && protocol.view.facts != nil && protocol.view.facts.payIndex != nil &&
		(channel.Operation == string(STPOpCommit) ||
			(protocol.view.facts.coopClose && channel.Operation == string(STPOpCoopClose))) {
		root := protocol.view.facts.payIndex
		return rgb11wallet.LocalChannelFunding(func(source rgb11wallet.ChannelFunding) ([]rgb11wallet.ValidatedAllocation, error) {
			allocations := root.facts[source.OutPoint]
			if len(allocations) == 0 {
				return nil, errSTPRGBEvidenceMissing
			}
			return allocations, nil
		}).BuildWithFacts(ctx, sources, tx, dbc, assignments, channel, evidence)
	}
	return rgb11wallet.BuildChannelStep(ctx, sources, tx, dbc, assignments, channel, evidence)
}

// Only bytes produced in this initiating reservation can use a candidate
// recheck. Standalone verification of any other package is unchanged.
func (protocol rgb11STPProtocol) checkSpliceCandidate(pkg *rgb11wallet.ChannelPackage, tx *wire.MsgTx, raw []byte,
	evidence rgb11wallet.BitcoinEvidenceProvider, constructed bool) (*rgb11wallet.ChannelPackageValidation, error) {
	local := protocol.ownSplice()
	if local != nil {
		id := sha256.Sum256(raw)
		if _, known := local.candidates[id]; known || constructed {
			report, err := rgb11wallet.LocalChannelFunding(local.funding).CheckCandidate(context.Background(), pkg, tx, evidence)
			if err == nil && constructed {
				local.candidates[id] = struct{}{}
			}
			return report, err
		}
	}
	report, err := rgb11wallet.ValidateChannelPackage(context.Background(), pkg, tx, evidence)
	if err == nil {
		protocol.rememberRGBExpand(pkg, tx, raw, report.TerminalAllocations)
	}
	return report, err
}

// Called only after the opposite payment key signed the exact locally
// constructed invoice, and before any funding or fee input is signed.
func (rgb11STPProtocol) verifyOwnSpliceInputs(p *Manager, resv *SplicingReservation, candidate *wire.MsgTx) error {
	facts, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence)
	if err != nil || facts == nil || facts.ownSplice == nil || !resv.IsInitiator || facts.channel != resv.Channel ||
		facts.peerFundingHash != ([32]byte{}) || resv.InReq == nil {
		return errSTPRGBEvidenceMissing
	}
	if err := facts.useView().complete(); err != nil {
		return err
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(resv.AssetProofs[rgb11wallet.Protocol])
	if err != nil || len(pkg.Steps) != 1 {
		return ErrRGB11AssetPreservation
	}
	raw := resv.AssetProofs[rgb11wallet.Protocol]
	if _, ok := facts.ownSplice.candidates[sha256.Sum256(raw)]; !ok {
		return ErrRGB11AssetPreservation
	}
	bound, err := decodeRGB11BroadcastTx(pkg.Steps[0].Tx)
	if err != nil || !sameRGB11UnsignedTx(bound, candidate) || !slices.Equal(facts.selectedInputs, resv.InReq.Utxos) {
		return ErrRGB11AssetPreservation
	}
	scope, err := p.stpRGB11Scope(resv.LocalWallet())
	if err != nil {
		return err
	}
	points := make([]string, len(resv.SplicingInputs))
	for i, input := range resv.SplicingInputs {
		if input == nil {
			return ErrRGB11AssetPreservation
		}
		points[i] = input.OutPointStr
	}
	if !slices.Equal(points, facts.selectedInputs) || len(facts.ownSplice.roots) != len(points) {
		return ErrRGB11AssetPreservation
	}
	local := pkg.Steps[0].Sources
	for i, point := range points {
		prior, known := facts.ownSplice.roots[point]
		if !known {
			return ErrRGB11AssetPreservation
		}
		outputs, err := scope.ownedSpliceOutputs(&prior.source.AssetName, []string{point})
		if err != nil || len(outputs) != 1 || outputs[0].Value() != resv.SplicingInputs[i].Value() ||
			!bytes.Equal(outputs[0].OutValue.PkScript, resv.SplicingInputs[i].OutValue.PkScript) {
			return fmt.Errorf("%w: local splice funding changed at %s", ErrRGB11AssetPreservation, point)
		}
		index := slices.IndexFunc(local, func(source rgb11wallet.ChannelFunding) bool { return source.OutPoint == point })
		if index < 0 || !sameSTPRGB11Funding(local[index], prior.source) {
			return ErrRGB11AssetPreservation
		}
		current, err := scope.ownSpliceRoot(prior.source)
		if err != nil || current.receipt != prior.receipt {
			return fmt.Errorf("%w: local splice receipt changed at %s", ErrRGB11AssetPreservation, point)
		}
	}
	return nil
}

func (rgb11STPProtocol) needsOwnSpliceInvoice(resv *SplicingReservation) bool {
	facts, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence)
	return err == nil && facts != nil && facts.ownSplice != nil
}
