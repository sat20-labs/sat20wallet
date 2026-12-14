package wallet

import (
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func (p *Manager) PrepareChannelPaymentEvidence(channel *Channel, request []byte, ordinary ...bool) (*ChannelReservationEvidence, error) {
	return p.channelPaymentEvidence(channel, nil, request, len(ordinary) != 0 && ordinary[0])
}

func (p *Manager) PrepChannelPaymentEvidence(resv *PaymentReservation, request []byte) (*ChannelReservationEvidence, error) {
	if resv == nil {
		return nil, fmt.Errorf("missing payment reservation")
	}
	return p.channelPaymentEvidence(resv.Channel, resv, request, resv.hasPaymentMaterial())
}

// An ordinary payment only consumes the published local inventory. Detached
// recovery uses a clone without the live payment's authority to save a journal.
func (info *RevocationInfo) hasPaymentMaterial() bool {
	return info != nil && info.ChannelEvidence != nil && info.ChannelEvidence.ordinary
}

func (p *Manager) channelPaymentEvidence(c *Channel, resv *PaymentReservation, request []byte, ordinary bool) (*ChannelReservationEvidence, error) {
	needed, err := needsChannelEvidence(c, nil, nil)
	if err != nil || !needed {
		return nil, err
	}
	var root *rgbSTPIndexRoot
	if ordinary {
		// A continuation can carry a revocation already owed to the peer.
		// Keep its prior branch while refusing fresh signatures across a reorg.
		if resv != nil {
			prior, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence)
			if err != nil {
				return nil, err
			}
			if prior != nil {
				root = prior.payIndex
			}
		}
		if root == nil {
			root, err = p.publishedRGBPayIndex(c)
			if err != nil {
				return nil, err
			}
		}
	}
	var facts *stpRGBReservationEvidence
	switch {
	case root != nil:
		facts, err = p.prepPublishedRGBPay(c, resv, request, root)
	case resv != nil:
		facts, err = p.prepRGBPaymentReserveEvidence(resv, request)
	default:
		facts, err = p.prepareRGBChannelPaymentEvidence(c, request)
	}
	if err != nil || facts == nil {
		return nil, err
	}
	return &ChannelReservationEvidence{protocol: rgb11wallet.Protocol, state: facts, ordinary: ordinary}, nil
}

// An ordinary payment pins verified funding at admission. An extension on
// the same branch may advance the publisher independently of the exchange.
func (p *Manager) checkPaymentNewState(info *RevocationInfo) error {
	if !info.hasPaymentMaterial() {
		return nil
	}
	facts, err := stpRGBPriorReservationEvidence(info.ChannelEvidence)
	if err != nil || facts == nil || facts.payIndex == nil {
		return err
	}
	if p.rgbManager == nil || info.Channel == nil || facts.payIndex.tip.epoch != p.l1CarrierReorgEpoch.Load() {
		return fmt.Errorf("%w: Bitcoin branch changed during channel payment", errSTPRGBEvidenceMissing)
	}
	return nil
}

// Each peer reconstructs ordinary-payment proofs from the same funding.
func paymentWireProofs(info *RevocationInfo, proofs map[string][]byte) map[string][]byte {
	if info.hasPaymentMaterial() && info.Channel != nil && info.Channel.IsPrivateChannel() {
		proofs = hideRGBProof(proofs)
	}
	return commitmentWireProofs(proofs)
}

func (p *Manager) encodePreparedPayment(record *stpPreparedRecoveryRecord) ([]byte, func(indexer.WriteBatch) error, error) {
	if !canStoreRGBChan(record.Candidate) {
		raw, err := EncodeToBytes(record)
		return raw, nil, err
	}
	return writeRGBSTPPrepared(p.db, record)
}

func (p *Manager) saveAcceptedPayment(resv *PaymentReservation) error {
	owned := resv.hasPaymentMaterial()
	if err := p.saveRuntimeChannel(resv.Channel, owned, resv.ChannelEvidence.useView()); err != nil {
		return err
	}
	if owned {
		p.publishRGBCommit(&resv.RevocationInfo)
		resv.Channel.stripOwnedRGBLive()
	}
	return nil
}
