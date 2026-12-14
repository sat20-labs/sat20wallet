package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// coreRGB11RecoveryIdentityAndBatchE2E adds focused CoreNode cold-recovery
// coverage for zero-balance contract intent, contract-derived asset identity,
// a real multi-output batch, and same-root self-send. The aggregate runner owns
// invoking this helper; this file does not define another E2E entry point.
func coreRGB11RecoveryIdentityAndBatchE2E(t *testing.T, cfg coreE2EConfig,
	chain *coreE2EChain, sender, receiver *Manager,
	senderMaterial, receiverMaterial *coreRecoveryMaterial) {
	t.Helper()
	t.Run("R03_zero_balance_contract_alias_cold_restore_receive_and_spend", func(t *testing.T) {
		coreRGB11ZeroBalanceAliasColdRestoreE2E(t, cfg, chain,
			sender, receiver, senderMaterial)
	})
	t.Run("R17_same_ticker_distinct_contracts_and_forged_cache", func(t *testing.T) {
		coreRGB11ContractIdentityAndCacheE2E(t, cfg, chain, sender, senderMaterial)
	})
	t.Run("R19_multi_output_batch_ack_cold_restore_and_respend", func(t *testing.T) {
		coreRGB11BatchColdRestoreE2E(t, cfg, chain, sender, receiver, senderMaterial, receiverMaterial)
	})
	t.Run("R19_self_send_ack_cold_restore_and_respend", func(t *testing.T) {
		coreRGB11SelfSendColdRestoreE2E(t, cfg, chain, sender, receiver, senderMaterial, receiverMaterial)
	})
}

// Join automatic receive work before confirming the final source closure.
// Replay its frozen outbox without consuming RGB mail or restarting the worker.
func coreSuspendRGBDevice(t *testing.T, manager *Manager) {
	t.Helper()
	manager.StopDKVSSync()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	coordinator := manager.ensureDKVSManager()
	// The stopped coordinator has no worker request context. Bound this final
	// handoff's transport calls to the same deadline as its account sync.
	coordinator.mu.Lock()
	previous := coordinator.requestCtx
	coordinator.requestCtx = ctx
	coordinator.mu.Unlock()
	defer func() {
		coordinator.mu.Lock()
		coordinator.requestCtx = previous
		coordinator.mu.Unlock()
	}()
	// Joining a canceled receive may revoke the online write session. This
	// device handoff explicitly verifies all subscriptions without restarting
	// the mailbox worker; a targeted account refresh cannot grant that session.
	client, err := coordinator.primaryClient()
	coreRequire(t, "open stopped source subscription client", err)
	coreRequire(t, "verify stopped source subscriptions before final backup", coordinator.ensureCurrentSubscription(client))
	coreRequire(t, "finish frozen outbox after automatic worker joined", coordinator.runTransport(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		client, err := coordinator.primaryClient()
		if err != nil {
			return err
		}
		store := newDKVSReplicaStore(manager.db)
		entries, err := store.LoadOutbox(client.replicaNamespace)
		if err != nil {
			return err
		}
		// This handoff only finishes captured requests; a refusal must fail here,
		// rather than letting the normal sender discard it for a fresh rebase.
		for _, entry := range entries {
			if entry.State == DKVSOutboxConflict || entry.State == DKVSOutboxTerminal {
				return dkvsOutboxEntryError(entry)
			}
		}
		_, err = manager.flushDKVSBatchOutbox(client, store)
		return err
	}))
	coreRequire(t, "confirm source account after automatic worker joined", manager.SyncAccountManagementState(ctx))
	coreRequire(t, "confirm source backup before device handoff", manager.WaitAccountManagedDataReady(ctx))
}

func coreRGB11ZeroBalanceAliasColdRestoreE2E(t *testing.T, cfg coreE2EConfig,
	chain *coreE2EChain, sender, receiver *Manager,
	senderMaterial *coreRecoveryMaterial) {
	t.Helper()
	coreTransferDeviceCleanup(t, sender, receiver)
	issued, err := sender.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "E2EZ", Name: "E2E zero-balance recovery asset", Amounts: []uint64{333},
	})
	coreRequire(t, "issue zero-balance recovery NIA", err)
	const alias = "e2e-zero-balance-alias"
	coreRequire(t, "set local alias before full transfer",
		sender.SetRGB11LocalAssetName(issued.ContractID, alias))
	_, err = sender.EnableConfiguredRGB11AddressReceive(RGB11ReceiveCapabilityOptions{})
	coreRequire(t, "publish issuer receive capability", err)
	_, err = receiver.EnableConfiguredRGB11AddressReceive(RGB11ReceiveCapabilityOptions{})
	coreRequire(t, "publish counterparty receive capability", err)

	beforeFullSend := chain.broadcastCount()
	coreSendRGB11AddressAmountAndSettle(t, chain, sender, receiver,
		issued.AssetName, "333", beforeFullSend)
	coreAssert(t, chain.broadcastCount() == beforeFullSend+1,
		"zero-balance setup did not broadcast its full transfer exactly once")

	// This manager has a new database and imports only the account's confirmed
	// recovery package. The contract and alias are still user intent even though
	// the issuer no longer owns an allocation.
	coreSuspendRGBDevice(t, sender)
	coldIssuer := coreRestoreE2E(t, cfg, chain, senderMaterial)
	coreSynchronizeRestoredAccount(t, coldIssuer)
	_, err = coldIssuer.RefreshRGB11State(context.Background())
	coreRequire(t, "refresh zero-balance cold issuer", err)
	zeroBalance, err := coldIssuer.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read zero-balance cold contract", err)
	coreAssert(t, coreRGB11BalanceIsZero(zeroBalance),
		"cold restore resurrected the issuer's consumed allocation")
	info := coreFindRGB11ContractInfo(t, coldIssuer, issued.ContractID)
	coreAssert(t, info.AssetKey == issued.AssetName.String() && info.Ticker == issued.AssetName.Ticker,
		"cold restore omitted the zero-balance contract identity")
	coreAssert(t, info.DisplayTicker == alias, "cold restore omitted the local alias")
	_, err = coldIssuer.EnableConfiguredRGB11AddressReceive(RGB11ReceiveCapabilityOptions{})
	coreRequire(t, "publish cold issuer receive capability", err)

	beforeReturn := chain.broadcastCount()
	coreSendRGB11AddressAmountAndSettle(t, chain, receiver, coldIssuer,
		issued.AssetName, "200", beforeReturn)
	coldBalance, err := coldIssuer.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read allocation received by cold issuer", err)
	receiverBalance, err := receiver.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read counterparty after zero-balance return", err)
	coreAssert(t, coldBalance != nil && coldBalance.Value.Uint64() == 200 &&
		receiverBalance != nil && receiverBalance.Value.Uint64() == 133,
		"zero-balance cold issuer did not receive the real allocation")

	beforeRespend := chain.broadcastCount()
	coreSendRGB11AddressAmountAndSettle(t, chain, coldIssuer, receiver,
		issued.AssetName, "100", beforeRespend)
	coldBalance, err = coldIssuer.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read cold issuer after recovered spend", err)
	receiverBalance, err = receiver.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read receiver after recovered spend", err)
	coreAssert(t, coldBalance != nil && coldBalance.Value.Uint64() == 100 &&
		receiverBalance != nil && receiverBalance.Value.Uint64() == 233,
		"cold-restored contract could not spend a newly received allocation")
	coreSuspendRGBDevice(t, coldIssuer)
	coreSuspendRGBDevice(t, receiver)
}

func coreRGB11ContractIdentityAndCacheE2E(t *testing.T, cfg coreE2EConfig,
	chain *coreE2EChain, sender *Manager, senderMaterial *coreRecoveryMaterial) {
	t.Helper()
	// Cold devices close before the original device returns to this account.
	t.Cleanup(func() {
		coreRequire(t, "resume duplicate-ticker source after cold devices close", sender.StartDKVSSync())
		coreSynchronizeRestoredAccount(t, sender)
		coreWaitPrivateBackup(t, sender)
	})
	first, err := sender.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "E2EDUP", Name: "E2E duplicate ticker first contract", Amounts: []uint64{111},
	})
	coreRequire(t, "issue first duplicate-ticker contract", err)
	_, err = sender.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "e2edup", Name: "E2E duplicate ticker second contract", Amounts: []uint64{222},
	})
	coreAssert(t, errors.Is(err, ErrRGB11TickerAlreadyExists), "same wallet issued the same base ticker twice")
	second, err := sender.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "E2EALT", Name: "E2E alternate ticker contract", Amounts: []uint64{222},
	})
	coreRequire(t, "issue second distinct contract", err)

	coreSuspendRGBDevice(t, sender)
	cold := coreRestoreE2E(t, cfg, chain, senderMaterial)
	coreSynchronizeRestoredAccount(t, cold)
	_, err = cold.RefreshRGB11State(context.Background())
	coreRequire(t, "refresh duplicate-ticker cold restore", err)
	coreAssertRGB11IdentityBalance(t, cold, first.ContractID, first.AssetName, 111)
	coreAssertRGB11IdentityBalance(t, cold, second.ContractID, second.AssetName, 222)
	coreSuspendRGBDevice(t, cold)

	// Export a structurally valid but false amount cache from an isolated copy,
	// then ask another cold database to import it against the real Core evidence.
	// The selected import must revalidate the original RGB consignment with the
	// local chain-evidence provider, fail closed on the forged cache, and retain
	// the prior real balances. CoreNode stores the account payload; it does not
	// attest to allocation contents.
	forger := coreRestoreE2E(t, cfg, chain, senderMaterial)
	coreSynchronizeRestoredAccount(t, forger)
	_, err = forger.RefreshRGB11State(context.Background())
	coreRequire(t, "refresh forged-cache fixture", err)
	coreSuspendRGBDevice(t, forger)
	// Only its healthy closure may reach the server. Keep this deliberately
	// corrupted device offline while the normal cold device validates the input.
	coreRequire(t, "resume healthy cold target before forged import", cold.StartDKVSSync())
	coreSynchronizeRestoredAccount(t, cold)
	coreRequire(t, "seed self-consistent forged allocation cache",
		coreForgeRGB11LocalAmountCache(t, forger, first.AssetName))
	forgerCatalog, err := forger.accountManagedDataCatalog()
	coreRequire(t, "read forged-cache account catalog", err)
	forgerProvider := &rgb11AccountManagedDataProvider{owner: forger}
	forgedPayloads, err := forgerProvider.Export(forgerCatalog)
	coreRequire(t, "export forged-cache recovery closure", err)
	coldCatalog, err := cold.accountManagedDataCatalog()
	coreRequire(t, "read cold target catalog for forged-cache import", err)
	coldProvider := &rgb11AccountManagedDataProvider{owner: cold}
	importErr := coldProvider.Import(coldCatalog, forgedPayloads)
	coreAssert(t, importErr != nil,
		"cold import accepted a cached amount that disagrees with the original consignment and local validation")
	coreAssertRGB11IdentityBalance(t, cold, first.ContractID, first.AssetName, 111)
	coreAssertRGB11IdentityBalance(t, cold, second.ContractID, second.AssetName, 222)
	coreSuspendRGBDevice(t, cold)
}

func coreForgeRGB11LocalAmountCache(t *testing.T, manager *Manager,
	assetName indexer.AssetName) error {
	t.Helper()
	proofs, err := manager.rgbManager.projectionStore.ListProofs()
	if err != nil {
		return err
	}
	var proof *rgb11wallet.AllocationProof
	for _, candidate := range proofs {
		if candidate != nil && candidate.AssetName == assetName && rgb11wallet.ProofCurrent(candidate) {
			proof = candidate
			break
		}
	}
	if proof == nil {
		return rgb11wallet.ErrInvalidProof
	}
	output, err := manager.rgbManager.projectionStore.LoadOutput(proof.OutPoint)
	if err != nil {
		return err
	}
	asset := output.GetAsset(&assetName)
	if asset == nil || asset.Value == nil || !asset.Value.IsUint64() || asset.Value.Uint64() == ^uint64(0) {
		return rgb11wallet.ErrProjectionMismatch
	}
	assetInfo, err := output.Assets.Find(&assetName)
	if err != nil {
		return err
	}
	receipt, err := manager.rgbManager.projectionStore.LoadValidationReceipt(proof.ConsignmentHash)
	if err != nil {
		return err
	}
	receipt.Allocations = append([]rgb11wallet.ValidatedAllocation(nil), receipt.Allocations...)
	allocationIndex := -1
	for i := range receipt.Allocations {
		if receipt.Allocations[i].OutPoint == proof.OutPoint && receipt.Allocations[i].AssetName == assetName {
			allocationIndex = i
			break
		}
	}
	if allocationIndex < 0 {
		return rgb11wallet.ErrValidationReceipt
	}
	forgedAmount := indexer.NewDecimalWithScale(int64(asset.Value.Uint64()+1), asset.Precision)
	receipt.Allocations[allocationIndex].Amount = *forgedAmount.Clone()
	raw, err := manager.rgbManager.projectionStore.LoadObject(proof.ConsignmentHash)
	if err != nil {
		return err
	}
	if err := manager.rgbManager.projectionStore.DiscardValidatedObject(proof.ConsignmentHash); err != nil {
		return err
	}
	storedReceipt, err := manager.rgbManager.projectionStore.ValidateAndStoreConsignment(
		context.Background(), rgb11ProjectionReceiptValidator{receipt: receipt},
		manager.rgbManager.evidence, raw)
	if err != nil {
		return err
	}
	receiptHash, err := storedReceipt.Hash()
	if err != nil {
		return err
	}
	forgedOutput := output.Clone()
	forgedProof := *proof
	forgedProof.ValidationHash = receiptHash
	return manager.rgbManager.projectionStore.CommitProjection(forgedOutput, &indexer.AssetInfo{
		Name: assetName, Amount: *forgedAmount.Clone(), BindingSat: assetInfo.BindingSat,
	}, &forgedProof)
}

func coreRGB11BatchColdRestoreE2E(t *testing.T, cfg coreE2EConfig,
	chain *coreE2EChain, originalSender, originalReceiver *Manager,
	senderMaterial, receiverMaterial *coreRecoveryMaterial) {
	t.Helper()
	coreTransferDeviceCleanup(t, originalSender, originalReceiver)
	coreSuspendRGBDevice(t, originalSender)
	coreSuspendRGBDevice(t, originalReceiver)
	// Give the public batch API its own cold devices and retain the real
	// Core endpoint when the recipient wallet is offline.
	sender := coreRestoreE2E(t, cfg, chain, senderMaterial)
	coreSynchronizeRestoredAccount(t, sender)
	receiver := coreRestoreE2E(t, cfg, chain, receiverMaterial)
	coreSynchronizeRestoredAccount(t, receiver)
	issued, err := sender.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "E2EB", Name: "E2E multi-output batch asset", Amounts: []uint64{600},
	})
	coreRequire(t, "issue multi-output batch asset", err)
	_, err = sender.EnableConfiguredRGB11AddressReceive(RGB11ReceiveCapabilityOptions{})
	coreRequire(t, "publish batch sender receive capability", err)
	from, err := sender.RootAccountID()
	coreRequire(t, "read batch sender root", err)
	to, err := receiver.RootAccountID()
	coreRequire(t, "read batch receiver root", err)
	coreID, err := accountServiceCoreNodeID(receiver.rootMessageNode(receiver.GetWallet()))
	coreRequire(t, "read the batch receiver's current Core", err)
	verify := dkvsindexer.RecordVerificationOptions{}
	address := receiver.GetWallet().GetAddress()
	endpoint, binding, err := sender.resolveRGBGroupBinding(address, verify)
	coreRequire(t, "verify batch receiver binding from the sender", err)
	coreAssert(t, from != to && binding.AccountID == to && binding.CoreNodeID == coreID,
		"batch receiver is not an independent root at the fixture Core")
	if binding.Capabilities&rgbGroupService == 0 {
		// Restored roots can retain the previous signed descriptor.
		coreRequire(t, "publish batch capability with the existing Core binding", receiver.BindAccountToCurrentCoreNode())
		endpoint, binding, err = sender.resolveRGBGroupBinding(address, verify)
		coreRequire(t, "read back the updated receiver binding from the sender", err)
	}
	coreAssert(t, endpoint.MailboxID == to && binding.CoreNodeID == coreID &&
		binding.Capabilities&rgbGroupService != 0,
		"batch receiver has no verified group binding at its Core")
	tickerInfo := coreFindRGB11ContractInfo(t, sender, issued.ContractID)
	assetName := issued.AssetName
	destinations := []*SendAssetInfo{
		{Address: receiver.GetWallet().GetAddress(), AssetName: &assetName,
			AssetAmt: indexer.NewDecimalWithScale(100, int(tickerInfo.Divisibility))},
		{Address: receiver.GetWallet().GetAddress(), AssetName: &assetName,
			AssetAmt: indexer.NewDecimalWithScale(200, int(tickerInfo.Divisibility))},
	}
	beforeBroadcast := chain.broadcastCount()
	coreSuspendRGBDevice(t, receiver)
	txid, fee, err := sender.BatchSendAssetsV3(destinations, issued.AssetName.String(), 2, nil, "", false)
	coreRequire(t, "complete public batch with the receiver wallet offline", err)
	coreAssert(t, txid != "" && fee > 0 && chain.broadcastCount() == beforeBroadcast+1,
		"two committed Core mailbox outputs did not produce one signed transaction")
	raw, err := chain.GetRawTx(txid)
	coreRequire(t, "read the one original batch transaction", err)
	tx, err := decodeRGB11BroadcastTx(raw)
	coreRequire(t, "decode the one original signed batch transaction", err)
	status, err := chain.GetTxStatus(txid)
	coreRequire(t, "verify original batch in the Bitcoin mempool before receiver resumes", err)
	coreAssert(t, tx.TxID() == txid && tx.HasWitness() && status != nil && status.InMempool && !status.Confirmed,
		"offline recipient did not leave a complete signed batch in the mempool")

	senderState, err := sender.GetRGB11State()
	coreRequire(t, "read current batch output identities", err)
	current := make(map[string]*rgb11wallet.TransferState)
	currentIDs := make(map[string]bool)
	private := make(map[string]*rgb11wallet.PendingTransfer)
	ids := make([]string, len(destinations))
	vouts := make([]uint32, len(destinations))
	var groupID, proofHash, receiptKey, receiptHash string
	for _, transfer := range senderState.Transfers {
		if transfer == nil || transfer.Direction != "send" || transfer.Asset.Name != issued.AssetName {
			continue
		}
		coreAssert(t, transfer.TransferID != "" && !currentIDs[transfer.TransferID],
			"batch output omitted or duplicated its transfer identity")
		committed, loadErr := sender.rgbManager.projectionStore.LoadPendingTransfer(transfer.TransferID)
		coreRequire(t, "read Core receipt for sender batch output", loadErr)
		coreAssert(t, committed != nil && rgbDeliveryReady(committed) && rgb11PendingHasWitness(committed) &&
			bytes.Equal(committed.SignedTx, raw),
			"batch output lost its committed mailbox receipt or the exact signed witness")
		state := &committed.State
		coreAssert(t, state.TransportMode == rgbGroupTransport && state.SenderAccountID == from &&
			state.ReceiverAccountID == to && state.AddressMessageID != "" && state.ConsignmentHash != "" &&
			state.DeliveryRecordKey != "" && state.DeliveryRecordHash != "" && state.WitnessTxID == txid &&
			state.AckStatus == "mailbox-committed" && !state.DeliveryAcknowledged && state.AckRecordKey == "",
			"batch child is missing its Core-only delivery identity")
		vout := state.RecipientVout
		coreAssert(t, vout > 0 && uint64(vout) <= uint64(len(ids)) && uint64(vout) < uint64(len(tx.TxOut)),
			"batch child has an unexpected signed output index")
		point := fmt.Sprintf("%s:%d", txid, vout)
		coreAssert(t, ids[vout-1] == "" && len(state.OutputOutPoints) > 0 && state.OutputOutPoints[0] == point &&
			tx.TxOut[vout].Value == rgb11CarrierValue && bytes.Equal(tx.TxOut[vout].PkScript, endpoint.PkScript) &&
			state.Asset.Amount.Cmp(destinations[vout-1].AssetAmt) == 0,
			"batch child does not bind its distinct signed recipient output and amount")
		if groupID == "" {
			groupID, proofHash, receiptKey, receiptHash = state.AddressMessageID, state.ConsignmentHash,
				state.DeliveryRecordKey, state.DeliveryRecordHash
		}
		coreAssert(t, groupID == state.AddressMessageID && proofHash == state.ConsignmentHash &&
			receiptKey == state.DeliveryRecordKey && receiptHash == state.DeliveryRecordHash,
			"one group must share the same committed Core message key and hash across both children")
		ids[vout-1], vouts[vout-1] = transfer.TransferID, vout
		current[transfer.TransferID], currentIDs[transfer.TransferID] = state, true
		private[transfer.TransferID] = committed
	}
	coreAssert(t, len(current) == len(destinations), "batch omitted a durable sender output")
	coreAssertRGBBatchSenderBackup(t, sender, ids, private)

	messageIDs := map[string]bool{groupID: true}
	for _, child := range ids {
		id, err := rgb11AddressMessageID(child)
		coreRequire(t, "derive the original child message identity", err)
		messageIDs[id] = true
	}
	envelope := coreReadRGBBatchGroup(t, receiver, from, to, groupID, txid, ids, vouts, messageIDs)
	coreAssert(t, envelope.Record.Key == receiptKey, "Core stored the group under a different receipt key")
	hash := sha256.Sum256(envelope.Record.Value)
	coreAssert(t, hex.EncodeToString(hash[:]) == receiptHash, "Core stored different signed envelope bytes")
	localReceipt := accountMessageView(envelope)
	coreAssert(t, localReceipt != nil, "cannot bind local receive rows to the verified Core record")

	coreRequire(t, "bring batch receiver online after broadcast", receiver.StartDKVSSync())
	coreSynchronizeRestoredAccount(t, receiver)

	// Each child must be verified before confirmation. The group generates
	// one Core receipt and the receiver persists both children without an ACK.
	var staged []*rgb11wallet.TransferState
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		result, syncErr := receiver.SyncConfiguredRGB11AddressMailbox(context.Background(),
			dkvsindexer.RecordVerificationOptions{})
		coreRequire(t, "verify and persist the CoreNode batch group", syncErr)
		coreAssertRGB11MailboxErrors(t, receiver, currentIDs, result)
		state, err := receiver.GetRGB11State()
		coreRequire(t, "read exact receiver batch states", err)
		staged = nil
		seen := make(map[string]bool)
		for _, transfer := range state.Transfers {
			if transfer == nil || transfer.Direction != "receive" {
				continue
			}
			expected := current[transfer.TransferID]
			if expected == nil {
				continue
			}
			coreAssert(t, !seen[transfer.TransferID], "batch output has duplicate receive lifecycles")
			seen[transfer.TransferID] = true
			coreAssert(t, transfer.Asset.Name == issued.AssetName && transfer.WitnessTxID == expected.WitnessTxID &&
				transfer.ConsignmentHash == proofHash && transfer.Asset.Amount.Cmp(&expected.Asset.Amount) == 0 &&
				transfer.RecipientVout == expected.RecipientVout && transfer.TransportMode == rgbGroupTransport &&
				transfer.AddressMessageID == groupID && transfer.BatchID == groupID &&
				transfer.BatchSize == len(ids) && slices.Equal(transfer.BatchTransferIDs, ids) &&
				transfer.SenderAccountID == from && transfer.ReceiverAccountID == to &&
				transfer.DeliveryRecordKey == receiptKey && transfer.DeliveryRecordHash == localReceipt.Receipt.Hash &&
				!transfer.DeliveryAcknowledged && transfer.AckRecordKey == "" &&
				len(transfer.OutputOutPoints) == 1 && transfer.OutputOutPoints[0] == expected.OutputOutPoints[0],
				"receiver batch state is not bound to its exact group and sender output")
			if transfer.Status == "pending" && transfer.AckStatus == "persisted" {
				staged = append(staged, transfer)
			}
		}
		coreAssert(t, len(staged) <= len(destinations), "batch produced extra receive output lifecycles")
		if len(staged) == len(destinations) {
			break
		}
		coreAssert(t, chain.broadcastCount() == beforeBroadcast+1,
			"receiving the batch repeated its original broadcast")
		time.Sleep(100 * time.Millisecond)
	}
	coreAssert(t, len(staged) == len(destinations),
		"receiver did not verify and persist both unconfirmed outputs before the bounded wait")
	for _, transfer := range staged {
		coreAssertRGB11DirectMempoolRecovery(t, receiver, &RGB11PreparedTransfer{State: transfer, TxID: txid})
	}
	for _, reply := range coreReadBatchMailbox(t, sender, to, from) {
		coreAssert(t, reply.Payload.Kind != AccountMessageKindRGB11ACK || !messageIDs[reply.Payload.ApplicationID],
			"the recipient sent a wallet ACK for the group or a group child")
	}
	coreAssert(t, chain.broadcastCount() == beforeBroadcast+1,
		"receiving or backing up the batch repeated its original broadcast")
	chain.confirm(txid)
	_, err = sender.RefreshRGB11State(context.Background())
	coreRequire(t, "settle public RGB11 batch sender", err)
	_, err = receiver.RefreshRGB11State(context.Background())
	coreRequire(t, "settle public RGB11 batch receiver", err)
	senderBalance, err := sender.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read sender after multi-output batch", err)
	receiverBalance, err := receiver.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read receiver after multi-output batch", err)
	coreAssert(t, senderBalance != nil && senderBalance.Value.Uint64() == 300 &&
		receiverBalance != nil && receiverBalance.Value.Uint64() == 300,
		"confirmed batch did not conserve both recipient allocations and sender change")

	coreSuspendRGBDevice(t, receiver)
	coldReceiver := coreRestoreE2E(t, cfg, chain, receiverMaterial)
	coreSynchronizeRestoredAccount(t, coldReceiver)
	_, err = coldReceiver.RefreshRGB11State(context.Background())
	coreRequire(t, "refresh batch receiver after cold restore", err)
	recoveredBalance, err := coldReceiver.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read cold-restored batch allocation", err)
	coreAssert(t, recoveredBalance != nil && recoveredBalance.Value.Uint64() == 300,
		"cold restore lost or duplicated the two verified batch outputs")

	beforeRespend := chain.broadcastCount()
	coreSendRGB11AddressAmountAndSettle(t, chain, coldReceiver, sender,
		issued.AssetName, "50", beforeRespend)
	recoveredBalance, err = coldReceiver.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read cold batch receiver after respend", err)
	senderBalance, err = sender.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read sender after cold batch respend", err)
	coreAssert(t, recoveredBalance != nil && recoveredBalance.Value.Uint64() == 250 &&
		senderBalance != nil && senderBalance.Value.Uint64() == 350,
		"cold-restored batch allocations could not be spent through the real send path")
	coreSuspendRGBDevice(t, coldReceiver)
	coreSuspendRGBDevice(t, sender)
}

func coreAssertRGBBatchSenderBackup(t *testing.T, sender *Manager, ids []string,
	private map[string]*rgb11wallet.PendingTransfer) {
	t.Helper()
	catalog, err := sender.accountManagedDataCatalog()
	coreRequire(t, "read sender catalog for the batch recovery package", err)
	scope := coreSelectedRGBScope(sender)
	selected, err := accountScopeCatalog(catalog, scope)
	coreRequire(t, "select sender batch recovery scope", err)
	provider := &rgb11AccountManagedDataProvider{owner: sender}
	payloads, err := provider.Export(selected)
	coreRequire(t, "export sender batch recovery package", err)
	coreAssert(t, len(payloads) == 1 && payloads[0].Scope == scope, "export omitted the sender batch scope")
	payload := payloads[0].Payload
	defer zeroBytes(payload)
	pack, err := rgb11wallet.DecodeRecoveryPackage(payload)
	coreRequire(t, "decode sender batch recovery package", err)
	snapshot, err := pack.WalletSnapshot()
	coreRequire(t, "restore the complete sender batch snapshot", err)
	pendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(snapshot.ProjectionRecords)
	coreRequire(t, "read the restored sender batch journals", err)
	byID := make(map[string]*rgb11wallet.PendingTransfer, len(pendings))
	for _, pending := range pendings {
		byID[pending.State.TransferID] = pending
	}
	first := private[ids[0]]
	coreAssert(t, first != nil && len(first.SignedTx) > 0 && len(first.SignedPSBT) > 0,
		"batch sender has no original witness and PSBT")
	body := coreRecoveryPackageRaw(t, payload)
	defer zeroBytes(body)
	coreAssert(t, bytes.Count(body, first.SignedPSBT) == 1, "batch PSBT was not stored once in the recovery package")
	for _, id := range ids {
		original, restored := private[id], byID[id]
		coreAssert(t, original != nil && restored != nil && bytes.Equal(original.SignedTx, first.SignedTx) &&
			bytes.Equal(original.SignedPSBT, first.SignedPSBT), "batch journals did not share the original signing material")
		coreAssert(t, restored.State.TransferID == original.State.TransferID && restored.State.RecipientVout == original.State.RecipientVout &&
			bytes.Equal(restored.SignedTx, original.SignedTx) && bytes.Equal(restored.SignedPSBT, original.SignedPSBT),
			"sender recovery changed a batch child's identity or exact signing material")
		coreAssert(t, restored.RecipientObjectHash == original.RecipientObjectHash && restored.LocalObjectHash == original.LocalObjectHash &&
			restored.SamePreservedChanges(original) && len(original.RecipientConsignment) > 0 && len(original.LocalConsignment) > 0 &&
			bytes.Equal(rgb11SnapshotObject(snapshot.ProjectionRecords, restored.RecipientObjectHash), original.RecipientConsignment) &&
			bytes.Equal(rgb11SnapshotObject(snapshot.ProjectionRecords, restored.LocalObjectHash), original.LocalConsignment),
			"sender recovery changed the recipient or local consignment object")
		for _, change := range original.PreservedChanges {
			coreAssert(t, len(change.Consignment) > 0 && bytes.Equal(rgb11SnapshotObject(snapshot.ProjectionRecords, change.ObjectHash), change.Consignment),
				"sender recovery changed a preserved change consignment object")
		}
	}
}

func coreReadRGBBatchGroup(t *testing.T, receiver *Manager, from, to, groupID, txid string,
	ids []string, vouts []uint32, messageIDs map[string]bool) *AccountDirectMessage {
	t.Helper()
	var group *AccountDirectMessage
	for _, message := range coreReadBatchMailbox(t, receiver, from, to) {
		item := accountMessageView(message)
		coreAssert(t, item != nil, "authenticated batch mailbox record could not be decoded")
		switch item.Kind {
		case rgbGroupKind:
			body, err := decodeRGBGroupEnvelope(item)
			coreRequire(t, "verify authenticated Core group envelope", err)
			if body.tx.TxID() != txid {
				continue
			}
			coreAssert(t, group == nil && item.ID == groupID && slices.Equal(body.vouts, vouts),
				"expected exactly one Core group envelope with the signed batch outputs")
			for i, vout := range body.vouts {
				coreAssert(t, ids[i] == rgb11BatchRecipientID(body.nativeID, vout-1),
					"group envelope does not contain the original child transfer identity")
			}
			group = message
		case AccountMessageKindRGB11Consignment:
			coreAssert(t, !messageIDs[item.ID], "Core stored a separate legacy envelope for a group child")
		}
	}
	coreAssert(t, group != nil, "verified Core mailbox is missing the batch group")
	return group
}

// Read the current Core directory without advancing either wallet's worker.
func coreReadBatchMailbox(t *testing.T, manager *Manager, from, to string) []*AccountDirectMessage {
	t.Helper()
	root, err := manager.accountManagementRootWallet()
	coreRequire(t, "read batch mailbox root", err)
	client, err := manager.ensureDKVSManager().primaryClient()
	coreRequire(t, "read batch mailbox Core client", err)
	prefix, err := mailboxPrefix(to, "msg")
	coreRequire(t, "derive the exact Core mailbox scope", err)
	ctx, cancel := context.WithTimeout(t.Context(), dkvsUnmanagedReadTimeout)
	defer cancel()
	records, err := client.readCurrentDirectory(ctx, prefix)
	coreRequire(t, "read current signed batch mailbox records from Core", err)
	var messages []*AccountDirectMessage
	for _, record := range records {
		if !strings.HasPrefix(record.Key, prefix+"/"+from+"/") {
			continue
		}
		message, err := decodeWalletDirectRecord(root, record)
		coreRequire(t, "authenticate the batch mailbox message", err)
		messages = append(messages, message)
	}
	return messages
}

func coreRGB11SelfSendColdRestoreE2E(t *testing.T, cfg coreE2EConfig,
	chain *coreE2EChain, sender, receiver *Manager,
	senderMaterial, receiverMaterial *coreRecoveryMaterial) {
	t.Helper()
	// The old devices go offline before cold devices take over their roots.
	// StopDKVSSync joins the worker, including automatic mailbox receive jobs.
	coreWaitPrivateBackup(t, sender)
	coreWaitPrivateBackup(t, receiver)
	sender.StopDKVSSync()
	receiver.StopDKVSSync()
	// Register before creating cold devices: their Close cleanups run first.
	// Later groups reuse these exact original instances after real online sync.
	t.Cleanup(func() {
		senderErr := sender.StartDKVSSync()
		receiverErr := receiver.StartDKVSSync()
		coreRequire(t, "resume original sender after cold device handoff", senderErr)
		coreRequire(t, "resume original receiver after cold device handoff", receiverErr)
		coreSynchronizeRestoredAccount(t, sender)
		coreSynchronizeRestoredAccount(t, receiver)
		coreWaitPrivateBackup(t, sender)
		coreWaitPrivateBackup(t, receiver)
	})
	// All self-send/receive stages use one public Manager and its real gate.
	self := coreRestoreE2E(t, cfg, chain, senderMaterial)
	coreRGBManagerRole(t, "self-sender-receiver", self)
	coreSynchronizeRestoredAccount(t, self)
	otherRoot := coreRestoreE2E(t, cfg, chain, receiverMaterial)
	coreRGBManagerRole(t, "self-other-root", otherRoot)
	coreSynchronizeRestoredAccount(t, otherRoot)

	issued, err := self.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "E2ESS", Name: "E2E self-send recovery asset", Amounts: []uint64{300},
	})
	coreRequire(t, "issue self-send recovery asset", err)
	_, err = self.EnableConfiguredRGB11AddressReceive(RGB11ReceiveCapabilityOptions{})
	coreRequire(t, "publish self-send receive capability", err)
	contractExport, err := self.ExportRGB11Contract(issued.ContractID)
	coreRequire(t, "export self-send contract for second root", err)
	contract, err := base64.StdEncoding.DecodeString(contractExport.ContractConsignmentBase64)
	coreRequire(t, "decode self-send contract for second root", err)
	_, err = otherRoot.ImportRGB11ContractFile(context.Background(), contract)
	coreRequire(t, "import self-send contract into second root", err)
	_, err = otherRoot.EnableConfiguredRGB11AddressReceive(RGB11ReceiveCapabilityOptions{})
	coreRequire(t, "publish second-root receive capability", err)
	coreAssert(t, self.GetWallet().GetAddress() != otherRoot.GetWallet().GetAddress(),
		"self-send respend destination is not an independent root")

	beforeBroadcast := chain.broadcastCount()
	prepared, _, err := self.PrepareConfiguredRGB11AddressTransfer(context.Background(), RGB11AddressSendRequest{
		ReceiverAddress: self.GetWallet().GetAddress(), AssetName: issued.AssetName,
		AmountRaw: "100", FeeRate: 2, MinConfirmations: 1,
	}, dkvsindexer.RecordVerificationOptions{})
	coreRequire(t, "prepare public RGB11 self-send", err)
	coreAssert(t, prepared != nil && prepared.State != nil && prepared.State.TransferID != "",
		"public self-send omitted its durable operation identity")
	coreAssert(t, chain.broadcastCount() == beforeBroadcast,
		"public self-send broadcast during preparation")
	checkBroadcast, releaseObserver := coreObserveSelfSendBroadcast(t, chain, self, prepared, beforeBroadcast)
	delivery, err := self.DeliverAndBroadcastConfiguredRGB11AddressTransfer(
		prepared.State.TransferID)
	coreRequire(t, "deliver public RGB11 self-send", err)
	coreAssert(t, delivery != nil && delivery.TransferID == prepared.State.TransferID &&
		delivery.Broadcast && !delivery.AwaitingACK && delivery.TxID == prepared.TxID,
		"self-send delivery did not return the original transaction after Core mailbox commit")

	receive := coreWaitSelfSendACK(t, chain, self, prepared, beforeBroadcast)
	coreAssertRGB11DirectMempoolRecovery(t, self, &RGB11PreparedTransfer{State: receive, TxID: prepared.TxID})
	// One Manager owns both roles, so its normal worker can consume its own
	// durable ACK while the foreground waits for the private recovery backup.
	coreWaitRGB11MailboxBroadcast(t, chain, self, prepared, beforeBroadcast)
	checkBroadcast()
	result, err := self.SyncConfiguredRGB11AddressMailbox(context.Background(),
		dkvsindexer.RecordVerificationOptions{})
	coreRequire(t, "repeat self-send mailbox synchronization after broadcast", err)
	coreAssertRGB11MailboxErrors(t, self, map[string]bool{prepared.State.TransferID: true}, result)
	checkBroadcast()
	releaseObserver()

	chain.confirm(prepared.TxID)
	_, err = self.RefreshRGB11State(context.Background())
	coreRequire(t, "settle both roles of RGB11 self-send", err)
	coreRequire(t, "publish settled self-send recovery package",
		self.SyncAccountManagementState(context.Background()))
	coreAssertSelfSendRecoveryRolesAndLocks(t, self, issued.AssetName, prepared.State.TransferID)
	selfBalance, err := self.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read self-send balance after settlement", err)
	coreAssert(t, selfBalance != nil && selfBalance.Value.Uint64() == 300,
		"self-send did not conserve the sender's total allocation")

	coreWaitPrivateBackup(t, self)
	self.Close()
	coldSelf := coreRestoreE2E(t, cfg, chain, senderMaterial)
	coreRGBManagerRole(t, "cold-self-respend", coldSelf)
	coreSynchronizeRestoredAccount(t, coldSelf)
	_, err = coldSelf.RefreshRGB11State(context.Background())
	coreRequire(t, "refresh cold-restored self-send root", err)
	coreAssertSelfSendRecoveryRolesAndLocks(t, coldSelf, issued.AssetName, prepared.State.TransferID)
	coldBalance, err := coldSelf.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read cold-restored self-send balance", err)
	coreAssert(t, coldBalance != nil && coldBalance.Value.Uint64() == 300,
		"cold self-send recovery lost or duplicated the two same-root roles")

	beforeRespend := chain.broadcastCount()
	defer func() {
		if t.Failed() {
			coreSelfSendACKFacts(t, chain, coldSelf, otherRoot, prepared.State.TransferID, issued.AssetName)
		}
	}()
	coreSendRGB11AddressAmountAndSettle(t, chain, coldSelf, otherRoot,
		issued.AssetName, "50", beforeRespend)
	coldBalance, err = coldSelf.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read cold self-send root after real respend", err)
	otherBalance, err := otherRoot.GetRGB11AssetBalance(&issued.AssetName)
	coreRequire(t, "read second root after cold self-send respend", err)
	coreAssert(t, coldBalance != nil && coldBalance.Value.Uint64() == 250 &&
		otherBalance != nil && otherBalance.Value.Uint64() == 50,
		"cold-restored self-send allocation could not be spent through the public ACK path")
	coreWaitPrivateBackup(t, coldSelf)
	coreWaitPrivateBackup(t, otherRoot)
}

// Failure-only local observation. Never receive, accept, refresh or repair an
// ACK here; preserve the failing mailbox assertion and the original state.
func coreSelfSendACKFacts(t *testing.T, chain *coreE2EChain, source, destination *Manager,
	originalID string, asset indexer.AssetName) {
	t.Helper()
	sourceID, sourceErr := source.RootAccountID()
	destinationID, destinationErr := destination.RootAccountID()
	originalMessage, originalErr := rgb11AddressMessageID(originalID)
	if sourceErr != nil || destinationErr != nil || originalErr != nil {
		t.Logf("self ACK facts: source_error=%T destination_error=%T original_error=%T", sourceErr, destinationErr, originalErr)
		return
	}
	for _, actor := range []struct {
		role    string
		manager *Manager
	}{{"respend-sender", source}, {"respend-receiver", destination}} {
		manager := actor.manager
		root, err := manager.accountManagementRootWallet()
		if err != nil {
			t.Logf("self ACK facts: role=%s manager=%d root_error=%T", actor.role, manager.debugID, err)
			continue
		}
		accountID, err := dkvsAccountID(root)
		if err != nil {
			t.Logf("self ACK facts: role=%s manager=%d identity_error=%T", actor.role, manager.debugID, err)
			continue
		}
		client, err := manager.dkvs.primaryClient()
		if err != nil {
			t.Logf("self ACK facts: role=%s manager=%d client_error=%T", actor.role, manager.debugID, err)
			continue
		}
		records, err := newDKVSReplicaStore(manager.db).ListSubscriptionRecords(client.replicaNamespace)
		if err != nil {
			t.Logf("self ACK facts: role=%s manager=%d replica_error=%T", actor.role, manager.debugID, err)
			continue
		}
		states, err := manager.rgbManager.projectionStore.ListTransfers()
		if err != nil {
			t.Logf("self ACK facts: role=%s manager=%d state_error=%T", actor.role, manager.debugID, err)
			continue
		}
		currentSends := 0
		for _, state := range states {
			if state != nil && state.Direction == "send" && state.TransferID != originalID &&
				state.Asset.Name == asset && state.SenderAccountID == sourceID && state.ReceiverAccountID == destinationID {
				currentSends++
			}
		}
		prefix := "/mail/" + accountID + "/msg/"
		for _, record := range records {
			if record == nil || !strings.HasPrefix(record.Key, prefix) {
				continue
			}
			message, err := decodeWalletDirectRecord(root, record)
			if err != nil {
				t.Logf("self ACK facts: role=%s manager=%d record_tag=%s verified=false decode_error=%T", actor.role, manager.debugID, accountTraceScope(record.Key), err)
				continue
			}
			if message == nil || message.Direct == nil || message.Payload == nil || message.Payload.Kind != AccountMessageKindRGB11ACK {
				continue
			}
			messageID := message.Payload.ApplicationID
			ack, ackErr := rgb11wallet.DecodeAddressACK(message.Payload.Body)
			t.Logf("self ACK facts: role=%s manager=%d message_tag=%s original_match=%t verified=true recipient_self=%t sender_self=%t sender_source=%t sender_destination=%t ack_decoded=%t ack_accepted=%t ack_rejected=%t ack_resend=%t processed=%t current_send_candidates=%d",
				actor.role, manager.debugID, accountTraceScope(messageID), messageID == originalMessage,
				message.Direct.RecipientAccount == accountID, message.Direct.SenderAccount == accountID,
				message.Direct.SenderAccount == sourceID, message.Direct.SenderAccount == destinationID,
				ackErr == nil, ackErr == nil && ack.Status == RGB11AddressACKAccepted,
				ackErr == nil && ack.Status == RGB11AddressACKRejected, ackErr == nil && ack.Status == RGB11AddressACKNeedResend,
				manager.rgbManager.rgb11AddressMessageProcessed("ack", messageID), currentSends)
			matches := 0
			for _, state := range states {
				if state == nil || !state.AddressMode {
					continue
				}
				id, err := rgb11AddressMessageID(state.TransferID)
				if err != nil || id != messageID {
					continue
				}
				matches++
				current := state.TransferID != originalID && state.Asset.Name == asset &&
					state.SenderAccountID == sourceID && state.ReceiverAccountID == destinationID
				status, statusErr := chain.GetTxStatus(state.WitnessTxID)
				t.Logf("self ACK binding: role=%s manager=%d message_tag=%s transfer_tag=%s send=%t receive=%t original_match=%t current_match=%t terminal=%t settled=%t confirmed=%t sender_match=%t recipient_match=%t stored_message_present=%t stored_message_match=%t stored_ack_accepted=%t stored_ack_sent=%t acknowledged=%t",
					actor.role, manager.debugID, accountTraceScope(messageID), accountTraceScope(state.TransferID),
					state.Direction == "send", state.Direction == "receive", state.TransferID == originalID, current,
					state.Status == "settled" || state.Status == "orphaned" || state.Status == "rejected",
					state.Status == "settled", statusErr == nil && status != nil && status.Confirmed,
					message.Direct.SenderAccount == state.ReceiverAccountID, message.Direct.RecipientAccount == state.SenderAccountID,
					state.AddressMessageID != "", state.AddressMessageID == messageID,
					state.AckStatus == "accepted", state.AckStatus == "ack-sent", state.DeliveryAcknowledged)
			}
			t.Logf("self ACK facts: role=%s manager=%d message_tag=%s canonical_matches=%d", actor.role, manager.debugID, accountTraceScope(messageID), matches)
		}
		latest, latestErr := manager.rgbManager.projectionStore.ListTransfers()
		t.Logf("self ACK facts: role=%s manager=%d state_unchanged=%t state_error=%T", actor.role, manager.debugID,
			latestErr == nil && coreDigest(states) == coreDigest(latest), latestErr)
	}
}

// Observe the real backend boundary without delaying, rejecting or replacing
// its transaction. This proves the Core receipt and signed intent existed before Broadcast.
func coreObserveSelfSendBroadcast(t *testing.T, chain *coreE2EChain, manager *Manager,
	prepared *RGB11PreparedTransfer, beforeBroadcast int) (func(), func()) {
	t.Helper()
	store := manager.rgbManager.projectionStore
	unsigned, err := store.LoadPendingTransfer(prepared.State.TransferID)
	coreRequire(t, "read original self-send unsigned intent", err)
	coreAssert(t, unsigned.State.SenderAccountID != "" &&
		unsigned.State.SenderAccountID == unsigned.State.ReceiverAccountID &&
		unsigned.State.WitnessTxID == prepared.TxID && unsigned.State.ConsignmentHash == prepared.State.ConsignmentHash &&
		!unsigned.State.DeliveryAcknowledged && unsigned.State.AckStatus != "accepted" && !rgb11PendingHasWitness(unsigned),
		"self-send was signed or acknowledged before delivery")
	var mu sync.Mutex
	calls, invalid := 0, false
	observe := func(raw []byte) {
		pending, err := store.LoadPendingTransfer(prepared.State.TransferID)
		valid := err == nil && pending != nil && pending.State.Direction == "send" &&
			rgbDeliveryReady(pending) &&
			pending.State.DeliveryRecordKey != "" && pending.State.DeliveryRecordHash != "" &&
			bytes.Equal(pending.SignedTx, raw) && validRGB11SigningTransition(unsigned, pending)
		mu.Lock()
		calls++
		invalid = invalid || !valid
		mu.Unlock()
	}
	func() {
		chain.mu.Lock()
		defer chain.mu.Unlock()
		coreAssert(t, chain.observeBroadcast == nil, "self-send cannot replace another broadcast observer")
		chain.observeBroadcast = observe
	}()
	release := func() {
		chain.mu.Lock()
		chain.observeBroadcast = nil
		chain.mu.Unlock()
	}
	t.Cleanup(release)
	return func() {
		mu.Lock()
		count, failed := calls, invalid
		mu.Unlock()
		coreAssert(t, count == 1 && !failed && chain.broadcastCount() == beforeBroadcast+1,
			"self-send did not broadcast exactly one original signed intent after its durable Core receipt")
		pending, err := store.LoadPendingTransfer(prepared.State.TransferID)
		coreRequire(t, "read completed self-send signed intent", err)
		coreAssert(t, (pending.State.Status == "broadcast" || pending.State.Status == "pending") &&
			rgbDeliveryReady(pending) && validRGB11SigningTransition(unsigned, pending),
			"self-send completion lost its original identity, Core receipt or verified signed witness")
		raw, err := chain.GetRawTx(prepared.TxID)
		coreRequire(t, "read actual self-send Bitcoin transaction", err)
		coreAssert(t, bytes.Equal(raw, pending.SignedTx), "self-send chain record differs from its durable signed transaction")
	}, release
}

func coreWaitSelfSendACK(t *testing.T, chain *coreE2EChain, manager *Manager,
	prepared *RGB11PreparedTransfer, beforeBroadcast int) *rgb11wallet.TransferState {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		result, err := manager.SyncConfiguredRGB11AddressMailbox(context.Background(),
			dkvsindexer.RecordVerificationOptions{})
		coreRequire(t, "receive self-send consignment and publish ACK", err)
		coreAssertRGB11MailboxErrors(t, manager, map[string]bool{prepared.State.TransferID: true}, result)
		coreAssert(t, chain.broadcastCount() <= beforeBroadcast+1, "self-send mailbox repeated its backend broadcast")
		state, err := manager.GetRGB11State()
		coreRequire(t, "read self-send receive ACK", err)
		var matched *rgb11wallet.TransferState
		for _, transfer := range state.Transfers {
			if transfer != nil && transfer.Direction == "receive" && transfer.TransferID == prepared.State.TransferID &&
				transfer.WitnessTxID == prepared.TxID && transfer.ConsignmentHash == prepared.State.ConsignmentHash &&
				transfer.DeliveryAcknowledged && transfer.AckStatus == "ack-sent" {
				coreAssert(t, matched == nil, "self-send consignment has duplicate receive ACKs")
				matched = transfer
			}
		}
		if matched != nil {
			return matched
		}
		coreAssert(t, time.Now().Before(deadline), "self-send did not persist its exact receive ACK")
		time.Sleep(100 * time.Millisecond)
	}
}

func coreAssertSelfSendRecoveryRolesAndLocks(t *testing.T, manager *Manager,
	assetName indexer.AssetName, transferID string) {
	t.Helper()
	state, err := manager.GetRGB11State()
	coreRequire(t, "read self-send role and proof state", err)
	foundSend, foundReceive := false, false
	for _, transfer := range state.Transfers {
		if transfer == nil || transfer.TransferID != transferID {
			continue
		}
		foundSend = foundSend || transfer.Direction == "send"
		foundReceive = foundReceive || transfer.Direction == "receive"
	}
	coreAssert(t, foundSend && foundReceive,
		"same-root recovery did not retain both send and receive lifecycle roles")
	locks := manager.GetUtxoLocker().GetLockedUtxoList()
	current := 0
	for _, proof := range state.Proofs {
		if proof == nil || proof.AssetName != assetName || !rgb11wallet.ProofCurrent(proof) {
			continue
		}
		current++
		lock := locks[proof.OutPoint]
		coreAssert(t, lock != nil && lock.Reason == sdkcommon.UtxoLockRGB,
			"self-send current carrier lost its RGB lock after restore")
	}
	coreAssert(t, current >= 2,
		"self-send did not recover both real recipient and change allocations")
}

func coreFindRGB11ContractInfo(t *testing.T, manager *Manager,
	contractID string) *RGB11TickerInfo {
	t.Helper()
	state, err := manager.GetRGB11State()
	coreRequire(t, "read RGB11 contract identity", err)
	if state != nil {
		for _, info := range state.TickerInfos {
			if info != nil && info.ContractID == contractID {
				return info
			}
		}
	}
	t.Fatalf("core-e2e: no RGB11 ticker information for selected contract")
	return nil
}

func coreAssertRGB11IdentityBalance(t *testing.T, manager *Manager,
	contractID string, assetName indexer.AssetName, expected uint64) {
	t.Helper()
	info := coreFindRGB11ContractInfo(t, manager, contractID)
	coreAssert(t, info.AssetKey == assetName.String(),
		"ticker metadata changed the immutable contract-derived asset identity")
	balance, err := manager.GetRGB11AssetBalance(&assetName)
	coreRequire(t, "read contract-derived RGB11 allocation balance", err)
	coreAssert(t, balance != nil && balance.Value.Uint64() == expected,
		"recovery used ticker metadata instead of the matching contract allocation")
}
