package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// The only shared boundary across the cold restore is Bitcoin evidence. The
// original database is closed before importing the account provider payload;
// subsequent transfers are built, signed and natively validated by the SDK.
func TestRGB11BackupMaterialsColdRestoreCanSpend(t *testing.T) {
	previousChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = previousChain })
	for _, accountIndex := range []uint32{0, 1} {
		for _, stage := range []string{"issued", "received", "sent-change"} {
			t.Run(fmt.Sprintf("account-%d/%s", accountIndex, stage), func(t *testing.T) {
				ctx := context.Background()
				chain := newCoreE2EChain()
				rpc := &coreE2EL1Indexer{chain: chain}
				wallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", &chaincfg.TestNet4Params)
				wallet.SetSubAccount(accountIndex)
				peerWallet := NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", &chaincfg.TestNet4Params)
				peerWallet.SetSubAccount(accountIndex)
				chain.fund(t, wallet.GetAddress(), 6)
				chain.fund(t, peerWallet.GetAddress(), 6)
				source := newRGB11FlowManager(t, wallet, rpc, chain, 940)
				peer := newRGB11FlowManager(t, peerWallet, rpc, chain, 941)
				issuer := source
				if stage == "received" {
					issuer = peer
				}
				issued, err := issuer.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
					Schema: "IFA", Ticker: "BACKUP", Name: "Cold backup material fixture",
					Amounts: []uint64{100}, InflationAmounts: []uint64{900},
				})
				if err != nil {
					t.Fatal(err)
				}
				wantBalance, wantControls := uint64(100), 1
				var completed *rgb11wallet.PendingTransfer
				var settledRecipient []byte
				if stage == "received" {
					completed = completeRGB11BackupMaterialSend(t, peer, source, chain, issued.ContractID, "40", 1)
					wantBalance, wantControls = 40, 0
				} else if stage == "sent-change" {
					completed = completeRGB11BackupMaterialSend(t, source, peer, chain, issued.ContractID, "40", 1)
					wantBalance = 60
					settledRecipient, err = source.rgbManager.projectionStore.LoadObject(completed.RecipientObjectHash)
					if err != nil || len(settledRecipient) == 0 {
						t.Fatalf("settled recipient object unavailable before backup: %v", err)
					}
				}
				if _, err := source.rgbManager.RefreshRGB11State(ctx); err != nil {
					t.Fatal(err)
				}
				catalog, err := source.accountManagedDataCatalog()
				if err != nil || len(catalog.Scopes) != int(accountIndex)+1 {
					t.Fatalf("source account catalog scopes=%d err=%v", len(catalog.Scopes), err)
				}
				provider := &rgb11AccountManagedDataProvider{owner: source}
				payloads, err := provider.Export(catalog)
				if err != nil {
					t.Fatal(err)
				}
				// A settled transfer's polling/relay bookkeeping must not rewrite an
				// otherwise identical recovery package or reach the restored device.
				if stage == "sent-change" {
					completed.State.AckStatus = "polled-again"
					completed.State.RelayDurability = "temporary-cache-status"
					completed.State.RelayExpiry++
					completed.CreatedAt++
					if err := source.rgbManager.projectionStore.SavePendingTransferState(completed); err != nil {
						t.Fatal(err)
					}
				}
				afterPolling, err := provider.Export(catalog)
				if err != nil {
					t.Fatal(err)
				}
				source.rgbManager.scopeStates.stopReconciliations()
				if err := source.db.Close(); err != nil {
					t.Fatal(err)
				}
				source.db = nil
				restoredWallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", &chaincfg.TestNet4Params)
				restoredWallet.SetSubAccount(accountIndex)
				restored := newRGB11FlowManager(t, restoredWallet, rpc, chain, 942)
				// This test drives each post-restore refresh explicitly; keep the
				// independent chain reconciler from racing that same candidate.
				restored.rgbManager.scopeStates.stopReconciliations()
				if err := (&rgb11AccountManagedDataProvider{owner: restored}).Import(catalog, payloads); err != nil {
					t.Fatalf("cold provider import: %v", err)
				}
				if stage == "sent-change" {
					packageForReceiver, exportErr := restored.ExportRGB11SettledConsignment(completed.State.TransferID)
					if exportErr != nil || packageForReceiver == nil ||
						packageForReceiver.State.Status != "settled" ||
						packageForReceiver.TxID != completed.State.WitnessTxID ||
						!bytes.Equal([]byte(packageForReceiver.RecipientConsignment), settledRecipient) ||
						packageForReceiver.RecipientConsignmentBase64 == "" {
						t.Fatalf("cold settled out-of-band export lost the exact recipient object: package=%v err=%v", packageForReceiver, exportErr)
					}
					if _, resumeErr := restored.ResumeRGB11PreparedTransfer(completed.State.TransferID); resumeErr == nil {
						t.Fatal("settled export must not reopen prepared-transfer continuation")
					}
				}
				balance, err := restored.GetRGB11AssetBalance(&issued.AssetName)
				if err != nil || balance == nil || balance.Value.Uint64() != wantBalance {
					t.Fatalf("restored balance=%v want=%d err=%v", balance, wantBalance, err)
				}
				proofs, err := restored.rgbManager.projectionStore.ListProofs()
				if err != nil {
					t.Fatal(err)
				}
				controls := 0
				for _, proof := range proofs {
					if proof.AssetName.Type == "control" && proof.Status == "settled" {
						controls++
						if !restored.utxoLockerL1.IsLocked(proof.OutPoint) {
							t.Fatal("restored IFA control carrier is unprotected")
						}
					}
				}
				if controls != wantControls {
					t.Fatalf("restored IFA controls=%d want=%d", controls, wantControls)
				}
				beforeBroadcasts := chain.broadcastCount()
				resent := completeRGB11BackupMaterialSend(t, restored, peer, chain, issued.ContractID, "5", 1)
				var signed wire.MsgTx
				if signed.Deserialize(bytes.NewReader(resent.SignedTx)) != nil || !signed.HasWitness() ||
					chain.broadcastCount() != beforeBroadcasts+1 {
					t.Fatal("cold recovery did not construct, sign and broadcast the next transfer")
				}
				if wantControls != 0 {
					completeRGB11BackupMaterialInflation(t, restored, peer, chain, issued.ContractID, issued.AssetName, 30)
					if accountIndex == 0 && stage == "issued" {
						completeRGB11BackupMaterialInflation(t, restored, peer, chain, issued.ContractID, issued.AssetName, 20)
					}
				}
				// Assert the new material contract only after proving actual use.
				if len(payloads) != len(afterPolling) {
					t.Fatal("execution bookkeeping changed backup scope count")
				}
				for i, payload := range payloads {
					if payload.Scope != afterPolling[i].Scope || !bytes.Equal(payload.Payload, afterPolling[i].Payload) {
						t.Fatal("execution bookkeeping changed recovery materials")
					}
					pkg, err := rgb11wallet.DecodeRecoveryPackage(payload.Payload)
					if err != nil {
						t.Fatal(err)
					}
					pending, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(pkg.ProjectionRecords)
					if err != nil {
						t.Fatal(err)
					}
					for _, value := range pending {
						if value.State.Status == "settled" && (value.CreatedAt != 0 ||
							value.State.AckStatus != "" || value.State.RelayDurability != "" || value.State.RelayExpiry != 0) {
							t.Fatal("settled backup still contains polling bookkeeping")
						}
						if stage == "sent-change" && value.State.TransferID == completed.State.TransferID &&
							value.ReservationID != completed.ReservationID {
							t.Fatal("settled backup lost the reservation identity needed after confirmation loss")
						}
					}
					// A received proof already carries its exact derivation path in
					// CarrierBinding; deleting its redundant ReceiveKey alone does not
					// prove loss of signing material. Remove referenced dependencies.
					for _, missing := range []string{"object-", "wallet/receive/"} {
						broken := *pkg
						broken.ProjectionRecords = append([]rgb11wallet.SnapshotRecord(nil), pkg.ProjectionRecords...)
						broken.EngineRecords = append([]rgb11wallet.SnapshotRecord(nil), pkg.EngineRecords...)
						removed := false
						if missing == "wallet/receive/" {
							removed = len(broken.EngineRecords) > 0
							broken.EngineRecords = nil
						} else {
							for j, record := range broken.ProjectionRecords {
								if strings.HasPrefix(record.Key, missing) {
									broken.ProjectionRecords = append(broken.ProjectionRecords[:j], broken.ProjectionRecords[j+1:]...)
									removed = true
									break
								}
							}
						}
						if removed && rgb11wallet.ValidateRecoveryPackage(&broken) == nil {
							t.Fatalf("incomplete recovery material accepted after removing %s", missing)
						}
					}
				}
			})
		}
	}
}

// A recovered 4010 must do more than remain locked and visible: the normal
// production API must consume it, sign and broadcast the 8000 transition, and
// deliver a newly issued 4000 allocation to the invoice recipient.
func completeRGB11BackupMaterialInflation(t *testing.T, issuer, recipient *Manager,
	chain *coreE2EChain, contractID string, assetName indexer.AssetName, amount uint64) {
	t.Helper()
	ctx := context.Background()
	before, err := recipient.GetRGB11AssetBalance(&assetName)
	if err != nil {
		t.Fatal(err)
	}
	beforeAmount := uint64(0)
	if before != nil {
		beforeAmount = before.Value.Uint64()
	}
	invoice, err := recipient.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: contractID,
		AmountRaw: fmt.Sprintf("%d", amount), WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := issuer.rgbManager.PrepareRGB11Inflation(ctx, RGB11InflationRequest{
		Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	if err != nil {
		t.Fatalf("recovered IFA control cannot prepare another inflation: %v", err)
	}
	beforeBroadcasts := chain.broadcastCount()
	txid, err := issuer.rgbManager.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
	if err != nil {
		t.Fatalf("recovered IFA control cannot sign and broadcast another inflation: %v", err)
	}
	chain.confirm(txid)
	pending, err := issuer.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	var signed wire.MsgTx
	if signed.Deserialize(bytes.NewReader(pending.SignedTx)) != nil || !signed.HasWitness() ||
		chain.broadcastCount() != beforeBroadcasts+1 {
		t.Fatal("recovered inflation did not sign and broadcast a witness transaction")
	}
	if _, err := recipient.rgbManager.AcceptRGB11Consignment(ctx, invoice.RequestID, pending.RecipientConsignment); err != nil {
		t.Fatalf("recipient cannot accept recovered issuer's inflation: %v", err)
	}
	for _, manager := range []*Manager{issuer, recipient} {
		if _, err := manager.rgbManager.RefreshRGB11State(ctx); err != nil {
			t.Fatal(err)
		}
	}
	after, err := recipient.GetRGB11AssetBalance(&assetName)
	if err != nil || after == nil || after.Value.Uint64() != beforeAmount+amount {
		t.Fatalf("inflation recipient balance=%v want=%d err=%v", after, beforeAmount+amount, err)
	}
}

func TestRGB11InflationPreservesFungibleStateOnTheSameControlCarrier(t *testing.T) {
	previousChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = previousChain })
	ctx := context.Background()
	chain := newCoreE2EChain()
	rpc := &coreE2EL1Indexer{chain: chain}
	issuerWallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", &chaincfg.TestNet4Params)
	recipientWallet := NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", &chaincfg.TestNet4Params)
	chain.fund(t, issuerWallet.GetAddress(), 6)
	chain.fund(t, recipientWallet.GetAddress(), 6)
	issuer := newRGB11FlowManager(t, issuerWallet, rpc, chain, 950)
	recipient := newRGB11FlowManager(t, recipientWallet, rpc, chain, 951)
	issued, err := issuer.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "IFA", Ticker: "MIXIF", Name: "mixed carrier inflation",
		Amounts: []uint64{100}, InflationAmounts: []uint64{900},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The fresh recipient has no earlier RGB commit to publish its scope.
	scope, ok := recipient.localRGB11ScopeForAddress("")
	if !ok {
		t.Fatal("inflation recipient has no local RGB scope")
	}
	recipient.publishRGBAssetScope(scope)
	completeRGB11BackupMaterialInflation(t, issuer, recipient, chain, issued.ContractID, issued.AssetName, 30)
	owned, err := issuer.GetRGB11AssetBalance(&issued.AssetName)
	if err != nil || owned == nil || owned.Value.Uint64() != 100 {
		t.Fatalf("original fungible allocation was not preserved after mixed IFA: balance=%v err=%v", owned, err)
	}
	control, err := rgb11wallet.NewContractAssetKey(issued.ContractID, "control", "MIXIF")
	if err != nil {
		t.Fatal(err)
	}
	remaining, err := issuer.GetRGB11AssetBalance(&control)
	if err != nil || remaining == nil || remaining.Value.Uint64() != 870 {
		t.Fatalf("remaining control allowance was not preserved: balance=%v err=%v", remaining, err)
	}
	completeRGB11BackupMaterialSend(t, issuer, recipient, chain, issued.ContractID, "5", 1)
}

func TestRGB11ColdRestoredSettledOutOfBandSenderCanSupplyMissedRecipient(t *testing.T) {
	previousChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = previousChain })
	ctx := context.Background()
	chain := newCoreE2EChain()
	rpc := &coreE2EL1Indexer{chain: chain}
	senderWallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", &chaincfg.TestNet4Params)
	receiverWallet := NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", &chaincfg.TestNet4Params)
	chain.fund(t, senderWallet.GetAddress(), 6)
	chain.fund(t, receiverWallet.GetAddress(), 6)
	sender := newRGB11FlowManager(t, senderWallet, rpc, chain, 946)
	receiver := newRGB11FlowManager(t, receiverWallet, rpc, chain, 947)
	// This fixture drives confirmation and projection explicitly. Do not let
	// its own background reconciler race the private refresh under test.
	sender.rgbManager.scopeStates.stopReconciliations()
	receiver.rgbManager.scopeStates.stopReconciliations()
	issued, err := sender.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "LATE", Name: "Late recipient recovery", Amounts: []uint64{100},
	})
	if err != nil {
		t.Fatal(err)
	}
	invoice, err := receiver.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: issued.ContractID,
		AmountRaw: "40", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := sender.rgbManager.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1})
	if err != nil {
		t.Fatal(err)
	}
	txid, err := sender.rgbManager.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
	if err != nil {
		t.Fatal(err)
	}
	chain.confirm(txid)
	if _, err := sender.rgbManager.RefreshRGB11State(ctx); err != nil {
		t.Fatal(err)
	}
	settled, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil || settled.State.Status != "settled" {
		t.Fatalf("sender must settle before the recipient receives the out-of-band body: pending=%v err=%v", settled, err)
	}
	catalog, err := sender.accountManagedDataCatalog()
	if err != nil {
		t.Fatal(err)
	}
	payloads, err := (&rgb11AccountManagedDataProvider{owner: sender}).Export(catalog)
	if err != nil {
		t.Fatal(err)
	}
	sender.rgbManager.scopeStates.stopReconciliations()
	if err := sender.db.Close(); err != nil {
		t.Fatal(err)
	}
	sender.db = nil
	restored := newRGB11FlowManager(t,
		NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", &chaincfg.TestNet4Params), rpc, chain, 948)
	restored.rgbManager.scopeStates.stopReconciliations()
	if err := (&rgb11AccountManagedDataProvider{owner: restored}).Import(catalog, payloads); err != nil {
		t.Fatalf("cold sender import: %v", err)
	}
	packageForReceiver, err := restored.ExportRGB11SettledConsignment(prepared.State.TransferID)
	if err != nil || packageForReceiver == nil || packageForReceiver.State.Status != "settled" {
		t.Fatalf("cold sender cannot export the settled recipient body: package=%v err=%v", packageForReceiver, err)
	}
	if packageForReceiver.State.DeliveryObjectID != "" || packageForReceiver.State.RelayRecordKey != "" ||
		packageForReceiver.State.ReceiveCapabilityKey != "" || packageForReceiver.State.NetworkBackupRef != "" {
		t.Fatal("historical recipient export leaked sender delivery or backup material")
	}
	storedPending, err := restored.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	decodedRecipient, err := coreconsignment.DecodeArmor(packageForReceiver.RecipientConsignment)
	if err != nil || rgb11SettledRecipientMatches(storedPending, decodedRecipient) != nil {
		t.Fatalf("original recipient proof does not match its invoice: %v", err)
	}
	for _, mutation := range []struct {
		name string
		edit func(*rgb11wallet.PendingTransfer)
	}{
		{"invoice", func(p *rgb11wallet.PendingTransfer) { p.State.Invoice = "invalid" }},
		{"recipient", func(p *rgb11wallet.PendingTransfer) { p.State.RecipientID = "another-recipient" }},
		{"contract", func(p *rgb11wallet.PendingTransfer) { p.State.Asset.Name.Ticker = "another-contract" }},
		{"vout", func(p *rgb11wallet.PendingTransfer) { p.State.RecipientVout++ }},
	} {
		t.Run("reject_"+mutation.name, func(t *testing.T) {
			candidate := *storedPending
			mutation.edit(&candidate)
			if err := rgb11SettledRecipientMatches(&candidate, decodedRecipient); err == nil {
				t.Fatal("settled export accepted mismatched recipient proof")
			}
		})
	}
	if _, err := receiver.rgbManager.AcceptRGB11Consignment(ctx, invoice.RequestID, []byte(packageForReceiver.RecipientConsignment)); err != nil {
		t.Fatalf("recipient cannot accept the recovered sender's original consignment: %v", err)
	}
	if _, err := receiver.rgbManager.RefreshRGB11State(ctx); err != nil {
		t.Fatal(err)
	}
	balance, err := receiver.GetRGB11AssetBalance(&issued.AssetName)
	if err != nil || balance == nil || balance.Value.Uint64() != 40 {
		t.Fatalf("late recipient balance=%v err=%v", balance, err)
	}
}

func completeRGB11BackupMaterialSend(t *testing.T, sender, receiver *Manager, chain *coreE2EChain,
	contractID, amount string, minConfirmations uint8) *rgb11wallet.PendingTransfer {
	t.Helper()
	ctx := context.Background()
	invoice, err := receiver.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: contractID,
		AmountRaw: amount, WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := sender.rgbManager.PrepareRGB11Transfer(ctx, RGB11SendRequest{
		Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: minConfirmations,
	})
	if err != nil {
		t.Fatalf("prepare next transfer: %v", err)
	}
	txid, err := sender.rgbManager.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
	if err != nil {
		t.Fatalf("sign and broadcast next transfer: %v", err)
	}
	chain.confirm(txid)
	pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.rgbManager.AcceptRGB11Consignment(ctx, invoice.RequestID, pending.RecipientConsignment); err != nil {
		t.Fatalf("validate received history from restored sender: %v", err)
	}
	for _, manager := range []*Manager{sender, receiver} {
		if _, err := manager.rgbManager.RefreshRGB11State(ctx); err != nil {
			t.Fatal(err)
		}
	}
	completed, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil || completed.State.Status != "settled" {
		t.Fatalf("complete transfer: pending=%v err=%v", completed, err)
	}
	return completed
}

// Supplies the real mined coordinates for this native-proof fixture without
// changing the deliberately smaller scalar evidence of unrelated SDK E2Es.
type rgb11ArchivedSpliceFixtureEvidence struct {
	*coreE2EChain
	tip                l1CarrierPoint
	txReads            int
	absentSplice       string
	spliceAbsenceReads int
	failSpliceRecheck  bool
}

func (e *rgb11ArchivedSpliceFixtureEvidence) GetTip() (*rgb11wallet.BitcoinTip, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return &rgb11wallet.BitcoinTip{Height: e.tip.Height, BlockHash: e.tip.Hash}, nil
}

func (e *rgb11ArchivedSpliceFixtureEvidence) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	e.mu.Lock()
	e.txReads++
	e.mu.Unlock()
	return e.coreE2EChain.GetTxStatus(txid)
}

func (e *rgb11ArchivedSpliceFixtureEvidence) GetRawTx(txid string) ([]byte, error) {
	e.mu.Lock()
	e.txReads++
	e.mu.Unlock()
	return e.coreE2EChain.GetRawTx(txid)
}

func (e *rgb11ArchivedSpliceFixtureEvidence) spliceTxAbsent(txid string) (bool, error) {
	e.mu.Lock()
	status, ok := e.status[txid]
	knownAbsent := strings.HasPrefix(e.absentSplice, txid+":") && ok && !status.Confirmed && !status.InMempool
	if knownAbsent {
		e.spliceAbsenceReads++
	}
	failRecheck := knownAbsent && e.spliceAbsenceReads >= 2 && e.failSpliceRecheck
	e.mu.Unlock()
	present := !knownAbsent
	row := &spliceTxStatusRow{Present: &present, BitcoinTxStatus: indexerwire.BitcoinTxStatus{
		TxID: txid, Confirmed: status.Confirmed, InMempool: status.InMempool,
		Confirmations: status.Confirmations, BlockHeight: status.BlockHeight, BlockHash: status.BlockHash,
	}}
	if failRecheck {
		row.Error = "-28: Loading block index"
	} else if knownAbsent {
		row.Error = "-5: No such mempool or blockchain transaction. Use gettransaction for wallet transactions."
	}
	return decodeSpliceTxAbsence(txid, row)
}

func (e *rgb11ArchivedSpliceFixtureEvidence) GetOutspend(point string) (*rgb11wallet.BitcoinOutspend, error) {
	e.mu.Lock()
	absent := e.absentSplice == point
	e.mu.Unlock()
	if absent {
		// The native outspends/batch per-item response wraps this exact
		// Core RPC error into the SDK adapter's error, not Spent=false.
		return nil, errors.New("-5: No such mempool or blockchain transaction. Use gettransaction for wallet transactions.")
	}
	return e.coreE2EChain.GetOutspend(point)
}

func (e *rgb11ArchivedSpliceFixtureEvidence) readTxCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.txReads
}

func (e *rgb11ArchivedSpliceFixtureEvidence) confirmAt(txid string, block l1CarrierPoint) {
	e.coreE2EChain.confirm(txid)
	e.mu.Lock()
	status := e.status[txid]
	status.BlockHeight, status.BlockHash = block.Height, block.Hash
	e.status[txid] = status
	e.tip = block
	e.mu.Unlock()
}

// Verify the same natively validated allocation and signed transaction used
// by the completed-splice archive gate. Keep the received proof and physical
// protection across the mempool phase without authorizing spending or sends.
func TestRGB11ArchivedSpliceMempoolKeepsExactRecipientPending(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "client-mempool")
}

func TestSpliceEndArchiveAcrossManagers(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "interleave")
}

func TestSpliceRemineWitnessMismatch(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "mismatch")
}

func TestRemineMissingCommitment(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "uncommitted")
}

func TestSpliceRemineAfterAbsence(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "client-absent")
}

func TestSpliceRemineOnAccountImport(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "import")
}

func TestSpliceCompensatedImport(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "compensated")
}

func TestCoreSpliceObservedArchive(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "core")
}

func TestSpliceAbsenceRecheck(t *testing.T) {
	t.Run("rpc", func(t *testing.T) { testRGB11SpliceHoldRepair(t, "core-ordinary-rpc-recheck") })
	t.Run("mempool", func(t *testing.T) { testRGB11SpliceHoldRepair(t, "core-ordinary-mempool-recheck") })
}

// Same-wallet B survives Core's real bounded checkpoint even when no A
// journal is loaded and the first recovery had no copy of the transaction.
func TestCoreSpliceCatchup(t *testing.T) {
	for _, mode := range []string{"catchup", "stale", "alternate"} {
		t.Run(mode, func(t *testing.T) { testRGB11SpliceHoldRepair(t, "core-"+mode) })
	}
}

// Exercise the same SDK wire adapter as an original retry, not a fabricated
// in-process proof. The in-memory transaction chain remains authoritative here.
type spliceFallbackRPC struct {
	IndexerRPCClient
	e         *rgb11ArchivedSpliceFixtureEvidence
	tip       *bitcoinMonitorTip
	read      int
	blocks    int
	witnesses int
	hashReads map[int]int
}

func (r *spliceFallbackRPC) GetBlockHash(height int) (string, error) {
	r.read++
	if r.hashReads != nil {
		r.hashReads[height]++
	}
	return r.tip.hashAt(int64(height))
}

func (r *spliceFallbackRPC) GetSyncHeight() int {
	return int(r.tip.point.Height)
}

func (r *spliceFallbackRPC) GetBlock(hash string) (string, error) {
	r.read++
	r.blocks++
	return r.tip.blockAt(hash)
}

func (r *spliceFallbackRPC) GetBitcoinTxEvidence(ids []string) (map[string]*indexerwire.BitcoinTxEvidence, error) {
	r.witnesses++
	result := make(map[string]*indexerwire.BitcoinTxEvidence, len(ids))
	for _, id := range ids {
		status, err := r.GetBitcoinTxStatus(id)
		if err != nil {
			return nil, err
		}
		raw, err := r.GetBitcoinRawTx(id)
		if err != nil {
			return nil, err
		}
		result[id] = &indexerwire.BitcoinTxEvidence{BitcoinTxStatus: *status, RawTx: raw.RawTx}
	}
	return result, nil
}

func (r *spliceFallbackRPC) GetBitcoinUTXOStatus(point string) (*indexerwire.BitcoinUTXOStatus, error) {
	r.read++
	u, err := r.e.GetUTXO(point)
	if err != nil || u == nil {
		return &indexerwire.BitcoinUTXOStatus{Outpoint: point}, err
	}
	return &indexerwire.BitcoinUTXOStatus{Outpoint: point, Exists: true, Unspent: true,
		Value: u.Value, PkScript: hex.EncodeToString(u.PkScript), Confirmations: u.Confirmations}, nil
}

func (r *spliceFallbackRPC) GetBitcoinRawTx(id string) (*indexerwire.BitcoinRawTx, error) {
	r.read++
	raw, err := r.e.GetRawTx(id)
	return &indexerwire.BitcoinRawTx{TxID: id, RawTx: hex.EncodeToString(raw)}, err
}

func (r *spliceFallbackRPC) GetBitcoinTxStatus(id string) (*indexerwire.BitcoinTxStatus, error) {
	r.read++
	tx, err := r.e.GetTxStatus(id)
	if err != nil || tx == nil {
		return nil, err
	}
	return &indexerwire.BitcoinTxStatus{TxID: id, Exists: true, InMempool: tx.InMempool,
		Confirmed: tx.Confirmed, BlockHeight: tx.BlockHeight, BlockHash: tx.BlockHash,
		Confirmations: tx.Confirmations}, nil
}

func (r *spliceFallbackRPC) GetBitcoinOutspend(point string) (*indexerwire.BitcoinOutspend, error) {
	r.read++
	out, err := r.e.GetOutspend(point)
	if err != nil || out == nil {
		return nil, err
	}
	return &indexerwire.BitcoinOutspend{Outpoint: point, Exists: true, Spent: out.Spent,
		SpendingTx: out.SpendingTx, Vin: out.Vin}, nil
}

func (r *spliceFallbackRPC) GetBitcoinTip() (*indexerwire.BitcoinTip, error) {
	r.read++
	return &indexerwire.BitcoinTip{Height: r.tip.point.Height, BlockHash: r.tip.point.Hash}, nil
}

func (*spliceFallbackRPC) BroadcastBitcoinTx([]byte) (string, error) {
	panic("an existing splice retry must never resubmit")
}

func TestSpliceBlockLocalReceipt(t *testing.T) {
	for _, scenario := range []string{"block-client", "block-core", "block-no-history", "block-missed-ack"} {
		t.Run(scenario, func(t *testing.T) { testRGB11SpliceHoldRepair(t, scenario) })
	}
}

func TestClientSpliceLostReply(t *testing.T) {
	for _, scenario := range []string{"client-lost-reply", "client-remine", "client-mismatch",
		"client-expected-match", "client-expected-mismatch", "client-active-origin", "client-unrestored-origin"} {
		t.Run(scenario, func(t *testing.T) { testRGB11SpliceHoldRepair(t, scenario) })
	}
}

func TestCommittedSpliceForkWindow(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "client-splice-in-window")
}

func TestClientSpliceInForkHistory(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "client-splice-in")
}

func TestClientSpliceInForkPending(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "client-splice-in-pending")
}

func TestClientSpliceInForkParent(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "client-splice-in-parent")
}

func TestImportedSpliceHistoryFork(t *testing.T) {
	testRGB11SpliceHoldRepair(t, "client-imported-history")
}

const coreSpliceFixtureWindow = 12 // production mainnet Core history

func testRGB11SpliceHoldRepair(t *testing.T, scenario string) {
	t.Helper()
	accountImport := scenario == "import" || scenario == "compensated"
	depositFork := strings.HasPrefix(scenario, "client-deposit-")
	clientIn := strings.HasPrefix(scenario, "client-splice-in")
	coreMode := scenario == "core" || strings.HasPrefix(scenario, "core-") || scenario == "block-core"
	normalBlock := strings.HasPrefix(scenario, "block-")
	longCore := scenario == "core-catchup" || scenario == "core-stale" || scenario == "core-alternate"
	previous := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = previous })
	ctx := context.Background()
	chain := newCoreE2EChain()
	rpc := &coreE2EL1Indexer{chain: chain}
	wallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", &chaincfg.TestNet4Params)
	recipient := NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", &chaincfg.TestNet4Params)
	recipient.id = 947
	chain.fund(t, wallet.GetAddress(), 6)
	chain.fund(t, recipient.GetAddress(), 6)
	evidence := &rgb11ArchivedSpliceFixtureEvidence{
		coreE2EChain: chain, tip: l1CarrierFixturePoint(83, "archived splice fixture funding parent"),
	}
	// Native STP validation needs the exact raw producer and a canonical
	// nonzero mined height/hash, not just a confirmation count. Build an
	// actual chain of blocks containing the seeded funding transactions.
	fundingHistory := []l1CarrierPoint{evidence.tip}
	for i, id := range slices.Sorted(maps.Keys(chain.raw)) {
		raw, err := chain.GetRawTx(id)
		if err != nil {
			t.Fatal(err)
		}
		tx := wire.NewMsgTx(wire.TxVersion)
		if err := tx.Deserialize(bytes.NewReader(raw)); err != nil || tx.TxID() != id {
			t.Fatalf("exact fixture funding transaction unavailable: %v", err)
		}
		block, _ := l1CarrierFixtureBlockWithTx(t, evidence.tip, tx, uint32(i+1))
		evidence.confirmAt(id, block)
		fundingHistory = append(fundingHistory, block)
	}
	senderDB := t.TempDir()
	sender := newRGB11FlowManagerAt(t, wallet, rpc, evidence, 946, senderDB)
	receiverDB := t.TempDir()
	var receiver *Manager
	if depositFork {
		remote := newRGB11MemoryDKVSHTTP()
		receiver = newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote, newRGB11MessageNodeClient(remote), evidence, rpc)
	} else {
		receiver = newRGB11FlowManagerAt(t, recipient, rpc, evidence, recipient.id, receiverDB)
	}
	issued, err := sender.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "SPMEM", Name: "Splice receipt mempool recovery", Amounts: []uint64{40},
	})
	if err != nil || issued == nil || len(issued.OutPoints) != 1 {
		t.Fatalf("set up real RGB11 issuing allocation: %v", err)
	}
	var sibling, unrelated *RGB11IssueResult
	if clientIn {
		sibling, err = sender.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
			Schema: "NIA", Ticker: "SPIN", Name: "Independent splice-in control", Amounts: []uint64{13},
		})
		if err != nil || sibling == nil || len(sibling.OutPoints) != 1 {
			t.Fatalf("issue independent history control: %v", err)
		}
	}
	if coreMode {
		sibling, err = receiver.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
			Schema: "NIA", Ticker: "SIBL", Name: "Independent available sibling", Amounts: []uint64{13},
		})
		if err != nil || sibling == nil || len(sibling.OutPoints) != 1 {
			t.Fatalf("issue independent exact healthy sibling in B's own scope: %v", err)
		}
		unrelated, err = receiver.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
			Schema: "NIA", Ticker: "SICK", Name: "Independent damaged-proof control", Amounts: []uint64{7},
		})
		if err != nil || unrelated == nil || len(unrelated.OutPoints) != 1 {
			t.Fatalf("issue separately identifiable same-scope fault control: %v", err)
		}
	}
	sender.rgbManager.scopeStates.stopReconciliations()
	receiver.rgbManager.scopeStates.stopReconciliations()
	contract, err := sender.rgbManager.ExportRGB11Contract(issued.ContractID)
	if err != nil {
		t.Fatal(err)
	}
	input, err := rpc.GetTxOutput(issued.OutPoints[0])
	if err != nil || input == nil || input.Value() <= 1330 {
		t.Fatalf("fund real signed splice: %v", err)
	}
	receiveScript, err := AddrToPkScript(recipient.GetAddress(), GetChainParam())
	if err != nil {
		t.Fatal(err)
	}
	operation := STPOpSpliceOut
	var redeem []byte
	if clientIn {
		operation = STPOpSpliceIn
		redeem, receiveScript, err = GetP2WSHscript(wallet.GetPaymentPubKey().SerializeCompressed(), recipient.GetPaymentPubKey().SerializeCompressed())
		if err != nil {
			t.Fatal(err)
		}
	}
	var parentInput string
	if scenario == "client-splice-in-parent" {
		parentInput = input.OutPointStr
		sender, input = spliceParentChange(t, sender, rpc, evidence, input, issued.AssetName, receiveScript, 20)
		fundingHistory = append(fundingHistory, evidence.tip)
	}
	exit := wire.NewMsgTx(wire.TxVersion)
	exit.AddTxIn(input.TxIn())
	if _, err := rgb11wallet.ReserveChannelDBC(exit, 0); err != nil {
		t.Fatal(err)
	}
	exit.AddTxOut(wire.NewTxOut(input.Value()-1000, receiveScript))
	amount := indexer.NewDefaultDecimal(40)
	funding := rgb11wallet.ChannelFunding{OutPoint: input.OutPointStr, Value: input.Value(),
		PkScript: input.OutValue.PkScript, AssetName: issued.AssetName, Amount: *amount, Consignment: []byte(contract.Armor)}
	if clientIn {
		local, err := sender.rgbManager.projectionStore.LoadOutput(input.OutPointStr)
		if err != nil {
			t.Fatal(err)
		}
		funding, err = sender.rgbManager.stpRGB11Funding(local, &issued.AssetName)
		if err != nil {
			t.Fatalf("load the real wallet splice package funding: %v", err)
		}
		amount = &funding.Amount
	}
	step, err := rgb11wallet.BuildChannelStep(ctx, []rgb11wallet.ChannelFunding{funding}, exit, 0,
		[]rgb11wallet.ChannelAssignment{{OutputIndex: 1, Amount: *amount}},
		rgb11wallet.ChannelContext{ChannelID: "test-private-splice", Operation: string(operation),
			Branch: "funding", Height: 1, Entropy: [32]byte{9, 1}, BitcoinNetwork: GetChainParam().Name}, evidence)
	if err != nil {
		t.Fatal(err)
	}
	pkg := &rgb11wallet.ChannelPackage{Version: 1, Funding: []rgb11wallet.ChannelFunding{funding},
		Steps: []rgb11wallet.ChannelStep{*step}}
	packageBytes, err := rgb11wallet.EncodeChannelPackage(pkg)
	if err != nil {
		t.Fatal(err)
	}
	prevout := txscript.NewMultiPrevOutFetcher(nil)
	prevout.AddPrevOut(*input.OutPoint(), input.TxOut())
	signed, err := SignTxWithWallet(wallet, exit, prevout)
	if err != nil {
		t.Fatal(err)
	}
	if clientIn {
		testClientSpliceInFork(t, sender, rpc, evidence, fundingHistory, signed, prevout,
			step, packageBytes, redeem, sibling, scenario, senderDB, parentInput)
		return
	}
	var wireBytes, body bytes.Buffer
	if err := signed.Serialize(&wireBytes); err != nil {
		t.Fatal(err)
	}
	if err := signed.SerializeNoWitness(&body); err != nil {
		t.Fatal(err)
	}
	witness := wireBytes.Bytes()
	txid := signed.TxID()
	point := txid + ":1"
	record := &rgb11SpliceRecipient{Scope: receiver.localAccountScopeForWallet(recipient), Point: point,
		Address: recipient.GetAddress(), Asset: issued.AssetName, Amount: amount.String(), Channel: step.Context.ChannelID,
		OriginReservation: 710,
		Script:            receiveScript, Value: signed.TxOut[1].Value, Package: packageBytes, Unsigned: body.Bytes()}
	if _, err := record.validate(signed); err != nil {
		t.Fatalf("authentic STP package cannot establish exact B scope: %v", err)
	}
	var deposit *RGB11ContractDeposit
	var oldInputs []string
	if scenario == "client-imported-history" {
		// Two private splice-ins spend successive change. The restored
		// account has their proofs, but neither local reservation nor spend height.
		sibling, err = receiver.IssueRGB11Asset(ctx, RGB11IssueRequest{
			Schema: "NIA", Ticker: "HIST", Name: "Earlier splice-ins", Amounts: []uint64{40},
		})
		coreRequire(t, "issue historical carrier", err)
		last, err := rpc.GetTxOutput(sibling.OutPoints[0])
		coreRequire(t, "load historical carrier", err)
		_, script, err := GetP2WSHscript(recipient.GetPaymentPubKey().SerializeCompressed(), wallet.GetPaymentPubKey().SerializeCompressed())
		coreRequire(t, "prepare channel address", err)
		for _, amount := range []int64{20, 10} {
			oldInputs = append(oldInputs, last.OutPointStr)
			receiver, last = spliceParentChange(t, receiver, rpc, evidence, last, sibling.AssetName, script, amount)
			fundingHistory = append(fundingHistory, evidence.tip)
		}
	}
	if depositFork {
		record.Scope = receiver.localAccountScopeForWallet(receiver.wallet)
		deposit, fundingHistory = pendingForkDeposit(t, receiver, rpc, evidence, fundingHistory, wallet.GetAddress(),
			strings.HasPrefix(scenario, "client-deposit-change"))
	}
	parent := evidence.tip
	previousMode := receiver.cfg.Mode
	defer func() { receiver.cfg.Mode = previousMode }()
	var monitor *l1CarrierMonitor
	if coreMode {
		receiver.cfg.Mode = SERVER_NODE
		if err := receiver.SaveBlockMonitorProgress(true, int(parent.Height), parent.Hash, 32); err != nil {
			t.Fatal(err)
		}
		if receiver.newL1CarrierMonitor() != nil {
			t.Fatal("Core must use its own real block checkpoints from the first receipt")
		}
	} else if scenario != "client-mempool" && !accountImport {
		monitor = receiver.newL1CarrierMonitor()
		if _, err := monitor.establishFirstBaseline(ctx, parent); err != nil {
			t.Fatal(err)
		}
	}
	if err := receiver.persistRGB11SpliceRecipient(record, receiver.status.CurrentWallet, receiver.accountGeneration); err != nil {
		t.Fatal(err)
	}
	catalogHold := rgb11SpliceCatalogKey(record)
	assertCatalogHold := func() {
		t.Helper()
		raw, err := receiver.db.Read(catalogHold)
		expected, encodeErr := json.Marshal(record)
		if err != nil || encodeErr != nil || !bytes.Equal(raw, expected) {
			t.Fatalf("RGB catalog hold is not the exact pending recipient: %v / %v", err, encodeErr)
		}
	}
	assertCatalogHold()
	if !coreMode {
		receiver.cfg.Mode = LIGHT_NODE
	}
	if scenario == "block-missed-ack" {
		// The final RPC returned an error. The sender's normal defer runs
		// without ever saving a formal splicing reservation.
		receiver.finishSpliceOrigin(&SplicingReservation{SplicingDataInDB: SplicingDataInDB{
			ReservationBase: ReservationBase{Id: record.OriginReservation}, ChannelId: record.Channel,
			AssetRecipientBound: true}, SplicingOutput: &TxOutput{OutPointStr: point}})
	} else {
		// A fresh runtime sees the receipt but has no in-process origin.
		receiver.rgbReservationMu.Lock()
		delete(receiver.rgbSpliceOriginFlights, record.OriginReservation)
		receiver.rgbReservationMu.Unlock()
	}
	got, err := chain.Broadcast(witness)
	if err != nil || got != txid {
		t.Fatalf("submit cryptographically verified splice witness: %s %v", got, err)
	}
	accepted, blockRaw := spliceWitnessBlock(t, parent, signed, 27)
	evidence.confirmAt(txid, accepted)
	tip := l1CarrierFixtureTip(accepted, []l1CarrierPoint{parent, accepted}, map[string]string{accepted.Hash: blockRaw})
	status, err := evidence.GetTxStatus(txid)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := exactRGB11SpliceMinedWitness(tip, status, txid)
	if err != nil || !equalSTPBitcoinTx(verified, signed) {
		t.Fatalf("initial pending receipt did not verify its real full block witness: %v", err)
	}
	if scenario == "core-ordinary-rpc-recheck" {
		checkCoreSpliceRPC(t, receiver, evidence, record, signed, pkg, sibling, fundingHistory, accepted, blockRaw, assertCatalogHold)
		return
	}
	if scenario == "core-ordinary-mempool-recheck" {
		checkCoreSpliceMempool(t, receiver, evidence, record, signed, pkg, sibling, fundingHistory, accepted, blockRaw, assertCatalogHold)
		return
	}
	bad, badRaw := l1CarrierFixtureBlockWithTx(t, parent, signed, 29)
	withoutCommitment := l1CarrierFixtureTip(bad, []l1CarrierPoint{parent, bad}, map[string]string{bad.Hash: badRaw})
	status.BlockHash = bad.Hash
	if _, err := exactRGB11SpliceMinedWitness(withoutCommitment, status, txid); !errors.Is(err, ErrRGB11AssetPreservation) {
		t.Fatalf("a pending-view request could rely on txid-only block inclusion: %v", err)
	}
	if strings.HasPrefix(scenario, "client-") || accountImport {
		id := input.OutPoint().Hash.String()
		fundingRaw, err := evidence.GetRawTx(id)
		if err != nil {
			t.Fatal(err)
		}
		fundingStatus, err := evidence.GetTxStatus(id)
		if err != nil {
			t.Fatal(err)
		}
		facts := newSTPRGBReservationEvidence()
		facts.channelID, facts.archiveGeneration = record.Channel, receiver.stpArchive.generation.Load()
		if err := receiver.rememberSTPRGBPaymentWitness(facts, id, &stpRGBPaymentWitness{Tx: fundingRaw, Mined: *fundingStatus}); err != nil {
			t.Fatal(err)
		}
		pendingTip := l1CarrierFixtureTip(accepted, append(slices.Clone(fundingHistory), accepted), map[string]string{accepted.Hash: blockRaw})
		wireRPC := &spliceFallbackRPC{IndexerRPCClient: rpc, e: evidence, tip: pendingTip}
		clients := NewIndexerRPCClientMgr()
		clients.Set(wireRPC)
		receiver.l1IndexerClient = clients
		receiver.rgbManager.evidence = newIndexerBitcoinEvidenceProvider(wireRPC)
		if len(oldInputs) != 0 {
			m := receiver.rgbManager
			m.scopeStates.resumeReconciliations()
			defer m.scopeStates.stopReconciliations()
			before := chain.broadcastCount()
			old, _ := l1CarrierFixtureBlock(t, parent, &wire.OutPoint{Index: 721}, 71)
			coreRequire(t, "store previous tip", m.saveRGB11L1MonitorCheckpoint(&rgb11L1MonitorCheckpoint{
				Version: rgb11L1MonitorCheckpointVersion, Tip: RGB11L1ChainPoint(old),
			}))
			receiver.monitorL1LocalState(ctx, nil)
			receiver.monitorL1LocalState(ctx, nil)
			checkpoint, err := m.loadRGB11L1MonitorCheckpoint()
			if err != nil || checkpoint.Tip != pendingTip.point || m.requireRGB11CurrentL1Branch() != nil ||
				receiver.stpAssets.stpReconciledTip.point != pendingTip.point {
				t.Fatalf("spent history blocked RGB and STP after fork: checkpoint=%+v state=%s err=%v", checkpoint, m.rgb11ScopeState().ReconciliationState, err)
			}
			for _, input := range oldInputs {
				proof, err := m.projectionStore.LoadProof(input, sibling.AssetName)
				if err != nil || proof == nil || proof.Status != "spending" || receiver.utxoLockerL1.confirmedCarrierSpends[input] != 0 {
					t.Fatalf("restored a spent input or inferred its confirmation: %s %v", input, err)
				}
			}
			saved, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
			coreRequire(t, "complete pending splice-out", err)
			done, err := readRGB11SpliceCompletion(saved)
			if err != nil || done.Mined != accepted || !bytes.Equal(done.Witness, witness) || chain.broadcastCount() != before {
				t.Fatalf("splice receipt was not independently settled: %v", err)
			}
			assertRGB11PublicScopeBalance(t, receiver, sibling.AssetName, 10)
			assertRGB11PublicScopeBalance(t, receiver, issued.AssetName, 40)
			return
		}
		if depositFork {
			checkDepositFork(t, receiver, wireRPC, record, deposit, strings.HasSuffix(scenario, "-restart"))
			return
		}
		before := chain.broadcastCount()
		exactBlocks := 1
		if scenario == "client-active-origin" || scenario == "client-unrestored-origin" {
			origin := &SplicingReservation{SplicingDataInDB: SplicingDataInDB{
				ReservationBase: ReservationBase{Id: record.OriginReservation, IsInitiator: true, Status: RS_SPLICINGOUT_BROADCASTED},
				ChannelId:       record.Channel, DestAddr: record.Address, SplicingTx: signed,
				AssetName: &AssetName{AssetName: record.Asset}, AssetRecipientBound: true,
				AssetProofs: map[string][]byte{rgb11wallet.Protocol: record.Package},
			}}
			if scenario == "client-active-origin" {
				origin.Channel = &Channel{}
			}
			if err := SaveReservation(receiver.db, &origin.SplicingDataInDB); err != nil {
				t.Fatal(err)
			}
			receiver.splicingChannelMap = map[int64]*SplicingReservation{record.OriginReservation: origin}
			key := []byte(GetResvKey(RESV_TYPE_SPLICING, record.OriginReservation))
			durable, err := receiver.db.Read(key)
			if err != nil {
				t.Fatal(err)
			}
			receiver.monitorL1LocalState(ctx, nil)
			if scenario == "client-active-origin" {
				if wireRPC.witnesses != 0 {
					t.Fatal("independent worker repeated an active origin's confirmation lookup")
				}
				return
			}
			after, err := receiver.db.Read(key)
			if err != nil || !bytes.Equal(durable, after) {
				t.Fatalf("recipient observation changed the unrestored origin: %v", err)
			}
			exactBlocks = 0 // the unrestored reservation supplied its exact prior signature
		} else if strings.HasPrefix(scenario, "client-expected-") {
			if _, err := receiver.db.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, record.OriginReservation))); !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("fixture must lack the durable A reservation: %v", err)
			}
			expected := signed
			if scenario == "client-expected-mismatch" {
				expected = alternateSpliceWitness(t, wallet, signed, prevout)
			}
			shared, err := receiver.observeClientSpliceReceipt(point, expected)
			if scenario == "client-expected-mismatch" {
				if shared != nil || !errors.Is(err, ErrRGB11AssetPreservation) || wireRPC.witnesses != 1 || wireRPC.blocks != 0 {
					t.Fatalf("different expected Bitcoin witness entered recipient publication: %v", err)
				}
				_, archiveErr := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
				proof, _ := receiver.rgbManager.projectionStore.LoadProof(point, record.Asset)
				if !errors.Is(archiveErr, indexer.ErrKeyNotFound) || proof != nil || !receiver.utxoLockerL1.IsLocked(point) ||
					chain.broadcastCount() != before {
					t.Fatalf("mismatched caller wrote a proof or archive, released custody or broadcast: %v", archiveErr)
				}
				return
			}
			if err != nil || shared == nil {
				t.Fatalf("exact expected witness could not publish without durable A: %v", err)
			}
			exactBlocks = 0
		} else {
			receiver.monitorL1LocalState(ctx, nil)
		}
		if wireRPC.witnesses != 1 || wireRPC.blocks != exactBlocks {
			t.Fatalf("lost-reply recovery must look up only this exact confirmation: witnesses=%d blocks=%d",
				wireRPC.witnesses, wireRPC.blocks)
		}
		saved, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
		if err != nil {
			t.Fatal(err)
		}
		archive, err := readRGB11SpliceCompletion(saved)
		if err != nil || archive.Mined != accepted || !bytes.Equal(archive.Witness, witness) {
			t.Fatalf("recipient did not record the independently verified witness: %+v %v", archive, err)
		}
		if _, err := receiver.db.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, record.OriginReservation))); (scenario != "client-unrestored-origin" &&
			!errors.Is(err, indexer.ErrKeyNotFound)) || chain.broadcastCount() != before {
			t.Fatalf("recipient recovery fabricated or replayed an origin: %v", err)
		}
		if scenario == "client-lost-reply" || scenario == "client-expected-match" || scenario == "client-unrestored-origin" {
			return
		}
		replacementTx := signed.Copy()
		if scenario == "client-mismatch" {
			replacementTx = alternateSpliceWitness(t, wallet, signed, prevout)
		}
		replacementParent := parent
		history := slices.Clone(fundingHistory)
		if scenario == "client-absent" || accountImport {
			// After the old block leaves the best chain, neither its transaction
			// nor its outputs are in the mempool. Keep the published receipt protected.
			replacementParent, _ = l1CarrierFixtureBlock(t, parent, &wire.OutPoint{Index: 654}, 52)
			history = append(history, replacementParent)
			wireRPC.tip = l1CarrierFixtureTip(replacementParent, history, nil)
			evidence.mu.Lock()
			evidence.tip = replacementParent
			evidence.status[txid] = rgb11wallet.BitcoinTxStatus{TxID: txid}
			delete(evidence.raw, txid)
			delete(evidence.spent, input.OutPointStr)
			outputs := make(map[string]*TxOutput)
			for i := range signed.TxOut {
				key := fmt.Sprintf("%s:%d", txid, i)
				outputs[key] = evidence.outputs[key]
				delete(evidence.outputs, key)
			}
			evidence.mu.Unlock()
			if err := receiver.handleRGB11L1MonitorTick(ctx); !errors.Is(err, errL1BranchRecoveryInProgress) ||
				!receiver.utxoLockerL1.IsLocked(point) || receiver.rgbManager.requireRGB11CurrentL1Branch() == nil {
				t.Fatalf("absent transaction must keep the receipt protected on the unresolved fork: %v", err)
			}
			assertCatalogHold()
			if scenario == "client-absent" {
				receiver = reopenSpliceClient(t, receiver, wireRPC, newIndexerBitcoinEvidenceProvider(wireRPC), receiverDB)
			} else {
				if err := receiver.requireRGB11SpliceRecvFrontier(); !errors.Is(err, errL1BranchRecoveryInProgress) {
					t.Fatalf("splice signing preflight did not reject the unresolved fork: %v", err)
				}
				checkpoint, err := receiver.rgbManager.loadRGB11L1MonitorCheckpoint()
				if err != nil || checkpoint.Tip != RGB11L1ChainPoint(accepted) {
					t.Fatalf("absent archived carrier changed the accepted checkpoint: %+v %v", checkpoint, err)
				}
				archived, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
				if err != nil || !bytes.Equal(archived, saved) || chain.broadcastCount() != before {
					t.Fatalf("absent archived carrier changed its receipt or rebroadcast: %v", err)
				}
			}
			evidence.mu.Lock()
			for k, output := range outputs {
				evidence.outputs[k] = output
			}
			evidence.spent[input.OutPointStr] = txid
			evidence.mu.Unlock()
		}
		var assertPending func()
		if scenario == "client-mempool" || accountImport {
			checkpoint, err := receiver.rgbManager.loadRGB11L1MonitorCheckpoint()
			if err != nil || checkpoint.Tip != RGB11L1ChainPoint(accepted) {
				t.Fatalf("original receipt has no accepted scope checkpoint: %+v %v", checkpoint, err)
			}
			assertPending = func() {
				t.Helper()
				proof, err := receiver.rgbManager.projectionStore.LoadProof(point, record.Asset)
				lock := receiver.utxoLockerL1.GetLockedUtxoList()[point]
				if err != nil || proof == nil || proof.Status != "valid" || proof.Confirmations != 0 ||
					rgb11ProofIsAvailable(proof, nil) || lock == nil || lock.Reason != sdkcommon.UtxoLockRGBPending {
					t.Fatalf("fork did not retain the exact pending carrier and custody: %+v %v", proof, err)
				}
				identity, err := rgb11SpliceRecvProofID(proof)
				if err != nil || identity != archive.Allocation {
					t.Fatalf("fork changed the pending allocation identity: %v", err)
				}
				display, err := receiver.GetL1AssetDisplay(record.Address, true)
				if err != nil || display == nil || display.LocalStatus != "known" ||
					!slices.ContainsFunc(display.Assets, func(row L1AssetDisplayRow) bool {
						return row.AssetName == record.Asset && row.AvailableAmount == "0" && row.LockedAmount == "40"
					}) {
					t.Fatalf("wallet did not show the same 40 units locked: %+v %v", display, err)
				}
				points, err := receiver.selectLocalL1Asset(record.Address, &record.Asset, amount, nil)
				if err == nil || len(points) != 0 {
					t.Fatalf("fork allowed selection of the unconfirmed carrier: %v %v", points, err)
				}
				archived, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
				if err != nil || !bytes.Equal(archived, saved) || chain.broadcastCount() != before {
					t.Fatalf("unverified fork changed the archive or rebroadcast: %v", err)
				}
				current, err := receiver.rgbManager.loadRGB11L1MonitorCheckpoint()
				if err != nil || !reflect.DeepEqual(current, checkpoint) ||
					!errors.Is(receiver.rgbManager.requireRGB11CurrentL1Branch(), errL1BranchRecoveryInProgress) {
					t.Fatalf("unverified fork advanced the scope or opened signing: %+v %v", current, err)
				}
				assertCatalogHold()
			}
			tickPending := func() {
				t.Helper()
				requests := wireRPC.witnesses
				receiver.monitorL1LocalState(ctx, nil)
				if wireRPC.witnesses <= requests || wireRPC.blocks != exactBlocks {
					t.Fatal("scope fork did not use paired evidence without scanning blocks")
				}
				assertPending()
			}
			if !accountImport {
				replacementParent, _ = l1CarrierFixtureBlock(t, parent, &wire.OutPoint{Index: 654}, 52)
				history = append(history, replacementParent)
				wireRPC.tip = l1CarrierFixtureTip(replacementParent, history, nil)
			}
			evidence.mu.Lock()
			evidence.tip = replacementParent
			evidence.status[txid] = rgb11wallet.BitcoinTxStatus{TxID: txid, InMempool: true}
			if accountImport {
				evidence.raw[txid] = witness // the same signed transaction returns to the mempool without broadcasting
			}
			evidence.mu.Unlock()
			tickPending()
			if scenario == "client-mempool" {
				receiver = reopenSpliceClient(t, receiver, wireRPC, newIndexerBitcoinEvidenceProvider(wireRPC), receiverDB)
				receiver.rgbManager.scopeStates.stopReconciliations()
				tickPending()

				alternate := alternateSpliceWitness(t, wallet, signed, prevout)
				var alternateRaw bytes.Buffer
				if err := alternate.Serialize(&alternateRaw); err != nil || alternate.TxID() != txid || bytes.Equal(alternateRaw.Bytes(), witness) {
					t.Fatalf("fixture needs a different valid full witness for the same txid: %v", err)
				}
				alternateBlock, rawBlock := spliceWitnessBlock(t, replacementParent, alternate, 46)
				evidence.confirmAt(txid, alternateBlock)
				evidence.mu.Lock()
				evidence.raw[txid] = alternateRaw.Bytes()
				evidence.mu.Unlock()
				wireRPC.tip = l1CarrierFixtureTip(alternateBlock, append(history, alternateBlock),
					map[string]string{alternateBlock.Hash: rawBlock})
				tickPending()
			}
		}
		replacement, replacementRaw := spliceWitnessBlock(t, replacementParent, replacementTx, 47)
		var rawReplacement bytes.Buffer
		if err := replacementTx.Serialize(&rawReplacement); err != nil {
			t.Fatal(err)
		}
		evidence.confirmAt(txid, replacement)
		evidence.mu.Lock()
		evidence.raw[txid] = rawReplacement.Bytes()
		evidence.mu.Unlock()
		wireRPC.tip = l1CarrierFixtureTip(replacement, append(history, replacement),
			map[string]string{replacement.Hash: replacementRaw})
		if accountImport {
			if scenario == "compensated" {
				checkSpliceImportRollback(t, receiver, record, issued.ContractID)
			} else {
				importSpliceAccount(t, receiver, record)
			}
			// The new block is visible, but account import cannot adopt its
			// confirmation. The scope's independent paired observer must run.
			assertPending()
		}
		pairedBefore := wireRPC.witnesses
		proof, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
		if err != nil {
			t.Fatal(err)
		}
		var done bool
		if scenario == "client-absent" || scenario == "client-mempool" || accountImport {
			// Publishing the re-anchored proof invalidates the previous pass's
			// snapshot. The next normal tick must acknowledge the new branch.
			for range 2 {
				receiver.monitorL1LocalState(ctx, nil)
			}
			available, _, err := receiver.GetAssetAmountForJS(record.Address, record.Asset.String())
			if err != nil || available == nil || available.Int64() != 40 || chain.broadcastCount() != before {
				t.Fatalf("monitor did not restore the exact re-mined allocation: %v, %v", available, err)
			}
			if scenario == "client-mempool" || accountImport {
				checkpoint, err := receiver.rgbManager.loadRGB11L1MonitorCheckpoint()
				points, selectErr := receiver.selectLocalL1Asset(record.Address, &record.Asset, amount, nil)
				if err != nil || checkpoint.Tip != RGB11L1ChainPoint(replacement) ||
					receiver.rgbManager.requireRGB11CurrentL1Branch() != nil ||
					selectErr != nil || !slices.Equal(points, []string{point}) || wireRPC.blocks != exactBlocks {
					t.Fatalf("scope did not acknowledge the exact re-mined carrier: checkpoint=%+v err=%v selection=%v %v", checkpoint, err, points, selectErr)
				}
			}
			if accountImport {
				lock, lockErr := receiver.utxoLockerL1.readRGB11LockRow(point)
				if wireRPC.witnesses <= pairedBefore || lockErr != nil || lock == nil || lock.Reason != sdkcommon.UtxoLockRGB ||
					!reflect.DeepEqual(lock, receiver.utxoLockerL1.GetLockedUtxoList()[point]) {
					t.Fatalf("paired re-mining did not restore the exact confirmed carrier lock: %v", lockErr)
				}
			}
			done = true
		} else {
			done, err = receiver.rgbManager.refreshClientSpliceAnchor(ctx, wireRPC.tip.point, wireRPC.tip.hashAt, proof, archive)
		}
		if scenario == "client-mismatch" {
			if done || !errors.Is(err, ErrRGB11AssetPreservation) {
				t.Fatalf("different full witness recredited the archive: %t %v", done, err)
			}
			return
		}
		if err != nil || !done {
			t.Fatalf("same witness did not recover in a replacement block: %t %v", done, err)
		}
		current, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
		if err != nil {
			t.Fatal(err)
		}
		reanchored, err := readRGB11SpliceCompletion(current)
		if err != nil || reanchored.Mined != replacement || reanchored.Allocation != archive.Allocation ||
			!bytes.Equal(reanchored.Receipt, archive.Receipt) || !bytes.Equal(reanchored.Witness, witness) {
			t.Fatalf("the re-mined receipt did not preserve its original witness: %+v %v", reanchored, err)
		}
		if scenario == "client-mempool" || accountImport {
			expected := *archive
			expected.Mined = replacement
			if !reflect.DeepEqual(reanchored, &expected) {
				t.Fatal("scope reconciliation changed more than the archive anchor")
			}
		}
		if scenario == "import" {
			beforeReads := evidence.readTxCount()
			if _, err := receiver.db.Read(catalogHold); err == nil {
				if _, queued := receiver.rgbSpliceEndJobs.Load(point); !queued {
					t.Fatal("the re-anchored recipient neither retired nor requeued its durable End")
				}
				receiver.retrySpliceHoldEnds()
			} else if !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatal(err)
			}
			for _, key := range [][]byte{catalogHold, rgb11SpliceOriginEndKey(point)} {
				if _, err := receiver.db.Read(key); !errors.Is(err, indexer.ErrKeyNotFound) {
					t.Fatalf("confirmed receipt did not retire its durable End and catalog hold: %v", err)
				}
			}
			if evidence.readTxCount() != beforeReads || chain.broadcastCount() != before {
				t.Fatal("retiring the settled import repeated a Bitcoin request or broadcast")
			}
		}
		if scenario == "client-absent" || scenario == "client-mempool" {
			checkColdSpliceEnd(t, receiver, record, receiverDB, evidence, assertCatalogHold, current, before)
		}
		return
	}
	effects := l1CarrierEffects{apply: receiver.CheckL1Block, rewind: receiver.RewindL1State,
		spliceRecipients: receiver.utxoLockerL1.rgb11SpliceRecipientPoints}
	if normalBlock {
		// The ACK can be lost before the ordinary reservation is saved.
		origin := &SplicingDataInDB{ReservationBase: ReservationBase{
			Id: record.OriginReservation, IsInitiator: true, Status: RS_SPLICINGOUT_BROADCASTED},
			ChannelId: record.Channel, DestAddr: record.Address, SplicingTx: signed,
			AssetRecipientBound: true, AssetProofs: map[string][]byte{rgb11wallet.Protocol: packageBytes}}
		if scenario != "block-missed-ack" {
			if err := SaveReservation(receiver.db, origin); err != nil {
				t.Fatal(err)
			}
		}
		if scenario != "block-no-history" {
			// This is the original verified admission archive key. Use the
			// genuine issued input's actual mined transaction in the fixture.
			id := input.OutPoint().Hash.String()
			raw, err := evidence.GetRawTx(id)
			if err != nil {
				t.Fatal(err)
			}
			mined, err := evidence.GetTxStatus(id)
			if err != nil {
				t.Fatal(err)
			}
			facts := newSTPRGBReservationEvidence()
			facts.channelID, facts.archiveGeneration = record.Channel, receiver.stpArchive.generation.Load()
			if err := receiver.rememberSTPRGBPaymentWitness(facts, id, &stpRGBPaymentWitness{Tx: raw, Mined: *mined}); err != nil {
				t.Fatal(err)
			}
		}
		reads, sends := evidence.readTxCount(), chain.broadcastCount()
		if coreMode {
			applyCoreSpliceBlock(t, receiver, accepted, blockRaw)
		} else {
			if _, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point)); !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("fixture should start with only its signed origin and pending receipt: %v", err)
			}
			tip := l1CarrierFixtureTip(accepted, append(slices.Clone(fundingHistory), accepted), map[string]string{accepted.Hash: blockRaw})
			rpc := &spliceFallbackRPC{IndexerRPCClient: rpc, e: evidence, tip: tip}
			indexers := NewIndexerRPCClientMgr()
			indexers.Set(rpc)
			receiver.l1IndexerClient = indexers
			shared, err := receiver.observeClientSpliceReceipt(point, nil)
			expectedBlocks := 0
			if scenario == "block-missed-ack" {
				expectedBlocks = 1 // no saved signed origin: authenticate the confirmed witness in its block
			}
			if (scenario == "block-no-history") != (err != nil) || (err == nil && shared == nil) ||
				rpc.witnesses != 1 || rpc.blocks != expectedBlocks {
				t.Fatalf("unexpected receipt evidence: %v witnesses=%d blocks=%d",
					err, rpc.witnesses, rpc.blocks)
			}
			if scenario == "block-missed-ack" {
				since := rpc.read
				if err := receiver.reconcileRGB11SpliceRecipients(ctx, nil); err != nil || rpc.read != since {
					t.Fatalf("completed recovery queried that recipient again: %v reads=%d→%d", err, since, rpc.read)
				}
			}
		}
		proof, proofErr := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
		stored, archiveErr := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
		if scenario == "block-no-history" {
			if !errors.Is(archiveErr, indexer.ErrKeyNotFound) || proof != nil ||
				!receiver.utxoLockerL1.IsLocked(point) {
				t.Fatalf("missing immutable history must stay protected, not received: %v %v", proofErr, archiveErr)
			}
		} else {
			done, err := readRGB11SpliceCompletion(stored)
			if archiveErr != nil || err != nil || done.Mined != accepted || !bytes.Equal(done.Witness, witness) ||
				proofErr != nil || !rgb11ProofIsAvailable(proof, nil) {
				t.Fatalf("exact original block did not project and archive the same full witness: %+v / %v / %v / %v", proof, proofErr, archiveErr, err)
			}
			if row := receiver.utxoLockerL1.GetLockedUtxoList()[point]; row == nil || row.Value != signed.TxOut[1].Value {
				t.Fatal("first ordinary splice lock must retain the exact accepted Bitcoin output value")
			}
		}
		if (coreMode && evidence.readTxCount() != reads) || chain.broadcastCount() != sends {
			t.Fatal("the accepted block path repeated a transaction read or broadcast")
		}
		if scenario == "block-missed-ack" {
			for _, key := range [][]byte{catalogHold, []byte(GetResvKey(RESV_TYPE_SPLICING, origin.Id))} {
				if _, err := receiver.db.Read(key); !errors.Is(err, indexer.ErrKeyNotFound) {
					t.Fatalf("missed ACK left a catalog hold or fabricated a sender reservation at %s: %v", key, err)
				}
			}
		} else {
			assertCatalogHold() // the normal origin still owns retirement
		}
		return
	}
	importCtx := ctx
	if coreMode {
		applyCoreSpliceBlock(t, receiver, accepted, blockRaw)
		frontier := &rgb11RecoveryFrontier{epoch: receiver.l1CarrierReorgEpoch.Load(), observation: accepted,
			requireExactTip: true, requireMined: &accepted, minedRecipientPoint: point, minedWitness: signed.WitnessHash().String()}
		importCtx = context.WithValue(ctx, rgb11SpliceRecipientFrontierKey{}, frontier)
	} else if ready, err := monitor.consume(ctx, tip, true, effects); err != nil || !ready ||
		monitor.cursor.last() != accepted || monitor.cursor.SpliceRecipients[point] != accepted {
		t.Fatalf("exact signed recipient transaction must be durably consumed before archival: %v", err)
	}
	if _, err := receiver.rgbManager.importObservedRGB11ChannelTransferAttempt(importCtx, signed, pkg, point); err != nil {
		t.Fatalf("actual splice recipient proof import: %v", err)
	}
	claim, err := receiver.db.Read(rgb11SpliceRecipientKey(point))
	if err != nil {
		t.Fatal(err)
	}
	frontier := &rgb11RecoveryFrontier{epoch: receiver.l1CarrierReorgEpoch.Load(), observation: accepted,
		requireExactTip: true, requireMined: &accepted, minedRecipientPoint: point, minedWitness: signed.WitnessHash().String()}
	if !coreMode {
		status, err := evidence.GetTxStatus(signed.TxID())
		if err != nil {
			t.Fatal(err)
		}
		frontier.spliceEvidence = newRGB11CandidateEvidence(evidence)
		frontier.spliceEvidence.statuses[signed.TxID()] = status
	}
	if scenario == "interleave" {
		// B sees no End, then A really persists End while the B
		// archive is still absent. Use independent Managers and the same
		// underlying store, so their RAM locks cannot serialize the two.
		receiverDB := receiver.db
		origin := &Manager{db: receiverDB, rgbSpliceOriginFlights: map[int64]rgbSpliceOriginFlight{
			record.OriginReservation: {channel: record.Channel, point: point},
		}}
		hook := &spliceEndReadDB{KVDB: receiverDB, key: rgb11SpliceOriginEndKey(point)}
		hook.afterMiss = func() {
			origin.finishSpliceOrigin(&SplicingReservation{SplicingDataInDB: SplicingDataInDB{
				ReservationBase: ReservationBase{Id: record.OriginReservation, IsInitiator: true},
				ChannelId:       record.Channel, AssetRecipientBound: true,
			}, SplicingOutput: &TxOutput{OutPointStr: point}})
			if end, err := receiverDB.Read(hook.key); err != nil || len(end) != sha256.Size {
				t.Fatalf("A did not post the exact End while B was between read and commit: %v", err)
			}
			if _, err := receiverDB.Read(rgb11SpliceRecipientCompleteKey(point)); !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("B already archived before the intended interleave: %v", err)
			}
		}
		receiver.db = hook
		defer func() { receiver.db = receiverDB }()
		if err := receiver.completeRGB11SpliceRecipient(receiver.rgbManager, record, claim, signed, frontier); err != nil {
			t.Fatalf("finish real B while A's independent End races local persistence: %v", err)
		}
		if hook.afterMiss != nil {
			t.Fatal("fixture never intercepted B's actual missing End preflight")
		}
		for _, key := range [][]byte{catalogHold, rgb11SpliceOriginEndKey(point)} {
			if _, err := receiverDB.Read(key); !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("last publisher failed to retire the exact hold and End: %v", err)
			}
		}
		if _, err := receiverDB.Read(rgb11SpliceRecipientCompleteKey(point)); err != nil {
			t.Fatalf("A/B hold retirement removed B's genuine archive: %v", err)
		}
		if _, err := receiverDB.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, record.OriginReservation))); !errors.Is(err, indexer.ErrKeyNotFound) {
			t.Fatalf("A/B hold retirement invented an A journal: %v", err)
		}
		return
	}
	if err := receiver.completeRGB11SpliceRecipient(receiver.rgbManager, record, claim, signed, frontier); err != nil {
		t.Fatalf("persist the genuine signed STP recipient archive: %v", err)
	}
	assertCatalogHold() // B is durable before A's final reservation write.
	if _, err := receiver.db.Read(rgb11SpliceRecipientKey(point)); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("a confirmed browser receipt with missing A must archive, not keep querying BTC: %v", err)
	}
	before, _, err := receiver.GetAssetAmountForJS(recipient.GetAddress(), issued.AssetName.String())
	if err != nil || before == nil || before.String() != "40" {
		t.Fatalf("exact independently confirmed B must be available without A: %v %v", before, err)
	}
	saved, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
	if err != nil {
		t.Fatal(err)
	}
	archive, err := readRGB11SpliceCompletion(saved)
	if err != nil {
		t.Fatal(err)
	}
	identity := archive.Allocation
	broadcasts := chain.broadcastCount()
	chain.mu.Lock()
	chain.status[txid] = rgb11wallet.BitcoinTxStatus{TxID: txid, InMempool: true}
	chain.mu.Unlock()
	// Changing the fixture status emits no chain event. Supply the archived
	// outpoint that the splice observer would select for this refresh.
	observed := context.WithValue(ctx, rgb11SplicePointKey{}, point)
	if _, err := receiver.rgbManager.RefreshRGB11State(observed); err != nil {
		t.Fatalf("same actual signed witness must remain recognized: %v", err)
	}
	pending, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
	if err != nil || pending == nil || pending.Status != "valid" || pending.Confirmations != 0 ||
		rgb11ProofIsAvailable(pending, nil) || !receiver.utxoLockerL1.IsLocked(point) {
		t.Fatalf("same proof must be pending, nonspendable and protected: %+v %v", pending, err)
	}
	// The wallet/PWA's actual local balance DTO must still show B's known
	// amount, with none available. Unknown public balance does not erase it.
	display, err := receiver.GetL1AssetDisplay(recipient.GetAddress(), true)
	foundPending := false
	if err == nil && display != nil && display.LocalStatus == "known" {
		for _, row := range display.Assets {
			if row.AssetName == issued.AssetName && row.AvailableAmount == "0" && row.LockedAmount == "40" {
				foundPending = true
			}
		}
	}
	if !foundPending {
		t.Fatalf("the actual wallet display hid or made available the pending receipt: %+v %v", display, err)
	}
	pendingID, err := rgb11SpliceRecvProofID(pending)
	if err != nil || pendingID != identity {
		t.Fatalf("observing mempool changed the authenticated allocation, not just the phase: %v", err)
	}
	// A second Schnorr nonce gives a different *valid* signed Bitcoin
	// witness for the same transaction ID, outputs and RGB commitment.
	otherWitness := alternateSpliceWitness(t, wallet, signed, prevout)
	var mutated bytes.Buffer
	if otherWitness.TxID() != txid || otherWitness.Serialize(&mutated) != nil || bytes.Equal(witness, mutated.Bytes()) {
		t.Fatal("fixture failed to isolate different witness bytes under the same txid")
	}
	mempool := &rgb11wallet.BitcoinTxStatus{TxID: txid, InMempool: true}
	if recognized, err := receiver.rgbManager.verifyRGB11ArchivedSpliceWitness(pending, witness, mempool); err != nil || !recognized {
		t.Fatalf("positive scoped archived receipt was not recognized: %v", err)
	}
	if recognized, err := receiver.rgbManager.verifyRGB11ArchivedSpliceWitness(pending, mutated.Bytes(), mempool); recognized ||
		!errors.Is(err, ErrRGB11AssetPreservation) {
		t.Fatalf("a different signed witness must not be recognized as the same receipt: %v", err)
	}
	// Force the production projection resolver against independently
	// confirmed raw replacement bytes. An exact TxID/Opout and the old
	// confirmed receipt must not promote B when the signed bytes differ.
	walletID, err := receiver.rgbManager.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := receiver.rgbManager.readRGB11Local(walletID)
	if err != nil {
		t.Fatal(err)
	}
	chain.mu.Lock()
	chain.raw[txid] = mutated.Bytes()
	chain.status[txid] = rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true, Confirmations: 3,
		BlockHeight: accepted.Height, BlockHash: accepted.Hash}
	chain.mu.Unlock()
	forced := context.WithValue(ctx, rgb11RecoveryAnchorKey{}, RGB11L1ChainPoint(accepted))
	if _, err := receiver.rgbManager.resolveRGB11RecoveryProjection(forced, snapshot); !errors.Is(err, ErrRGB11AssetPreservation) {
		t.Fatalf("confirmed different raw witness passed the real forced resolver: %v", err)
	}
	kept, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
	if err != nil || kept == nil || kept.Confirmations != 0 || !receiver.utxoLockerL1.IsLocked(point) {
		t.Fatalf("forced rejection bypassed prior pending custody: %+v %v", kept, err)
	}
	chain.mu.Lock()
	chain.raw[txid] = witness
	chain.mu.Unlock()
	for _, unrelated := range []*rgb11wallet.BitcoinTxStatus{
		{TxID: txid}, // explicit absence even if a stale raw response retains it
		{TxID: strings.Repeat("a", 64), InMempool: true}, // replaced by another transaction
	} {
		if recognized, err := receiver.rgbManager.verifyRGB11ArchivedSpliceWitness(pending, witness, unrelated); err != nil || recognized {
			t.Fatalf("absent/replaced transaction was recognized by this path: %+v %v", unrelated, err)
		}
	}
	evidence.confirmAt(txid, accepted)
	if _, err := receiver.rgbManager.RefreshRGB11State(ctx); err != nil {
		t.Fatalf("re-confirm the original witness without sending it again: %v", err)
	}
	reconfirmed, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
	if err != nil || !rgb11ProofIsAvailable(reconfirmed, nil) || chain.broadcastCount() != broadcasts {
		t.Fatalf("original receipt did not become available again, or was broadcast again: %+v %v", reconfirmed, err)
	}
	failClose := errors.New("originating reservation write failed")
	if err := receiver.verifyRGB11SpliceCompletion(record, archive, func(indexer.WriteBatch) error { return failClose }); !errors.Is(err, failClose) {
		t.Fatalf("failed A terminal must not retire receiving obligation: %v", err)
	}
	assertCatalogHold()
	// A forced pass may see the original tx in mempool or genuinely
	// absent (no raw bytes and its input restored), and finish the Fork
	// latch before the later ordinary miner includes the same nonce.
	absent := scenario == "mismatch" || coreMode
	forkOnly, forkRaw := l1CarrierFixtureBlock(t, parent, &wire.OutPoint{Index: 654}, 52)
	oldTip := accepted
	if longCore {
		var oldRaw string
		oldTip, oldRaw = l1CarrierFixtureBlock(t, accepted, &wire.OutPoint{Index: 655}, 53)
		applyCoreSpliceBlock(t, receiver, oldTip, oldRaw)
	}
	savedOutputs := make(map[string]*TxOutput)
	evidence.mu.Lock()
	evidence.status[txid] = rgb11wallet.BitcoinTxStatus{TxID: txid, InMempool: !absent}
	if scenario == "core-stale" {
		evidence.status[txid] = rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true, Confirmations: 3, BlockHeight: accepted.Height, BlockHash: accepted.Hash}
	} else if absent {
		evidence.absentSplice = point
		delete(evidence.raw, txid)
		delete(evidence.spent, input.OutPointStr)
		for i := range signed.TxOut {
			p := fmt.Sprintf("%s:%d", txid, i)
			savedOutputs[p] = evidence.outputs[p]
			delete(evidence.outputs, p)
		}
	}
	evidence.mu.Unlock()
	branch := append(append([]l1CarrierPoint(nil), fundingHistory...), forkOnly)
	rawBlocks := map[string]string{forkOnly.Hash: forkRaw}
	forkProgress, conflict := forkOnly, forkOnly
	if longCore {
		for i := 0; i < coreSpliceFixtureWindow; i++ {
			next, raw := l1CarrierFixtureBlock(t, forkProgress, &wire.OutPoint{Index: uint32(800 + i)}, uint32(210+i))
			forkProgress = next
			if i == 0 {
				conflict = next
			}
			branch = append(branch, next)
			rawBlocks[next.Hash] = raw
		}
	}
	evidence.mu.Lock()
	evidence.tip = forkProgress
	evidence.mu.Unlock()
	forkTip := l1CarrierFixtureTip(forkProgress, branch, rawBlocks)
	if coreMode {
		if err := receiver.BeginL1BranchRecovery(int(oldTip.Height), oldTip.Hash, conflict.Hash); err != nil {
			t.Fatal(err)
		}
		if err := receiver.RewindL1State(parent.Height); err != nil {
			t.Fatal(err)
		}
		if err := receiver.SaveL1BranchRollback(int(parent.Height), parent.Hash, coreSpliceFixtureWindow); err != nil {
			t.Fatal(err)
		}
		if longCore {
			watch, err := receiver.readCoreSpliceTrack(point)
			if err != nil || watch.Original != accepted || watch.Replaced || watch.Mined.valid() {
				t.Fatalf("rewind must stage only the exact old receipt, not fabricate replacement: %+v %v", watch, err)
			}
		}
		for _, block := range branch {
			if block.Height > parent.Height {
				applyCoreSpliceBlock(t, receiver, block, rawBlocks[block.Hash])
			}
		}
		if longCore {
			watch, err := receiver.readCoreSpliceTrack(point)
			if err != nil || !watch.Replaced || receiver.status.BlockHashMapL1[int(accepted.Height)] != "" {
				t.Fatalf("Core did not retain exact verified displacement after pruning H: %+v %v", watch, err)
			}
		}
		coreFork, coreTip := receiver.coreL1BranchState()
		if !coreFork.readyAt(coreTip) {
			t.Fatal("true Core fork never reached its replacement checkpoint")
		}
		ancestor := RGB11L1ChainPoint(parent)
		forced := &RGB11L1ReorgEvent{
			OldTip: RGB11L1ChainPoint(oldTip), NewTip: forkTip.point, CommonAncestor: &ancestor,
		}
		if err := receiver.rgbManager.handleL1MonitorTick(ctx, forkTip.point, forkTip.hashAt, forced); err != nil {
			t.Fatalf("displaced absent B must not prevent genuine Core branch recovery: %v", err)
		}
		if err := receiver.acknowledgeCoreL1Branch(coreFork, coreTip); err != nil {
			t.Fatal(err)
		}
		if current, _ := receiver.coreL1BranchState(); current != nil || receiver.newL1CarrierMonitor() != nil {
			t.Fatal("Core fork did not finish on the actual consumer")
		}
		for _, fault := range receiver.rgbManager.rgb11ScopeState().ProofFaults {
			if fault.OutPoint == point {
				t.Fatal("real absent archived B was incorrectly labeled damaged")
			}
		}
	} else {
		monitor = receiver.newL1CarrierMonitor()
		if err := monitor.load(); err != nil {
			t.Fatal(err)
		}
		if ready, err := monitor.consume(ctx, forkTip, true, effects); err != nil || !ready || monitor.forkHint() == nil {
			t.Fatalf("consume a real replacement branch before re-mining: %t %v", ready, err)
		}
		if err := receiver.reconcileRGB11AtTip(ctx, forkTip, monitor.forkHint()); err != nil {
			t.Fatalf("forced pending reconciliation of the original signed witness: %v", err)
		}
		if scenario != "uncommitted" {
			if err := monitor.acknowledgeFork(); err != nil {
				t.Fatal(err)
			}
			if monitor.forkHint() != nil {
				t.Fatal("client forced phase left the fork pending")
			}
		}
		if !monitor.cursor.SpliceRecipientRechecks[point] {
			t.Fatal("client forced phase lost the exact displaced receipt")
		}
	}
	pending, err = receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
	if err != nil || pending == nil || rgb11ProofIsAvailable(pending, nil) {
		t.Fatalf("forced phase cannot credit the old B: %+v %v", pending, err)
	}
	if scenario == "core-stale" {
		if pending.Status != "valid" || pending.Confirmations != 0 || !receiver.utxoLockerL1.IsLocked(point) {
			t.Fatalf("stale old positive status/raw/UTXO recredited B on the new local branch: %+v", pending)
		}
		available, _, err := receiver.GetAssetAmountForJS(recipient.GetAddress(), sibling.AssetName.String())
		if err != nil || available == nil || available.String() != "13" {
			t.Fatalf("stale archived B blocked its healthy sibling: %v %v", available, err)
		}
		assertCatalogHold()
		return
	}
	if absent {
		ordinaryWork, err := receiver.rgbManager.hasPendingRGB11ChainReconciliation()
		if err != nil || ordinaryWork || pending.Status != "orphaned" || (monitor != nil && len(monitor.spliceRefreshes) != 0) {
			t.Fatalf("genuine absence must be orphaned, not an ordinary pending poll: B=%+v pending=%t err=%v", pending, ordinaryWork, err)
		}
	}

	// The same TxID can have different independently valid Schnorr
	// bytes. The read-only indexer's scalar raw response deliberately
	// remains original in both cases. Only the already-consumed BTC block
	// can authenticate what actually mined.
	minedWitness := signed
	if scenario == "mismatch" || scenario == "core-alternate" {
		minedWitness = otherWitness
	}
	replacement, replacementRaw := spliceWitnessBlock(t, forkProgress, minedWitness, 63)
	wantWitness := minedWitness.WitnessHash().String()
	var pendingLocks map[string]*LockedUtxo
	if scenario == "uncommitted" {
		pendingLocks = receiver.utxoLockerL1.GetLockedUtxoList()
		corruptPoint, corruptRaw := l1CarrierFixtureBlockWithTx(t, forkProgress, minedWitness, 64)
		broken := l1CarrierFixtureTip(corruptPoint, append(slices.Clone(branch), corruptPoint), map[string]string{corruptPoint.Hash: corruptRaw})
		called := 0
		intercept := effects
		intercept.apply = func(_ context.Context, _ []*btcutil.Tx, _ ...int64) error {
			called++
			return fmt.Errorf("malformed exact block reached Locker effects")
		}
		ready, err := monitor.consume(ctx, broken, true, intercept)
		if err == nil || !strings.Contains(err.Error(), "witness commitment") || ready || called != 0 ||
			monitor.cursor.last() != forkProgress || monitor.cursor.Pending == nil || *monitor.cursor.Pending != corruptPoint ||
			!monitor.cursor.SpliceRecipientRechecks[point] {
			t.Fatalf("missing BIP141 commitment did not keep the exact block unapplied: %t %v, calls=%d", ready, err, called)
		}
		old, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
		if err != nil || !bytes.Equal(old, saved) || chain.broadcastCount() != broadcasts {
			t.Fatalf("malformed scoped block changed the authenticated receipt or resubmitted a transaction: %v", err)
		}
		proof, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
		if err != nil || !reflect.DeepEqual(proof, pending) ||
			!reflect.DeepEqual(pendingLocks, receiver.utxoLockerL1.GetLockedUtxoList()) {
			t.Fatalf("malformed block changed the pending proof or original locks: %v", err)
		}
		assertCatalogHold()
		// Now consume the real authenticated replacement using the ordinary
		// existing pending-block branch handling. No manual cursor repair.
	}
	tail := replacement
	branch = append(branch, replacement)
	rawBlocks[replacement.Hash] = replacementRaw
	catchup := l1CarrierHistorySize
	if longCore {
		catchup = coreSpliceFixtureWindow + 2
	}
	for i := 0; i < catchup; i++ {
		next, raw := l1CarrierFixtureBlock(t, tail, &wire.OutPoint{Index: uint32(1000 + i)}, uint32(80+i))
		tail = next
		branch = append(branch, tail)
		rawBlocks[tail.Hash] = raw
	}
	if absent {
		evidence.mu.Lock()
		evidence.absentSplice = ""
		evidence.raw[txid] = bytes.Clone(witness) // stale original scalar reply in the mismatch control
		evidence.spent[input.OutPointStr] = txid
		for p, output := range savedOutputs {
			evidence.outputs[p] = output
		}
		evidence.mu.Unlock()
	}
	evidence.confirmAt(txid, replacement)
	evidence.mu.Lock()
	evidence.tip = tail
	evidence.mu.Unlock()
	replacementTip := l1CarrierFixtureTip(tail, branch, rawBlocks)
	if coreMode {
		for _, mined := range branch {
			if mined.Height > forkProgress.Height {
				applyCoreSpliceBlock(t, receiver, mined, rawBlocks[mined.Hash])
			}
		}
	} else {
		for i := 0; i < len(branch); i++ {
			ready, err := monitor.consume(ctx, replacementTip, true, effects)
			if err != nil {
				t.Fatal(err)
			}
			if ready {
				break
			}
		}
		if scenario == "uncommitted" {
			// Reload what consume persisted. Block application records the
			// authenticated witness; only scope reconciliation may credit B.
			durable := receiver.newL1CarrierMonitor()
			err := durable.load()
			if err != nil || durable.cursor == nil || durable.cursor.last() != tail ||
				durable.cursor.Pending != nil || durable.forkHint() == nil ||
				durable.cursor.Blocks[0].Height <= replacement.Height ||
				durable.cursor.SpliceRecipients[point] != replacement ||
				durable.cursor.SpliceRecipientWitnesses[point] != wantWitness {
				t.Fatalf("catchup lost the authenticated H' in the durable cursor: %+v %v", durable.cursor, err)
			}
			old, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
			proof, proofErr := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
			if err != nil || !bytes.Equal(old, saved) || proofErr != nil || !reflect.DeepEqual(proof, pending) ||
				!reflect.DeepEqual(pendingLocks, receiver.utxoLockerL1.GetLockedUtxoList()) || chain.broadcastCount() != broadcasts {
				t.Fatalf("block consumption credited or unlocked B before scope reconciliation: %v %v", err, proofErr)
			}
			assertCatalogHold()
			return
		}
		if monitor.forkHint() != nil || monitor.cursor.last() != tail || monitor.cursor.Blocks[0].Height <= replacement.Height ||
			monitor.cursor.SpliceRecipients[point] != replacement ||
			monitor.cursor.SpliceRecipientWitnesses[point] != wantWitness {
			t.Fatalf("local consumer did not retain the authenticated full H' witness across catchup: %+v", monitor.cursor)
		}
	}
	assertCatalogHold()
	if coreMode {
		if longCore {
			if receiver.status.BlockHashMapL1[int(replacement.Height)] != "" {
				t.Fatal("fixture did not prune the actual new inclusion, H′")
			}
			watch, err := receiver.readCoreSpliceTrack(point)
			if err != nil || watch.Mined != replacement || watch.MinedWTx != wantWitness {
				t.Fatalf("Core status did not atomically retain real BIP141 witness across replay: %+v %v", watch, err)
			}
			selectID := receiver.status.CurrentWallet
			if err := receiver.db.Close(); err != nil {
				t.Fatal(err)
			}
			receiver.db = nil
			remote, ok := receiver.http.(*rgb11MemoryDKVSHTTP)
			if !ok {
				t.Fatal("reopening requires the original synthetic DKVS endpoint")
			}
			receiver = newRGB11FlowManagerAt(t, recipient, rpc, evidence, selectID, receiverDB, accountGroupUnprepared)
			// The minimal constructor bypasses Manager.initDB; recover the
			// persisted Locker claims before observing the reopened wallet.
			if err := receiver.utxoLockerL1.Init(); err != nil {
				t.Fatal(err)
			}
			prepareInactiveRGBGroup(t, receiver, remote, true)
			receiver.status = LoadStatusFromDB(receiver.db)
			receiver.cfg.Mode = SERVER_NODE
			receiver.rgbManager.scopeStates.stopReconciliations()
			if _, err := receiver.db.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, record.OriginReservation))); !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("exact B must have no loaded/persisted A operation in this fixture: %v", err)
			}
			replacementTip.blockAt = func(string) (string, error) {
				t.Fatal("positive Core receipt would have downloaded a block already applied")
				return "", nil
			}
		}
		_, coreTip := receiver.coreL1BranchState()
		if coreTip != tail {
			t.Fatalf("Core did not actually ACK exact tip %s", tail)
		}
		siblingKey := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, sibling.OutPoints[0]))
		siblingBefore, err := receiver.db.Read(siblingKey)
		if err != nil {
			t.Fatal(err)
		}
		faultKey := []byte("rgb11-" + receiver.rgbManager.rgb11ScopeKey() + "-proof-" +
			unrelated.OutPoints[0] + "-" + unrelated.AssetName.String())
		if _, err := receiver.db.Read(faultKey); err != nil {
			t.Fatal(err)
		}
		damage := []byte{0xff, 0, 0xff}
		if err := receiver.db.Write(faultKey, damage); err != nil {
			t.Fatal(err)
		}
		switch {
		case scenario == "core-alternate":
			before := evidence.readTxCount()
			protectedBefore := receiver.utxoLockerL1.IsLocked(point)
			if err := receiver.refreshCoreSpliceTracks(ctx, replacementTip); err != nil || evidence.readTxCount() != before {
				t.Fatalf("alternate branch witness should not schedule receipt evidence IO: %v", err)
			}
			proof, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
			if err != nil || proof == nil || rgb11ProofIsAvailable(proof, nil) {
				t.Fatalf("stale provider raw credited a genuinely different mined witness: %+v %v", proof, err)
			}
			spent, unavailable := receiver.utxoLockerL1.l1InputState(point)
			if !unavailable {
				t.Errorf("alternate witness carrier is not protected: before refresh=%t after refresh=%t spent=%t", protectedBefore, unavailable, spent)
			}
			if actual := chain.broadcastCount(); actual != broadcasts {
				t.Errorf("alternate witness unexpectedly rebroadcast: before=%d after=%d", broadcasts, actual)
			}
			assertCatalogHold()
			return
		case longCore:
			if err := receiver.refreshCoreSpliceTracks(ctx, replacementTip); err != nil {
				t.Fatalf("durable Core wake could not receive independent B without A: %v", err)
			}
			if watch, err := receiver.readCoreSpliceTrack(point); err != nil || watch.Original.valid() {
				t.Fatalf("exact projected B did not retire its transient wake: %+v %v", watch, err)
			}
		default:
			status, err := evidence.GetTxStatus(txid)
			if err != nil {
				t.Fatal(err)
			}
			actual, err := exactRGB11SpliceMinedWitness(replacementTip, status, txid)
			if err != nil || !equalSTPBitcoinTx(signed, actual) {
				t.Fatalf("active A must already know exact signed B: %v", err)
			}
			badge := &rgb11RecoveryFrontier{epoch: receiver.l1CarrierReorgEpoch.Load(), observation: tail, requireExactTip: true,
				requireMined: &replacement, minedRecipientPoint: point, minedWitness: actual.WitnessHash().String()}
			ctx := context.WithValue(ctx, rgb11SpliceRecipientFrontierKey{}, badge)
			invalid := *badge
			invalid.minedWitness = otherWitness.WitnessHash().String()
			if same, err := receiver.rgbManager.matchSpliceRemine(point, rgbSpliceReanchor{archive: archive, mined: replacement,
				witness: otherWitness.WitnessHash().String(), core: &invalid}); err == nil || same {
				t.Fatal("accepted Core hash alone authenticated another full witness")
			}
			if _, err := receiver.rgbManager.importObservedRGB11ChannelTransferAttempt(ctx, actual, pkg, point); err != nil {
				t.Fatalf("active Core's observed B settlement could not resume: %v", err)
			}
		}
		proof, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
		if err != nil || proof == nil || !rgb11ProofIsAvailable(proof, nil) {
			t.Fatalf("actual Core adapter did not make exact B available: %+v %v", proof, err)
		}
		for _, row := range []struct {
			asset indexer.AssetName
			point string
			units int64
		}{
			{issued.AssetName, point, 40}, {sibling.AssetName, sibling.OutPoints[0], 13},
		} {
			available, locked, err := receiver.GetAssetAmountForJS(recipient.GetAddress(), row.asset.String())
			if err != nil || available == nil || locked == nil || available.String() != fmt.Sprint(row.units) || locked.Sign() != 0 {
				t.Fatalf("real checked wallet amount for %s: %v locked=%v err=%v", row.asset, available, locked, err)
			}
			points, err := receiver.selectLocalL1Asset(recipient.GetAddress(), &row.asset, indexer.NewDefaultDecimal(row.units), nil)
			if err != nil || !slices.Equal(points, []string{row.point}) {
				t.Fatalf("normal RGB shared selector did not return the exact available carrier %s: %v %v", row.point, points, err)
			}
		}
		if after, err := receiver.db.Read(siblingKey); err != nil || !bytes.Equal(after, siblingBefore) {
			t.Fatalf("Core B publication rewrote an unrelated healthy lock: %v", err)
		}
		damaged, err := receiver.db.Read(faultKey)
		if err != nil || !bytes.Equal(damaged, damage) || !receiver.utxoLockerL1.IsLocked(unrelated.OutPoints[0]) {
			t.Fatalf("exact Core observation erased an unrelated damaged proof or its lock: %v", err)
		}
		raw, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
		if err != nil {
			t.Fatal(err)
		}
		current, err := readRGB11SpliceCompletion(raw)
		if err != nil || current.Mined != replacement || !bytes.Equal(current.Witness, witness) || chain.broadcastCount() != broadcasts {
			t.Fatalf("Core did not move only the immutable existing receipt's anchor: %+v %v", current, err)
		}
		assertCatalogHold()
		return
	}
	if scenario == "mismatch" {
		reads := evidence.readTxCount()
		if err := receiver.refreshConsumedSplices(ctx, monitor, replacementTip); err != nil ||
			len(monitor.spliceRefreshes) != 0 || evidence.readTxCount() != reads {
			t.Fatalf("independently mined alternate witness triggered network or remained polling: %v", err)
		}
		baseline, err := receiver.rgbManager.readRGB11Local(walletID)
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := receiver.rgbManager.resolveRGB11RecoveryProjection(ctx, baseline)
		if err != nil || candidate == nil || candidate.snapshot == nil {
			t.Fatalf("one mismatched witness must not abort the whole recovery: %v", err)
		}
		proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(candidate.snapshot.ProjectionRecords)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(proofs, func(proof *rgb11wallet.AllocationProof) bool {
			return proof.OutPoint == point && proof.AssetName == issued.AssetName
		})
		if i < 0 || proofs[i].Confirmations != 0 || rgb11ProofIsAvailable(proofs[i], nil) ||
			candidate.lockReasons[point] != sdkcommon.UtxoLockRGBPending {
			t.Fatal("recovery must retain the exact mismatched carrier at zero confirmations with its pending lock")
		}
		projected, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
		if err != nil || projected == nil || rgb11ProofIsAvailable(projected, nil) ||
			!receiver.utxoLockerL1.IsLocked(point) || chain.broadcastCount() != broadcasts {
			t.Fatalf("different actual witness released B or caused a broadcast: %+v %v", projected, err)
		}
		assertCatalogHold()
		return
	}
	if err := receiver.reconcileRGB11AtTip(ctx, replacementTip); err != nil {
		t.Fatalf("healthy monitor must handle delayed exact re-mining after Fork was ACKed: %v", err)
	}
	if absent {
		prior, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
		if err != nil || prior == nil || rgb11ProofIsAvailable(prior, nil) {
			t.Fatalf("ordinary pass should not poll orphaned B: %+v %v", prior, err)
		}
		monitor = receiver.newL1CarrierMonitor() // restart from the ACK, with no RAM event
		if err := monitor.load(); err != nil {
			t.Fatal(err)
		}
		monitor.loadSpliceRefreshes()
	}
	if err := receiver.refreshConsumedSplices(ctx, monitor, replacementTip); err != nil || len(monitor.spliceRefreshes) != 0 {
		t.Fatalf("original existing worker failed to consume the exact delayed B event: %v", err)
	}
	projected, err := receiver.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
	if err != nil || projected == nil {
		t.Fatalf("healthy replay lost the original carrier proof: %v", err)
	}

	if !rgb11ProofIsAvailable(projected, nil) {
		t.Fatalf("the original exact witness must be available on its independently applied new branch: %+v", projected)
	}
	saved, err = receiver.db.Read(rgb11SpliceRecipientCompleteKey(point))
	if err != nil {
		t.Fatal(err)
	}
	reanchored, err := readRGB11SpliceCompletion(saved)
	if err != nil || reanchored.Mined != replacement || reanchored.Allocation != identity ||
		!bytes.Equal(reanchored.Receipt, archive.Receipt) || !bytes.Equal(reanchored.Witness, archive.Witness) {
		t.Fatalf("forced repair did not reanchor only the exact same receipt: %+v %v", reanchored, err)
	}

	checkColdSpliceEnd(t, receiver, record, receiverDB, evidence, assertCatalogHold, saved, broadcasts)
}

func reopenSpliceClient(t *testing.T, manager *Manager, rpc IndexerRPCClient, facts rgb11wallet.BitcoinEvidenceProvider, dir string) *Manager {
	t.Helper()
	manager.StopDKVSSync()
	manager.stopAccountBackgroundTasks()
	manager.rgbManager.scopeStates.stopReconciliations()
	if err := manager.db.Close(); err != nil {
		t.Fatal(err)
	}
	manager.db = nil
	reopened := newRGB11FlowManagerAt(t, manager.wallet, rpc, facts, manager.status.CurrentWallet, dir, accountGroupUnprepared)
	configureRGB11DKVSTestManager(reopened, manager.http)
	reopened.cfg.Mode = LIGHT_NODE
	t.Cleanup(reopened.stopAccountBackgroundTasks)
	t.Cleanup(reopened.StopDKVSSync)
	discoverInactiveAccount(t, reopened)
	return reopened
}

func checkColdSpliceEnd(t *testing.T, receiver *Manager, record *rgb11SpliceRecipient, dir string,
	evidence *rgb11ArchivedSpliceFixtureEvidence, assertCatalogHold func(), saved []byte, broadcasts int) {
	t.Helper()
	point := record.Point
	catalogHold := rgb11SpliceCatalogKey(record)
	// The old process exits after persisting affirmative End but before
	// its post-commit retirement. Use the actual End writer, then open
	// a new wallet runtime and give it no RAM job or live origin.
	endKey := rgb11SpliceOriginEndKey(point)
	if err := receiver.db.Write(endKey, bytes.Repeat([]byte{0xff}, sha256.Size)); err != nil {
		t.Fatal(err)
	}
	if err := receiver.loadSpliceHoldEnds(); err != nil {
		t.Fatal(err)
	}
	receiver.retrySpliceHoldEnds()
	assertCatalogHold() // a structurally valid but non-matching End is never authority
	if err := receiver.db.Delete(endKey); err != nil {
		t.Fatal(err)
	}
	origin := &Manager{db: receiver.db}
	origin.rgbReservationMu.Lock()
	err := origin.writeSpliceOriginEnd(record.OriginReservation, rgbSpliceOriginFlight{
		channel: record.Channel, point: point, ended: true,
	})
	origin.rgbReservationMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	assertCatalogHold()
	reopened := reopenSpliceClient(t, receiver, receiver.l1IndexerClient.getActiveIndexer(), receiver.rgbManager.evidence, dir)
	reopened.rgbManager.scopeStates.stopReconciliations()
	beforeReads := evidence.readTxCount()
	coldDB := reopened.db
	faults := &spliceEndReadDB{KVDB: coldDB, failReads: map[string]int{
		string(rgb11SpliceRecipientCompleteKey(point)): 1,
		string(catalogHold):                            1,
	}}
	reopened.db = faults
	defer func() { reopened.db = coldDB }()
	if err := reopened.loadSpliceHoldEnds(); err != nil {
		t.Fatal(err)
	}
	if _, queued := reopened.rgbSpliceEndJobs.Load(point); !queued ||
		faults.failReads[string(rgb11SpliceRecipientCompleteKey(point))] != 0 {
		t.Fatal("one cold archive read failure discarded the durable End job")
	}
	reopened.retrySpliceHoldEnds()
	if _, queued := reopened.rgbSpliceEndJobs.Load(point); !queued ||
		faults.failReads[string(catalogHold)] != 0 {
		t.Fatal("one exact catalog hold read failure discarded the durable End job")
	}
	if _, err := coldDB.Read(catalogHold); err != nil {
		t.Fatalf("failed reads prematurely removed the exact catalog hold: %v", err)
	}
	reopened.retrySpliceHoldEnds()
	for _, key := range [][]byte{catalogHold, rgb11SpliceOriginEndKey(point)} {
		if _, err := reopened.db.Read(key); !errors.Is(err, indexer.ErrKeyNotFound) {
			t.Fatalf("fresh worker did not retire the exact B hold and End: %v", err)
		}
	}
	if _, err := reopened.db.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, record.OriginReservation))); !errors.Is(err, indexer.ErrKeyNotFound) ||
		evidence.broadcastCount() != broadcasts || evidence.readTxCount() != beforeReads {
		t.Fatalf("releasing B's local hold created A, queried Bitcoin, or broadcast again: %v", err)
	}
	if after, err := reopened.db.Read(rgb11SpliceRecipientCompleteKey(point)); err != nil || !bytes.Equal(after, saved) {
		t.Fatalf("terminal write must keep the exact reanchored archive: %v", err)
	}
}

// Settle a real splice with wallet change. Restore just the RGB projection on
// another device, without the first device's local Locker heights or STP rows.
func spliceParentChange(t *testing.T, sender *Manager, rpc *coreE2EL1Indexer, evidence *rgb11ArchivedSpliceFixtureEvidence,
	input *TxOutput, asset indexer.AssetName, channelScript []byte, units int64) (*Manager, *TxOutput) {
	t.Helper()
	ctx := context.Background()
	local, err := sender.rgbManager.projectionStore.LoadOutput(input.OutPointStr)
	coreRequire(t, "load first splice input", err)
	source, err := sender.rgbManager.stpRGB11Funding(local, &asset)
	coreRequire(t, "prepare first splice source", err)
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(input.TxIn())
	_, err = rgb11wallet.ReserveChannelDBC(tx, 0)
	coreRequire(t, "reserve first splice commitment", err)
	tx.AddTxOut(wire.NewTxOut(330, channelScript))
	tx.AddTxOut(wire.NewTxOut(input.Value()-1330, input.OutValue.PkScript))
	half := *indexer.NewDefaultDecimal(units)
	step, err := rgb11wallet.BuildChannelStep(ctx, []rgb11wallet.ChannelFunding{source}, tx, 0,
		[]rgb11wallet.ChannelAssignment{{OutputIndex: 1, Amount: half}, {OutputIndex: 2, Amount: half}},
		rgb11wallet.ChannelContext{ChannelID: "test-private-splice", Operation: string(STPOpSpliceIn),
			Branch: "funding", Height: 1, Entropy: [32]byte{9, 1}, BitcoinNetwork: GetChainParam().Name}, evidence)
	coreRequire(t, "build first splice with change", err)
	prevout := txscript.NewMultiPrevOutFetcher(nil)
	prevout.AddPrevOut(*input.OutPoint(), input.TxOut())
	signed, err := SignTxWithWallet(sender.wallet, tx, prevout)
	coreRequire(t, "sign first splice", err)
	var raw bytes.Buffer
	coreRequire(t, "serialize first splice", signed.Serialize(&raw))
	_, err = evidence.Broadcast(raw.Bytes())
	coreRequire(t, "broadcast first splice", err)
	mined, _ := spliceWitnessBlock(t, evidence.tip, signed, 60)
	evidence.confirmAt(signed.TxID(), mined)
	_, err = sender.rgbManager.importObservedRGB11ChannelTransfer(ctx, signed, &rgb11wallet.ChannelPackage{
		Version: 1, Funding: step.Sources, Steps: []rgb11wallet.ChannelStep{*step}})
	coreRequire(t, "settle first splice", err)

	id, err := sender.rgbManager.RGB11WalletID()
	coreRequire(t, "identify splice wallet", err)
	snapshot, _, err := sender.rgbManager.exportRGB11WalletSnapshot(id)
	coreRequire(t, "export splice proofs", err)
	restored := newRGB11FlowManager(t, sender.wallet, rpc, evidence, sender.status.CurrentWallet)
	restored.rgbManager.scopeStates.stopReconciliations()
	coreRequire(t, "restore splice proofs", restored.rgbManager.importRGB11WalletSnapshot(snapshot))
	coreRequire(t, "rebuild local carrier locks after restore", restored.rgbManager.RebuildRGB11Locks())
	change, err := rpc.GetTxOutput(signed.TxID() + ":2")
	coreRequire(t, "load first splice change", err)
	proof, err := restored.rgbManager.projectionStore.LoadProof(input.OutPointStr, asset)
	if err != nil || proof == nil || proof.Status != "spending" || !restored.utxoLockerL1.IsLocked(change.OutPointStr) ||
		restored.utxoLockerL1.confirmedCarrierSpends[input.OutPointStr] != 0 {
		t.Fatalf("expected a historical input without a spend height and protected change: %v", err)
	}
	return restored, change
}

func testClientSpliceInFork(t *testing.T, sender *Manager, rpc *coreE2EL1Indexer, evidence *rgb11ArchivedSpliceFixtureEvidence,
	history []l1CarrierPoint, signed *wire.MsgTx, prevout txscript.PrevOutputFetcher,
	step *rgb11wallet.ChannelStep, raw, redeem []byte, sibling *RGB11IssueResult, scenario, senderDB, parentInput string) {
	t.Helper()
	ctx := context.Background()
	sender.cfg.Mode = LIGHT_NODE
	wallet := sender.wallet.(*InternalWallet)
	wallet.id = sender.status.CurrentWallet
	funding := step.Sources[0]
	terminal, err := rgb11wallet.ChannelFundingFromStep(*step, 1, step.Assignments[0].Amount)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := rgb11wallet.EncodeChannelInventoryWithLast([]rgb11wallet.ChannelFunding{terminal}, raw)
	if err != nil {
		t.Fatal(err)
	}
	channel := &Channel{ChannelInDB: ChannelInDB{ChannelId: step.Context.ChannelID, AssetEntropy: step.Context.Entropy,
		CommitHeight: 1, RedeemScript: redeem, FundingParents: []*wire.MsgTx{signed},
		AssetFunding: map[string][]byte{rgb11wallet.Protocol: inventory}}}
	channel.SetLocalWallet(wallet)
	sender.channelMap = map[string]*Channel{channel.ChannelId: channel}
	resv := &SplicingReservation{SplicingDataInDB: SplicingDataInDB{
		ReservationBase: NewReservationBase(711, true, RS_SPLICINGIN_BROADCASTED, wallet),
		ChannelId:       channel.ChannelId, NeedSendSplicingTx: true, SplicingTx: signed, RecoverAscended: true,
		AssetName: &AssetName{AssetName: funding.AssetName}, AssetProofs: map[string][]byte{rgb11wallet.Protocol: raw},
		AssetEntropy: channel.AssetEntropy,
	}, RevocationInfo: RevocationInfo{Channel: channel}}
	var witness bytes.Buffer
	if err := signed.Serialize(&witness); err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.Broadcast(witness.Bytes()); err != nil {
		t.Fatal(err)
	}
	endpoint := &spliceFallbackRPC{IndexerRPCClient: rpc, e: evidence, hashReads: make(map[int]int)}
	clients := NewIndexerRPCClientMgr()
	clients.Set(endpoint)
	sender.l1IndexerClient = clients
	sender.rgbManager.evidence = newIndexerBitcoinEvidenceProvider(clients)
	if scenario == "client-splice-in-window" {
		header := channel.ChannelInDB
		header.LocalWalletId = wallet.GetWalletId().Id
		header.LocalChanCfg.WalletId = wallet.GetSubAccount()
		header.LocalChanCfg.PaymentKey = wallet.GetPaymentPubKey()
		if err := putLocalSTPChan(sender.db, nil, []byte(GetChannelKey(channel.ChannelId)), &header,
			stpChannelInputClaims{}, true); err != nil {
			t.Fatal(err)
		}
		if err := sender.SaveWalletReservation(resv); err != nil {
			t.Fatal(err)
		}
		sender.indexAssetReservation(resv.Id, resv)
		endpoint.tip = l1CarrierFixtureTip(evidence.tip, history, nil)
		if _, err := sender.RefreshRGB11State(ctx); err != nil {
			t.Fatalf("refresh while signed splice is still in mempool: %v", err)
		}
		proof, err := sender.rgbManager.projectionStore.LoadProof(funding.OutPoint, funding.AssetName)
		if err != nil || proof.Status != "spending" || !sender.utxoLockerL1.IsLocked(funding.OutPoint) {
			t.Fatalf("unconfirmed splice input must stay protected: %+v, %v", proof, err)
		}
	}
	mined, blockRaw := spliceWitnessBlock(t, evidence.tip, signed, 61)
	evidence.confirmAt(signed.TxID(), mined)
	history = append(slices.Clone(history), mined)
	endpoint.tip = l1CarrierFixtureTip(mined, history, map[string]string{mined.Hash: blockRaw})
	if scenario == "client-splice-in-window" {
		// The same normal RGB settlement adapter commits before the outer
		// channel status advances. Use that ordinary ordering, not a status edit.
		if err := sender.importSTPSettlement(signed, resv.AssetProofs, resv); err != nil ||
			resv.Status != RS_SPLICINGIN_BROADCASTED {
			t.Fatalf("confirm the exact splice while its channel is still broadcasted: %v", err)
		}
		testCommittedSpliceInForkWindow(t, sender, endpoint, resv, funding,
			history[len(history)-2], mined, senderDB)
		return
	}
	alternate := alternateSpliceWitness(t, wallet, signed, prevout)
	resv.SplicingTx = alternate
	if err := sender.HandleSplicingInConfirmed(resv); !errors.Is(err, ErrRGB11AssetPreservation) {
		t.Fatalf("confirmed RPC accepted unrelated signed witness bytes: %v", err)
	}
	if spent, _ := sender.utxoLockerL1.l1InputState(funding.OutPoint); spent || !sender.utxoLockerL1.IsLocked(funding.OutPoint) {
		t.Fatal("a mismatched full witness retired the RGB input")
	}
	resv.SplicingTx = signed
	if scenario == "client-splice-in-pending" || parentInput != "" {
		if parentInput != "" {
			state, err := sender.GetRGB11State()
			if err != nil || state == nil || !rgbFaultHasAsset(state.AvailableAssets, sibling.AssetName) {
				t.Fatalf("independent asset must be available before the fork: %v", err)
			}
		}
		if err := sender.SaveWalletReservation(resv); err != nil {
			t.Fatal(err)
		}
		if err := sender.handleRGB11L1MonitorTick(ctx); err != nil {
			t.Fatal(err)
		}
		checkClientSpliceFork(t, sender, endpoint, evidence, history, originalSpliceTest{
			funding: funding, mined: mined, priorTip: mined, signed: signed, alternate: alternate,
			sibling: sibling.AssetName, siblingPoint: sibling.OutPoints[0], parentInput: parentInput,
		})
		if err := sender.HandleSplicingInConfirmed(resv); err != nil || resv.Status != RS_CLOSED {
			t.Fatalf("exact fork recovery must unblock the original STP confirmation: %v, %v", resv.Status, err)
		}
		return
	}
	before := endpoint.witnesses
	hashReads := endpoint.hashReads[int(mined.Height)]
	if err := sender.HandleSplicingInConfirmed(resv); err != nil {
		t.Fatalf("confirm real SDK splice-in: %v", err)
	}
	if endpoint.hashReads[int(mined.Height)] != hashReads+1 {
		t.Fatal("confirmation must validate the common mined height and tip with one final hash read")
	}
	m := sender.rgbManager
	proof, err := m.projectionStore.LoadProof(funding.OutPoint, funding.AssetName)
	sender.utxoLockerL1.mutex.RLock()
	height := sender.utxoLockerL1.confirmedCarrierSpends[funding.OutPoint]
	sender.utxoLockerL1.mutex.RUnlock()
	if err != nil || proof == nil || proof.Status != "spending" || height != mined.Height || endpoint.witnesses != before+1 {
		t.Fatalf("confirmed projection and exact spend were not published together: %+v height=%d err=%v", proof, height, err)
	}
	head, _ := l1CarrierFixtureBlock(t, mined, &wire.OutPoint{Index: 62}, 62)
	endpoint.tip = l1CarrierFixtureTip(head, append(slices.Clone(history), head), nil)
	if err := sender.handleRGB11L1MonitorTick(ctx); err != nil {
		t.Fatal(err)
	}
	replacement, _ := l1CarrierFixtureBlock(t, mined, &wire.OutPoint{Index: 63}, 63)
	endpoint.tip = l1CarrierFixtureTip(replacement, append(history, replacement), nil)
	if err := sender.handleRGB11L1MonitorTick(ctx); err != nil {
		t.Fatalf("common-chain splice-in blocked healthy account after a fork: %v", err)
	}
	checkpoint, err := m.loadRGB11L1MonitorCheckpoint()
	state, stateErr := sender.GetRGB11State()
	if err != nil || checkpoint.Tip != RGB11L1ChainPoint(replacement) || m.requireRGB11CurrentL1Branch() != nil ||
		stateErr != nil || state == nil || !rgbFaultHasAsset(state.AvailableAssets, sibling.AssetName) {
		t.Fatalf("healthy control was not available after the fork: checkpoint=%+v err=%v / %v", checkpoint, err, stateErr)
	}
	if resv.Status != RS_CLOSED {
		t.Fatalf("fixture must go through the actual client completion: %v", resv.Status)
	}
	checkClientSpliceFork(t, sender, endpoint, evidence, history, originalSpliceTest{
		funding: funding, mined: mined, priorTip: replacement, spendAt: mined.Height,
		signed: signed, alternate: alternate, sibling: sibling.AssetName, siblingPoint: sibling.OutPoints[0],
	})
}

type rgb11ForkSpliceScanDB struct {
	indexer.KVDB
	scans int
}

func (d *rgb11ForkSpliceScanDB) NewAtomicWriteBatch() indexer.WriteBatch {
	return d.KVDB.(indexer.AtomicWriteBatchDB).NewAtomicWriteBatch()
}

func (d *rgb11ForkSpliceScanDB) BatchRead(prefix []byte, reverse bool, visit func([]byte, []byte) error) error {
	if string(prefix) == GetDBKeyPrefix()+DB_KEY_RESV+RESV_TYPE_SPLICING+"-" {
		d.scans++
	}
	return d.KVDB.BatchRead(prefix, reverse, visit)
}

// Window selection only; the signed spend was mined once before this read.
func testCommittedSpliceInForkWindow(t *testing.T, sender *Manager, endpoint *spliceFallbackRPC,
	resv *SplicingReservation, funding rgb11wallet.ChannelFunding, parent, mined l1CarrierPoint, senderDB string) {
	t.Helper()
	ctx := context.Background()
	manager := sender.rgbManager
	id, err := manager.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	old := RGB11L1ChainPoint(mined)
	prior := &rgb11L1MonitorCheckpoint{Version: rgb11L1MonitorCheckpointVersion, Tip: old}
	ancestor := RGB11L1ChainPoint(parent)
	fork := &RGB11L1ReorgEvent{OldTip: old, CommonAncestor: &ancestor}
	beforeReads, beforeWitnesses := endpoint.read, endpoint.witnesses
	wantID := resv.SplicingTx.TxID()
	read := func(runtime *rgb11Manager, walletID string, event *RGB11L1ReorgEvent,
		checkpoint *rgb11L1MonitorCheckpoint, scans int) (rgbWitnessSet, *RGB11WalletSnapshot) {
		t.Helper()
		db := &rgb11ForkSpliceScanDB{KVDB: runtime.Manager.db}
		runtime.Manager.db = db
		defer func() { runtime.Manager.db = db.KVDB }()
		splices := rgbWitnessSet{before: checkpoint}
		window, err := runtime.readRGBWindow(walletID, rgbSelection{fork: event, refresh: true, bindings: &splices})
		if err != nil || db.scans != scans {
			t.Fatalf("read scoped fork window: splice scans=%d want=%d err=%v", db.scans, scans, err)
		}
		return splices, window
	}
	check := func(splices rgbWitnessSet, window *RGB11WalletSnapshot) {
		t.Helper()
		inputs := splices.inputs[funding.OutPoint]
		proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(window.ProjectionRecords)
		if err != nil || !slices.ContainsFunc(proofs, func(proof *rgb11wallet.AllocationProof) bool {
			return proof.OutPoint == funding.OutPoint && proof.AssetName == funding.AssetName && proof.Status == "spending"
		}) || len(inputs) != 1 || inputs[0].txid != wantID {
			t.Fatalf("window omitted the committed input or its original signed association: %v", err)
		}
	}
	r := manager.scopeStates
	r.mu.RLock()
	indexed := r.ledgers[manager.rgb11ScopeKey()].spentBy[funding.OutPoint]
	r.mu.RUnlock()
	if indexed != wantID {
		t.Fatal("the successful original splice was not published to the warm index")
	}
	check(read(manager, id, fork, prior, 1))
	late := RGB11L1ChainPoint{Height: mined.Height + 7}
	common := &RGB11L1ReorgEvent{OldTip: RGB11L1ChainPoint{Height: late.Height + 1}, CommonAncestor: &late}
	// Use the normal ledger publication callback with already confirmed
	// producer observations. There are no fake status/witness substitutions.
	placeProducers := func(runtime *rgb11Manager) {
		t.Helper()
		registry := runtime.scopeStates
		registry.mu.RLock()
		ledger := registry.ledgers[runtime.rgb11ScopeKey()]
		unplaced := slices.Collect(maps.Keys(ledger.unplaced))
		registry.mu.RUnlock()
		observed := make(map[string]*rgb11wallet.BitcoinTxStatus)
		for _, producer := range unplaced {
			status, err := endpoint.e.GetTxStatus(producer)
			if err != nil || status == nil || !status.Confirmed {
				t.Fatalf("closed fixture producer is not confirmed: %v", err)
			}
			observed[producer] = status
		}
		registry.mu.Lock()
		ledger.recordBlock(&rgb11SnapshotReservations{observedTx: observed})
		registry.mu.Unlock()
	}
	placeProducers(manager)
	unaffected, _ := read(manager, id, common, prior, 0)
	if len(unaffected.inputs) != 0 || endpoint.read != beforeReads || endpoint.witnesses != beforeWitnesses {
		t.Fatal("local range selection touched unaffected history or requested Bitcoin evidence")
	}

	// The same wallet ID under another subaccount cannot trigger any lookup
	// of this completed splice, even though Locker is shared by both scopes.
	other := sender.wallet.Clone()
	other.SetSubAccount(sender.wallet.GetSubAccount() + 1)
	otherWallet := other.GetWalletId()
	otherScope, err := sender.newScopedRGB11Manager(localRGB11Account{
		WalletID: otherWallet.Id, AccountIndex: otherWallet.SubAccountId, Address: other.GetAddress(), Wallet: other,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := otherScope.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	foreign, _ := read(otherScope, otherID, fork, prior, 0)
	if len(foreign.inputs) != 0 || len(foreign.witnesses) != 0 {
		t.Fatal("another subaccount selected the locally committed splice")
	}

	// Finish the real outer channel status and exercise a normal continuation.
	if err := sender.HandleSplicingInConfirmed(resv); err != nil || resv.Status != RS_CLOSED {
		t.Fatalf("complete the original signed private splice-in: status=%v err=%v", resv.Status, err)
	}
	head, _ := l1CarrierFixtureBlock(t, mined, &wire.OutPoint{Index: 62}, 62)
	hashAt := func(height int64) (string, error) {
		switch height {
		case head.Height:
			return head.Hash, nil
		case mined.Height:
			return mined.Hash, nil
		case parent.Height:
			return parent.Hash, nil
		default:
			return l1CarrierFixturePoint(height, "earlier checkpoint history").Hash, nil
		}
	}
	checkpoint, err := buildRGB11L1MonitorCheckpoint(old, hashAt)
	if err != nil {
		t.Fatal(err)
	}
	beforeReads, beforeWitnesses = endpoint.read, endpoint.witnesses
	if err := manager.saveRGB11L1MonitorCheckpoint(checkpoint); err != nil {
		t.Fatal(err)
	}
	db := &rgb11ForkSpliceScanDB{KVDB: sender.db}
	sender.db = db
	err = manager.handleL1MonitorTick(ctx, RGB11L1ChainPoint(head), hashAt, nil)
	sender.db = db.KVDB
	if err != nil || db.scans != 0 {
		t.Fatalf("ordinary continuation scanned splice history: scans=%d err=%v", db.scans, err)
	}
	checkpoint, err = manager.loadRGB11L1MonitorCheckpoint()
	if err != nil || checkpoint.Tip != RGB11L1ChainPoint(head) || endpoint.read != beforeReads ||
		endpoint.witnesses != beforeWitnesses {
		t.Fatalf("ordinary continuation added historical Bitcoin evidence reads: %v", err)
	}

	// Close the real fixture DB and reopen through the existing wallet fixture.
	sender.stopAccountBackgroundTasks()
	sender.StopDKVSSync()
	if err := sender.db.Close(); err != nil {
		t.Fatal(err)
	}
	sender.db = nil
	reopened := newRGB11FlowManagerAt(t, sender.wallet.Clone(), endpoint, manager.evidence,
		sender.status.CurrentWallet, senderDB, accountGroupUnprepared)
	reopened.cfg = sender.cfg
	if err := reopened.utxoLockerL1.Init(); err != nil {
		t.Fatal(err)
	}
	cold := reopened.rgbManager
	savedCheckpoint, err := cold.loadRGB11L1MonitorCheckpoint()
	if err != nil || savedCheckpoint.Tip != RGB11L1ChainPoint(head) {
		t.Fatalf("cold fixture did not read the actual persisted checkpoint: %v", err)
	}
	coldFork := &RGB11L1ReorgEvent{OldTip: savedCheckpoint.Tip, CommonAncestor: &ancestor}
	if _, err := cold.readRGBWindow(id, rgbSelection{fork: coldFork, refresh: true}); err != nil {
		t.Fatal(err)
	}
	placeProducers(cold)
	previousWindow, err := cold.readRGBWindow(id, rgbSelection{fork: coldFork, refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	outputs, err := rgb11wallet.OutputsFromProjectionSnapshot(previousWindow.ProjectionRecords)
	if err != nil || outputs[funding.OutPoint] != nil {
		t.Fatalf("cold control already selected the old producer: %v", err)
	}
	check(read(cold, id, coldFork, savedCheckpoint, 1))
	if endpoint.read != beforeReads || endpoint.witnesses != beforeWitnesses {
		t.Fatal("local startup and selection fetched Bitcoin evidence")
	}
}

type originalSpliceTest struct {
	funding           rgb11wallet.ChannelFunding
	mined, priorTip   l1CarrierPoint
	spendAt           int64
	signed, alternate *wire.MsgTx
	sibling           indexer.AssetName
	siblingPoint      string
	parentInput       string
}

func checkClientSpliceFork(t *testing.T, sender *Manager, endpoint *spliceFallbackRPC,
	evidence *rgb11ArchivedSpliceFixtureEvidence, history []l1CarrierPoint, splice originalSpliceTest) {
	t.Helper()
	ctx := context.Background()
	m := sender.rgbManager
	base := history[:len(history)-1]
	forkAt, _ := l1CarrierFixtureBlock(t, base[len(base)-1], &wire.OutPoint{Index: 64}, 64)
	observeReplacement := func(tx *wire.MsgTx, nonce uint32) l1CarrierPoint {
		t.Helper()
		var raw bytes.Buffer
		if err := tx.Serialize(&raw); err != nil {
			t.Fatal(err)
		}
		evidence.mu.Lock()
		evidence.raw[splice.signed.TxID()] = raw.Bytes()
		evidence.mu.Unlock()
		point, _ := spliceWitnessBlock(t, forkAt, tx, nonce)
		evidence.confirmAt(splice.signed.TxID(), point)
		endpoint.tip = l1CarrierFixtureTip(point, append(slices.Clone(base), forkAt, point), nil)
		return point
	}
	spendHeight := func() int64 {
		sender.utxoLockerL1.mutex.RLock()
		defer sender.utxoLockerL1.mutex.RUnlock()
		return sender.utxoLockerL1.confirmedCarrierSpends[splice.funding.OutPoint]
	}
	observeReplacement(splice.alternate, 65)
	if err := sender.handleRGB11L1MonitorTick(ctx); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("different valid WTx must leave the original scope pending: %v", err)
	}
	after, err := m.loadRGB11L1MonitorCheckpoint()
	if err != nil || after.Tip != RGB11L1ChainPoint(splice.priorTip) || spendHeight() != splice.spendAt ||
		m.requireRGB11CurrentL1Branch() == nil || splice.spendAt == 0 && !sender.utxoLockerL1.IsLocked(splice.funding.OutPoint) {
		t.Fatalf("different WTx moved the checkpoint, the historical marker, or the signing gate: %+v, %v", after, err)
	}
	remined := observeReplacement(splice.signed, 66)
	if remined.Height <= splice.mined.Height || remined.Hash == splice.mined.Hash {
		t.Fatal("fixture must move the splice above the common ancestor and its old mined height")
	}
	store := sender.db
	point := splice.funding.OutPoint
	spendKey := []byte(sender.utxoLockerL1.rgb11CarrierSpendPrefix() + point)
	lockKey := []byte(GetLockedUtxoKey(sender.utxoLockerL1.network, point))
	fault := &spliceForkWriteDB{KVDB: store, checkpoint: []byte("rgb11-local-" + m.rgb11ScopeKey() + "-" + m.l1MonitorMetadataKey())}
	sender.db = fault
	defer func() { sender.db = store }()
	if splice.spendAt == 0 {
		before := rgb11SnapshotRawDBRecords(t, store, m.rgb11ScopeKey())
		beforeLock, err := store.Read(lockKey)
		if err != nil {
			t.Fatal(err)
		}
		checkUnchanged := func() {
			t.Helper()
			if splice.parentInput != "" {
				_, err := store.Read([]byte(sender.utxoLockerL1.rgb11CarrierSpendPrefix() + splice.parentInput))
				if !errors.Is(err, indexer.ErrKeyNotFound) || sender.utxoLockerL1.confirmedCarrierSpends[splice.parentInput] != 0 {
					t.Fatal("failed replacement published the parent spend")
				}
			}
			checkpoint, err := m.loadRGB11L1MonitorCheckpoint()
			if err != nil || checkpoint.Tip != RGB11L1ChainPoint(splice.priorTip) ||
				*checkpoint != *after || m.requireRGB11CurrentL1Branch() == nil {
				t.Fatalf("failed replacement changed the original checkpoint or opened signing: %+v, %v", checkpoint, err)
			}
			_, spendErr := store.Read(spendKey)
			lock, lockErr := store.Read(lockKey)
			if !errors.Is(spendErr, indexer.ErrKeyNotFound) || spendHeight() != 0 ||
				lockErr != nil || !bytes.Equal(lock, beforeLock) || !sender.utxoLockerL1.IsLocked(point) ||
				!maps.EqualFunc(before, rgb11SnapshotRawDBRecords(t, store, m.rgb11ScopeKey()), bytes.Equal) {
				t.Fatal("failed replacement published projection, spend or lock changes before ACK")
			}
		}
		checkMissing := func(id string) {
			t.Helper()
			evidence.mu.Lock()
			raw := evidence.raw[id]
			delete(evidence.raw, id)
			evidence.mu.Unlock()
			err := sender.handleRGB11L1MonitorTick(ctx)
			evidence.mu.Lock()
			evidence.raw[id] = raw
			evidence.mu.Unlock()
			if len(raw) == 0 || !errors.Is(err, errL1BranchRecoveryInProgress) || fault.attempts != 0 {
				t.Fatalf("missing evidence for %s must block the splice commit: %v", id, err)
			}
			checkUnchanged()
		}
		checkMissing(allocationOutpointTxID(splice.siblingPoint))
		if splice.parentInput != "" {
			checkMissing(allocationOutpointTxID(point))
		}

		fault.failure = errors.New("injected splice fork checkpoint write failure")
		if err := sender.handleRGB11L1MonitorTick(ctx); !errors.Is(err, fault.failure) || fault.attempts != 1 {
			t.Fatalf("the atomic checkpoint write must hit the injected failure: %v", err)
		}
		checkUnchanged()
		fault.failure = nil
	}
	fault.afterFlush = func() {
		if splice.parentInput != "" {
			raw, err := store.Read([]byte(sender.utxoLockerL1.rgb11CarrierSpendPrefix() + splice.parentInput))
			_, lockErr := store.Read([]byte(GetLockedUtxoKey(sender.utxoLockerL1.network, splice.parentInput)))
			var height int64
			if err != nil || DecodeFromBytes(raw, &height) != nil || height != base[len(base)-1].Height ||
				!errors.Is(lockErr, indexer.ErrKeyNotFound) {
				t.Error("parent spend was not committed with the replacement checkpoint")
			}
		}
		checkpoint, err := m.loadRGB11L1MonitorCheckpoint()
		raw, spendErr := store.Read(spendKey)
		var height int64
		_, lockErr := store.Read(lockKey)
		proof, proofErr := m.projectionStore.LoadProof(point, splice.funding.AssetName)
		if err != nil || checkpoint.Tip != RGB11L1ChainPoint(remined) ||
			spendErr != nil || DecodeFromBytes(raw, &height) != nil || height != remined.Height ||
			!errors.Is(lockErr, indexer.ErrKeyNotFound) || proofErr != nil || proof == nil || proof.Status != "spending" {
			t.Error("one DB flush must publish the checkpoint, projection, spend marker and lock retirement together")
		}
		if m.requireRGB11CurrentL1Branch() == nil {
			t.Error("the signing gate opened before Locker RAM publication")
		}
	}
	if err := sender.handleRGB11L1MonitorTick(ctx); err != nil || fault.flushes != 1 {
		t.Fatalf("the original signed splice must recover on the replacement branch: %v", err)
	}
	after, err = m.loadRGB11L1MonitorCheckpoint()
	if splice.parentInput != "" {
		proof, err := m.projectionStore.LoadProof(splice.parentInput, splice.funding.AssetName)
		spent, unavailable := sender.utxoLockerL1.l1InputState(splice.parentInput)
		if err != nil || proof == nil || proof.Status != "spending" || !spent || !unavailable ||
			sender.utxoLockerL1.confirmedCarrierSpends[splice.parentInput] != base[len(base)-1].Height {
			t.Fatalf("the common-chain input must remain spent at the first splice height: %v", err)
		}
	}
	state, stateErr := sender.GetRGB11State()
	proof, proofErr := m.projectionStore.LoadProof(splice.funding.OutPoint, splice.funding.AssetName)
	if err != nil || after.Tip != RGB11L1ChainPoint(remined) || spendHeight() != remined.Height ||
		m.requireRGB11CurrentL1Branch() != nil || stateErr != nil || state == nil ||
		!rgbFaultHasAsset(state.AvailableAssets, splice.sibling) || endpoint.blocks != 0 ||
		proofErr != nil || proof == nil || proof.Status != "spending" {
		t.Fatalf("remined splice: checkpoint=%v spend=%d want=%d gate=%v state=%v sibling=%t blocks=%d proof=%v",
			err, spendHeight(), remined.Height, m.requireRGB11CurrentL1Branch(), stateErr,
			state != nil && rgbFaultHasAsset(state.AvailableAssets, splice.sibling), endpoint.blocks, proofErr)
	}
}

type spliceForkWriteDB struct {
	indexer.KVDB
	checkpoint []byte
	failure    error
	afterFlush func()
	attempts   int
	flushes    int
}

type spliceForkWriteBatch struct {
	indexer.WriteBatch
	db     *spliceForkWriteDB
	staged bool
}

func (d *spliceForkWriteDB) NewAtomicWriteBatch() indexer.WriteBatch {
	return &spliceForkWriteBatch{WriteBatch: d.KVDB.(indexer.AtomicWriteBatchDB).NewAtomicWriteBatch(), db: d}
}

func (b *spliceForkWriteBatch) Put(key, value []byte) error {
	if bytes.Equal(key, b.db.checkpoint) {
		b.db.attempts++
		if b.db.failure != nil {
			return b.db.failure
		}
		b.staged = true
	}
	return b.WriteBatch.Put(key, value)
}

func (b *spliceForkWriteBatch) Flush() error {
	if err := b.WriteBatch.Flush(); err != nil {
		return err
	}
	if b.staged {
		b.db.flushes++
		b.db.afterFlush()
	}
	return nil
}

func importSpliceAccount(t *testing.T, receiver *Manager, record *rgb11SpliceRecipient) {
	t.Helper()
	// The worker's original one-time load predates End from the other Manager.
	if err := receiver.loadSpliceHoldEnds(); err != nil {
		t.Fatal(err)
	}
	if _, queued := receiver.rgbSpliceEndJobs.Load(record.Point); queued {
		t.Fatal("a missing End cannot already have scheduled cleanup")
	}
	origin := &Manager{db: receiver.db}
	origin.rgbReservationMu.Lock()
	err := origin.writeSpliceOriginEnd(record.OriginReservation, rgbSpliceOriginFlight{
		channel: record.Channel, point: record.Point, ended: true,
	})
	origin.rgbReservationMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := receiver.accountManagedDataCatalog()
	if err != nil || len(catalog.Scopes) != 1 || catalog.Scopes[0].ID() != record.Scope.ID() {
		t.Fatalf("expected the exact recipient account scope: %v", err)
	}
	provider := &rgb11AccountManagedDataProvider{owner: receiver}
	payloads, err := provider.Export(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.Import(catalog, payloads); err != nil {
		t.Fatalf("import the archived receipt without granting a new confirmation: %v", err)
	}
	if _, err := receiver.db.Read(rgb11SpliceOriginEndKey(record.Point)); err != nil {
		t.Fatalf("import must preserve the durable End until the observer reanchors the receipt: %v", err)
	}
}

func checkSpliceImportRollback(t *testing.T, receiver *Manager, record *rgb11SpliceRecipient, contractID string) {
	t.Helper()
	db := receiver.db
	receiver.mutex.Lock()
	id := receiver.status.CurrentWallet
	receiver.walletInfoMap[id].Accounts = 2
	receiver.accountGeneration++
	receiver.mutex.Unlock()
	catalog, err := receiver.accountManagedDataCatalog()
	if err != nil || len(catalog.Scopes) != 2 || catalog.Scopes[0].ID() != record.Scope.ID() {
		t.Fatalf("fixture requires the recipient as the first of two real scopes: %v", err)
	}
	provider := &rgb11AccountManagedDataProvider{owner: receiver}
	payloads, err := provider.Export(catalog)
	if err != nil || len(payloads) != 2 || payloads[0].Scope != record.Scope.ID() {
		t.Fatalf("export the two ordered recovery packages: %v", err)
	}
	walletID, err := receiver.rgbManager.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	prior, err := receiver.rgbManager.readRGB11Local(walletID)
	if err != nil {
		t.Fatal(err)
	}
	lockKey := []byte(GetLockedUtxoKey(receiver.utxoLockerL1.network, record.Point))
	priorLock, err := db.Read(lockKey)
	if err != nil {
		t.Fatal(err)
	}

	// Give the first import a real local mutation to undo. An independent
	// instance of the same fixture account creates a normal unused invoice.
	peer := newRGB11FlowManager(t, receiver.wallet.Clone(), receiver.l1IndexerClient.getActiveIndexer(), receiver.rgbManager.evidence, id)
	invoice, err := peer.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: contractID, AmountRaw: "1", WitnessVout: 1,
	})
	if err != nil || invoice == nil {
		t.Fatalf("create the selected account's receive request: %v", err)
	}
	peerSnapshot, err := peer.rgbManager.readRGB11Local(walletID)
	if err != nil || len(peerSnapshot.EngineRecords) != 1 {
		t.Fatalf("read the persisted receive request and its key: %v", err)
	}
	incoming := *prior
	incoming.EngineRecords = append(slices.Clone(prior.EngineRecords), peerSnapshot.EngineRecords...)
	incoming.ProjectionRecords = append(slices.Clone(prior.ProjectionRecords), peerSnapshot.ProjectionRecords...)
	pack, err := rgb11wallet.RecoveryPackageFromSnapshot(&incoming, 0)
	if err != nil {
		t.Fatal(err)
	}
	payloads[0].Payload, err = rgb11wallet.EncodeRecoveryPackage(pack)
	if err != nil {
		t.Fatal(err)
	}

	fault := &spliceImportFault{failNthFlushDB: failNthFlushDB{KVDB: db, failAt: 2}}
	fault.beforeSecond = func() {
		// Read the original engine store, whose DB has really committed the
		// first scope. This distinguishes a real write from a no-op flush.
		request := peerSnapshot.EngineRecords[0]
		raw, err := receiver.rgbManager.engineStore.Get([]byte(request.Key))
		if err != nil || !bytes.Equal(raw, request.Value) {
			t.Error("the first scope did not durably apply the selected request before the second flush")
		}
	}
	func() {
		receiver.db = fault
		defer func() { receiver.db = db }()
		err = provider.Import(catalog, payloads)
	}()
	if err == nil || !strings.Contains(err.Error(), "injected RGB11 post-broadcast persistence failure") ||
		strings.Contains(err.Error(), "rollback failed") || fault.count != 3 || fault.hits != 1 {
		t.Fatalf("expected a first commit, second failure, and compensating commit: flushes=%d faults=%d err=%v",
			fault.count, fault.hits, err)
	}
	restored, err := receiver.rgbManager.readRGB11Local(walletID)
	if err != nil || rgb11SnapshotChanged(prior, restored) {
		t.Fatalf("compensation did not restore both exact snapshot domains: %v", err)
	}
	lock, err := db.Read(lockKey)
	if err != nil || !bytes.Equal(lock, priorLock) || !receiver.utxoLockerL1.IsLocked(record.Point) {
		t.Fatalf("compensation did not restore the exact durable carrier lock: %v", err)
	}
}

type spliceImportFault struct {
	failNthFlushDB
	beforeSecond func()
}

type spliceImportBatch struct {
	indexer.WriteBatch
	fault *spliceImportFault
}

func (f *spliceImportFault) NewAtomicWriteBatch() indexer.WriteBatch {
	return &spliceImportBatch{WriteBatch: f.failNthFlushDB.NewAtomicWriteBatch(), fault: f}
}

func (b *spliceImportBatch) Flush() error {
	b.fault.mu.Lock()
	second := b.fault.count == 1
	b.fault.mu.Unlock()
	if second {
		b.fault.beforeSecond()
	}
	return b.WriteBatch.Flush()
}

// Only records results from the real resolution/recheck. It does not
// add any reads, synthesize absence, or implement another fault source.
type rgb11OrdinarySpliceAbsenceResult struct {
	absent bool
	err    error
}

type rgb11OrdinarySpliceAbsenceProbe struct {
	*rgb11ArchivedSpliceFixtureEvidence
	target  string
	results []rgb11OrdinarySpliceAbsenceResult
}

func (p *rgb11OrdinarySpliceAbsenceProbe) spliceTxAbsent(txid string) (bool, error) {
	absent, err := p.rgb11ArchivedSpliceFixtureEvidence.spliceTxAbsent(txid)
	if txid == p.target {
		p.mu.Lock()
		p.results = append(p.results, rgb11OrdinarySpliceAbsenceResult{absent, err})
		p.mu.Unlock()
	}
	return absent, err
}

func checkCoreSpliceRPC(t *testing.T, receiver *Manager, evidence *rgb11ArchivedSpliceFixtureEvidence,
	record *rgb11SpliceRecipient, signed *wire.MsgTx, pkg *rgb11wallet.ChannelPackage, sibling *RGB11IssueResult,
	funding []l1CarrierPoint, accepted l1CarrierPoint, blockRaw string, assertHold func()) {
	t.Helper()
	ctx := t.Context()
	txid, parent := signed.TxID(), funding[len(funding)-1]
	chain := evidence.coreE2EChain
	frontier := func(block l1CarrierPoint) *rgb11RecoveryFrontier {
		return &rgb11RecoveryFrontier{epoch: receiver.l1CarrierReorgEpoch.Load(), observation: block,
			requireExactTip: true, requireMined: &block, minedRecipientPoint: record.Point, minedWitness: signed.WitnessHash().String()}
	}
	importAt := func(tx *wire.MsgTx, block l1CarrierPoint) {
		t.Helper()
		c := context.WithValue(ctx, rgb11SpliceRecipientFrontierKey{}, frontier(block))
		if _, err := receiver.rgbManager.importObservedRGB11ChannelTransferAttempt(c, tx, pkg, record.Point); err != nil {
			t.Fatalf("import exact original Core receipt: %v", err)
		}
	}
	loadArchive := func() ([]byte, *rgb11SpliceRecipientCompletion) {
		t.Helper()
		raw, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(record.Point))
		if err != nil {
			t.Fatal(err)
		}
		a, err := readRGB11SpliceCompletion(raw)
		if err != nil {
			t.Fatal(err)
		}
		return raw, a
	}
	assertAmount := func(asset indexer.AssetName, point, value string) {
		t.Helper()
		n, locked, err := receiver.GetAssetAmountForJS(record.Address, asset.String())
		if err != nil || n == nil || n.String() != value || locked == nil || locked.Sign() != 0 {
			t.Fatalf("Core published wrong holding: available=%v locked=%v err=%v", n, locked, err)
		}
		points, err := receiver.selectLocalL1Asset(record.Address, &asset, n, nil)
		if err != nil || !slices.Equal(points, []string{point}) {
			t.Fatalf("Core did not publish the exact available carrier: %v", err)
		}
	}
	applyCoreSpliceBlock(t, receiver, accepted, blockRaw)
	importAt(signed, accepted)
	claim, err := receiver.db.Read(rgb11SpliceRecipientKey(record.Point))
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.completeRGB11SpliceRecipient(receiver.rgbManager, record, claim, signed, frontier(accepted)); err != nil {
		t.Fatalf("complete exact original receipt: %v", err)
	}
	archive, prior := loadArchive()
	var expectedWitness bytes.Buffer
	if err := signed.Serialize(&expectedWitness); err != nil || prior.Mined != accepted ||
		!bytes.Equal(prior.Witness, expectedWitness.Bytes()) {
		t.Fatalf("archive did not record the exact original signed bytes and authenticated block: %v", err)
	}
	if _, err := receiver.db.Read(rgb11SpliceRecipientKey(record.Point)); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("the accepted receipt still has an unarchived claim: %v", err)
	}
	originalProof, err := receiver.rgbManager.projectionStore.LoadProof(record.Point, record.Asset)
	if err != nil || !rgb11ProofIsAvailable(originalProof, nil) {
		t.Fatalf("normal archived B must be selectable before the fork: %v", err)
	}
	identity, err := rgb11SpliceRecvProofID(originalProof)
	if err != nil || identity != prior.Allocation {
		t.Fatalf("original proof does not belong to the archived receipt: %v", err)
	}
	siblingLock := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, sibling.OutPoints[0]))
	lockBefore, err := receiver.db.Read(siblingLock)
	if err != nil {
		t.Fatal(err)
	}
	assertAmount(record.Asset, record.Point, "40")
	assertAmount(sibling.AssetName, sibling.OutPoints[0], "13")
	assertHold()
	sends := chain.broadcastCount()

	oldTip := l1CarrierFixtureTip(accepted, append(slices.Clone(funding), accepted), nil)
	old, err := buildRGB11L1MonitorCheckpoint(oldTip.point, oldTip.hashAt)
	if err != nil {
		t.Fatal(err)
	}
	reward := wire.NewMsgTx(wire.TxVersion)
	reward.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex},
		[]byte{1, byte(parent.Height + 1)}, nil))
	reward.AddTxOut(wire.NewTxOut(0, []byte{0x51}))
	siblingBlock, siblingRaw := l1CarrierFixtureBlockWithTx(t, parent, reward, 52)
	branch := append(slices.Clone(funding), siblingBlock)
	siblingTip := l1CarrierFixtureTip(siblingBlock, branch, map[string]string{siblingBlock.Hash: siblingRaw})
	notice := observedRGBChange(t, old, siblingTip.point, siblingTip.hashAt)
	ancestor := RGB11L1ChainPoint(parent)
	notice.CommonAncestor = &ancestor
	// The confirmed transaction was displaced and has not been readmitted.
	// Keep the original signed bytes only in the immutable wallet archive.
	evidence.mu.Lock()
	evidence.tip = siblingBlock
	evidence.status[txid] = rgb11wallet.BitcoinTxStatus{TxID: txid}
	evidence.absentSplice, evidence.failSpliceRecheck = record.Point, true
	delete(evidence.raw, txid)
	for _, in := range signed.TxIn {
		delete(evidence.spent, in.PreviousOutPoint.String())
	}
	for n := range signed.TxOut {
		delete(evidence.outputs, fmt.Sprintf("%s:%d", txid, n))
	}
	evidence.mu.Unlock()
	missing, err := evidence.GetUTXO(record.Point)
	status, statusErr := evidence.GetTxStatus(txid)
	if err != nil || missing != nil || statusErr != nil || status == nil || status.Confirmed || status.InMempool {
		t.Fatal("replacement view must really omit the exact original transaction and output")
	}
	if err := receiver.BeginL1BranchRecovery(int(accepted.Height), accepted.Hash, siblingBlock.Hash); err != nil {
		t.Fatal(err)
	}
	if err := receiver.RewindL1State(parent.Height); err != nil {
		t.Fatal(err)
	}
	if err := receiver.SaveL1BranchRollback(int(parent.Height), parent.Hash, coreSpliceFixtureWindow); err != nil {
		t.Fatal(err)
	}
	applyCoreSpliceBlock(t, receiver, siblingBlock, siblingRaw)
	coreFork, coreTip := receiver.coreL1BranchState()
	if coreTip != siblingBlock || !coreFork.readyAt(coreTip) {
		t.Fatal("Core did not apply the detected sibling")
	}
	probe := &rgb11OrdinarySpliceAbsenceProbe{rgb11ArchivedSpliceFixtureEvidence: evidence, target: txid}
	if err := func() error {
		runtime := receiver.rgbManager
		previous := runtime.evidence
		runtime.evidence = probe
		defer func() { runtime.evidence = previous }()
		return runtime.handleL1MonitorTick(ctx, siblingTip.point, siblingTip.hashAt, notice)
	}(); err != nil {
		t.Fatal(err)
	}
	probe.mu.Lock()
	reads := slices.Clone(probe.results)
	probe.mu.Unlock()
	if len(reads) != 2 || !reads[0].absent || reads[0].err != nil || reads[1].absent ||
		reads[1].err == nil || reads[1].err.Error() != "-28: Loading block index" {
		t.Fatalf("ordinary absence plus temporarily unavailable exact recheck wasn't observed: %d reads", len(reads))
	}
	if err := receiver.acknowledgeCoreL1Branch(coreFork, coreTip); err != nil {
		t.Fatal(err)
	}
	proof, err := receiver.rgbManager.projectionStore.LoadProof(record.Point, record.Asset)
	if err != nil || proof == nil || proof.Status != "valid" || proof.Confirmations != 0 ||
		rgb11ProofIsAvailable(proof, nil) || !receiver.utxoLockerL1.IsLocked(record.Point) ||
		evidence.spliceAbsenceReads != 2 || chain.broadcastCount() != sends {
		t.Fatalf("one temporary recheck error did not keep exact B pending and protected: reads=%d err=%v", evidence.spliceAbsenceReads, err)
	}
	if got, err := rgb11SpliceRecvProofID(proof); err != nil || got != identity {
		t.Fatalf("the read error changed the original receipt identity: %v", err)
	}
	if pinned, _ := loadArchive(); !bytes.Equal(archive, pinned) {
		t.Fatal("transient RPC unavailability changed the immutable receipt or signed archive")
	}
	if lock, err := receiver.db.Read(siblingLock); err != nil || !bytes.Equal(lock, lockBefore) {
		t.Fatal("recheck rewrote the unrelated healthy lock")
	}
	if checkpoint, err := receiver.rgbManager.loadRGB11L1MonitorCheckpoint(); err != nil || checkpoint.Tip != siblingTip.point {
		t.Fatalf("Core did not finish the authentic replacement checkpoint: %v", err)
	}
	if active, _ := receiver.coreL1BranchState(); active != nil || receiver.newL1CarrierMonitor() != nil {
		t.Fatal("Core did not finish branch recovery on its real consumer")
	}
	for _, fault := range receiver.rgbManager.rgb11ScopeState().ProofFaults {
		if fault.OutPoint == record.Point {
			t.Fatal("temporary indexer unavailability must not mark the exact receipt as damaged")
		}
	}
	assertAmount(sibling.AssetName, sibling.OutPoints[0], "13")
	assertHold()
	t.Log("the exact original splice stayed pending on a real sibling branch after the second lookup encountered ordinary RPC unavailability")
}

// An external peer can reintroduce the exact original transaction without
// advancing the accepted block. Apply that single ordinary admission in the
// test chain before the second read, not by overriding a response.
type rgb11OrdinarySpliceMempoolProbe struct {
	*rgb11ArchivedSpliceFixtureEvidence
	target       string
	original     []byte
	branch       l1CarrierPoint
	calls        int
	tips         []l1CarrierPoint
	results      []rgb11OrdinarySpliceAbsenceResult
	admitted     bool
	admissionErr error
}

func (p *rgb11OrdinarySpliceMempoolProbe) spliceTxAbsent(txid string) (bool, error) {
	if txid != p.target {
		return p.rgb11ArchivedSpliceFixtureEvidence.spliceTxAbsent(txid)
	}
	p.mu.Lock()
	p.tips = append(p.tips, p.tip)
	p.mu.Unlock()
	p.calls++
	if p.calls == 2 {
		p.admissionErr = p.admitOriginalFromPeer()
		p.admitted = p.admissionErr == nil
	}
	absent, err := p.rgb11ArchivedSpliceFixtureEvidence.spliceTxAbsent(txid)
	p.results = append(p.results, rgb11OrdinarySpliceAbsenceResult{absent, err})
	return absent, err
}

func (p *rgb11OrdinarySpliceMempoolProbe) admitOriginalFromPeer() error {
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(p.original)); err != nil || tx.TxID() != p.target || !tx.HasWitness() {
		return errors.New("peer did not supply the exact previously archived signed transaction")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	old, exists := p.status[p.target]
	if p.tip != p.branch || !exists || old.InMempool || old.Confirmed || len(p.raw[p.target]) != 0 {
		return errors.New("peer admission expects the true absence on the same accepted branch")
	}
	prevouts := make(map[wire.OutPoint]*wire.TxOut, len(tx.TxIn))
	for _, in := range tx.TxIn {
		point := in.PreviousOutPoint.String()
		prev := p.outputs[point]
		if prev == nil || p.spent[point] != "" {
			return errors.New("original input no longer present and unspent on the accepted branch")
		}
		out := prev.OutValue
		prevouts[in.PreviousOutPoint] = &out
	}
	if err := VerifySignedTx(&tx, txscript.NewMultiPrevOutFetcher(prevouts)); err != nil {
		return fmt.Errorf("readmit the exact archived witness into the test mempool: %w", err)
	}
	p.raw[p.target] = bytes.Clone(p.original)
	p.status[p.target] = rgb11wallet.BitcoinTxStatus{TxID: p.target, InMempool: true}
	for _, in := range tx.TxIn {
		p.spent[in.PreviousOutPoint.String()] = p.target
	}
	for i, out := range tx.TxOut {
		if txscript.IsUnspendable(out.PkScript) {
			continue
		}
		output := indexer.NewTxOutput(out.Value)
		output.OutPointStr = fmt.Sprintf("%s:%d", p.target, i)
		output.OutValue.PkScript = bytes.Clone(out.PkScript)
		p.outputs[output.OutPointStr] = output
	}
	p.absentSplice = ""
	return nil
}

func checkCoreSpliceMempool(t *testing.T, receiver *Manager, evidence *rgb11ArchivedSpliceFixtureEvidence,
	record *rgb11SpliceRecipient, signed *wire.MsgTx, pkg *rgb11wallet.ChannelPackage, sibling *RGB11IssueResult,
	funding []l1CarrierPoint, accepted l1CarrierPoint, blockRaw string, assertHold func()) {
	t.Helper()
	ctx := t.Context()
	txid, parent := signed.TxID(), funding[len(funding)-1]
	chain := evidence.coreE2EChain
	frontier := func(block l1CarrierPoint) *rgb11RecoveryFrontier {
		return &rgb11RecoveryFrontier{epoch: receiver.l1CarrierReorgEpoch.Load(), observation: block,
			requireExactTip: true, requireMined: &block, minedRecipientPoint: record.Point, minedWitness: signed.WitnessHash().String()}
	}
	importAt := func(tx *wire.MsgTx, block l1CarrierPoint) {
		t.Helper()
		c := context.WithValue(ctx, rgb11SpliceRecipientFrontierKey{}, frontier(block))
		if _, err := receiver.rgbManager.importObservedRGB11ChannelTransferAttempt(c, tx, pkg, record.Point); err != nil {
			t.Fatalf("import exact original Core receipt: %v", err)
		}
	}
	loadArchive := func() ([]byte, *rgb11SpliceRecipientCompletion) {
		t.Helper()
		raw, err := receiver.db.Read(rgb11SpliceRecipientCompleteKey(record.Point))
		if err != nil {
			t.Fatal(err)
		}
		a, err := readRGB11SpliceCompletion(raw)
		if err != nil {
			t.Fatal(err)
		}
		return raw, a
	}
	assertAmount := func(asset indexer.AssetName, point, value string) {
		t.Helper()
		n, locked, err := receiver.GetAssetAmountForJS(record.Address, asset.String())
		if err != nil || n == nil || n.String() != value || locked == nil || locked.Sign() != 0 {
			t.Fatalf("Core published wrong holding: available=%v locked=%v err=%v", n, locked, err)
		}
		points, err := receiver.selectLocalL1Asset(record.Address, &asset, n, nil)
		if err != nil || !slices.Equal(points, []string{point}) {
			t.Fatalf("Core did not publish the exact available carrier: %v", err)
		}
	}
	applyCoreSpliceBlock(t, receiver, accepted, blockRaw)
	importAt(signed, accepted)
	claim, err := receiver.db.Read(rgb11SpliceRecipientKey(record.Point))
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.completeRGB11SpliceRecipient(receiver.rgbManager, record, claim, signed, frontier(accepted)); err != nil {
		t.Fatalf("complete exact original receipt: %v", err)
	}
	archive, prior := loadArchive()
	var expectedWitness bytes.Buffer
	if err := signed.Serialize(&expectedWitness); err != nil || prior.Mined != accepted ||
		!bytes.Equal(prior.Witness, expectedWitness.Bytes()) {
		t.Fatalf("archive did not record the exact original signed bytes and authenticated block: %v", err)
	}
	if _, err := receiver.db.Read(rgb11SpliceRecipientKey(record.Point)); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("the accepted receipt still has an unarchived claim: %v", err)
	}
	originalProof, err := receiver.rgbManager.projectionStore.LoadProof(record.Point, record.Asset)
	if err != nil || !rgb11ProofIsAvailable(originalProof, nil) {
		t.Fatalf("normal archived B must be selectable before the fork: %v", err)
	}
	identity, err := rgb11SpliceRecvProofID(originalProof)
	if err != nil || identity != prior.Allocation {
		t.Fatalf("original proof does not belong to the archived receipt: %v", err)
	}
	siblingLock := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, sibling.OutPoints[0]))
	lockBefore, err := receiver.db.Read(siblingLock)
	if err != nil {
		t.Fatal(err)
	}
	assertAmount(record.Asset, record.Point, "40")
	assertAmount(sibling.AssetName, sibling.OutPoints[0], "13")
	assertHold()
	sends := chain.broadcastCount()

	oldTip := l1CarrierFixtureTip(accepted, append(slices.Clone(funding), accepted), nil)
	old, err := buildRGB11L1MonitorCheckpoint(oldTip.point, oldTip.hashAt)
	if err != nil {
		t.Fatal(err)
	}
	reward := wire.NewMsgTx(wire.TxVersion)
	reward.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex},
		[]byte{1, byte(parent.Height + 1)}, nil))
	reward.AddTxOut(wire.NewTxOut(0, []byte{0x51}))
	siblingBlock, siblingRaw := l1CarrierFixtureBlockWithTx(t, parent, reward, 52)
	branch := append(slices.Clone(funding), siblingBlock)
	siblingTip := l1CarrierFixtureTip(siblingBlock, branch, map[string]string{siblingBlock.Hash: siblingRaw})
	notice := observedRGBChange(t, old, siblingTip.point, siblingTip.hashAt)
	ancestor := RGB11L1ChainPoint(parent)
	notice.CommonAncestor = &ancestor
	// The confirmed transaction was displaced and has not been readmitted.
	// Keep the original signed bytes only in the immutable wallet archive.
	evidence.mu.Lock()
	evidence.tip = siblingBlock
	evidence.status[txid] = rgb11wallet.BitcoinTxStatus{TxID: txid}
	evidence.absentSplice = record.Point
	delete(evidence.raw, txid)
	for _, in := range signed.TxIn {
		delete(evidence.spent, in.PreviousOutPoint.String())
	}
	for n := range signed.TxOut {
		delete(evidence.outputs, fmt.Sprintf("%s:%d", txid, n))
	}
	evidence.mu.Unlock()
	missing, err := evidence.GetUTXO(record.Point)
	status, statusErr := evidence.GetTxStatus(txid)
	if err != nil || missing != nil || statusErr != nil || status == nil || status.Confirmed || status.InMempool {
		t.Fatal("replacement view must really omit the exact original transaction and output")
	}
	if err := receiver.BeginL1BranchRecovery(int(accepted.Height), accepted.Hash, siblingBlock.Hash); err != nil {
		t.Fatal(err)
	}
	if err := receiver.RewindL1State(parent.Height); err != nil {
		t.Fatal(err)
	}
	if err := receiver.SaveL1BranchRollback(int(parent.Height), parent.Hash, coreSpliceFixtureWindow); err != nil {
		t.Fatal(err)
	}
	applyCoreSpliceBlock(t, receiver, siblingBlock, siblingRaw)
	coreFork, coreTip := receiver.coreL1BranchState()
	if coreTip != siblingBlock || !coreFork.readyAt(coreTip) {
		t.Fatal("Core did not apply the detected sibling")
	}
	probe := &rgb11OrdinarySpliceMempoolProbe{
		rgb11ArchivedSpliceFixtureEvidence: evidence, target: txid,
		original: bytes.Clone(prior.Witness), branch: siblingBlock,
	}
	if err := func() error {
		runtime := receiver.rgbManager
		previous := runtime.evidence
		runtime.evidence = probe
		defer func() { runtime.evidence = previous }()
		return runtime.handleL1MonitorTick(ctx, siblingTip.point, siblingTip.hashAt, notice)
	}(); err != nil {
		t.Fatal(err)
	}
	reads := probe.results
	if len(reads) != 2 || !reads[0].absent || reads[0].err != nil ||
		reads[1].absent || reads[1].err != nil || probe.admissionErr != nil || !probe.admitted ||
		!slices.Equal(probe.tips, []l1CarrierPoint{siblingBlock, siblingBlock}) {
		t.Fatalf("the exact recheck never observed genuine original-witness mempool admission: %d reads, admission=%v", len(reads), probe.admissionErr)
	}
	poolStatus, err := evidence.GetTxStatus(txid)
	poolRaw, rawErr := evidence.GetRawTx(txid)
	poolOutput, outputErr := evidence.GetUTXO(record.Point)
	poolTip, tipErr := evidence.GetTip()
	if err != nil || poolStatus == nil || !poolStatus.InMempool || poolStatus.Confirmed ||
		poolStatus.Confirmations != 0 || poolStatus.BlockHeight != 0 || poolStatus.BlockHash != "" ||
		rawErr != nil || !bytes.Equal(poolRaw, prior.Witness) || outputErr != nil || poolOutput == nil ||
		poolOutput.Value != signed.TxOut[1].Value || !bytes.Equal(poolOutput.PkScript, signed.TxOut[1].PkScript) ||
		poolOutput.Confirmations != 0 || tipErr != nil || poolTip == nil ||
		poolTip.Height != siblingBlock.Height || poolTip.BlockHash != siblingBlock.Hash {
		t.Fatal("ordinary mempool transition did not preserve one consistent transaction, output and accepted branch")
	}
	for _, in := range signed.TxIn {
		spend, err := evidence.GetOutspend(in.PreviousOutPoint.String())
		if err != nil || spend == nil || !spend.Spent || spend.SpendingTx != txid {
			t.Fatalf("the same mempool ledger did not spend the original input: %v", err)
		}
	}
	if err := receiver.acknowledgeCoreL1Branch(coreFork, coreTip); err != nil {
		t.Fatal(err)
	}
	proof, err := receiver.rgbManager.projectionStore.LoadProof(record.Point, record.Asset)
	if err != nil || proof == nil || proof.Status != "valid" || proof.Confirmations != 0 ||
		rgb11ProofIsAvailable(proof, nil) || !receiver.utxoLockerL1.IsLocked(record.Point) ||
		chain.broadcastCount() != sends {
		t.Fatalf("same-witness mempool admission did not keep exact B pending and protected: %v", err)
	}
	if got, err := rgb11SpliceRecvProofID(proof); err != nil || got != identity {
		t.Fatalf("mempool admission changed the original receipt identity: %v", err)
	}
	if pinned, _ := loadArchive(); !bytes.Equal(archive, pinned) {
		t.Fatal("mempool admission changed the immutable receipt or signed archive")
	}
	if lock, err := receiver.db.Read(siblingLock); err != nil || !bytes.Equal(lock, lockBefore) {
		t.Fatal("recheck rewrote the unrelated healthy lock")
	}
	if checkpoint, err := receiver.rgbManager.loadRGB11L1MonitorCheckpoint(); err != nil || checkpoint.Tip != siblingTip.point {
		t.Fatalf("Core did not finish the authentic replacement checkpoint: %v", err)
	}
	if active, _ := receiver.coreL1BranchState(); active != nil || receiver.newL1CarrierMonitor() != nil {
		t.Fatal("Core did not finish branch recovery on its real consumer")
	}
	for _, fault := range receiver.rgbManager.rgb11ScopeState().ProofFaults {
		if fault.OutPoint == record.Point {
			t.Fatal("same-witness mempool presence must not mark the exact receipt as damaged")
		}
	}
	assertAmount(sibling.AssetName, sibling.OutPoints[0], "13")
	assertHold()
	t.Log("the exact original splice was readmitted by the same fixture mempool during the second lookup and stayed pending")
}

func applyCoreSpliceBlock(t *testing.T, receiver *Manager, point l1CarrierPoint, serialized string) {
	t.Helper()
	raw, err := hex.DecodeString(serialized)
	if err != nil {
		t.Fatal(err)
	}
	block, err := btcutil.NewBlockFromBytes(raw)
	if err != nil || block.Hash().String() != point.Hash {
		t.Fatalf("malformed exact Core fixture block: %v", err)
	}
	if err := receiver.CheckL1BlockForCheckpoint(context.Background(), block, point.Height); err != nil {
		t.Fatal(err)
	}
	if err := receiver.SaveBlockMonitorProgress(true, int(point.Height), point.Hash, coreSpliceFixtureWindow); err != nil {
		t.Fatal(err)
	}
}

// Make a test Bitcoin block with a genuine BIP141 coinbase commitment to
// the full signed transaction. A TxID-only Merkle fixture is insufficient.
func alternateSpliceWitness(t *testing.T, wallet *InternalWallet, signed *wire.MsgTx, prevout txscript.PrevOutputFetcher) *wire.MsgTx {
	t.Helper()
	tx := signed.Copy()
	hash, err := txscript.CalcTaprootSignatureHash(txscript.NewTxSigHashes(tx, prevout), txscript.SigHashDefault, tx, 0, prevout)
	if err != nil {
		t.Fatal(err)
	}
	key := txscript.TweakTaprootPrivKey(*wallet.getPaymentPrivKey(), nil)
	alternate, err := schnorr.Sign(key, hash, schnorr.CustomNonce([32]byte{7, 3, 2}))
	if err != nil {
		t.Fatal(err)
	}
	tx.TxIn[0].Witness = wire.TxWitness{alternate.Serialize()}
	if tx.TxID() != signed.TxID() || tx.WitnessHash() == signed.WitnessHash() {
		t.Fatal("fixture needs a different witness for the same transaction")
	}
	if err := VerifySignedTx(tx, prevout); err != nil {
		t.Fatalf("replacement must have valid Bitcoin signatures: %v", err)
	}
	return tx
}

func spliceWitnessBlock(t *testing.T, parent l1CarrierPoint, tx *wire.MsgTx, nonce uint32) (l1CarrierPoint, string) {
	t.Helper()
	prev, err := chainhash.NewHashFromStr(parent.Hash)
	if err != nil {
		t.Fatal(err)
	}
	coinbase := wire.NewMsgTx(wire.TxVersion)
	reserved := make([]byte, chainhash.HashSize)
	coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: ^uint32(0)}, []byte{0x01, 0x01}, wire.TxWitness{reserved}))
	txs := []*btcutil.Tx{btcutil.NewTx(coinbase), btcutil.NewTx(tx)}
	witnessTree := blockchain.BuildMerkleTreeStore(txs, true)
	preimage := append(append([]byte(nil), witnessTree[len(witnessTree)-1][:]...), reserved...)
	commitment := chainhash.DoubleHashB(preimage)
	coinbase.AddTxOut(wire.NewTxOut(0, append([]byte{0x6a, 0x24, 0xaa, 0x21, 0xa9, 0xed}, commitment...)))
	// Fresh wrappers avoid any cached coinbase hash from the witness tree.
	txs[0] = btcutil.NewTx(coinbase)
	tree := blockchain.BuildMerkleTreeStore(txs, false)
	header := wire.BlockHeader{Version: 1, PrevBlock: *prev, MerkleRoot: *tree[len(tree)-1],
		Timestamp: time.Unix(parent.Height+1, 0), Nonce: nonce}
	block := wire.NewMsgBlock(&header)
	for _, transaction := range txs {
		if err := block.AddTransaction(transaction.MsgTx()); err != nil {
			t.Fatal(err)
		}
	}
	if err := blockchain.ValidateWitnessCommitment(btcutil.NewBlock(block)); err != nil {
		t.Fatalf("invalid synthetic witness commitment: %v", err)
	}
	var raw bytes.Buffer
	if err := block.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	return l1CarrierPoint{Height: parent.Height + 1, Hash: block.BlockHash().String()}, hex.EncodeToString(raw.Bytes())
}

type spliceEndReadDB struct {
	indexer.KVDB
	key       []byte
	afterMiss func()
	failReads map[string]int
}

func (db *spliceEndReadDB) NewAtomicWriteBatch() indexer.WriteBatch {
	return db.KVDB.(interface{ NewAtomicWriteBatch() indexer.WriteBatch }).NewAtomicWriteBatch()
}

func (db *spliceEndReadDB) Read(key []byte) ([]byte, error) {
	if db.failReads[string(key)] > 0 {
		db.failReads[string(key)]--
		return nil, errors.New("injected transient exact splice read failure")
	}
	raw, err := db.KVDB.Read(key)
	if db.afterMiss != nil && bytes.Equal(key, db.key) && errors.Is(err, indexer.ErrKeyNotFound) {
		run := db.afterMiss
		db.afterMiss = nil
		run()
	}
	return raw, err
}

func TestSpliceAbsenceWireCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		absent bool
	}{
		{err: fmt.Errorf("%w: selected output", errBTCOutpointAbsent), absent: true},
		{err: errors.New("-5: No such mempool or blockchain transaction. Use gettransaction for wallet transactions."), absent: true},
		{err: errors.New("-5: No such mempool transaction. Use -txindex or provide a block hash.")},
		{err: errors.New("-28: Loading block index...")},
		{err: errors.New("HTTP 503: upstream request timeout")},
		{err: nil},
	} {
		if got := bitcoinOutputIsAbsent(tc.err); got != tc.absent {
			t.Fatalf("Bitcoin status classification for %v: got=%v absent=%v", tc.err, got, tc.absent)
		}
	}
}

func TestCoreSplicePinsNoopLocker(t *testing.T) {
	db := newMemoryKVDB()
	locker := NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)
	batch := db.NewWriteBatch()
	defer batch.Close()
	point := strings.Repeat("b", 64) + ":1"
	plan := rgb11LockPlan{spliceUnspent: map[string]bool{point: true}}
	finish, err := locker.stageRGB11LockPlan(batch, plan)
	if err != nil || finish == nil {
		t.Fatalf("exact no-op holder did not pin Locker through publish: %v", err)
	}
	if locker.mutex.TryLock() {
		locker.mutex.Unlock()
		t.Fatal("no-op stage had already released Locker")
	}
	finish(false)
	// Simulate a sibling context committing an exact spent exclusion
	// which is not yet in this Locker's cached map.
	raw, err := EncodeToBytes(int64(109))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write([]byte(locker.protectedSpentPrefix()+point), raw); err != nil {
		t.Fatal(err)
	}
	if done, err := locker.stageRGB11LockPlan(batch, plan); done != nil || !errors.Is(err, ErrRGB11AssetPreservation) {
		t.Fatalf("stale Locker cache ignored exact durable spend: %v", err)
	}
}

func TestSpliceStrictStatusWire(t *testing.T) {
	txid := strings.Repeat("a", 64)
	for _, sample := range []struct {
		json        string
		absent, bad bool
	}{
		{`{"exists":false,"error":"-5: No such mempool or blockchain transaction. Use gettransaction for wallet transactions."}`, true, false},
		{`{"exists":false}`, true, false},
		{`{}`, false, false},
		{`{"exists":false,"error":"-28: Loading block index..."}`, false, true},
		{`{"exists":false,"error":"503: upstream unavailable"}`, false, true},
		{`{"exists":true,"in_mempool":true}`, false, false},
		{`{"exists":true,"confirmed":true,"confirmations":4}`, false, false},
		{`{"exists":true,"error":"-5: No such mempool or blockchain transaction."}`, false, true},
	} {
		var row spliceTxStatusRow
		if err := json.Unmarshal([]byte(sample.json), &row); err != nil {
			t.Fatal(err)
		}
		row.TxID = txid
		if absent, err := decodeSpliceTxAbsence(txid, &row); absent != sample.absent || (err != nil) != sample.bad {
			t.Fatalf("wire status %s: absent=%t err=%v", sample.json, absent, err)
		}
	}
	if absent, err := decodeSpliceTxAbsence(txid, nil); absent || err == nil {
		t.Fatal("no exact status row must never be accepted as a disappearance")
	}
}

func TestSpliceEndRetryKeepsNewToken(t *testing.T) {
	db := newMemoryKVDB()
	point := strings.Repeat("a", 64) + ":1"
	archiveKey := rgb11SpliceRecipientCompleteKey(point)
	end := rgb11SpliceOriginEndKey(point)
	if err := db.Write(end, bytes.Repeat([]byte{9}, sha256.Size)); err != nil {
		t.Fatal(err)
	}
	p := &Manager{}
	wrapped := &spliceEndReadDB{KVDB: db, key: archiveKey}
	p.db = wrapped
	old := &spliceHoldEndToken{}
	p.rgbSpliceEndJobs.Store(point, old)
	wrapped.afterMiss = func() {
		// New event sees a transient exact read; preserve its distinct
		// retry token even as the old query returns known absence.
		wrapped.failReads = map[string]int{string(archiveKey): 1}
		p.queueSpliceHoldEnd(point)
	}
	p.retrySpliceHoldEnds()
	if token, ok := p.rgbSpliceEndJobs.Load(point); !ok || token == old || wrapped.afterMiss != nil {
		t.Fatal("an old completed retry deleted the concurrently requeued exact point")
	}
}

type spliceEndFaultDB struct {
	indexer.KVDB
	key  []byte
	fail bool
}

func (db *spliceEndFaultDB) Write(key, raw []byte) error {
	if db.fail && bytes.Equal(db.key, key) {
		return errors.New("injected exact origin end write failure")
	}
	return db.KVDB.Write(key, raw)
}

func TestSpliceOriginEndedAuthority(t *testing.T) {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 42}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(330, []byte{0x51}))
	point := (&wire.OutPoint{Hash: tx.TxHash()}).String()
	record := &rgb11SpliceRecipient{OriginReservation: 44, Channel: "exact-origin", Point: point}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	database := &spliceEndFaultDB{KVDB: newMemoryKVDB(), key: rgb11SpliceOriginEndKey(point), fail: true}
	if err := database.Write(rgb11SpliceRecipientKey(point), raw); err != nil {
		t.Fatal(err)
	}
	if err := database.Write(rgb11SpliceCatalogKey(record), raw); err != nil {
		t.Fatal(err)
	}
	owner := &Manager{db: database, cfg: &sdkcommon.Config{Mode: CLIENT_NODE},
		rgbSpliceOriginFlights: map[int64]rgbSpliceOriginFlight{44: {channel: record.Channel, point: point}}}
	// Independent native/IndexedDB Managers may both see the same DB.
	for _, mode := range []string{CLIENT_NODE, LIGHT_NODE} {
		reader := &Manager{db: database, cfg: &sdkcommon.Config{Mode: mode}}
		if retire, err := reader.mayRetireSpliceCatalog(record, raw, tx); retire || err != nil {
			t.Fatalf("%s absence guessed at another manager's still-active attempt: %t %v", mode, retire, err)
		}
	}
	origin := &SplicingReservation{SplicingDataInDB: SplicingDataInDB{
		ReservationBase: ReservationBase{Id: 44, IsInitiator: true}, ChannelId: record.Channel, AssetRecipientBound: true,
	}, SplicingOutput: &TxOutput{OutPointStr: point}}
	owner.finishSpliceOrigin(origin)
	restart := &Manager{db: database, cfg: &sdkcommon.Config{Mode: LIGHT_NODE}}
	if retire, err := restart.mayRetireSpliceCatalog(record, raw, tx); retire || err != nil {
		t.Fatalf("failed storage write became positive restart authority: %t %v", retire, err)
	}
	database.fail = false
	owner.retrySpliceOriginEnds() // same-process authoritative end can retry locally
	if retire, err := restart.mayRetireSpliceCatalog(record, raw, tx); !retire || err != nil {
		t.Fatalf("cold reader did not see exact durable end after local retry: %t %v", retire, err)
	}
	forged := *record
	forged.OriginReservation++
	changed, err := json.Marshal(&forged)
	if err != nil {
		t.Fatal(err)
	}
	if retire, err := restart.mayRetireSpliceCatalog(&forged, changed, tx); retire || !errors.Is(err, ErrRGB11AssetPreservation) {
		t.Fatalf("an ended marker authorized another origin: %t %v", retire, err)
	}
}

// Exercise the real Core checkpoint commit, not just the in-memory block
// observer. Failure keeps both sides old; a stale watch cannot return.
func TestCoreSpliceAckWatchCAS(t *testing.T) {
	for _, fate := range []string{"flush-failure", "removed-after-check"} {
		t.Run(fate, func(t *testing.T) {
			store := newMemoryKVDB()
			manager := &Manager{db: store, status: &Status{}, cfg: &sdkcommon.Config{Mode: SERVER_NODE},
				utxoLockerL1: NewUtxoLocker(store, nil, L1_NETWORK_BITCOIN)}
			parent := l1CarrierFixturePoint(100, "core exact witness parent")
			tx := wire.NewMsgTx(wire.TxVersion)
			input := wire.NewTxIn(&wire.OutPoint{Index: 2}, nil, wire.TxWitness{[]byte("fixture full witness")})
			tx.AddTxIn(input)
			tx.AddTxOut(wire.NewTxOut(330, []byte{txscript.OP_TRUE}))
			mined, encoded := spliceWitnessBlock(t, parent, tx, 12)
			point := tx.TxID() + ":0"
			watch := coreSpliceTrack{Original: l1CarrierFixturePoint(101, "old branch B"),
				WTxID: tx.WitnessHash().String(), Receipt: sha256.Sum256([]byte("receipt")), Allocation: sha256.Sum256([]byte("allocation"))}
			payload, err := json.Marshal(watch)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Write(coreSpliceWatchKey(point), payload); err != nil {
				t.Fatal(err)
			}
			if err := manager.SaveBlockMonitorProgress(true, int(parent.Height), parent.Hash, coreSpliceFixtureWindow); err != nil {
				t.Fatal(err)
			}
			raw, err := hex.DecodeString(encoded)
			if err != nil {
				t.Fatal(err)
			}
			block, err := btcutil.NewBlockFromBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.CheckL1BlockForCheckpoint(context.Background(), block, mined.Height); err != nil {
				t.Fatal(err)
			}
			if current, err := manager.readCoreSpliceTrack(point); err != nil || current != watch {
				t.Fatalf("block Check alone granted durable receipt authority: %+v %v", current, err)
			}
			switch fate {
			case "flush-failure":
				manager.db = &coreSpliceAckFault{KVDB: store}
				if err := manager.SaveBlockMonitorProgress(true, int(mined.Height), mined.Hash, coreSpliceFixtureWindow); !errors.Is(err, errCoreSpliceAckFault) {
					t.Fatalf("actual staged checkpoint did not hit the injected Flush: %v", err)
				}
				if loadStatusFromDB(store).SyncHeightL1 != int(parent.Height) {
					t.Fatal("failed ACK advanced its checkpoint")
				}
				if current, err := manager.readCoreSpliceTrack(point); err != nil || current != watch {
					t.Fatalf("failed ACK published a replacement witness: %+v %v", current, err)
				}
				manager.db = store
			case "removed-after-check":
				if err := store.Delete(coreSpliceWatchKey(point)); err != nil {
					t.Fatal(err)
				}
			}
			if err := manager.SaveBlockMonitorProgress(true, int(mined.Height), mined.Hash, coreSpliceFixtureWindow); err != nil {
				t.Fatal(err)
			}
			if loadStatusFromDB(store).SyncHeightL1 != int(mined.Height) {
				t.Fatal("successful ACK did not publish its checkpoint")
			}
			current, err := manager.readCoreSpliceTrack(point)
			if err != nil {
				t.Fatal(err)
			}
			if fate == "removed-after-check" && current != (coreSpliceTrack{}) {
				t.Fatalf("stale prepared Check resurrected removed custody: %+v", current)
			}
			if fate == "flush-failure" && (current.Mined != mined || current.MinedWTx != tx.WitnessHash().String()) {
				t.Fatalf("successful retry failed to store the exact accepted witness: %+v", current)
			}
		})
	}
}

var errCoreSpliceAckFault = errors.New("fixture Core splice ACK flush failure")

type coreSpliceAckFault struct{ indexer.KVDB }
type coreSpliceFaultBatch struct{ indexer.WriteBatch }

func (p *coreSpliceAckFault) NewAtomicWriteBatch() indexer.WriteBatch {
	return &coreSpliceFaultBatch{WriteBatch: p.KVDB.NewWriteBatch()}
}
func (*coreSpliceFaultBatch) Flush() error { return errCoreSpliceAckFault }
