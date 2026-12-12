package wallet

import (
	"context"
	"testing"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgb11TxAdvanceProbe struct {
	rgb11wallet.BitcoinEvidenceProvider
	confirmed rgb11wallet.BitcoinTxStatus
	tip       rgb11wallet.BitcoinTip
	reads     int
	carrier   string
}

func (p *rgb11TxAdvanceProbe) GetTip() (*rgb11wallet.BitcoinTip, error) {
	return &p.tip, nil
}

func (p *rgb11TxAdvanceProbe) GetUTXO(point string) (*rgb11wallet.BitcoinUTXO, error) {
	utxo, err := p.BitcoinEvidenceProvider.GetUTXO(point)
	if err == nil && utxo != nil && point == p.carrier && p.reads > 1 {
		utxo.Confirmations = p.confirmed.Confirmations
	}
	return utxo, err
}

func (p *rgb11TxAdvanceProbe) GetTxStatus(id string) (*rgb11wallet.BitcoinTxStatus, error) {
	if id == p.confirmed.TxID {
		p.reads++
		if p.reads > 1 {
			status := p.confirmed
			return &status, nil
		}
	}
	return p.BitcoinEvidenceProvider.GetTxStatus(id)
}

func TestRGB11MonitorConfirmsPending(t *testing.T) {
	for _, tc := range []struct {
		name      string
		canonical bool
	}{
		{"same_tip", true}, {"wrong_block", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRGB11MonitorReceiveFixture(t)
			m := f.manager.rgbManager
			f.setConfirmations(0)
			if _, err := m.RefreshRGB11State(ctx); err != nil {
				t.Fatal(err)
			}
			stored, err := m.projectionStore.LoadTransferState(f.state.TransferID)
			if err != nil || stored.Status != "pending" {
				t.Fatalf("setup must leave the RGB receipt pending: %v, %v", stored, err)
			}
			chain := rgb11MonitorHashes("current-", 10)
			point := RGB11L1ChainPoint{Height: 10, Hash: chain[10]}
			hashAt := func(height int64) (string, error) { return chain[int(height)], nil }
			checkpoint, err := buildRGB11L1MonitorCheckpoint(point, hashAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.saveRGB11L1MonitorCheckpoint(checkpoint); err != nil {
				t.Fatal(err)
			}

			h := point.Hash
			if !tc.canonical {
				h = "unrelated-block"
			}
			probe := &rgb11TxAdvanceProbe{
				BitcoinEvidenceProvider: f.flow,
				carrier:                 f.carrier,
				tip:                     rgb11wallet.BitcoinTip{Height: point.Height, BlockHash: point.Hash},
				confirmed: rgb11wallet.BitcoinTxStatus{TxID: stored.WitnessTxID,
					Confirmed: true, BlockHeight: point.Height, BlockHash: h, Confirmations: 1},
			}
			m.evidence = probe
			pass := context.WithValue(ctx, rgb11CandidateFactsKey{}, newRGB11CandidateEvidence(probe))
			tip := &bitcoinMonitorTip{point: point, hashAt: hashAt}
			tickErr := m.handleL1MonitorTick(pass, point, hashAt, nil, tip)
			stored, err = m.projectionStore.LoadTransferState(f.state.TransferID)
			if err != nil {
				t.Fatal(err)
			}
			status := m.rgb11ScopeState().ReconciliationState
			if !tc.canonical {
				if tickErr == nil || stored.Status != "pending" || status != "error" {
					t.Fatalf("invalid block advanced the transfer: result=%v transfer=%s scope=%s", tickErr, stored.Status, status)
				}
				return
			}
			if tickErr != nil || stored.Status != "settled" || status != "idle" {
				t.Fatalf("normal confirmation did not settle: result=%v transfer=%s scope=%s", tickErr, stored.Status, status)
			}
			// First observation, changed observation, final precommit recheck.
			// The retry's builder must reuse the newly observed status.
			if probe.reads != 3 {
				t.Fatalf("confirmation witness was read %d times, want 3", probe.reads)
			}
			pass = context.WithValue(ctx, rgb11CandidateFactsKey{}, newRGB11CandidateEvidence(probe))
			if err := m.handleL1MonitorTick(pass, point, hashAt, nil, tip); err != nil || probe.reads != 3 {
				t.Fatalf("unchanged tick rechecked settled transfer: reads=%d err=%v", probe.reads, err)
			}
		})
	}
}
