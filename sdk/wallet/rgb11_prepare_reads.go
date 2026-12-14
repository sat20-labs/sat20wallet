package wallet

import (
	"bytes"

	"github.com/sat20-labs/rgb11/consensus"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgb11SpendHistory struct {
	base       *coreconsignment.Container
	parentHash string
	payout     *rgb11PayoutCheck
}

// rgb11PrepareReads lives only while one RGB transaction is prepared. Only
// the winning payout's proof facts can reach signing in that same invocation.
type rgb11PrepareReads struct {
	*rgb11CandidateEvidence
	genesis          *string
	outputs          map[string]*TxOutput
	histories        map[consensus.ContractID]rgb11SpendHistory
	minConfirmations uint8
	inflation        bool
}

func newRGB11PrepareReads(provider rgb11wallet.BitcoinEvidenceProvider, minConfirmations uint8, inflation bool) *rgb11PrepareReads {
	evidence := newRGB11CandidateEvidence(provider)
	if !inflation {
		// Ordinary sends keep their existing provider and failover behavior.
		evidence.BitcoinEvidenceProvider = provider
	}
	return &rgb11PrepareReads{
		rgb11CandidateEvidence: evidence,
		outputs:                make(map[string]*TxOutput),
		minConfirmations:       minConfirmations,
		inflation:              inflation,
	}
}

func (r *rgb11PrepareReads) GetGenesisHash() (string, error) {
	if r.genesis != nil {
		return *r.genesis, nil
	}
	hash, err := r.BitcoinEvidenceProvider.GetGenesisHash()
	if err == nil {
		r.genesis = &hash
	}
	return hash, err
}

func (p *rgb11Manager) preparedSpendHistory(reads *rgb11PrepareReads, id consensus.ContractID,
	selected []rgb11SpendAllocation) (*coreconsignment.Container, string, error) {
	if reads.histories == nil {
		return p.mergeRGB11SpendHistories(selected)
	}
	history, ok := reads.histories[id]
	if !ok {
		return nil, "", ErrRGB11Inconsistent
	}
	return history.base, history.parentHash, nil
}

func (p *rgb11Manager) prepareBitcoinEvidence(reads *rgb11PrepareReads) rgb11wallet.BitcoinEvidenceProvider {
	if reads != nil && reads.inflation {
		return reads
	}
	return p.evidence
}

func (p *rgb11Manager) prepareTxOutput(point string, reads *rgb11PrepareReads) (*TxOutput, error) {
	if reads == nil {
		return p.getL1TxOutput(point)
	}
	if view, ok := reads.outputs[point]; ok {
		return view, nil
	}
	view, err := p.getL1TxOutput(point)
	if err == nil {
		reads.outputs[point] = view
	}
	return view, err
}

// For inflation, prepareInputUTXO first takes the complete asset view from the trusted indexer.
// An indexed block height proves one confirmation; the current durable tip
// checkpoint has no freshness information, so higher depths must use a live
// status read rather than incorrectly treating a stale height as current.
func (p *rgb11Manager) prepareInputUTXO(point string, reads *rgb11PrepareReads) (*rgb11wallet.BitcoinUTXO, error) {
	if reads == nil {
		return p.evidence.GetUTXO(point)
	}
	if !reads.inflation {
		return reads.GetUTXO(point)
	}
	view, err := p.prepareTxOutput(point, reads)
	if err != nil || view == nil {
		return nil, err
	}
	if view.OutPointStr != point || view.Value() <= 0 || len(view.OutValue.PkScript) == 0 {
		return nil, ErrRGB11Inconsistent
	}
	if _, cached := reads.utxos[point]; !cached {
		switch {
		case view.Height() < 0:
			return nil, nil // TxOut identifies a mempool entry, ineligible for this mint.
		case view.Height() > 0 && reads.minConfirmations <= 1:
			reads.utxos[point] = &rgb11wallet.BitcoinUTXO{
				OutPoint: point, Value: view.Value(), PkScript: bytes.Clone(view.OutValue.PkScript),
				Confirmations: 1,
			}
		}
	}
	utxo, err := reads.GetUTXO(point)
	if err != nil || utxo == nil {
		return nil, err
	}
	if utxo.OutPoint != point || utxo.Value != view.Value() || !bytes.Equal(utxo.PkScript, view.OutValue.PkScript) {
		return nil, ErrRGB11Inconsistent
	}
	return utxo, nil
}
