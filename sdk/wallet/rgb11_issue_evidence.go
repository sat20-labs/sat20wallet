package wallet

import (
	"bytes"
	"context"
	"fmt"
	"sort"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Only locally constructed genesis contracts may use these operation-local
// facts. The selected outputs are checked against the same indexer after the
// name lookup, before any projection, metadata or lock can be published.
type rgb11IssueContext struct {
	context.Context
	evidence *rgb11IssueEvidence
}

type rgb11IssueEvidence struct {
	baseTicker  string
	genesis     string
	script      []byte
	indexer     IndexerRPCClient
	outputs     map[string]*rgb11wallet.BitcoinUTXO
	publication *rgb11CarrierPublication
}

func (e *rgb11IssueEvidence) GetGenesisHash() (string, error) {
	return e.genesis, nil
}

func (e *rgb11IssueEvidence) GetUTXO(point string) (*rgb11wallet.BitcoinUTXO, error) {
	return cloneRGB11UTXO(e.outputs[point]), nil
}

func (e *rgb11IssueEvidence) GetOutspend(point string) (*rgb11wallet.BitcoinOutspend, error) {
	if e.outputs[point] == nil {
		return nil, ErrRGB11Inconsistent
	}
	return &rgb11wallet.BitcoinOutspend{}, nil
}

// A fresh genesis has no Bitcoin witnesses to look up or broadcast.
func (*rgb11IssueEvidence) GetRawTx(string) ([]byte, error) { return nil, ErrRGB11Inconsistent }
func (*rgb11IssueEvidence) GetTxStatus(string) (*rgb11wallet.BitcoinTxStatus, error) {
	return nil, ErrRGB11Inconsistent
}
func (*rgb11IssueEvidence) GetTip() (*rgb11wallet.BitcoinTip, error) {
	return nil, ErrRGB11Inconsistent
}
func (*rgb11IssueEvidence) Broadcast([]byte) (string, error) { return "", ErrRGB11Inconsistent }

func (p *rgb11Manager) prepareRGB11Issue(ctx context.Context, count int) (*rgb11IssueEvidence, []string, error) {
	if count <= 0 {
		return nil, nil, ErrRGB11IssueUTXOUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	address := p.scopeAccount().Wallet.GetAddress()
	script, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil, nil, err
	}
	source := p.Manager.l1IndexerClient.getActiveIndexer()
	issue := &rgb11IssueEvidence{genesis: GetChainParam().GenesisHash.String(), script: script, indexer: source, outputs: make(map[string]*rgb11wallet.BitcoinUTXO, count)}
	candidates := source.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	selected := make([]string, 0, count)
	reserved, err := p.rgb11ExpectedChangeOutpoints()
	if err != nil {
		return nil, nil, err
	}
	p.Manager.utxoLockerL1.Reload(address)
	// Sort only usable rows; nil entries from the indexer are not candidates.
	for _, item := range candidates {
		if item == nil || item.Value <= 0 || !bytes.Equal(item.PkScript, script) {
			continue
		}
		point, err := wire.NewOutPointFromString(item.OutPoint)
		if err != nil || point.String() != item.OutPoint {
			continue
		}
		if issue.outputs[item.OutPoint] == nil {
			selected = append(selected, item.OutPoint)
			issue.outputs[item.OutPoint] = &rgb11wallet.BitcoinUTXO{OutPoint: item.OutPoint, Value: item.Value, PkScript: script}
		}
	}
	sort.Strings(selected)
	points := make([]string, 0, count)
	for _, point := range selected {
		if len(points) == count {
			delete(issue.outputs, point)
			continue
		}
		free, err := p.rgb11IssuePointFree(point, reserved)
		if err != nil {
			return nil, nil, err
		}
		if free {
			points = append(points, point)
		} else {
			delete(issue.outputs, point)
		}
	}
	if len(points) == count {
		return issue, points, nil
	}
	return nil, nil, fmt.Errorf("%w: need %d, found %d", ErrRGB11IssueUTXOUnavailable, count, len(points))
}

func (e *rgb11IssueEvidence) confirmOutputs(ctx context.Context, p *rgb11Manager) error {
	provider := &indexerBitcoinEvidenceProvider{client: e.indexer, genesis: e.genesis}
	var err error
	e.publication, err = p.captureRGB11PublicationFrontier(provider)
	if err != nil {
		return err
	}
	points := sortedRGB11EvidenceKeys(e.outputs)
	var liveBatch map[string]*rgb11wallet.BitcoinUTXO
	if e.publication != nil {
		liveBatch, err = provider.GetUTXOs(points)
		if err != nil {
			return err
		}
	}
	checkpoint, _ := p.loadRGB11L1MonitorCheckpoint()
	for _, point := range points {
		if err := ctx.Err(); err != nil {
			return err
		}
		out, err := e.indexer.GetTxOutput(point)
		if err != nil {
			return fmt.Errorf("%w: read selected output %s: %w", ErrRGB11IssueUTXOUnavailable, point, err)
		}
		expected := e.outputs[point]
		if out == nil || out.OutPointStr != point || out.Value() != expected.Value ||
			!bytes.Equal(out.OutValue.PkScript, e.script) || len(out.Assets) != 0 {
			return fmt.Errorf("%w: selected output %s changed or is not plain", ErrRGB11IssueUTXOUnavailable, point)
		}
		if e.publication != nil {
			live := liveBatch[point]
			if live == nil || live.OutPoint != point || live.Value != expected.Value ||
				!bytes.Equal(live.PkScript, e.script) {
				return fmt.Errorf("%w: issuance carrier %s no longer matches the pinned Bitcoin source",
					ErrRGB11IssueUTXOUnavailable, point)
			}
		}
		// Confirmation depth is display/availability metadata, not an
		// issuance gate. An indexer mempool output has no indexed height.
		if height := out.Height(); height > 0 {
			expected.Confirmations = 1
			if checkpoint != nil && checkpoint.Tip.Height >= int64(height) {
				expected.Confirmations = checkpoint.Tip.Height - int64(height) + 1
			}
		}
	}
	return nil
}

func (p *rgb11Manager) commitRGB11Issue(ctx context.Context, current, candidate *RGB11WalletSnapshot,
	info *indexer.TickerInfo, raw []byte, issue *rgb11IssueEvidence) error {
	info, err := p.withRGB11NamingOriginWithEvidence(info, raw, issue)
	if err != nil {
		return err
	}
	plan := rgb11LockPlan{Reasons: make(map[string]string, len(issue.outputs)), NewCarriers: make(map[string]struct{}, len(issue.outputs)),
		firstLockValues: make(map[string]int64, len(issue.outputs))}
	for point, output := range issue.outputs {
		reason := sdkcommon.UtxoLockRGBPending
		if output.Confirmations > 0 {
			reason = sdkcommon.UtxoLockRGB
			plan.firstLockValues[point] = output.Value
		}
		plan.Reasons[point] = reason
		plan.NewCarriers[point] = struct{}{}
	}
	// Add only the new genesis. The background reconciler, not issuance,
	// updates existing asset histories and their locks.
	local := &rgb11ResolvedRecoveryProjection{preserveFaults: true, issueBaseTicker: issue.baseTicker, faults: p.rgb11ScopeState().ProofFaults}
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return verifyRGB11PublicationPoint(&indexerBitcoinEvidenceProvider{client: issue.indexer, genesis: issue.genesis}, issue.publication)
	}
	return p.importRGB11ReservationSnapshotWithMutation(withRGB11PublicationFrontier(ctx, issue.publication),
		candidate, []*indexer.TickerInfo{info}, nil, &plan, check, current, true, local, nil)
}
