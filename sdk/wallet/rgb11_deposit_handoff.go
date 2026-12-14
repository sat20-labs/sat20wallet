package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

type rgb11DepositHandoffKey struct{}

// A live Core invocation can replace the exact already protected receive
// with its RGB pool marker before that block is acknowledged. It conveys no
// authority for other outputs, accounts, ledger phases or branch changes.
type rgb11DepositHandoff struct {
	obligation     l1ApplyObligation
	view           l1PublicationView
	scope, channel string
	contractURL    string
	receiptKey     []byte
	receipt        []byte
	sourceMaterial *RGB11ChannelSource
	sourceBytes    []byte
	outpoint       string
	txid           string
	witness        []byte
	source         *indexerBitcoinEvidenceProvider
	evidence       *rgb11CandidateEvidence
	anchorFacts    *nativeproof.Result
	recipient      string
}

func rgb11DepositHandoffFrom(ctx context.Context) *rgb11DepositHandoff {
	if ctx == nil {
		return nil
	}
	value, _ := ctx.Value(rgb11DepositHandoffKey{}).(*rgb11DepositHandoff)
	return value
}

// Copy only the verified leaf facts needed by the Anchor. The history
// and resolver remain owned by RGB and are not reused by any later operation.
func (h *rgb11DepositHandoff) rememberAnchorFacts(result *nativeproof.Result) {
	if result == nil || result.Mode != nativeproof.Current || result.Outpoint != h.outpoint {
		return
	}
	facts := &nativeproof.Result{Mode: result.Mode, ContractID: result.ContractID,
		SchemaID: result.SchemaID, Asset: result.Asset, Value: result.Value}
	facts.Asset.Amount = *result.Asset.Amount.Clone()
	h.anchorFacts = facts
}

func clearDepositAnchors(data *InvokeDataInBlock, url string) {
	if data == nil {
		return
	}
	for _, invoke := range data.InvokeTxVect {
		if invoke != nil && invoke.authenticatedAssetInput != nil && invoke.authenticatedAssetInput.contractURL == url {
			invoke.authenticatedAssetInput.depositAnchor = nil
		}
	}
}

func takeDepositAnchor(url, outpoint string, l1 []*InvokeDataInBlock) *rgb11DepositHandoff {
	if len(l1) != 1 || l1[0] == nil {
		return nil
	}
	for _, invoke := range l1[0].InvokeTxVect {
		if invoke == nil {
			continue
		}
		input := invoke.authenticatedAssetInput
		if input != nil && input.contractURL == url && input.outpoint == outpoint {
			h := input.depositAnchor
			input.depositAnchor = nil
			return h
		}
	}
	return nil
}

func (p *Manager) consumeDepositAnchorFacts(ctx context.Context, h *rgb11DepositHandoff,
	contract ContractRuntime, recipient string, source *RGB11ChannelSource) *nativeproof.Result {
	if h == nil || h.anchorFacts == nil || ctx.Err() != nil || h.contractURL != contract.URL() || h.recipient != recipient {
		return nil
	}
	facts := h.anchorFacts
	h.anchorFacts = nil
	scope, err := p.stpRGB11Scope(contract.GetRuntimeBase().GetLocalWallet())
	if err != nil || h.matchesSource(scope, contract.Address(), source) != nil {
		return nil
	}
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	p.status.RLock()
	defer p.status.RUnlock()
	if !h.anchorFrontierMatches(p, p.status.L1PendingEffects) {
		return nil
	}
	return facts
}

// Caller holds the Core frontier and status read guards. The pending effect
// and proof digest are published atomically with the admitted RGB source.
func (h *rgb11DepositHandoff) anchorFrontierMatches(p *Manager, pending *l1ApplyObligation) bool {
	return pending != nil && pending.Block == h.obligation.Block && pending.ParentHash == h.obligation.ParentHash &&
		p.l1CarrierReorgEpoch.Load() == h.view.reorg && p.l1CarrierApplyGeneration == h.view.application &&
		p.l1CarrierRewinds == 0 && p.status.SyncHeightL1 == int(h.view.point.Height) &&
		p.status.BlockHashMapL1[p.status.SyncHeightL1] == h.view.point.Hash &&
		(p.status.L1BranchRecovery == nil || p.status.L1BranchRecovery.RolledBack) &&
		pending.Proofs[rgb11DepositHandoffIdentity(h.scope, h.contractURL, h.outpoint, h.receipt)] == sha256.Sum256(h.witness)
}

func (p *rgb11Manager) proveRGB11DepositHandoff(ctx context.Context, contract ContractRuntime,
	deposit *RGB11ContractDeposit, key, raw []byte, data *InvokeDataInBlock, invoke *InvokeTx) (*rgb11DepositHandoff, error) {
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	view, err := owner.l1PublicationViewLocked()
	owner.l1CarrierFrontierMu.Unlock()
	if err != nil {
		return nil, err
	}
	if int64(data.Height) <= view.point.Height {
		return nil, nil // acknowledged historical material uses the ordinary path
	}
	block := data.LiveL1Block
	point := l1CarrierPoint{Height: int64(data.Height), Hash: data.BlockHash}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !view.core || !view.point.valid() || !point.valid() || view.point.Height+1 != point.Height ||
		block == nil || block.BlockHash().String() != point.Hash || data.RequestedL1Hash != point.Hash ||
		block.Header.PrevBlock.String() != view.point.Hash || invoke == nil || invoke.Tx == nil ||
		invoke.TxIndex < 0 || invoke.TxIndex >= len(block.Transactions) || block.Transactions[invoke.TxIndex] == nil ||
		invoke.Address != contract.Address() || deposit.Source.ChannelID != contract.Address() ||
		len(deposit.Source.DescendTxIDs) != 0 || len(deposit.Source.PrivateWitness) != 0 {
		return nil, fmt.Errorf("%w: RGB11 deposit is not in the Core consumer's next block", ErrRGB11Inconsistent)
	}
	if err := VerifyL1BlockTransactions(btcutil.NewBlock(block)); err != nil {
		return nil, err
	}
	out, err := wire.NewOutPointFromString(deposit.Source.Output.OutPointStr)
	if err != nil || invoke.InvokeVout < 0 || int(out.Index) != invoke.InvokeVout ||
		out.Hash != invoke.Tx.TxHash() || invoke.InvokeVout >= len(invoke.Tx.TxOut) ||
		!bytes.Equal(key, rgb11DepositKey("receive", out.String())) {
		return nil, fmt.Errorf("%w: RGB11 deposit is not the acknowledged output", ErrRGB11Inconsistent)
	}
	actual := invoke.Tx.TxOut[invoke.InvokeVout]
	asset, err := owner.RGB11LocalAsset(contract.GetAssetName())
	if err != nil || len(deposit.Source.Output.Assets) != 1 || deposit.Source.Output.Assets[0].Name != *asset ||
		deposit.Source.Output.Assets[0].Amount.Value.String() != deposit.Intent.Amount ||
		actual.Value != deposit.Source.Output.Value() || !bytes.Equal(actual.PkScript, deposit.Source.Output.OutValue.PkScript) {
		return nil, fmt.Errorf("%w: RGB11 deposit source does not match its contract or output", ErrRGB11Inconsistent)
	}
	var fromBlock, fromInvoke bytes.Buffer
	if err := block.Transactions[invoke.TxIndex].Serialize(&fromBlock); err != nil {
		return nil, err
	}
	if err := invoke.Tx.Serialize(&fromInvoke); err != nil || !bytes.Equal(fromBlock.Bytes(), fromInvoke.Bytes()) {
		return nil, fmt.Errorf("%w: RGB11 deposit has a different block witness", ErrRGB11Inconsistent)
	}
	source, ok := rgb11wallet.ScopedBitcoinEvidence(p.evidence).(*indexerBitcoinEvidenceProvider)
	if !ok || source.client == nil {
		return nil, fmt.Errorf("%w: RGB11 deposit requires a fixed Bitcoin evidence source", ErrRGB11Inconsistent)
	}
	material, err := json.Marshal(deposit.Source)
	if err != nil {
		return nil, err
	}
	h := &rgb11DepositHandoff{obligation: l1ApplyObligation{Block: point, ParentHash: view.point.Hash},
		view: view, scope: p.rgb11ScopeKey(), channel: contract.Address(), contractURL: contract.URL(),
		receiptKey: bytes.Clone(key), receipt: bytes.Clone(raw),
		sourceMaterial: deposit.Source, sourceBytes: material, outpoint: out.String(), txid: out.Hash.String(),
		witness: fromBlock.Bytes(), source: source, evidence: newRGB11CandidateEvidence(source)}
	checked, err := h.readConfirmedStatus(h.evidence)
	if err != nil {
		return nil, err
	}
	fixed, err := decodeRGB11BroadcastTx(deposit.SignedTx)
	if err != nil {
		return nil, err
	}
	witness, err := validateRGB11DepositWitness(h.evidence, fixed, checked, true)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(witness, h.witness) {
		return nil, fmt.Errorf("%w: RGB11 deposit evidence differs from the block witness", ErrRGB11Inconsistent)
	}
	return h, nil
}

func (h *rgb11DepositHandoff) readConfirmedStatus(source rgb11wallet.BitcoinEvidenceProvider) (*rgb11wallet.BitcoinTxStatus, error) {
	status, err := source.GetTxStatus(h.txid)
	if err != nil {
		return nil, err
	}
	if status == nil || status.TxID != h.txid || !status.Confirmed || status.InMempool || status.Confirmations < 1 ||
		status.BlockHeight != h.obligation.Block.Height || status.BlockHash != h.obligation.Block.Hash {
		return nil, fmt.Errorf("%w: Bitcoin does not confirm the exact RGB11 deposit in this block", ErrRGB11Inconsistent)
	}
	return status, nil
}

func (h *rgb11DepositHandoff) matchesSource(p *rgb11Manager, channel string, source *RGB11ChannelSource) error {
	if source == nil || source.Output == nil || source.Output.OutPointStr != h.outpoint ||
		p.rgb11ScopeKey() != h.scope || channel != h.channel || source.ChannelID != h.channel {
		return ErrRGB11Inconsistent
	}
	raw, err := json.Marshal(source)
	if err != nil || !bytes.Equal(raw, h.sourceBytes) {
		return ErrRGB11Inconsistent
	}
	return nil
}

// Recheck only this real RGB deposit's dependencies, after the candidate
// batch is built and before any local commit gate is acquired.
func (h *rgb11DepositHandoff) checkEvidence(ctx context.Context) error {
	if err := h.evidence.verifyStable(ctx); err != nil {
		return err
	}
	raw, err := h.source.GetRawTx(h.txid)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, h.witness) {
		return fmt.Errorf("%w: RGB11 deposit witness changed before commit", errRGB11StaleLocal)
	}
	hash, err := h.source.blockHashAt(h.obligation.Block.Height)
	if err != nil {
		return err
	}
	if hash != h.obligation.Block.Hash {
		return fmt.Errorf("%w: the RGB11 deposit block is no longer canonical", errRGB11StaleLocal)
	}
	return nil
}

// The Locker mutex is held. The exact immutable receive bytes and the
// durable claim written with them must still protect this physical output.
func (h *rgb11DepositHandoff) checkProtectionLocked(locker *UtxoLocker) error {
	return h.checkReceiptClaimLocked(locker, true)
}

func (h *rgb11DepositHandoff) checkReceiptClaimLocked(locker *UtxoLocker, requireLive bool) error {
	points := locker.protectedSources[string(h.receiptKey)]
	if readErr := locker.loadErr; readErr != nil {
		return readErr
	}
	if _, ok := points[h.outpoint]; !ok || len(points) != 1 ||
		requireLive && (!locker.protectedInputActive(h.outpoint) || locker.confirmedL1InputSpent(h.outpoint)) {
		return fmt.Errorf("%w: RGB11 deposit lost its exact legacy receive protection", ErrRGB11Inconsistent)
	}
	receipt, err := locker.db.Read(h.receiptKey)
	if err != nil {
		return err
	}
	if !bytes.Equal(receipt, h.receipt) {
		return errRGB11StaleLocal
	}
	claim, err := locker.db.Read([]byte(locker.protectedInputPrefix() + string(h.receiptKey)))
	if err != nil {
		return err
	}
	var durable []string
	if DecodeFromBytes(claim, &durable) != nil || len(durable) != 1 || durable[0] != h.outpoint {
		return ErrRGB11Inconsistent
	}
	return nil
}

// The exact protected lock and reservation are already held through Flush.
// Neither RAM nor the acknowledged height changes when staging fails.
func (h *rgb11DepositHandoff) stageFrontier(p *rgb11Manager, batch indexer.WriteBatch, authorizeAnchor bool) (func(bool), error) {
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	now, err := owner.l1PublicationViewLocked()
	if err != nil || now != h.view || owner.l1CarrierRewinds != 0 || owner.l1CarrierApplyActive != 0 ||
		owner.l1CarrierHighestApplied > now.point.Height {
		owner.l1CarrierFrontierMu.Unlock()
		if err != nil {
			return nil, err
		}
		return nil, errRGB11StaleLocal
	}
	owner.status.Lock()
	release := func() {
		owner.status.Unlock()
		owner.l1CarrierFrontierMu.Unlock()
	}
	state := snapshotStatusLocked(owner.status)
	if fork := state.L1BranchRecovery; fork != nil && !fork.RolledBack {
		release()
		return nil, errL1BranchRecoveryInProgress
	}
	if pending := state.L1PendingEffects; pending != nil {
		if pending.Block != h.obligation.Block || pending.ParentHash != h.obligation.ParentHash {
			release()
			return nil, errL1BranchRecoveryInProgress
		}
	} else {
		state.L1PendingEffects = cloneL1ApplyObligation(&h.obligation)
	}
	id := rgb11DepositHandoffIdentity(h.scope, h.contractURL, h.outpoint, h.receipt)
	if authorizeAnchor {
		if state.L1PendingEffects.Proofs == nil {
			state.L1PendingEffects.Proofs = make(map[string][32]byte)
		}
		digest := sha256.Sum256(h.witness)
		if previous, exists := state.L1PendingEffects.Proofs[id]; exists && previous != digest {
			release()
			return nil, errL1BranchRecoveryInProgress
		}
		state.L1PendingEffects.Proofs[id] = digest
	} else {
		// Canonical historical mapping is observational, never a second
		// authorization to generate an anchor for this output.
		delete(state.L1PendingEffects.Proofs, id)
	}
	raw, err := EncodeToBytes(&state)
	if err == nil {
		err = batch.Put([]byte(DB_KEY_STATUS), raw)
	}
	if err != nil {
		release()
		return nil, err
	}
	return func(committed bool) {
		if committed {
			owner.status.L1PendingEffects = state.L1PendingEffects
			owner.l1CarrierPublicationGeneration.Add(1)
		}
		release()
	}, nil
}

// A previously mapped deposit may still advance a live contract's local H.
// Remember that effect too, without creating spendable inventory, and without
// reinstating a receipt claim that the block consumer has already retired.
func (h *rgb11DepositHandoff) stageMappedEffect(ctx context.Context, p *rgb11Manager) error {
	if err := h.checkEvidence(ctx); err != nil {
		return err
	}
	locker := p.Manager.utxoLockerL1
	if locker == nil {
		return ErrRGB11Inconsistent
	}
	batch, err := NewAtomicWriteBatch(p.Manager.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	owner := p.accountManagementOwner()
	owner.mutex.RLock()
	defer owner.mutex.RUnlock()
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	if err := h.checkReceiptClaimLocked(locker, false); err != nil {
		return err
	}
	finish, err := h.stageFrontier(p, batch, false)
	if err != nil {
		return err
	}
	err = batch.Flush()
	finish(err == nil)
	return err
}

func rgb11DepositHandoffIdentity(scope, contractURL, outpoint string, receipt []byte) string {
	prefix := []byte("rgb11-deposit\x00" + scope + "\x00" + contractURL + "\x00" + outpoint + "\x00")
	digest := sha256.Sum256(append(prefix, receipt...))
	return hex.EncodeToString(digest[:])
}

// Contract invocation already builds its exact deposit anchor before the
// consumer ACK. Preserve that one authorization, not general fresh RGB
// dispatch from a previous/replacement block. The signing callback repeats
// the local proof check after the existing anchor-policy lookup.
func (p *Manager) rgb11DepositAnchorSigner(ctx context.Context, contract ContractRuntime, outpoint string,
	sign func([]byte) ([]byte, error)) (func([]byte) ([]byte, error), error) {
	if !p.IsServerMode() {
		return sign, nil
	}
	if p.status == nil || p.utxoLockerL1 == nil {
		return nil, ErrRGB11Inconsistent
	}
	p.l1CarrierFrontierMu.Lock()
	epoch := p.l1CarrierReorgEpoch.Load()
	p.status.RLock()
	pending := cloneL1ApplyObligation(p.status.L1PendingEffects)
	fork := cloneL1BranchRecovery(p.status.L1BranchRecovery)
	p.status.RUnlock()
	p.l1CarrierFrontierMu.Unlock()
	if pending == nil {
		if rgb11DepositHandoffFrom(ctx) != nil || fork != nil {
			return nil, errL1BranchRecoveryInProgress
		}
		return func(invoice []byte) ([]byte, error) {
			p.l1CarrierFrontierMu.Lock()
			defer p.l1CarrierFrontierMu.Unlock()
			if p.l1CarrierReorgEpoch.Load() != epoch || p.l1CarrierRewinds != 0 {
				return nil, errL1BranchRecoveryInProgress
			}
			if err := p.requireCoreL1Branch(); err != nil {
				return nil, err
			}
			return sign(invoice)
		}, nil
	}
	scope, err := p.stpRGB11Scope(contract.GetRuntimeBase().GetLocalWallet())
	if err != nil {
		return nil, err
	}
	key := rgb11DepositKey("receive", outpoint)
	raw, err := p.GetDB().Read(key)
	deposit, err := decodeRGB11ContractDepositRecord(contract.URL(), outpoint, raw, err)
	if err != nil {
		return nil, err
	}
	id := rgb11DepositHandoffIdentity(scope.rgb11ScopeKey(), contract.URL(), outpoint, raw)
	digest, ok := pending.Proofs[id]
	if !ok {
		return nil, errL1BranchRecoveryInProgress
	}
	point, err := wire.NewOutPointFromString(outpoint)
	if err != nil {
		return nil, err
	}
	source, ok := rgb11wallet.ScopedBitcoinEvidence(scope.evidence).(*indexerBitcoinEvidenceProvider)
	if !ok || source.client == nil || p.l2IndexerClient == nil {
		return nil, ErrRGB11Inconsistent
	}
	if _, err := p.l2IndexerClient.GetAscendData(outpoint); err == nil {
		return nil, fmt.Errorf("%w: the RGB11 deposit already has an anchor", ErrRGB11ContractRetry)
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	check := rgb11DepositHandoff{obligation: *pending, receiptKey: key, receipt: raw, outpoint: outpoint, txid: point.Hash.String()}
	if _, err := check.readConfirmedStatus(source); err != nil {
		return nil, err
	}
	observed, err := source.GetRawTx(check.txid)
	if err != nil {
		return nil, err
	}
	if sha256.Sum256(observed) != digest || deposit.Source.Output.OutPointStr != outpoint {
		return nil, errL1BranchRecoveryInProgress
	}
	hash, err := source.blockHashAt(pending.Block.Height)
	if err != nil || hash != pending.Block.Hash {
		return nil, errL1BranchRecoveryInProgress
	}
	return func(invoice []byte) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		locker := p.utxoLockerL1
		locker.mutex.RLock()
		defer locker.mutex.RUnlock()
		if err := check.checkProtectionLocked(locker); err != nil {
			return nil, err
		}
		p.l1CarrierFrontierMu.Lock()
		defer p.l1CarrierFrontierMu.Unlock()
		p.status.RLock()
		defer p.status.RUnlock()
		current := p.status.L1PendingEffects
		if h := rgb11DepositHandoffFrom(ctx); h != nil && !h.anchorFrontierMatches(p, current) {
			return nil, errL1BranchRecoveryInProgress
		}
		if p.l1CarrierReorgEpoch.Load() != epoch || p.l1CarrierRewinds != 0 ||
			current == nil || current.Block != pending.Block || current.ParentHash != pending.ParentHash ||
			current.Proofs[id] != digest || p.status.L1BranchRecovery != nil && !p.status.L1BranchRecovery.RolledBack {
			return nil, errL1BranchRecoveryInProgress
		}
		return sign(invoice)
	}, nil
}
