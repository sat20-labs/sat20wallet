package wallet

import (
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// A channel with public/indexed allocations does not call a private evidence
// provider. An adapter is selected only for the operation's asset or a proof
// carried by the channel/request. Preparing a payment only consumes admitted
// local evidence; admitting or spending a new Bitcoin carrier is separate.
type stpChannelEvidenceAdapter interface {
	Protocol() string
	paymentEvidence(*Manager, *Channel, []byte) (stpChannelReservationState, error)
	paymentReservationEvidence(*Manager, *PaymentReservation, []byte) (stpChannelReservationState, error)
	splicingEvidence(*Manager, *Channel, *indexer.AssetName, []string, map[string][]byte, []byte, stpChannelReservationState) (stpChannelReservationState, error)
	peerSplicingEvidence(*Manager, *Channel, *indexer.AssetName, []string, map[string][]byte, []byte, bool) (stpChannelReservationState, *indexer.TickerInfo, error)
	splicingReservationEvidence(*Manager, *SplicingReservation, []byte) (stpChannelReservationState, error)
	newExpansionEvidencePreparer(reuseReads bool) stpPrepareExpansionEvidence
}

// A reservation only owns the protocol's lifecycle. Its witness format,
// transports, request binding and mutable construction facts are private.
type stpChannelReservationState interface {
	ValidateForChannel(*Channel, []byte) error
	reservationView() stpAssetEvidenceView
	oldObligationView(*Channel) (stpAssetEvidenceView, error)
	cloneReservationState() stpChannelReservationState
}

// ChannelReservationEvidence is opaque, request-scoped runtime state. The
// handle keeps verified peer funding for the lifetime of the request. It is
// intentionally absent from persisted reservations and wire requests.
type ChannelReservationEvidence struct {
	protocol    string
	state       stpChannelReservationState
	peerFunding *stpPeerSpliceFunding
}

func wrapChannelReservationEvidence(protocol string, state stpChannelReservationState, err error) (*ChannelReservationEvidence, error) {
	if err != nil || state == nil {
		return nil, err
	}
	return &ChannelReservationEvidence{protocol: protocol, state: state}, nil
}

func (e *ChannelReservationEvidence) stateForProtocol(protocol string) (stpChannelReservationState, error) {
	if e == nil {
		return nil, nil
	}
	if protocol == "" || e.protocol != protocol || e.state == nil {
		return nil, fmt.Errorf("channel evidence belongs to a different protocol or has no captured state")
	}
	return e.state, nil
}

// ValidateForChannel runs under the original business lock, before mutation.
// No handle is required for an ordinary, entirely indexer-backed channel.
func (e *ChannelReservationEvidence) ValidateForChannel(channel *Channel, request []byte) error {
	if e == nil {
		return nil
	}
	state, err := e.stateForProtocol(e.protocol)
	if err != nil {
		return err
	}
	if channel != nil {
		if err := e.validateProtocolContext(channel, channel.LocalCommitment, channel.RemoteCommitment); err != nil {
			return err
		}
	}
	return state.ValidateForChannel(channel, request)
}

// Clone lets a detached commitment calculation own its mutable state without
// repeating preparation or clearing an existing validation failure.
func (e *ChannelReservationEvidence) Clone() *ChannelReservationEvidence {
	if e == nil {
		return nil
	}
	copy := &ChannelReservationEvidence{protocol: e.protocol, peerFunding: e.peerFunding}
	if e.state != nil {
		copy.state = e.state.cloneReservationState()
	}
	return copy
}

func (e *ChannelReservationEvidence) useView() stpAssetEvidenceView {
	if e == nil || e.protocol == "" || e.state == nil {
		return nil
	}
	return e.state.reservationView()
}

func (e *ChannelReservationEvidence) retainsClosedFunding() bool {
	view := e.useView()
	return view != nil && view.retainsClosedFunding()
}

func (e *ChannelReservationEvidence) oldObligationView(channel *Channel) (stpAssetEvidenceView, error) {
	if e == nil || e.protocol == "" || e.state == nil {
		return nil, fmt.Errorf("missing previous channel evidence")
	}
	if channel != nil {
		if err := e.validateProtocolContext(channel, channel.RemoteCommitment); err != nil {
			return nil, err
		}
	}
	return e.state.oldObligationView(channel)
}

// A captured handle is not authority to fall back to a different protocol if
// that protocol appears later in the live or previous commitment. Call only
// under the operation's existing exclusion (the old channel is detached).
func (e *ChannelReservationEvidence) validateProtocolContext(channel *Channel, commitments ...*ChannelCommitment) error {
	for _, registered := range stpAssetProtocols.ordered {
		if _, private := registered.(stpChannelEvidenceAdapter); !private || registered.Protocol() == e.protocol {
			continue
		}
		for _, commit := range commitments {
			if channelHasPrivateMaterial(channel, commit, registered.Protocol()) {
				return fmt.Errorf("channel evidence does not cover the %s commitment obligation", registered.Protocol())
			}
		}
	}
	return nil
}

// A batch may cache one opaque preparer for each actual asset it expands.
// The adapter owns the scope and lifetime of any internal read cache.
type stpPrepareExpansionEvidence func(*Manager, *Channel, *indexer.AssetName, string, []byte, bool) (stpChannelReservationState, error)

// Only one private evidence provider is currently supported per operation.
// Fail closed instead of treating a second proof as public indexer state.
func channelEvidenceAdapter(channel *Channel, name *indexer.AssetName, funding map[string][]byte) (stpChannelEvidenceAdapter, error) {
	if channel == nil {
		return nil, fmt.Errorf("missing channel evidence context")
	}
	channel.Mutex.RLock()
	defer channel.Mutex.RUnlock()
	var selected string
	var adapter stpChannelEvidenceAdapter
	include := func(protocol string) error {
		candidate, ok := stpAssetProtocols.byName[protocol].(stpChannelEvidenceAdapter)
		if !ok {
			return nil
		}
		if adapter != nil && selected != protocol {
			return fmt.Errorf("multiple private evidence protocols in one channel operation")
		}
		selected, adapter = protocol, candidate
		return nil
	}
	if hasRGBOwnerMaterial(channel) {
		if err := include(rgb11wallet.Protocol); err != nil {
			return nil, err
		}
	}
	if name != nil {
		if err := include(name.Protocol); err != nil {
			return nil, err
		}
	}
	for _, records := range []map[string][]byte{channel.AssetFunding, funding} {
		for protocol, raw := range records {
			if len(raw) != 0 {
				if err := include(protocol); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, commit := range []*ChannelCommitment{channel.LocalCommitment, channel.RemoteCommitment} {
		if commit == nil {
			continue
		}
		for protocol, raw := range commit.AssetProofs {
			if len(raw) != 0 {
				if err := include(protocol); err != nil {
					return nil, err
				}
			}
		}
		for protocol, recovery := range commit.AuxiliaryRecovery {
			if recovery != nil {
				if err := include(protocol); err != nil {
					return nil, err
				}
			}
		}
	}
	return adapter, nil
}

func (p *Manager) PrepareChannelPaymentEvidence(channel *Channel, request []byte, ordinary ...bool) (*ChannelReservationEvidence, error) {
	adapter, err := channelEvidenceAdapter(channel, nil, nil)
	if err != nil || adapter == nil {
		return nil, err
	}
	root, err := p.needRGBSTPPayIndex(channel, adapter.Protocol(), len(ordinary) != 0 && ordinary[0])
	if err != nil {
		return nil, err
	}
	if root != nil {
		state, err := p.prepPublishedRGBPay(channel, nil, request, root)
		return wrapChannelReservationEvidence(adapter.Protocol(), state, err)
	}
	state, err := adapter.paymentEvidence(p, channel, request)
	return wrapChannelReservationEvidence(adapter.Protocol(), state, err)
}

func (p *Manager) PrepChannelPaymentEvidence(resv *PaymentReservation, request []byte) (*ChannelReservationEvidence, error) {
	if resv == nil {
		return nil, fmt.Errorf("missing payment reservation")
	}
	adapter, err := channelEvidenceAdapter(resv.Channel, nil, nil)
	if err != nil || adapter == nil {
		return nil, err
	}
	// A continuation can contain an old revocation which is already owed.
	// Bind its previously admitted facts rather than refusing the whole
	// message on the latest tip. Fresh signatures reject a recorded branch change.
	var root *rgbSTPIndexRoot
	if resv.RGBRecoveryJournal && resv.ChannelEvidence != nil {
		if facts, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence); err != nil {
			return nil, err
		} else if facts != nil {
			root = facts.payIndex
		}
	}
	if root == nil {
		root, err = p.needRGBSTPPayIndex(resv.Channel, adapter.Protocol(), resv.RGBRecoveryJournal)
		if err != nil {
			return nil, err
		}
	}
	if root != nil {
		state, err := p.prepPublishedRGBPay(resv.Channel, resv, request, root)
		return wrapChannelReservationEvidence(adapter.Protocol(), state, err)
	}
	state, err := adapter.paymentReservationEvidence(p, resv, request)
	return wrapChannelReservationEvidence(adapter.Protocol(), state, err)
}

func (p *Manager) PrepareChannelSplicingEvidence(channel *Channel, asset *indexer.AssetName, inputs []string,
	funding map[string][]byte, request []byte, prior *ChannelReservationEvidence) (*ChannelReservationEvidence, error) {
	adapter, err := channelEvidenceAdapter(channel, asset, funding)
	if err != nil || adapter == nil {
		return nil, err
	}
	previous, err := prior.stateForProtocol(adapter.Protocol())
	if err != nil {
		return nil, err
	}
	state, err := adapter.splicingEvidence(p, channel, asset, inputs, funding, request, previous)
	return wrapChannelReservationEvidence(adapter.Protocol(), state, err)
}

func (p *Manager) PreparePeerChannelSplicingIn(channel *Channel, asset *indexer.AssetName,
	inputs []string, funding map[string][]byte, request []byte, ordinary ...bool) (*ChannelReservationEvidence, *indexer.TickerInfo, error) {
	epoch := p.l1CarrierReorgEpoch.Load()
	material, err := decodeSTPSpliceFunding(asset, funding)
	if err != nil {
		return nil, nil, err
	}
	if material != nil {
		funding = material.inventory
	}
	adapter, err := channelEvidenceAdapter(channel, asset, funding)
	if err != nil {
		return nil, nil, err
	}
	if adapter == nil {
		if material != nil {
			return nil, nil, fmt.Errorf("missing peer splice funding adapter")
		}
		return nil, nil, nil
	}
	// The second flag is set only by the caller that observed a fresh Anchor input.
	state, ticker, err := adapter.peerSplicingEvidence(p, channel, asset, inputs, funding, request, len(ordinary) > 1 && ordinary[1])
	evidence, err := wrapChannelReservationEvidence(adapter.Protocol(), state, err)
	if err == nil && material != nil {
		if evidence == nil || ticker == nil {
			return nil, nil, fmt.Errorf("missing peer splice funding evidence or metadata")
		}
		evidence.peerFunding = material
		if len(ordinary) != 0 && ordinary[0] && channel.IsPrivateChannel() {
			facts, err := stpRGBPriorReservationEvidence(evidence)
			if err != nil || facts == nil {
				return nil, nil, errSTPRGBEvidenceMissing
			}
			if err := p.admitRGBPeerSplice(channel, asset, inputs, material, facts, ticker, epoch); err != nil {
				return nil, nil, err
			}
		}
	}
	return evidence, ticker, err
}

func (p *Manager) PrepChannelSpliceEvidence(resv *SplicingReservation, request []byte) (*ChannelReservationEvidence, error) {
	if resv == nil {
		return nil, fmt.Errorf("missing splicing reservation")
	}
	if resv.Channel == nil {
		return nil, fmt.Errorf("missing splicing channel")
	}
	resv.Channel.Mutex.RLock()
	var name *indexer.AssetName
	if resv.AssetName != nil {
		copied := resv.AssetName.AssetName
		name = &copied
	}
	funding := cloneSTPAssetProofs(resv.AssetFunding)
	resv.Channel.Mutex.RUnlock()
	adapter, err := channelEvidenceAdapter(resv.Channel, name, funding)
	if err != nil || adapter == nil {
		return nil, err
	}
	state, err := adapter.splicingReservationEvidence(p, resv, request)
	return wrapChannelReservationEvidence(adapter.Protocol(), state, err)
}

func (p *Manager) prepareChannelExpansionEvidence(channel *Channel, asset *indexer.AssetName,
	point string, request []byte, fresh bool) (*ChannelReservationEvidence, error) {
	return p.prepareExpandEvidence(channel, asset, point, request, nil, fresh)
}

func (p *Manager) prepareExpandEvidence(channel *Channel, asset *indexer.AssetName,
	point string, request []byte, reads *expandReads, fresh ...bool) (*ChannelReservationEvidence, error) {
	adapter, err := channelEvidenceAdapter(channel, asset, nil)
	if err != nil || adapter == nil {
		return nil, err
	}
	protocol := adapter.Protocol()
	var prepare stpPrepareExpansionEvidence
	if reads != nil && asset != nil && asset.Protocol == protocol {
		if reads.evidence == nil {
			reads.evidence = make(map[string]stpPrepareExpansionEvidence)
		}
		prepare = reads.evidence[protocol]
		if prepare == nil {
			prepare = adapter.newExpansionEvidencePreparer(true)
			reads.evidence[protocol] = prepare
		}
	} else {
		prepare = adapter.newExpansionEvidencePreparer(false)
	}
	if prepare == nil {
		return nil, fmt.Errorf("%s channel expansion evidence is unavailable", protocol)
	}
	state, err := prepare(p, channel, asset, point, request, len(fresh) != 0 && fresh[0])
	return wrapChannelReservationEvidence(protocol, state, err)
}

// The STP coordinator only binds an opaque proof view to a registered asset
// implementation and checks its completion before persistence or signing.
type stpAssetEvidenceView interface {
	hasEvidence() bool
	bindProtocol(STPAssetProtocol) STPAssetProtocol
	complete() error
	bindConstructedChannel(*Channel) error
	retainsClosedFunding() bool
	verifiedFundingTicker(*Manager, *indexer.AssetName) (*indexer.TickerInfo, error)
	archiveAdmission(*Manager) error
}

func stpProtocolWithAssetView(protocol STPAssetProtocol, view stpAssetEvidenceView) STPAssetProtocol {
	if view != nil && view.hasEvidence() {
		return view.bindProtocol(protocol)
	}
	return protocol
}

func completeSTPAssetView(view stpAssetEvidenceView) error {
	if view != nil && view.hasEvidence() {
		return view.complete()
	}
	return nil
}

// Callers hold their existing per-operation exclusion. Do not acquire the
// channel mutex again from signing or reservation paths.
func reservationAssetEvidenceView(info *RevocationInfo) (stpAssetEvidenceView, error) {
	if info == nil || info.Channel == nil {
		return nil, fmt.Errorf("missing reservation asset evidence context")
	}
	if info.ChannelEvidence != nil {
		if err := info.ChannelEvidence.validateProtocolContext(info.Channel, info.Channel.LocalCommitment, info.Channel.RemoteCommitment); err != nil {
			return nil, err
		}
		view := info.ChannelEvidence.useView()
		if view == nil || !view.hasEvidence() {
			return nil, fmt.Errorf("private asset evidence has no captured view")
		}
		return view, view.complete()
	}
	if channelRequiresPrivateMaterial(info.Channel, info.Channel.LocalCommitment) ||
		channelRequiresPrivateMaterial(info.Channel, info.Channel.RemoteCommitment) {
		return nil, fmt.Errorf("private asset evidence is missing")
	}
	return nil, nil
}

func channelRequiresPrivateMaterial(channel *Channel, commitment *ChannelCommitment) bool {
	for _, protocol := range stpAssetProtocols.ordered {
		if _, ok := protocol.(stpChannelEvidenceAdapter); !ok {
			continue
		}
		if channelHasPrivateMaterial(channel, commitment, protocol.Protocol()) {
			return true
		}
	}
	return false
}

func channelHasPrivateMaterial(channel *Channel, commitment *ChannelCommitment, protocol string) bool {
	return protocol == rgb11wallet.Protocol && hasRGBOwnerMaterial(channel) ||
		channel.HasProtocolAsset(protocol) || len(channel.AssetFunding[protocol]) != 0 ||
		commitment != nil && (len(commitment.AssetProofs[protocol]) != 0 || commitment.AuxiliaryRecovery[protocol] != nil)
}

type stpSpliceOutEvidence interface {
	spliceOutEvidence(*Manager, *Channel, *indexer.AssetName, []string, []byte) (stpChannelReservationState, error)
}

func (p *Manager) prepareSTPSpliceOutEvidence(channel *Channel, asset *indexer.AssetName, inputs []string,
	request []byte) (*ChannelReservationEvidence, error) {
	adapter, err := channelEvidenceAdapter(channel, asset, nil)
	if err != nil || adapter == nil {
		return nil, err
	}
	if local, ok := adapter.(stpSpliceOutEvidence); ok {
		state, err := local.spliceOutEvidence(p, channel, asset, inputs, request)
		return wrapChannelReservationEvidence(adapter.Protocol(), state, err)
	}
	return p.PrepareChannelSplicingEvidence(channel, asset, inputs, nil, request, nil)
}

type stpSpliceOutTickerPolicy interface {
	peerSpliceOutTicker(*Manager, *Channel, *indexer.AssetName) *indexer.TickerInfo
}

func (p *Manager) PreparePeerChannelSplicingOut(channel *Channel, asset *indexer.AssetName, inputs []string,
	request []byte) (*ChannelReservationEvidence, *indexer.TickerInfo, error) {
	if err := ValidateSTPAsset(asset, STPOpSpliceOut); err != nil {
		return nil, nil, err
	}
	evidence, err := p.prepareSTPSpliceOutEvidence(channel, asset, inputs, request)
	if err != nil {
		return nil, nil, err
	}
	// Keep the generic ticker normalization for ordinary assets. A selected
	// protocol can choose a different authoritative ticker without changing
	// peer validation or adding work for unrelated cases.
	var ticker *indexer.TickerInfo
	if policy, ok := stpAssetProtocols.byName[asset.Protocol].(stpSpliceOutTickerPolicy); ok {
		ticker = policy.peerSpliceOutTicker(p, channel, asset)
	} else {
		ticker = p.GetTickerInfo(asset)
	}
	if ticker == nil {
		return nil, nil, fmt.Errorf("ticker information not available for %s", asset.String())
	}
	return evidence, ticker, nil
}

func (p *Manager) archiveSTPAdmission(view stpAssetEvidenceView) error {
	if view == nil || !view.hasEvidence() {
		return nil
	}
	return view.archiveAdmission(p)
}
