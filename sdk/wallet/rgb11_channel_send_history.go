package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

// Owned by one candidate or one incoming signing request. Only the winning
// candidate can carry receipt facts forward into the same sender invocation.
type rgb11PayoutCheck struct {
	epoch, branch uint64
	chains        *settlementChains
	owner         rgbPoolOwner
	channel, txID string
	inputs        map[string]rgb11PayoutInput
}

type rgb11PayoutInput struct {
	digest   [32]byte
	carriers *rgb11CarrierFacts
}

// Each party builds its own facts from its own Current and receipt graph.
// Only the exact inventory row just proved can be used later in this call.
func (check *rgb11PayoutCheck) verifyReceipt(ctx context.Context, local common.Wallet,
	source *RGB11ChannelSource) (*nativeproof.Result, error) {
	p := check.chains.manager
	validated, carriers, err := p.checkedRGB11Spend(ctx, local, check.channel, source, nativeproof.Current, "")
	if err != nil {
		return nil, err
	}
	if err := p.checkRGB11ReceiptGraph(local, source, validated, check.chains); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	if check.inputs == nil {
		check.owner = rgbPoolOwnerOf(local)
		check.inputs = make(map[string]rgb11PayoutInput)
	}
	check.inputs[validated.Outpoint] = rgb11PayoutInput{digest: sha256.Sum256(raw), carriers: carriers}
	return validated, nil
}

// Discard the graph and transaction cache before waiting for delivery.
// Normal tip growth is fine if the old tip and the L1/L2 anchors remain canonical.
func (check *rgb11PayoutCheck) bind(txID string) {
	check.txID = txID
	c := check.chains
	c.l1, c.l2, c.l2Heights, c.bitcoin = nil, nil, nil, nil
}

func (check *rgb11PayoutCheck) consume(p *Manager, local common.Wallet, source *RGB11ChannelSource,
	value int64, script []byte) error {
	point := source.Output.OutPointStr
	input, ok := check.inputs[point]
	if !ok || check.chains.manager != p || check.owner != rgbPoolOwnerOf(local) ||
		check.channel != source.ChannelID || value != source.Output.Value() ||
		!bytes.Equal(script, source.Output.OutValue.PkScript) {
		return ErrRGB11Inconsistent
	}
	raw, err := json.Marshal(source)
	if err != nil || sha256.Sum256(raw) != input.digest {
		return ErrRGB11Inconsistent
	}
	scope, err := p.stpRGB11Scope(local)
	if err != nil {
		return err
	}
	// A proof is immutable. Spendability, inventory faults and co-assets
	// can change during mailbox delivery or admission on the other side.
	spend, err := scope.evidence.GetOutspend(point)
	if err != nil {
		return err
	}
	if spend == nil || spend.Spent || spend.SpendingTx != "" {
		return fmt.Errorf("RGB11 payout input is no longer unspent")
	}
	utxo, err := scope.evidence.GetUTXO(point)
	if err != nil {
		return err
	}
	if utxo == nil || utxo.OutPoint != point || utxo.Value != value || !bytes.Equal(utxo.PkScript, script) {
		return fmt.Errorf("RGB11 payout carrier changed")
	}
	if err := input.carriers.check(scope, scope.evidence, p.l1IndexerClient.getIndexedTxOutput, ""); err != nil {
		return err
	}
	if err := scope.requireRGB11CurrentL1Branch(); err != nil {
		return err
	}
	delete(check.inputs, point)
	return nil
}

func (check *rgb11PayoutCheck) finish() error {
	if len(check.inputs) != 0 {
		return ErrRGB11Inconsistent
	}
	c := check.chains
	p := c.manager
	if hash := c.bitcoinHeaders[c.tip.Height]; hash != "" && hash != c.tip.BlockHash {
		return errL1ViewUnpublished
	}
	c.bitcoinHeaders[c.tip.Height] = c.tip.BlockHash
	c.bitcoinHeadersRPC = settlementBitcoinHeaders{client: p.l1IndexerClient.getActiveIndexer()}
	if err := c.stableHeaders(); err != nil {
		return err
	}
	if err := p.requireCoreL1Branch(); err != nil {
		return err
	}
	return check.currentBranch(p)
}

func (check *rgb11PayoutCheck) currentBranch(p *Manager) error {
	if p.l1CarrierReorgEpoch.Load() != check.epoch || p.poolReceiptBranch(check.channel) != check.branch {
		return errL1ViewUnpublished
	}
	return nil
}

func (p *rgb11Manager) checkPayoutBranch(check *rgb11PayoutCheck) error {
	if check.chains != nil {
		if err := check.chains.stable(); err != nil {
			return err
		}
	}
	if err := check.currentBranch(p.accountManagementOwner()); err != nil {
		return err
	}
	return p.requireRGB11CurrentL1Branch()
}

// A mapped public source carries the complete public history, including
// already disclosed sibling returns/burns. Its ordinary wallet projection can
// legitimately retain an older immutable encoding used by a managed send.
// Build new public transfers from the independently authenticated inventory
// material without changing that earlier transfer's object or proof hashes.
func (p *rgb11Manager) mergeRGB11PublicSpendHistories(selected []rgb11SpendAllocation,
	check *rgb11PayoutCheck) (*coreconsignment.Container, string, error) {
	if p.channelSend == nil || !p.channelSend.preserveChannelValue || len(selected) == 0 {
		return nil, "", ErrRGB11Inconsistent
	}
	byPoint := make(map[string]rgb11SpendAllocation, len(selected))
	for _, allocation := range selected {
		if allocation.proof == nil || allocation.asset == nil || byPoint[allocation.proof.OutPoint].proof != nil {
			return nil, "", rgb11wallet.ErrInvalidProof
		}
		byPoint[allocation.proof.OutPoint] = allocation
	}
	points := make([]string, 0, len(byPoint))
	for point := range byPoint {
		points = append(points, point)
	}
	sort.Strings(points)
	owner := p.accountManagementOwner()
	local := p.scopeAccount().Wallet
	check.epoch = owner.l1CarrierReorgEpoch.Load()
	check.channel = p.channelSend.data.ChannelID
	check.branch = owner.poolReceiptBranch(check.channel)
	ctx := context.Background()
	containers := make([]*coreconsignment.Container, 0, len(points))
	stateHasher := sha256.New()
	for _, point := range points {
		selected := byPoint[point]
		source, err := owner.loadRGB11ChannelSource(p.channelSend.data.ChannelID, point)
		if err != nil {
			return nil, "", err
		}
		receipt := poolHasReceipt(source)
		if receipt && check.chains == nil {
			check.chains, err = owner.newSettlementChainsWithEvidence(ctx, p.evidence)
			if err != nil {
				return nil, "", err
			}
		}
		var validated *nativeproof.Result
		if receipt {
			validated, err = check.verifyReceipt(ctx, local, source)
		} else {
			validated, err = owner.validateRGB11ChannelSource(ctx, local, source.ChannelID, source, nativeproof.Current)
		}
		if err != nil {
			return nil, "", err
		}
		if validated.Asset.Name != selected.asset.Name || validated.Asset.Amount.Cmp(&selected.asset.Amount) != 0 {
			return nil, "", fmt.Errorf("selected public RGB11 amount differs from its complete authenticated carrier")
		}
		material, err := nativeproof.Decode(source.PublicProof)
		if err != nil {
			return nil, "", err
		}
		raw, err := rgb11wallet.PublicChannelConsignment(material.Consignment, material.Reveals)
		if err != nil {
			return nil, "", err
		}
		history, err := rgb11wallet.NewRGB11ConsensusValidator().ValidateHistoricalConsignmentReport(ctx, raw, p.evidence)
		if err != nil || history == nil || history.MaterialReceipt == nil {
			return nil, "", fmt.Errorf("RGB11 public history is not independently validated: %w", errRGB11ProjectionEvidence(err))
		}
		retained, err := p.projectionStore.LoadValidationReceipt(selected.proof.ConsignmentHash)
		if err != nil {
			return nil, "", err
		}
		output, err := p.projectionStore.LoadOutput(point)
		if err != nil {
			return nil, "", err
		}
		if retained.ContractID != history.MaterialReceipt.ContractID || retained.SchemaID != history.MaterialReceipt.SchemaID ||
			!rgb11ProofMatchesHistoricalReceipt(selected.proof, retained, output, history) {
			return nil, "", fmt.Errorf("RGB11 public inventory does not match the selected exact Opout")
		}
		container, err := coreconsignment.Decode(raw)
		if err != nil {
			return nil, "", err
		}
		containers = append(containers, container)
		stateHasher.Write(history.MaterialReceipt.StateHash[:])
	}
	merged, err := coreconsignment.MergeHistories(containers...)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrRGB11HistoryMerge, err)
	}
	return merged, hex.EncodeToString(stateHasher.Sum(nil)), nil
}
