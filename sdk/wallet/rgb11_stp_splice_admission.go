package wallet

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"maps"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// This receipt is scoped to one ordinary peer Splice In request. It is not
// reusable funding authorization and is never persisted or sent to the peer.
type rgbSpliceAdmission struct {
	asset       indexer.AssetName
	entropy     [32]byte
	rawHash     [32]byte
	epoch       uint64
	ticker      indexer.TickerInfo
	fundingTime int64
	proof       []byte
	inputs      []*TxOutput
}

func (p *Manager) admitRGBPeerSplice(channel *Channel, asset *indexer.AssetName, points []string,
	material *stpPeerSpliceFunding, facts *stpRGBReservationEvidence, ticker *indexer.TickerInfo, epoch uint64) error {
	if asset == nil || asset.Protocol != rgb11wallet.Protocol || material == nil || facts == nil ||
		ticker == nil || ticker.AssetName != *asset || len(points) == 0 {
		return errSTPRGBEvidenceMissing
	}
	if epoch != p.l1CarrierReorgEpoch.Load() {
		return errSTPRGBEvidenceMissing
	}
	if err := p.requireCoreL1Branch(); err != nil {
		return err
	}
	channel.Mutex.RLock()
	candidate, _, err := p.stpFundingValidationContext(channel, nil, facts.useView())
	channel.Mutex.RUnlock()
	if err != nil {
		return err
	}
	if candidate.AssetEntropy != ([32]byte{}) && candidate.AssetEntropy != material.entropy {
		return fmt.Errorf("invalid channel entropy")
	}
	inputs := make([]*TxOutput, len(points))
	for i, point := range points {
		input, err := p.GetIndexerClient().GetTxOutput(point)
		if err != nil {
			return err
		}
		if input == nil || input.OutPointStr != point {
			return fmt.Errorf("RGB funding carrier differs from signed request")
		}
		inputs[i] = input.Clone()
	}
	raw := material.inventory[rgb11wallet.Protocol]
	protocol := rgb11STPProtocol{view: facts.useView()}
	proof, err := protocol.ValidateChannelFunding(p, candidate, &AssetName{AssetName: *asset}, inputs, raw)
	if err != nil {
		return err
	}
	if err := facts.useView().complete(); err != nil {
		return err
	}
	if epoch != p.l1CarrierReorgEpoch.Load() {
		return errSTPRGBEvidenceMissing
	}
	if !bytes.Equal(proof, raw) {
		return errSTPRGBEvidenceMissing
	}
	info := *ticker
	info.Content = bytes.Clone(ticker.Content)
	facts.spliceAdmission = &rgbSpliceAdmission{asset: *asset, ticker: info, entropy: material.entropy,
		rawHash: sha256.Sum256(raw), epoch: epoch, fundingTime: candidate.FundingTime, proof: proof, inputs: inputs}
	return nil
}

func (a *rgbSpliceAdmission) readTicker(name *indexer.AssetName, raw []byte) (*indexer.TickerInfo, error) {
	if name == nil || a.asset != *name || a.rawHash != sha256.Sum256(raw) {
		return nil, errSTPRGBEvidenceMissing
	}
	info := a.ticker
	info.Content = bytes.Clone(info.Content)
	return &info, nil
}

func (a *rgbSpliceAdmission) readInputs(points []string) ([]*TxOutput, error) {
	if len(points) != len(a.inputs) {
		return nil, errSTPRGBEvidenceMissing
	}
	for i, point := range points {
		if point != a.inputs[i].OutPointStr {
			return nil, errSTPRGBEvidenceMissing
		}
	}
	return cloneSTPSelectedFundingInputs(a.inputs), nil
}

func (f *stpRGBReservationEvidence) useRGBSpliceAdmission(p *Manager, channel *Channel,
	asset *AssetName, inputs []*TxOutput, raw []byte) ([]byte, error) {
	a := f.spliceAdmission
	owner := channel.LocalWallet()
	if f.manager != p || f.channelID != channel.ChannelId || f.capturedHeight != channel.CommitHeight ||
		owner == nil || f.walletID != owner.GetId() || f.account != owner.GetSubAccount() ||
		!bytes.Equal(f.paymentKey, owner.GetPaymentPubKey().SerializeCompressed()) ||
		a.asset != asset.AssetName || a.entropy != channel.AssetEntropy || a.fundingTime != channel.FundingTime ||
		a.rawHash != sha256.Sum256(raw) || len(inputs) != len(a.inputs) ||
		a.epoch != p.l1CarrierReorgEpoch.Load() {
		return nil, errSTPRGBEvidenceMissing
	}
	if err := f.useView().complete(); err != nil {
		return nil, err
	}
	for i, input := range inputs {
		want := a.inputs[i]
		if input == nil || input.OutPointStr != want.OutPointStr || input.Value() != want.Value() ||
			!bytes.Equal(input.OutValue.PkScript, want.OutValue.PkScript) {
			return nil, errSTPRGBEvidenceMissing
		}
	}
	applySTPValidatedFundingInputs(inputs, cloneSTPSelectedFundingInputs(a.inputs))
	return a.proof, nil
}

// Subsequent messages have their own exact request/reservation bindings.
// Reuse admitted mined witnesses and the locally constructed candidate,
// without re-running the historical dependency graph before each round.
// Actual new commitment/Anchor/transaction signatures are checked as before.
func (p *Manager) reuseRGBSplicePhase(f, prior *stpRGBReservationEvidence, inventories, packages [][]byte) error {
	f.genesisHash = prior.genesisHash
	f.localHistory = prior.localHistory
	materials, sources, err := stpRGBEvidenceMaterials(inventories, packages)
	if err != nil {
		return err
	}
	refs, err := referencedSTPChannelWitnesses(materials)
	if err != nil {
		return err
	}
	external, err := sourceSTPChannelWitnesses(f, sources, f.localHistory)
	if err != nil {
		return err
	}
	maps.Copy(refs, external)
	missing := p.loadSTPChannelWitnesses(f, refs)
	if len(missing) != 0 {
		missing = p.useLocallySettledSTPWitness(f, sources, missing)
	}
	if len(missing) != 0 {
		return fmt.Errorf("%w: channel recovery required for historical transaction %s", errSTPRGBEvidenceMissing, missing[0])
	}
	return f.useView().complete()
}

func useRGBSpliceSnapshot(c *Channel, asset *AssetName) bool {
	return asset.Protocol == rgb11wallet.Protocol && canStoreRGBChan(&c.ChannelInDB)
}
