package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// RGB11ChannelSource is an authenticated, local recovery record. It is never
// a Bitcoin-indexer balance: signing validates the source against current
// chain evidence. Liquidity uses the inventory published by the monitor.
type RGB11ChannelSource struct {
	Version        uint32    `json:"version"`
	ChannelID      string    `json:"channel_id"`
	Output         *TxOutput `json:"output"`
	PublicProof    []byte    `json:"public_proof"`
	DescendTxIDs   []string  `json:"descend_txids,omitempty"`
	PrivateWitness []byte    `json:"private_witness,omitempty"`
}

// Serializes immutable-source/monotonic-receipt checks with their local writes.
// No network work is performed while this mutex is held.
var rgb11ChannelInventoryMu sync.Mutex

func rgb11ChannelInventoryRoot() string {
	return GetDBKeyPrefix() + "rgb11-channel-source/" + _chain + "/"
}

func rgb11ChannelInventoryPrefix(channel string) []byte {
	h := sha256.Sum256([]byte(channel))
	return []byte(rgb11ChannelInventoryRoot() + hex.EncodeToString(h[:]) + "/")
}

func rgb11ChannelInventoryKey(channel, outpoint string) []byte {
	return append(rgb11ChannelInventoryPrefix(channel), []byte(outpoint)...)
}

func (p *Manager) validateRGB11ChannelSource(ctx context.Context, local common.Wallet,
	channelID string, source *RGB11ChannelSource, mode nativeproof.Mode) (*nativeproof.Result, error) {
	return p.validateRGB11SourceSpend(ctx, local, channelID, source, mode, "")
}

// confirmedSpender is supplied only after the caller validates the confirmed
// withdrawal and its exact RGB consumption of this immutable historical source.
func (p *Manager) validateRGB11SourceSpend(ctx context.Context, local common.Wallet,
	channelID string, source *RGB11ChannelSource, mode nativeproof.Mode, confirmedSpender string) (*nativeproof.Result, error) {
	result, _, err := p.checkedRGB11Spend(ctx, local, channelID, source, mode, confirmedSpender)
	return result, err
}

func (p *Manager) checkedRGB11Spend(ctx context.Context, local common.Wallet,
	channelID string, source *RGB11ChannelSource, mode nativeproof.Mode, confirmedSpender string) (*nativeproof.Result, *rgb11CarrierFacts, error) {
	if confirmedSpender != "" && mode != nativeproof.Historical {
		return nil, nil, fmt.Errorf("confirmed RGB11 source spend requires historical validation")
	}
	rgb, err := p.stpRGB11Scope(local)
	if err != nil {
		return nil, nil, err
	}
	evidence := rgb.evidence
	lookup := p.l1IndexerClient.getIndexedTxOutput
	if handoff := rgb11DepositHandoffFrom(ctx); handoff != nil {
		if err := handoff.matchesSource(rgb, channelID, source); err != nil {
			return nil, nil, err
		}
		evidence, lookup = handoff.evidence, handoff.source.client.GetTxOutput
	}
	result, err := p.checkRGB11SourceProofWithFacts(ctx, local, channelID, source, mode, evidence)
	if err != nil {
		return nil, nil, err
	}
	carriers, err := rgb11SourceCarriers(result)
	if err != nil {
		return nil, nil, err
	}
	if err := carriers.check(rgb, evidence, lookup, confirmedSpender); err != nil {
		return nil, nil, err
	}
	return result, carriers, nil
}

// Keep only the carrier facts needed for a fresh co-asset check. A mined
// ancestor is allowed to be absent only with the same spend evidence below.
type rgb11CarrierFacts struct {
	terminal wire.OutPoint
	asset    indexer.AssetInfo
	mode     nativeproof.Mode
	spenders map[string]string
}

func rgb11SourceCarriers(result *nativeproof.Result) (*rgb11CarrierFacts, error) {
	// A source can only be treated as a single-asset carrier when none of its
	// exact consumed ancestors or terminal carriers is known to contain another
	// RGB11 asset. Checking just the final output loses this information after
	// a transfer consumes a mixed carrier.
	consumers := make(map[schemas.InputRef]string)
	for _, consumer := range result.History.ValidatedConsumers {
		if consumer.WitnessState == consignment.WitnessMined {
			txid := chainhash.Hash(consumer.WitnessTxID)
			consumers[consumer.Input] = txid.String()
		}
	}
	terminalPoint, err := wire.NewOutPointFromString(result.Outpoint)
	if err != nil {
		return nil, err
	}
	lineage := rgb11SourceLineage(&result.History, *terminalPoint)
	historicalSpenders := make(map[string]string)
	for _, state := range result.History.HistoricalStates {
		if !lineage[state.Reference] {
			continue
		}
		point := wire.OutPoint{Hash: state.Outpoint.TxID, Index: state.Outpoint.Vout}
		key := point.String()
		if txid := consumers[state.Reference]; txid != "" || historicalSpenders[key] == "" {
			historicalSpenders[key] = txid
		}
	}
	return &rgb11CarrierFacts{terminal: *terminalPoint, asset: result.Asset, mode: result.Mode, spenders: historicalSpenders}, nil
}

func (facts *rgb11CarrierFacts) check(rgb *rgb11Manager, evidence rgb11wallet.BitcoinEvidenceProvider,
	lookup func(string) (*TxOutput, error), confirmedSpender string) error {
	view, err := rgb.publishedView()
	if err != nil {
		return err
	}
	for point := range facts.spenders {
		if err := view.faults[point]; err != nil {
			return err
		}
		for _, proof := range view.index.Allocations(point) {
			if proof.AssetName != facts.asset.Name {
				return fmt.Errorf("RGB11 channel history contains a known co-asset")
			}
		}
	}
	for point, spender := range facts.spenders {
		historicalPoint, err := wire.NewOutPointFromString(point)
		if err != nil {
			return err
		}
		if facts.mode == nativeproof.Prepared && historicalPoint.Hash == facts.terminal.Hash {
			// The signed candidate has not been broadcast. Indexed co-assets
			// can only exist on its consumed ancestors; those are checked.
			continue
		}
		output, err := lookup(point)
		if err != nil {
			// Historical RGB validation proves the exact consuming witness.
			// A UTXO-only indexer may report a spent output using its own error
			// vocabulary. Accept absence only after independently observing that
			// exact Bitcoin spend, never on a missing row or RPC failure alone.
			spent, evidenceErr := evidence.GetOutspend(point)
			if confirmedSpender != "" && *historicalPoint == facts.terminal {
				if evidenceErr == nil && spent != nil && spent.Spent &&
					(spent.SpendingTx == "" || spent.SpendingTx == confirmedSpender) {
					if _, observed := verifyRGB11ExpectedSpend(evidence, point, confirmedSpender); observed {
						continue
					}
				}
				return fmt.Errorf("RGB11 historical source is not spent by its confirmed consumer")
			}
			if evidenceErr == nil && spent != nil && spent.Spent &&
				rgb11KnownObservedChannelSpend(evidence, point, spent.SpendingTx) {
				continue
			}
			// Core's outspend RPC only names mempool spenders. Once mined,
			// use the exact consumer from the validated RGB history, then
			// independently recheck its confirmed transaction and input.
			if evidenceErr == nil && spent != nil && spent.Spent && spent.SpendingTx == "" {
				if _, observed := verifyRGB11ExpectedSpend(evidence, point, spender); observed {
					continue
				}
			}
			return fmt.Errorf("RGB11 history co-asset evidence unavailable: %w", err)
		}
		if output != nil && len(output.Assets) != 0 {
			return fmt.Errorf("RGB11 channel history contains indexed co-assets")
		}
	}
	return nil
}

// validateRGB11SourceProof verifies immutable source facts, without granting
// current spendability. Historical anchor replay uses only these facts; other
// callers retain the inventory and co-asset checks in validateRGB11SourceSpend.
func (p *Manager) validateRGB11SourceProof(ctx context.Context, local common.Wallet,
	channelID string, source *RGB11ChannelSource, mode nativeproof.Mode) (*nativeproof.Result, error) {
	rgb, err := p.stpRGB11Scope(local)
	if err != nil {
		return nil, err
	}
	return p.checkRGB11SourceProofWithFacts(ctx, local, channelID, source, mode, rgb.evidence)
}

func (p *Manager) checkRGB11SourceProofWithFacts(ctx context.Context, local common.Wallet,
	channelID string, source *RGB11ChannelSource, mode nativeproof.Mode, evidence rgb11wallet.BitcoinEvidenceProvider) (*nativeproof.Result, error) {
	if source == nil || source.Version != 1 || source.ChannelID != channelID || source.Output == nil ||
		len(source.Output.Assets) != 1 || source.Output.Assets[0].Name.Protocol != rgb11wallet.Protocol ||
		source.Output.Assets[0].BindingSat != 0 || len(source.PublicProof) == 0 || local == nil {
		return nil, fmt.Errorf("invalid RGB11 channel source")
	}
	witness, _, err := p.channelOwnerWitness(local, channelID)
	if err != nil {
		return nil, err
	}
	script, err := utils.WitnessScriptHash(witness)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(script, source.Output.OutValue.PkScript) {
		return nil, fmt.Errorf("RGB11 source does not belong to fixed channel owner")
	}
	result, err := nativeproof.Validate(source.PublicProof, nativeproof.Source{
		Outpoint: source.Output.OutPointStr, Value: source.Output.Value(),
		PkScript: script, Assets: source.Output.Assets, BitcoinNetwork: GetChainParam().Name,
	}, rgb11wallet.RGB11BitcoinResolver(ctx, evidence), mode)
	if err != nil {
		return nil, err
	}
	if result.Value != source.Output.Value() {
		return nil, fmt.Errorf("RGB11 source must preserve its complete Bitcoin carrier")
	}
	return result, nil
}

// A selected RGB operation can also produce allocations for other owners.
// Follow validated input edges backwards from every allocation at this Bitcoin
// output so only the terminal and its consumed ancestors supply carrier facts.
func rgb11SourceLineage(history *consignment.HistoryReport, point wire.OutPoint) map[schemas.InputRef]bool {
	inputs := make(map[[32]byte][]schemas.InputRef)
	for _, edge := range history.ValidatedConsumers {
		inputs[edge.ConsumerOperationID] = append(inputs[edge.ConsumerOperationID], edge.Input)
	}
	var pending []schemas.InputRef
	for _, state := range history.HistoricalStates {
		if state.Outpoint.TxID == point.Hash && state.Outpoint.Vout == point.Index {
			pending = append(pending, state.Reference)
		}
	}
	lineage := make(map[schemas.InputRef]bool)
	visited := make(map[[32]byte]bool)
	for len(pending) != 0 {
		last := len(pending) - 1
		ref := pending[last]
		pending = pending[:last]
		lineage[ref] = true
		if !visited[ref.OperationID] {
			visited[ref.OperationID] = true
			pending = append(pending, inputs[ref.OperationID]...)
		}
	}
	return lineage
}

// RegisterRGB11SettlementSource records material only after full
// current-chain validation. A source's proof and carrier cannot be replaced;
// settlement receipts may only be appended, retaining their exact prefix.
func (p *Manager) RegisterRGB11SettlementSource(ctx context.Context, local common.Wallet,
	channelID string, source *RGB11ChannelSource) error {
	return p.registerRGB11SettlementSource(ctx, local, channelID, source, false)
}

// observed is used only by the SDK's independently verified mined channel
// settlement path. Publicly presented new sources retain normal write checks.
func (p *Manager) registerRGB11SettlementSource(ctx context.Context, local common.Wallet,
	channelID string, source *RGB11ChannelSource, observed bool) error {
	epoch := p.l1CarrierReorgEpoch.Load()
	branch := p.poolReceiptBranch(channelID)
	// Bracket the first Current and the receipt walk with one chain observation.
	var chains *settlementChains
	if isRGB11WithdrawChange(ctx, source) {
		var err error
		chains, err = p.newSettlementChains(ctx, local)
		if err != nil {
			return err
		}
	}
	validated, err := p.validateRGB11ChannelSource(ctx, local, channelID, source, nativeproof.Current)
	if err != nil {
		return err
	}
	if chains != nil {
		if err := p.checkRGB11ReceiptGraph(local, source, validated, chains); err != nil {
			return err
		}
		if err := chains.stable(); err != nil {
			return err
		}
	} else if poolHasReceipt(source) {
		if err := p.ValidateRGB11ChannelReceipt(ctx, local, channelID, source); err != nil {
			return err
		}
	}
	return p.admitRGB11Source(ctx, local, source, validated, observed, epoch, branch)
}

func (p *Manager) admitRGB11Source(ctx context.Context, local common.Wallet, source *RGB11ChannelSource,
	validated *nativeproof.Result, observed bool, epoch, branch uint64) error {
	channelID := source.ChannelID
	scope, err := p.stpRGB11Scope(local)
	if err != nil {
		return err
	}
	reconcile, err := p.rgb11SourceRecorded(scope, channelID, source)
	if err != nil {
		return err
	}
	reconcile = reconcile || observed
	mode := rgb11ManagedOperationContinue
	if reconcile {
		mode = rgb11ManagedOperationReconcile
	}
	_, err = runRGB11ManagedOperationWithManager(p, ctx, mode,
		func() (*rgb11Manager, error) { return scope, nil },
		func(scope *rgb11Manager) (*RGB11ImportResult, error) {
			if handoff := rgb11DepositHandoffFrom(ctx); handoff != nil {
				// The exact protected receive and its published pool inventory
				// join the projection/Locker/checkpoint in one local commit.
				if err := handoff.matchesSource(scope, channelID, source); err != nil {
					return nil, err
				}
				return scope.importObservedRGB11PoolTransfer(ctx, source, reconcile)
			}
			// Qualify before the first write: a new registration must not
			// authorize its own retry merely by saving an inventory row.
			if err := p.saveRGB11ChannelSource(source); err != nil {
				return nil, err
			}
			stored, err := p.loadRGB11ChannelSource(channelID, source.Output.OutPointStr)
			if err != nil {
				return nil, err
			}
			return scope.importObservedRGB11PoolTransfer(ctx, stored, reconcile)
		})
	if err == nil {
		if h := rgb11DepositHandoffFrom(ctx); h != nil {
			p.invalidatePoolPoint(source.Output.OutPointStr)
			h.rememberAnchorFacts(validated)
		}
		p.publishPoolAdmission(local, source, epoch, branch)
	}
	return err
}

// Only prior local material can select the reconciliation path. A newly
// presented proof, even if valid, still needs the normal business permission.
func (p *Manager) rgb11SourceRecorded(scope *rgb11Manager, channelID string,
	source *RGB11ChannelSource) (bool, error) {
	stored, err := p.loadRGB11ChannelSource(channelID, source.Output.OutPointStr)
	if err == nil {
		before, after := *stored, *source
		before.DescendTxIDs, after.DescendTxIDs = nil, nil
		a, aErr := json.Marshal(before)
		b, bErr := json.Marshal(after)
		if aErr != nil || bErr != nil || !bytes.Equal(a, b) {
			return false, fmt.Errorf("RGB11 channel source is immutable")
		}
		// Monotonic receipt validation is repeated by saveRGB11ChannelSource.
		return true, nil
	}
	if !errors.Is(err, indexer.ErrKeyNotFound) {
		return false, err
	}
	point, err := wire.NewOutPointFromString(source.Output.OutPointStr)
	if err != nil {
		return false, err
	}
	raw, err := p.GetDB().Read(rgb11ContractWithdrawKey("signed", point.Hash.String()))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var pair rgb11ContractBroadcastPair
	if json.Unmarshal(raw, &pair) != nil || pair.Version != 1 || pair.Proof == nil {
		return false, fmt.Errorf("invalid durable RGB11 withdrawal pair")
	}
	channel, asset, _, err := ParseContractURL(pair.ContractURL)
	if err != nil || channel != channelID || len(source.PrivateWitness) != 0 {
		return false, fmt.Errorf("RGB11 source differs from its recorded withdrawal")
	}
	local, err := p.RGB11LocalAsset(ParseAssetString(asset))
	if err != nil || *local != source.Output.Assets[0].Name {
		return false, fmt.Errorf("RGB11 source differs from its recorded withdrawal")
	}
	proof, err := nativeproof.BuildRGB11(pair.Proof.Consignment, pair.Proof.ChangeSeals)
	if err != nil || !bytes.Equal(proof, source.PublicProof) {
		return false, fmt.Errorf("RGB11 source proof differs from its recorded withdrawal")
	}
	descend := new(swire.MsgTx)
	reader := bytes.NewReader(pair.Descend)
	if descend.Deserialize(reader) != nil || reader.Len() != 0 || len(source.DescendTxIDs) == 0 ||
		source.DescendTxIDs[len(source.DescendTxIDs)-1] != descend.TxID() {
		return false, fmt.Errorf("RGB11 source lacks its recorded descend receipt")
	}
	status, err := scope.evidence.GetTxStatus(point.Hash.String())
	if err != nil {
		return false, err
	}
	if !validRGB11ObservedTxStatus(status, point.Hash.String()) || (!status.Confirmed && !status.InMempool) {
		return false, fmt.Errorf("recorded RGB11 withdrawal is not observed")
	}
	observed, err := scope.evidence.GetRawTx(point.Hash.String())
	if err != nil {
		return false, err
	}
	if !bytes.Equal(observed, pair.Bitcoin) {
		return false, fmt.Errorf("observed RGB11 withdrawal differs from recorded signed bytes")
	}
	if p.l2IndexerClient == nil {
		return false, fmt.Errorf("recorded RGB11 descend evidence unavailable")
	}
	encoded, err := p.l2IndexerClient.GetRawTx(descend.TxID())
	if err != nil {
		return false, err
	}
	observedDescend, err := hex.DecodeString(encoded)
	if err != nil || !bytes.Equal(observedDescend, pair.Descend) {
		return false, fmt.Errorf("observed RGB11 descend differs from recorded signed bytes")
	}
	return true, nil
}

func (p *Manager) saveRGB11ChannelSource(source *RGB11ChannelSource) error {
	rgb11ChannelInventoryMu.Lock()
	defer rgb11ChannelInventoryMu.Unlock()
	key, raw, err := p.prepareRGB11ChannelSourceLocked(source)
	if err != nil {
		return err
	}
	if err := p.GetDB().Write(key, raw); err != nil {
		return err
	}
	// A durable registration may need a later reconciliation. Never
	// continue to quote an older receipt while that operation completes.
	p.invalidatePoolPoint(source.Output.OutPointStr)
	return nil
}

func (p *Manager) prepareRGB11ChannelSourceLocked(source *RGB11ChannelSource) ([]byte, []byte, error) {
	if p == nil || p.GetDB() == nil {
		return nil, nil, fmt.Errorf("RGB11 channel inventory database unavailable")
	}
	seen := make(map[string]bool)
	for _, id := range source.DescendTxIDs {
		decoded, err := hex.DecodeString(id)
		if err != nil || len(decoded) != 32 || hex.EncodeToString(decoded) != id || seen[id] {
			return nil, nil, fmt.Errorf("invalid or duplicate RGB11 settlement receipt")
		}
		seen[id] = true
	}
	key := rgb11ChannelInventoryKey(source.ChannelID, source.Output.OutPointStr)
	raw, err := p.GetDB().Read(key)
	if err == nil {
		var existing RGB11ChannelSource
		if json.Unmarshal(raw, &existing) != nil || existing.Output == nil {
			return nil, nil, fmt.Errorf("invalid persisted RGB11 channel source")
		}
		oldSource, newSource := existing, *source
		oldSource.DescendTxIDs, newSource.DescendTxIDs = nil, nil
		oldRaw, _ := json.Marshal(oldSource)
		newRaw, _ := json.Marshal(newSource)
		if !bytes.Equal(oldRaw, newRaw) || len(source.DescendTxIDs) < len(existing.DescendTxIDs) {
			return nil, nil, fmt.Errorf("RGB11 channel source is immutable")
		}
		for i, id := range existing.DescendTxIDs {
			if source.DescendTxIDs[i] != id {
				return nil, nil, fmt.Errorf("RGB11 settlement receipts must retain their exact prefix")
			}
		}
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil, err
	}
	raw, err = json.Marshal(source)
	return key, raw, err
}

func (p *Manager) loadRGB11ChannelSource(channelID, outpoint string) (*RGB11ChannelSource, error) {
	raw, err := p.GetDB().Read(rgb11ChannelInventoryKey(channelID, outpoint))
	if err != nil {
		return nil, err
	}
	var source RGB11ChannelSource
	if err := json.Unmarshal(raw, &source); err != nil || source.Version != 1 ||
		source.ChannelID != channelID || source.Output == nil || source.Output.OutPointStr != outpoint {
		return nil, fmt.Errorf("invalid persisted RGB11 channel source")
	}
	return &source, nil
}

func (p *Manager) ListRGB11ChannelSources(ctx context.Context, local common.Wallet,
	channelID string, asset *indexer.AssetName) ([]*TxOutput, error) {
	if asset == nil || asset.Protocol != rgb11wallet.Protocol || local == nil {
		return nil, fmt.Errorf("invalid RGB11 channel inventory query")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	list, err := p.readRGBPoolList(local, channelID, *asset)
	if err != nil {
		return nil, err
	}
	outputs := make([]*TxOutput, len(list.outputs))
	for i, output := range list.outputs {
		outputs[i] = rgb11wallet.CloneOutput(output)
	}
	return outputs, nil
}
