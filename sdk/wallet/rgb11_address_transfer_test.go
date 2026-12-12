package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerdb "github.com/sat20-labs/indexer/indexer/db"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/btcec"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

type directReplyProbe struct {
	*rgb11MessageNodeClient
	attempts    []swire.DirectMessage
	acceptFirst bool
	committed   bool
}

func (c *directReplyProbe) SendMessageServiceReq(req *swire.MessageServiceRequest) (*swire.MessageServiceResponse, error) {
	if req.Action != swire.MessageServiceActionSendDirect {
		return c.rgb11MessageNodeClient.SendMessageServiceReq(req)
	}
	c.attempts = append(c.attempts, *req.Direct)
	if len(c.attempts) == 1 && !c.acceptFirst {
		return nil, context.DeadlineExceeded
	}
	resp, err := c.rgb11MessageNodeClient.SendMessageServiceReq(req)
	if err == nil {
		if len(c.attempts) == 1 {
			return nil, context.DeadlineExceeded
		}
		resp.MailboxCommitted = c.committed
	}
	return resp, err
}

type rgb11AddressEvidence struct {
	*rgb11FlowEvidence
	statusMu sync.Mutex
	statuses map[string]*rgb11wallet.BitcoinTxStatus
}

type rgb11AddressACKObservedMessageClient struct {
	*rgb11MessageNodeClient
	wallet            *InternalWallet
	beforeAcceptedACK func(*swire.DirectMessage) error
}

func (c *rgb11AddressACKObservedMessageClient) SendMessageServiceReq(
	req *swire.MessageServiceRequest) (*swire.MessageServiceResponse, error) {
	if c != nil && req != nil && req.Action == swire.MessageServiceActionSendDirect &&
		req.Direct != nil && c.wallet != nil && c.beforeAcceptedACK != nil {
		plain, err := c.wallet.DecryptFromAccount(req.Direct.RecipientAccount, req.Direct.Ciphertext)
		if err == nil {
			payload, decodeErr := decodeAccountMessagePayload(plain)
			if decodeErr == nil && payload.Kind == AccountMessageKindRGB11ACK {
				ack, ackErr := rgb11wallet.DecodeAddressACK(payload.Body)
				if ackErr == nil && ack.Status == RGB11AddressACKAccepted {
					if err := c.beforeAcceptedACK(req.Direct); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return c.rgb11MessageNodeClient.SendMessageServiceReq(req)
}

func verifyRGB11ACKUsesDurableLocalRecovery(t *testing.T, manager *Manager,
	transferID string, expectedRecord *swire.DKVSRecord) error {
	t.Helper()
	if manager == nil || expectedRecord == nil || transferID == "" {
		return fmt.Errorf("missing RGB11 ACK recovery assertion inputs")
	}
	state, err := manager.rgbManager.projectionStore.LoadTransferState(transferID)
	if err != nil {
		return err
	}
	expectedHash := dkvsindexer.RecordHash(expectedRecord)
	if state.DeliveryRecordKey != expectedRecord.Key ||
		state.DeliveryRecordHash != hex.EncodeToString(expectedHash[:]) {
		return fmt.Errorf("ACK attempted before actual AccountBound delivery identity was persisted")
	}
	if !manager.accountManagedRecoveryConfigured() {
		return nil
	}
	// ACK safety depends on durable local recovery material. DKVS publication is
	// asynchronous and must not be an extra transaction in the receive path.
	walletID, err := manager.rgbManager.RGB11WalletID()
	if err != nil {
		return err
	}
	snapshot, _, err := manager.rgbManager.exportRGB11WalletSnapshot(walletID)
	if err != nil {
		return err
	}
	recovery, err := rgb11wallet.RecoveryPackageFromSnapshot(snapshot, 0)
	if err != nil {
		return fmt.Errorf("ACK attempted before complete local recovery closure: %w", err)
	}
	found := false
	for _, record := range recovery.ProjectionRecords {
		if record.Key == "transfer-"+transferID {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("ACK recovery closure omitted its durable transfer")
	}
	if state.ReceiveRequestID == "" {
		return fmt.Errorf("ACK omitted the durable receive request identity")
	}
	if _, err := manager.rgbManager.engine.LoadReceive(state.ReceiveRequestID); err != nil {
		return err
	}
	module := rgb11LocalModuleForTest(t, manager)
	if module.Generation == 0 {
		return fmt.Errorf("ACK lost its durable module generation")
	}
	if module.Generation == module.Confirmed {
		// The async worker may have already confirmed this generation. Prove
		// that it contains this same complete closure instead of requiring dirty.
		entry, err := accountEntry(manager.accountSecret, module.AccountID, module.Provider, module.Scope)
		if err != nil || module.Baseline == nil {
			return fmt.Errorf("ACK has no confirmed module baseline")
		}
		payload, err := openAccountPayload(manager.accountSecret, module.AccountID, module.Network, entry, module.Baseline.Value)
		if err != nil {
			return err
		}
		defer zeroBytes(payload)
		confirmed, err := rgb11wallet.DecodeRecoveryPackage(payload)
		if err != nil || confirmed == nil || !sameRGB11SnapshotRecords(confirmed.EngineRecords, recovery.EngineRecords) ||
			!sameRGB11SnapshotRecords(confirmed.ProjectionRecords, recovery.ProjectionRecords) {
			return fmt.Errorf("ACK confirmed module omitted its current recovery closure")
		}
	}

	return nil
}

type rgb11ReadFault struct {
	rgb11wallet.BitcoinEvidenceProvider
	txid, outpoint string
	err            error
}

func (e *rgb11ReadFault) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	if txid == e.txid {
		return nil, e.err
	}
	return e.BitcoinEvidenceProvider.GetTxStatus(txid)
}

func (e *rgb11ReadFault) GetUTXO(outpoint string) (*rgb11wallet.BitcoinUTXO, error) {
	if outpoint == e.outpoint {
		return nil, e.err
	}
	return e.BitcoinEvidenceProvider.GetUTXO(outpoint)
}

func mustRGB11ConfiguredStore(t *testing.T, manager *Manager) *dkvsStore {
	t.Helper()
	store, err := manager.accountDKVSStore()
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func countRGB11Receives(t *testing.T, db indexer.KVDB) int {
	t.Helper()
	count := 0
	err := db.BatchRead([]byte("rgb11-engine-"), false, func(key, _ []byte) error {
		if bytes.Contains(key, []byte("-wallet/receive/")) {
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func nextRGB11AddressRecordOptions(client *SatsNetDKVSClient, keys []string,
	opts dkvsindexer.RecordOptions) dkvsindexer.RecordOptions {

	if opts.IssueHeight == 0 {
		opts.IssueHeight = uint64(time.Now().UnixMilli())
	}
	if opts.Seq != 0 {
		return opts
	}
	var maxSeq uint64
	for _, key := range keys {
		if key == "" || client == nil {
			continue
		}
		existing, err := client.GetRecord(key)
		if err == nil && existing != nil && existing.Seq > maxSeq {
			maxSeq = existing.Seq
		}
	}
	opts.Seq = maxSeq + 1
	return opts
}

func (e *rgb11AddressEvidence) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	e.statusMu.Lock()
	status := e.statuses[txid]
	if status != nil {
		copy := *status
		e.statusMu.Unlock()
		return &copy, nil
	}
	e.statusMu.Unlock()
	return e.rgb11FlowEvidence.GetTxStatus(txid)
}

func (e *rgb11AddressEvidence) setStatus(txid string, status rgb11wallet.BitcoinTxStatus) {
	e.statusMu.Lock()
	copy := status
	e.statuses[txid] = &copy
	e.statusMu.Unlock()
}

func TestRGB11AddressCodecsAndAccountEncryption(t *testing.T) {
	inline, err := rgb11wallet.EncodeAddressEnvelope(rgb11AddressEnvelopeInline, []byte("ciphertext"))
	if err != nil || len(inline) != 2+len("ciphertext") {
		t.Fatalf("inline envelope len=%d err=%v", len(inline), err)
	}
	mode, payload, err := rgb11wallet.DecodeAddressEnvelope(inline)
	if err != nil || mode != rgb11AddressEnvelopeInline || string(payload) != "ciphertext" {
		t.Fatalf("inline decode mode=%d payload=%q err=%v", mode, payload, err)
	}
	blob, err := rgb11wallet.EncodeAddressEnvelope(rgb11AddressEnvelopeBlob, nil)
	if err != nil || len(blob) != 2 {
		t.Fatalf("blob envelope len=%d err=%v", len(blob), err)
	}
	if _, _, err := rgb11wallet.DecodeAddressEnvelope([]byte{9, 9}); err == nil {
		t.Fatal("invalid envelope accepted")
	}

	encodedACK, err := rgb11wallet.EncodeAddressACK(RGB11AddressACK{Status: RGB11AddressACKAccepted, Code: 7})
	if err != nil || len(encodedACK) != 4 {
		t.Fatalf("ACK len=%d err=%v", len(encodedACK), err)
	}
	decodedACK, err := rgb11wallet.DecodeAddressACK(encodedACK)
	if err != nil || decodedACK.Status != RGB11AddressACKAccepted || decodedACK.Code != 7 {
		t.Fatalf("ACK decode=%+v err=%v", decodedACK, err)
	}

	var odd, other *btcec.PrivateKey
	for odd == nil || other == nil {
		priv, err := btcec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		if priv.PubKey().SerializeCompressed()[0] == 0x03 && odd == nil {
			odd = priv
		} else if other == nil {
			other = priv
		}
	}
	oddWallet := dkvsTestWalletFromPriv(t, odd)
	otherWallet := dkvsTestWalletFromPriv(t, other)
	oddID, err := dkvsAccountID(oddWallet)
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := dkvsAccountID(otherWallet)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := oddWallet.EncryptToAccount(otherID, []byte("rgb11 mailbox payload"))
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := otherWallet.DecryptFromAccount(oddID, ciphertext)
	if err != nil || string(plaintext) != "rgb11 mailbox payload" {
		t.Fatalf("account decrypt=%q err=%v", plaintext, err)
	}
	wrong, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	wrongWallet := dkvsTestWalletFromPriv(t, wrong)
	if _, err := wrongWallet.DecryptFromAccount(oddID, ciphertext); err == nil {
		t.Fatal("unrelated account decrypted mailbox payload")
	}
}

func TestRGB11AddressMailboxUsesMessageManagerSenderSequence(t *testing.T) {
	senderWallet := NewInternalWalletWithMnemonic(
		"inflict resource march liquid pigeon salad ankle miracle badge twelve smart wire", "", &chaincfg.TestNet4Params,
	)
	receiverWallet := NewInternalWalletWithMnemonic(
		"comfort very add tuition senior run eight snap burst appear exile dutch", "", &chaincfg.TestNet4Params,
	)
	if senderWallet == nil || receiverWallet == nil {
		t.Fatal("create message wallets")
	}
	remote := newRGB11MemoryDKVSHTTP()
	messageClient := newRGB11MessageNodeClient(remote)
	newManager := func(wallet *InternalWallet) *Manager {
		database := indexerdb.NewKVDB(t.TempDir())
		if database == nil {
			t.Fatal("create test database")
		}
		t.Cleanup(func() { _ = database.Close() })
		manager := &Manager{
			db: database, wallet: wallet,
			walletInfoMap: map[int64]*WalletInfo{wallet.GetId(): {
				WalletInDB: WalletInDB{Id: wallet.GetId(), Accounts: 1, Type: WALLET_TYPE_MNEMONIC}, Wallet: wallet,
			}},
			cfg: &sdkcommon.Config{Env: "test", Chain: "testnet", IndexerL2: &sdkcommon.Indexer{
				Scheme: "http", Host: "dkvs.test", Proxy: "testnet",
			}},
			http: remote,
		}
		node := NewNode(messageClient, "message.test", SERVER_NODE, messageClient.CoreNodePubKey(), messageClient.CoreNodePubKey())
		if err := manager.SetAccountServiceNode(node); err != nil {
			t.Fatal(err)
		}
		return manager
	}
	sender := newManager(senderWallet)
	receiver := newManager(receiverWallet)
	receiverID := receiver.rootDKVSAccountID()
	first, err := sender.sendWalletDirectMessage(senderWallet, strings.Repeat("1", 64),
		AccountMessageKindRGB11Consignment, receiverID, []byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := sender.sendWalletDirectMessage(senderWallet, strings.Repeat("2", 64),
		AccountMessageKindRGB11Consignment, receiverID, []byte("second"))
	if err != nil {
		t.Fatal(err)
	}
	if first.SenderMsgID != 0 || second.SenderMsgID != 1 {
		t.Fatalf("sender sequence first=%d second=%d", first.SenderMsgID, second.SenderMsgID)
	}
	firstKey, _ := dkvsindexer.MailMsgKey(receiverID, first.SenderAccount, first.MessageID)
	secondKey, _ := dkvsindexer.MailMsgKey(receiverID, second.SenderAccount, second.MessageID)
	firstRecord, err := NewSatsNetDKVSClient("http", "dkvs.test", "testnet", remote).GetRecord(firstKey)
	if err != nil {
		t.Fatal(err)
	}
	secondRecord, err := NewSatsNetDKVSClient("http", "dkvs.test", "testnet", remote).GetRecord(secondKey)
	if err != nil {
		t.Fatal(err)
	}
	if firstRecord.Seq != 1 || secondRecord.Seq != 1 || firstRecord.Key == secondRecord.Key {
		t.Fatalf("immutable mailbox records first=%+v second=%+v", firstRecord, secondRecord)
	}

	for i, tc := range []struct {
		name        string
		payout      bool
		acceptFirst bool
	}{
		{"transfer-before-accept", false, false},
		{"transfer-lost-response", false, true},
		{"payout-before-accept", true, false},
		{"payout-lost-response", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &directReplyProbe{rgb11MessageNodeClient: messageClient, acceptFirst: tc.acceptFirst}
			node := NewNode(probe, "message.test", SERVER_NODE, messageClient.CoreNodePubKey(), messageClient.CoreNodePubKey())
			id := fmt.Sprintf("%064x", 100+i)
			deliver := func() (*swire.DirectMessage, error) {
				return sender.ensureDKVSManager().sendWalletMessageOnNode(senderWallet, id,
					AccountMessageKindRGB11Consignment, receiverID, []byte("consignment"), node, tc.payout)
			}
			original, err := deliver()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Len(t, probe.attempts, 1)
			other, err := sender.sendWalletDirectMessage(senderWallet, fmt.Sprintf("%064x", 200+i),
				AccountMessageKindGeneric, receiverID, []byte("another transfer"))
			require.NoError(t, err)

			retried, err := deliver()
			if tc.payout {
				require.ErrorIs(t, err, errRGBMailboxPending)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, *original, probe.attempts[1])
			if tc.acceptFirst {
				require.Len(t, probe.attempts, 2)
				require.Equal(t, *original, *retried)
			} else {
				require.Len(t, probe.attempts, 3)
				require.Equal(t, other.SenderMsgID+1, retried.SenderMsgID)
				require.Equal(t, original.MessageID, retried.MessageID)
				require.Equal(t, original.Ciphertext, retried.Ciphertext)
			}
			if tc.payout {
				probe.committed = true
				final, err := deliver()
				require.NoError(t, err)
				require.Equal(t, *retried, *final)
			}
		})
	}
}

// A fixed recipient view may inspect its exact settled mail without asking any
// Bitcoin evidence method or invoking consensus validation that needs them.
type settledDirectNoEvidence struct {
	rgb11wallet.BitcoinEvidenceProvider
	calls int
}

func (p *settledDirectNoEvidence) GetGenesisHash() (string, error) {
	p.calls++
	return "", errors.New("unexpected replay genesis query")
}
func (p *settledDirectNoEvidence) GetTip() (*rgb11wallet.BitcoinTip, error) {
	p.calls++
	return nil, errors.New("unexpected replay tip query")
}
func (p *settledDirectNoEvidence) GetTxStatus(string) (*rgb11wallet.BitcoinTxStatus, error) {
	p.calls++
	return nil, errors.New("unexpected replay transaction status")
}
func (p *settledDirectNoEvidence) GetRawTx(string) ([]byte, error) {
	p.calls++
	return nil, errors.New("unexpected replay raw transaction")
}
func (p *settledDirectNoEvidence) GetUTXO(string) (*rgb11wallet.BitcoinUTXO, error) {
	p.calls++
	return nil, errors.New("unexpected replay spendability check")
}
func (p *settledDirectNoEvidence) GetOutspend(string) (*rgb11wallet.BitcoinOutspend, error) {
	p.calls++
	return nil, errors.New("unexpected replay spend history")
}
func (p *settledDirectNoEvidence) Broadcast([]byte) (string, error) {
	p.calls++
	return "", errors.New("unexpected replay broadcast")
}

func TestRGB11AddressTransferSchemeA(t *testing.T) {
	senderWallet := NewInternalWalletWithMnemonic(
		"inflict resource march liquid pigeon salad ankle miracle badge twelve smart wire", "", &chaincfg.TestNet4Params,
	)
	recipientWallet := NewInternalWalletWithMnemonic(
		"comfort very add tuition senior run eight snap burst appear exile dutch", "", &chaincfg.TestNet4Params,
	)
	unregisteredWallet := NewInternalWalletWithMnemonic(
		"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "", &chaincfg.TestNet4Params,
	)
	if senderWallet == nil || recipientWallet == nil || unregisteredWallet == nil {
		t.Fatal("create RGB11 address-mode wallets")
	}
	sender, recipient, imported, evidence, rpc := newRGB11GenericSendFixture(t)
	accepted := newRGB11AcceptedEvidence(evidence, rpc)
	sender.rgbManager.evidence = accepted
	if sender.wallet.GetAddress() != senderWallet.GetAddress() || recipient.wallet.GetAddress() != recipientWallet.GetAddress() {
		t.Fatal("activated fixture changed original wallet addresses")
	}
	baseEvidence := evidence.rgb11FlowEvidence
	sourceOutpoint := rgb11GenericFixtureSource(t, sender, imported)
	remote := sender.http.(*rgb11MemoryDKVSHTTP)
	client := NewSatsNetDKVSClient("http", "dkvs.test", "testnet", remote)
	messageClient := newRGB11MessageNodeClient(remote)
	recordOptions := dkvsindexer.RecordOptions{TTL: testRGB11FreeLocalTTL}

	request := RGB11AddressSendRequest{
		ReceiverAddress:  unregisteredWallet.GetAddress(),
		AssetName:        imported.AssetName,
		AmountRaw:        "20000",
		FeeRate:          2,
		MinConfirmations: 1,
	}
	if _, _, err := sender.PrepareConfiguredRGB11AddressTransfer(context.Background(), request,
		dkvsindexer.RecordVerificationOptions{}); !errors.Is(err, ErrRGB11TraditionalReceiveRequired) {
		t.Fatalf("unregistered receiver err=%v", err)
	}

	endpoint, err := recipient.EnableConfiguredRGB11AddressReceive(RGB11ReceiveCapabilityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mailboxTarget, err := mailboxSubscriptionTarget(endpoint.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	if err := recipient.SubscribeDKVSPrefix(mailboxTarget); err != nil {
		t.Fatal(err)
	}
	capabilityRecord, err := client.GetRecord(endpoint.CapabilityRecordKey)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, decodeErr := dkvsindexer.DecodeAccountServiceDescriptor(capabilityRecord.Value)
	if decodeErr != nil || descriptor.AccountID != endpoint.AccountID ||
		descriptor.Capabilities&accountServiceCapabilityRGB11Direct == 0 ||
		len(capabilityRecord.PubKey) != 0 || capabilityRecord.Version != dkvsindexer.Version {
		t.Fatalf("capability value=%x pubkey=%x version=%d", capabilityRecord.Value, capabilityRecord.PubKey, capabilityRecord.Version)
	}

	request.ReceiverAddress = recipientWallet.GetAddress()
	prepared, resolved, err := sender.PrepareConfiguredRGB11AddressTransfer(context.Background(), request,
		dkvsindexer.RecordVerificationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if prepared.State == nil || !prepared.State.AddressMode || prepared.State.Invoice != "" ||
		!prepared.State.SyntheticInvoiceRemoved || resolved.AccountID != endpoint.AccountID {
		t.Fatalf("prepared address transfer=%+v endpoint=%+v", prepared.State, resolved)
	}
	if decoded, err := hex.DecodeString(prepared.State.AddressMessageID); err != nil || len(decoded) != 32 {
		t.Fatalf("address message ID=%q err=%v", prepared.State.AddressMessageID, err)
	}
	if _, err := sender.BroadcastRGB11AddressTransfer(prepared.State.TransferID); !errors.Is(err, ErrRGB11AddressDeliveryRequired) {
		t.Fatalf("broadcast before delivery err=%v", err)
	}

	senderID, err := dkvsAccountID(senderWallet)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 256; i++ {
		messageID := fmt.Sprintf("%064x", i)
		key, err := dkvsindexer.MailMsgKey(endpoint.AccountID, senderID, messageID)
		if err != nil {
			t.Fatal(err)
		}
		record := &swire.DKVSRecord{
			Version: dkvsindexer.Version, Key: key, Value: []byte("invalid"),
			Seq: 1, IssueHeight: 1, TTL: testRGB11FreeLocalTTL,
		}
		proof, err := dkvsindexer.NewFreeLocalFeeProof(
			record.Key, "mail", uint32(dkvsindexer.RecordSize(record)),
			record.IssueHeight+record.TTL,
		)
		if err != nil {
			t.Fatal(err)
		}
		record.FeeProof, err = dkvsindexer.EncodeFeeProof(proof)
		if err != nil {
			t.Fatal(err)
		}
		remote.seedInternalMailboxRecord(record)
	}
	firstDelivery, err := sender.rgbManager.deliverRGBAddress(
		prepared.State.TransferID,
	)
	if err != nil {
		t.Fatal(err)
	}
	if firstDelivery.Mode != "direct" || !firstDelivery.Temporary {
		t.Fatalf("first delivery=%+v", firstDelivery)
	}
	firstRecord, err := client.GetRecord(firstDelivery.RecordKey)
	if err != nil {
		t.Fatal(err)
	}
	secondDelivery, err := sender.rgbManager.deliverRGBAddress(
		prepared.State.TransferID,
	)
	if err != nil {
		t.Fatal(err)
	}
	secondRecord, err := client.GetRecord(secondDelivery.RecordKey)
	if err != nil {
		t.Fatalf("second delivery=%+v first=%+v err=%v", secondDelivery, firstDelivery, err)
	}
	if secondRecord.Seq != firstRecord.Seq ||
		dkvsindexer.RecordHash(secondRecord) != dkvsindexer.RecordHash(firstRecord) {
		t.Fatalf("idempotent delivery changed record: first=%d second=%d",
			firstRecord.Seq, secondRecord.Seq)
	}
	pendingBeforeSnapshot, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	expectedRecipientConsignment := append([]byte(nil), pendingBeforeSnapshot.RecipientConsignment...)
	if len(expectedRecipientConsignment) == 0 ||
		rgb11ObjectHash(expectedRecipientConsignment) != pendingBeforeSnapshot.State.ConsignmentHash {
		t.Fatal("unacknowledged Direct delivery did not retain its exact retry consignment")
	}

	snapshot, err := sender.rgbManager.projectionStore.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	engineSnapshot, err := sender.rgbManager.engineStore.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	walletID, err := sender.rgbManager.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.rgbManager.importRGB11WalletSnapshot(&RGB11WalletSnapshot{
		Version: rgb11wallet.WalletSnapshotVersion, WalletID: walletID,
		ProjectionRecords: snapshot, EngineRecords: engineSnapshot,
	}); err != nil {
		t.Fatal(err)
	}
	// Snapshot restore intentionally discards old chain readiness. Run the
	// public startup reconciliation before continuing the original ACK flow.
	if _, err := sender.RefreshRGB11State(context.Background()); err != nil {
		t.Fatalf("refresh restored source before ACK: %v", err)
	}
	sourceProof, err := sender.rgbManager.projectionStore.LoadProof(sourceOutpoint, imported.AssetName)
	if err != nil || sourceProof == nil || sourceProof.OutPoint != sourceOutpoint {
		t.Fatalf("restored original source is not verified: proof_present=%t err=%v", sourceProof != nil, err)
	}
	foundPending := false
	for _, record := range snapshot {
		if record.Key != "pending-"+prepared.State.TransferID {
			continue
		}
		foundPending = true
		pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending.RecipientConsignment) == 0 || len(pending.LocalConsignment) == 0 ||
			!bytes.Equal(pending.RecipientConsignment, expectedRecipientConsignment) ||
			rgb11ObjectHash(pending.RecipientConsignment) != pending.State.ConsignmentHash {
			t.Fatalf("snapshot lost unacknowledged retry material: recipient=%d local=%d",
				len(pending.RecipientConsignment), len(pending.LocalConsignment))
		}
	}
	if !foundPending {
		t.Fatal("address pending transfer absent from snapshot")
	}

	if !rgbDeliveryReady(pendingBeforeSnapshot) || pendingBeforeSnapshot.State.DeliveryAcknowledged {
		t.Fatal("Core commit must authorize signing before wallet feedback")
	}
	deliveryRecord, err := client.GetRecord(secondDelivery.RecordKey)
	if err != nil {
		t.Fatalf("post-broadcast delivery=%+v err=%v", secondDelivery, err)
	}
	forgedTransferID := strings.Repeat("a", 64)
	if forgedTransferID == prepared.State.AddressMessageID {
		forgedTransferID = strings.Repeat("b", 64)
	}
	forgedKey, err := dkvsindexer.MailMsgKey(endpoint.AccountID, senderID, forgedTransferID)
	if err != nil {
		t.Fatal(err)
	}
	forged, err := NewDKVSAccountSignedRecord(senderWallet, forgedKey, deliveryRecord.Value,
		dkvsindexer.RecordOptions{Seq: 1, TTL: recordOptions.TTL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeWalletDirectRecord(recipientWallet, forged); err == nil {
		t.Fatal("replayed consignment accepted with a forged outer record")
	}

	firstSync, err := recipient.SyncConfiguredRGB11AddressMailbox(
		context.Background(), dkvsindexer.RecordVerificationOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if firstSync.Scanned != 256 || firstSync.Received != 0 ||
		firstSync.Invalid != 256 {
		t.Fatalf("first mailbox page=%+v", firstSync)
	}
	var attempts []swire.DirectMessage
	ackClient := &rgb11AddressACKObservedMessageClient{
		rgb11MessageNodeClient: messageClient, wallet: recipientWallet,
		beforeAcceptedACK: func(msg *swire.DirectMessage) error {
			attempts = append(attempts, *msg)
			if len(attempts) == 1 {
				return errors.New("ACK request lost before Core acceptance")
			}
			return verifyRGB11ACKUsesDurableLocalRecovery(t, recipient, prepared.State.TransferID, deliveryRecord)
		},
	}
	recipient.serverNode = NewNode(ackClient, "message.test", SERVER_NODE,
		messageClient.CoreNodePubKey(), messageClient.CoreNodePubKey())
	failedSync, err := recipient.SyncConfiguredRGB11AddressMailbox(
		context.Background(), dkvsindexer.RecordVerificationOptions{},
	)
	if err != nil || failedSync == nil || failedSync.Received != 1 || len(attempts) != 1 {
		t.Fatalf("failed ACK sync=%+v err=%v", failedSync, err)
	}
	receivesBeforeRetry := countRGB11Receives(t, recipient.db)
	if receivesBeforeRetry != 1 {
		t.Fatalf("receive records after failed ACK=%d", receivesBeforeRetry)
	}
	// A different Direct is accepted while the first ACK is waiting for the user.
	other, err := recipient.sendWalletDirectMessage(recipientWallet, strings.Repeat("e", 64),
		AccountMessageKindGeneric, senderID, []byte("next message"))
	if err != nil || other.SenderMsgID != attempts[0].SenderMsgID {
		t.Fatalf("intervening Direct did not use the unaccepted sequence: %v", err)
	}
	// Two pages cover the entire rotating mailbox, including the failed receipt.
	for range 2 {
		if _, err := recipient.syncRootRGB11AddressMailbox(context.Background(), dkvsindexer.RecordVerificationOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(attempts) != 1 {
		t.Fatal("background scan retried a failed Direct ACK")
	}
	syncResult, err := recipient.SyncConfiguredRGB11AddressMailbox(
		context.Background(), dkvsindexer.RecordVerificationOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if syncResult.Received != 0 || syncResult.AlreadyDone == 0 || syncResult.ACKs != 0 {
		t.Fatalf("mailbox sync=%+v", syncResult)
	}
	if len(attempts) != 3 || !reflect.DeepEqual(attempts[0], attempts[1]) ||
		attempts[2].SenderMsgID != other.SenderMsgID+1 || attempts[2].MessageID != attempts[0].MessageID ||
		!bytes.Equal(attempts[2].Ciphertext, attempts[0].Ciphertext) {
		t.Fatal("manual retry must replay the signed ACK, then re-sign the same receipt at the next sequence")
	}
	if receivesAfterRetry := countRGB11Receives(t, recipient.db); receivesAfterRetry != receivesBeforeRetry {
		t.Fatalf("retry created receive records: before=%d after=%d", receivesBeforeRetry, receivesAfterRetry)
	}
	stagedReceive, err := recipient.rgbManager.projectionStore.LoadTransferState(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stagedReceive.TransferID) == 64 || stagedReceive.Status != "awaiting_broadcast" ||
		stagedReceive.AckStatus != "ack-sent" || !stagedReceive.AddressMode ||
		!stagedReceive.DeliveryAcknowledged || stagedReceive.Invoice != "" ||
		!stagedReceive.SyntheticInvoiceRemoved || len(stagedReceive.OutputOutPoints) != 1 {
		t.Fatalf("invalid staged Direct receive: %+v", stagedReceive)
	}
	requestID, err := recipient.rgbManager.projectionStore.LoadPreparedReceive(stagedReceive.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	privateReceive, err := recipient.rgbManager.engine.LoadReceive(requestID)
	if err != nil {
		t.Fatal(err)
	}
	if privateReceive.TransferID != stagedReceive.TransferID || privateReceive.Invoice == "" ||
		privateReceive.ObjectHash != stagedReceive.ConsignmentHash ||
		privateReceive.WitnessTxID != stagedReceive.WitnessTxID {
		t.Fatalf("invalid private Direct receive: %+v", privateReceive)
	}
	preparedOutpoint := fmt.Sprintf("%s:%d", prepared.State.WitnessTxID, prepared.State.RecipientVout)
	locked := recipient.utxoLockerL1.GetLockedUtxoList()
	if locked[preparedOutpoint] != nil {
		t.Fatalf("prepared output was locked before broadcast: %+v", locked[preparedOutpoint])
	}
	// Sender mailbox sync consumes the durable ACK and advances the Direct
	// reservation itself. No PWA-side "already tried" state is required.
	logRGB11BroadcastState(t, "before-ack", sender, prepared.State.TransferID, accepted)
	senderSync, err := sender.SyncConfiguredRGB11AddressMailbox(
		context.Background(), dkvsindexer.RecordVerificationOptions{},
	)
	logRGB11BroadcastState(t, "after-ack", sender, prepared.State.TransferID, accepted)
	if err != nil {
		t.Fatal(err)
	}
	if senderSync.ACKs != 1 {
		t.Fatalf("sender mailbox ACK sync=%+v", senderSync)
	}
	pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	witnessTxID := pending.State.WitnessTxID
	if !rgb11BroadcastCompleteStatus(pending.State.Status) {
		t.Fatalf("SDK reservation did not resume Direct broadcast: %+v", pending.State)
	}
	witness := wire.NewMsgTx(wire.TxVersion)
	if err := witness.Deserialize(bytes.NewReader(pending.SignedTx)); err != nil {
		t.Fatal(err)
	}
	if witness.TxHash().String() != witnessTxID || len(baseEvidence.broadcasted) == 0 {
		t.Fatalf("broadcast witness=%s returned=%s", witness.TxHash(), witnessTxID)
	}
	recipientOutpoint := fmt.Sprintf("%s:%d", witnessTxID, pending.State.RecipientVout)
	changeOutpoint := fmt.Sprintf("%s:%d", witnessTxID, len(witness.TxOut)-1)
	baseEvidence.mu.Lock()
	baseEvidence.rawTx[witnessTxID] = append([]byte(nil), pending.SignedTx...)
	baseEvidence.spendingTx[sourceOutpoint] = witnessTxID
	baseEvidence.utxos[recipientOutpoint] = &rgb11wallet.BitcoinUTXO{
		OutPoint: recipientOutpoint, Value: witness.TxOut[pending.State.RecipientVout].Value,
		PkScript: append([]byte(nil), witness.TxOut[pending.State.RecipientVout].PkScript...),
	}
	baseEvidence.utxos[changeOutpoint] = &rgb11wallet.BitcoinUTXO{
		OutPoint: changeOutpoint, Value: witness.TxOut[len(witness.TxOut)-1].Value,
		PkScript: append([]byte(nil), witness.TxOut[len(witness.TxOut)-1].PkScript...),
	}
	baseEvidence.mu.Unlock()
	evidence.setStatus(witnessTxID, rgb11wallet.BitcoinTxStatus{TxID: witnessTxID, InMempool: true})
	pending, err = sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if !pending.State.DeliveryAcknowledged || pending.State.DeliveryCacheCompacted {
		t.Fatalf("pre-confirmation sender state=%+v", pending.State)
	}

	evidence.setStatus(witnessTxID, rgb11wallet.BitcoinTxStatus{
		TxID: witnessTxID, Confirmed: true, Confirmations: 1,
	})
	baseEvidence.mu.Lock()
	baseEvidence.utxos[recipientOutpoint].Confirmations = 1
	baseEvidence.utxos[changeOutpoint].Confirmations = 1
	baseEvidence.mu.Unlock()
	if _, err := recipient.RefreshRGB11State(context.Background()); err != nil {
		t.Fatal(err)
	}
	received, err := recipient.rgbManager.projectionStore.LoadTransferState(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if !received.AddressMode || received.TransportMode != RGB11AddressTransport ||
		received.AddressMessageID != prepared.State.AddressMessageID ||
		received.SenderAccountID != senderID || received.ReceiverAccountID != endpoint.AccountID ||
		!received.SyntheticInvoiceRemoved {
		t.Fatalf("receiver identity lost after promotion: %+v", received)
	}
	if _, err := sender.RefreshRGB11State(context.Background()); err != nil {
		t.Fatal(err)
	}
	if lock := sender.utxoLockerL1.GetLockedUtxoList()[sourceOutpoint]; lock != nil {
		t.Fatalf("settled address transfer retained spent-input lock: %+v", lock)
	}
	expectedSpends, err := sender.rgbManager.rgb11ExpectedInputs()
	if err != nil || expectedSpends[sourceOutpoint] != witnessTxID {
		t.Fatalf("settled address transfer lost expected spend: txid=%q err=%v",
			expectedSpends[sourceOutpoint], err)
	}
	locked = recipient.utxoLockerL1.GetLockedUtxoList()
	if locked[recipientOutpoint] == nil || locked[recipientOutpoint].Reason != sdkcommon.UtxoLockRGB {
		t.Fatalf("confirmed lock=%+v", locked[recipientOutpoint])
	}
	pending, err = sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	// Candidate imports rehydrate immutable object references for runtime use.
	// Portable recovery must keep one exact object, never duplicate inline bodies.
	if pending.State.Status != "settled" || !pending.State.DeliveryAcknowledged || len(pending.LocalConsignment) == 0 {
		t.Fatalf("final sender state=%+v local=%d", pending.State, len(pending.LocalConsignment))
	}
	finalSnapshot, err := sender.rgbManager.projectionStore.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	finalPendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(finalSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	finalPendingFound := false
	for _, portable := range finalPendings {
		if portable.State.TransferID != prepared.State.TransferID {
			continue
		}
		finalPendingFound = true
		if len(portable.RecipientConsignment) != 0 || len(portable.LocalConsignment) != 0 || portable.RecipientObjectHash != pending.State.ConsignmentHash || portable.LocalObjectHash == "" {
			t.Fatal("settled recovery duplicated bodies or lost exact object references")
		}
	}
	if !finalPendingFound {
		t.Fatal("settled sender journal missing from recovery")
	}
	recipientObjects := 0
	for _, record := range finalSnapshot {
		if record.Key == "object-"+pending.State.ConsignmentHash {
			recipientObjects++
			if !bytes.Equal(record.Value, expectedRecipientConsignment) {
				t.Fatal("settled recovery recipient material changed")
			}
		}
	}
	if recipientObjects != 1 {
		t.Fatalf("settled recipient object count=%d", recipientObjects)
	}

	replayRemote := newRGB11MemoryDKVSHTTP()
	var settledMessage *accountMessage
	for key, record := range remote.records {
		if strings.HasPrefix(key, "/account/") || strings.HasPrefix(key, rgb11wallet.RGB11RegistryPath+"/") {
			replayRemote.records[key] = cloneRGB11DKVSRecord(record)
			continue
		}
		direct, decodeErr := decodeWalletDirectRecord(recipientWallet, record)
		if decodeErr == nil && direct.Payload.Kind == AccountMessageKindRGB11Consignment &&
			direct.Payload.ApplicationID == prepared.State.AddressMessageID {
			replayRemote.records[key] = cloneRGB11DKVSRecord(record)
			settledMessage = accountMessageView(direct)
		}
	}
	require.NotNil(t, settledMessage)
	t.Run("settled_direct_remail", func(t *testing.T) {
		view, err := recipient.captureRGB11NetworkScope(true)
		require.NoError(t, err)
		watch := &settledDirectNoEvidence{}
		view.evidence = watch
		checked, err := view.settledDirectMailboxReplay(context.Background(), settledMessage)
		require.NoError(t, err)
		require.Equal(t, directReplayDone, checked)

		mismatch := *settledMessage
		mismatch.Sender = endpoint.AccountID
		_, err = view.settledDirectMailboxReplay(context.Background(), &mismatch)
		require.ErrorIs(t, err, ErrRGB11Inconsistent)
		require.False(t, errors.Is(err, ErrRGB11AddressMailbox))

		scope := view.rgb11ScopeKey()
		before := view.rgb11ScopeState().ReconciliationState
		view.updateRGB11ScopeState(func(s *rgb11ScopeBackupState) { s.ReconciliationState = "reorging" })
		checked, err = view.settledDirectMailboxReplay(context.Background(), settledMessage)
		view.updateRGB11ScopeState(func(s *rgb11ScopeBackupState) { s.ReconciliationState = before })
		require.NoError(t, err)
		require.Equal(t, directReplayWaiting, checked)

		receiptKey := []byte("rgb11-" + scope + "-validation-" + received.ConsignmentHash)
		receipt, err := view.db.Read(receiptKey)
		require.NoError(t, err)
		require.NoError(t, view.db.Delete(receiptKey))
		t.Cleanup(func() { require.NoError(t, view.db.Write(receiptKey, receipt)) })
		checked, err = view.settledDirectMailboxReplay(context.Background(), settledMessage)
		require.NoError(t, err)
		require.Equal(t, directReplayWaiting, checked)
		require.NoError(t, view.db.Write(receiptKey, receipt))

		marker := append([]byte("rgb11-local-"+scope+"-"), rgb11AddressProcessedMetadata("consignment", settledMessage.ID)...)
		require.NoError(t, view.db.Delete(marker))
		result, err := view.syncRGBMailbox(context.Background(), dkvsindexer.RecordVerificationOptions{}, true, mailboxForceReceive)
		require.NoError(t, err)
		require.True(t, view.rgb11AddressMessageProcessed("consignment", settledMessage.ID))
		require.Zero(t, result.Received)
		require.Zero(t, result.ACKs)
		// Earlier phases deliberately left opaque mailbox records behind.
		// The exact retained Direct message must not be among the rejected items.
		for _, detail := range result.ErrorDetails {
			require.NotContains(t, detail, settledMessage.ID)
		}
		require.Positive(t, result.AlreadyDone)
		require.Zero(t, watch.calls)
	})

	mailboxRecords := 0
	for key := range replayRemote.records {
		if strings.HasPrefix(key, "/mail/") {
			mailboxRecords++
		}
	}
	if mailboxRecords != 1 {
		t.Fatalf("replay mailbox records=%d", mailboxRecords)
	}
	replayClient := newRGB11MessageNodeClient(replayRemote)
	restoredRecipient := newRGB11ActivatedFlowAccount(t, "comfort very add tuition senior run eight snap burst appear exile dutch",
		replayRemote, replayClient, evidence, rpc)
	if restoredRecipient.wallet.GetAddress() != recipientWallet.GetAddress() {
		t.Fatal("activated replay changed the original recipient identity")
	}
	if err := restoredRecipient.SubscribeDKVSPrefix(mailboxTarget); err != nil {
		t.Fatal(err)
	}
	// An online root can receive the retained proof during fixture activation.
	// A later mailbox pass must then recognize that exact application ID.
	receivedAtStartup := restoredRecipient.rgbManager.rgb11AddressMessageProcessed("consignment", prepared.State.AddressMessageID)
	recoveryResult, err := restoredRecipient.SyncConfiguredRGB11AddressMailbox(
		context.Background(), dkvsindexer.RecordVerificationOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	wantReceived, wantDone := 1, 0
	if receivedAtStartup {
		wantReceived, wantDone = 0, 1
	}
	if recoveryResult.Received != wantReceived || recoveryResult.AlreadyDone != wantDone || recoveryResult.Invalid != 0 {
		t.Fatalf("mnemonic replay result=%+v, processed at startup=%t", recoveryResult, receivedAtStartup)
	}
	if _, err := restoredRecipient.RefreshRGB11State(context.Background()); err != nil {
		t.Fatal(err)
	}
	recoveredState, err := restoredRecipient.rgbManager.projectionStore.LoadTransferState(
		prepared.State.TransferID)
	if err != nil || recoveredState.Status != "settled" {
		t.Fatalf("mnemonic replay state=%+v err=%v", recoveredState, err)
	}

	beforeState, err := recipient.rgbManager.projectionStore.LoadTransferState(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	beforeProof, err := recipient.rgbManager.projectionStore.LoadProof(recipientOutpoint, imported.AssetName)
	if err != nil {
		t.Fatal(err)
	}
	beforeLocks := recipient.utxoLockerL1.GetLockedUtxoList()
	beforeLock := beforeLocks[recipientOutpoint]
	if beforeLock == nil || beforeLock.Reason != sdkcommon.UtxoLockRGB {
		t.Fatal("read-fault boundary requires the original verified RGB lock")
	}
	beforeRecords, err := recipient.rgbManager.projectionStore.ReadLocalRecords()
	if err != nil {
		t.Fatal(err)
	}
	beforeEngine, err := recipient.rgbManager.engineStore.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	baseEvidence.mu.Lock()
	beforeBroadcasts := baseEvidence.broadcastCount
	baseEvidence.mu.Unlock()
	readErr := errors.New("RGB11 evidence unavailable")
	recipient.rgbManager.evidence = &rgb11ReadFault{
		BitcoinEvidenceProvider: evidence, txid: witnessTxID, outpoint: recipientOutpoint, err: readErr,
	}
	result, refreshErr := recipient.RefreshRGB11State(context.Background())
	recipient.rgbManager.evidence = evidence
	// Observe the rejected read boundary before the original fatal assertion.
	// These reads do not retry evidence, refresh, or mutate the projection.
	diagState, stateErr := recipient.rgbManager.projectionStore.LoadTransferState(prepared.State.TransferID)
	diagProof, proofErr := recipient.rgbManager.projectionStore.LoadProof(recipientOutpoint, imported.AssetName)
	diagLock := recipient.utxoLockerL1.GetLockedUtxoList()[recipientOutpoint]
	t.Logf("rgb-read-fault-diag state_read_ok=%t state_present=%t state_equal=%t proof_read_ok=%t proof_present=%t proof_equal=%t lock_present=%t lock_equal=%t",
		stateErr == nil, diagState != nil, stateErr == nil && reflect.DeepEqual(beforeState, diagState),
		proofErr == nil, diagProof != nil, proofErr == nil && reflect.DeepEqual(beforeProof, diagProof),
		diagLock != nil, reflect.DeepEqual(beforeLock, diagLock))
	t.Logf("rgb-read-fault-diag result_nil=%t raw_error=%t inconsistent_error=%t consistency=%s",
		result == nil, errors.Is(refreshErr, readErr), errors.Is(refreshErr, ErrRGB11Inconsistent),
		recipient.rgbManager.consistencyStatus)
	if beforeLock != nil && diagLock != nil {
		diagExpected := *beforeLock
		diagExpected.Reason = diagLock.Reason
		t.Logf("rgb-read-fault-diag reason_before=%s reason_after=%s only_reason_changed=%t owner_equal=%t reservation_equal=%t previous_reason_equal=%t assets_equal=%t value_equal=%t time_equal=%t",
			beforeLock.Reason, diagLock.Reason, reflect.DeepEqual(&diagExpected, diagLock),
			reflect.DeepEqual(beforeLock.Owner, diagLock.Owner), beforeLock.ReservationID == diagLock.ReservationID,
			beforeLock.ReservationPreviousReason == diagLock.ReservationPreviousReason,
			reflect.DeepEqual(beforeLock.Assets, diagLock.Assets), beforeLock.Value == diagLock.Value,
			beforeLock.LockedTime == diagLock.LockedTime)
	}
	if result != nil {
		t.Logf("rgb-read-fault-diag diagnostic_targets=%d target_recipient=%t settled=%d pending=%d reorged=%d conflicted=%d unresolved=%d",
			len(result.Inconsistent), containsString(result.Inconsistent, recipientOutpoint), result.Settled,
			result.Pending, result.Reorged, result.Conflicted, result.Unresolved)
	}
	// The partial diagnostic may quarantine only this carrier. It must retain
	// the exact read error and claim no successful business transition.
	if !errors.Is(refreshErr, readErr) || !errors.Is(refreshErr, ErrRGB11Inconsistent) || result == nil ||
		len(result.Inconsistent) != 1 || result.Inconsistent[0] != recipientOutpoint ||
		result.Settled != 0 || result.Pending != 0 || result.Reorged != 0 || result.Conflicted != 0 || result.Unresolved != 0 {
		t.Fatalf("read fault result=%+v err=%v", result, refreshErr)
	}
	afterState, err := recipient.rgbManager.projectionStore.LoadTransferState(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	afterProof, err := recipient.rgbManager.projectionStore.LoadProof(recipientOutpoint, imported.AssetName)
	if err != nil {
		t.Fatal(err)
	}
	afterLocks := recipient.utxoLockerL1.GetLockedUtxoList()
	afterLock := afterLocks[recipientOutpoint]
	expectedLock := *beforeLock
	expectedLock.Reason = sdkcommon.UtxoLockRGBPending
	if !reflect.DeepEqual(beforeState, afterState) || !reflect.DeepEqual(beforeProof, afterProof) ||
		!reflect.DeepEqual(&expectedLock, afterLock) {
		t.Fatal("read fault lost data or changed more than the target carrier lock reason")
	}
	if len(beforeLocks) != len(afterLocks) {
		t.Fatal("read fault changed the lock set")
	}
	for point, lock := range beforeLocks {
		if point != recipientOutpoint && !reflect.DeepEqual(lock, afterLocks[point]) {
			t.Fatal("read fault changed an unrelated lock")
		}
	}
	afterRecords, err := recipient.rgbManager.projectionStore.ReadLocalRecords()
	if err != nil || !sameRGB11SnapshotRecords(beforeRecords, afterRecords) {
		t.Fatalf("read fault changed complete local projection material: %v", err)
	}
	afterEngine, err := recipient.rgbManager.engineStore.ExportSnapshot()
	if err != nil || !sameRGB11SnapshotRecords(beforeEngine, afterEngine) {
		t.Fatalf("read fault changed private receive recovery material: %v", err)
	}
	baseEvidence.mu.Lock()
	afterBroadcasts := baseEvidence.broadcastCount
	baseEvidence.mu.Unlock()
	if afterBroadcasts != beforeBroadcasts {
		t.Fatal("read fault caused another broadcast")
	}

	// Restoring evidence uses the normal public refresh once, without changing
	// readiness by hand or replaying the original send/ACK operation.
	if _, err := recipient.RefreshRGB11State(context.Background()); err != nil {
		t.Fatalf("retry read fault with healthy evidence: %v", err)
	}
	retryState, err := recipient.rgbManager.projectionStore.LoadTransferState(prepared.State.TransferID)
	if err != nil || !reflect.DeepEqual(beforeState, retryState) {
		t.Fatalf("healthy retry changed settled transfer: %v", err)
	}
	retryProof, err := recipient.rgbManager.projectionStore.LoadProof(recipientOutpoint, imported.AssetName)
	if err != nil || !reflect.DeepEqual(beforeProof, retryProof) {
		t.Fatalf("healthy retry changed original proof: %v", err)
	}
	if recipient.rgbManager.consistencyStatus != "ok" ||
		!reflect.DeepEqual(beforeLocks, recipient.utxoLockerL1.GetLockedUtxoList()) {
		t.Fatal("healthy retry did not restore the original carrier protection")
	}
	baseEvidence.mu.Lock()
	retryBroadcasts := baseEvidence.broadcastCount
	baseEvidence.mu.Unlock()
	if retryBroadcasts != beforeBroadcasts {
		t.Fatal("healthy evidence retry repeated the broadcast")
	}

	// ACK is now a normal MessageManager Direct message. Reload the durable
	// mailbox record instead of carrying a UI/test-local handle across the flow.
	directMessages, err := sender.readWalletDirectMessages(senderWallet)
	if err != nil {
		t.Fatal(err)
	}
	var ackRecord *swire.DKVSRecord
	for _, item := range directMessages {
		if item != nil && item.Payload != nil &&
			item.Payload.Kind == AccountMessageKindRGB11ACK &&
			item.Payload.ApplicationID == prepared.State.AddressMessageID {
			ackRecord = item.Record
			break
		}
	}
	if ackRecord == nil {
		t.Fatal("durable Direct ACK record is unavailable")
	}
	ackDirect, err := verifyAccountDirectRecord(senderID, ackRecord)
	if err != nil {
		t.Fatal(err)
	}
	recipientID, err := dkvsAccountID(recipientWallet)
	if err != nil {
		t.Fatal(err)
	}
	if ackDirect.SenderAccount != recipientID || ackDirect.RecipientAccount != senderID ||
		!reflect.DeepEqual(*ackDirect, attempts[2]) {
		t.Fatal("mailbox did not persist the re-signed ACK from the recipient")
	}
	outerACK, err := rgb11wallet.EncodeAddressACK(RGB11AddressACK{Status: RGB11AddressACKAccepted})
	if err != nil {
		t.Fatal(err)
	}
	oldFormatACK, err := NewDKVSAccountSignedRecord(recipientWallet, ackRecord.Key, outerACK,
		dkvsindexer.RecordOptions{Seq: 1, TTL: recordOptions.TTL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeWalletDirectRecord(senderWallet, oldFormatACK); err == nil {
		t.Fatal("outer-signed ACK format was accepted")
	}

	if _, err := hex.DecodeString(prepared.State.AddressMessageID); err != nil {
		t.Fatalf("address message ID is not canonical hex: %v", err)
	}
}

func TestDirectNACKKeepsReservation(t *testing.T) {
	fixture := newExpiredCancelFixture(t, 1)
	pending, err := fixture.manager.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	receiverWallet := NewInternalWalletWithMnemonic(
		"comfort very add tuition senior run eight snap burst appear exile dutch",
		"", &chaincfg.TestNet4Params,
	)
	senderID, err := dkvsAccountID(fixture.manager.wallet)
	if err != nil {
		t.Fatal(err)
	}
	receiverID, err := dkvsAccountID(receiverWallet)
	if err != nil {
		t.Fatal(err)
	}
	messageID, err := rgb11AddressMessageID(pending.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.State.AddressMessageID != messageID {
		t.Fatal("NACK fixture message identity differs from its transfer")
	}
	pending.State.AddressMode = true
	pending.State.TransportMode = RGB11AddressTransport
	pending.State.Status = "delivered"
	pending.State.AckStatus = "awaiting-persistence"
	pending.State.SenderAccountID = senderID
	pending.State.ReceiverAccountID = receiverID
	pending.State.AddressMessageID = messageID
	if err := fixture.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	ack, err := fixture.manager.rgbManager.acceptRGB11AddressACKDecoded(
		senderID, receiverID, messageID,
		RGB11AddressACK{Status: RGB11AddressACKRejected},
	)
	if err != nil || ack == nil || ack.Status != RGB11AddressACKRejected {
		t.Fatalf("reject ACK result=%+v err=%v", ack, err)
	}
	stored, err := fixture.manager.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil || stored.State.Status != "delivered" || stored.State.RejectReason != "" {
		t.Fatalf("wallet feedback changed Direct intent: %+v, %v", stored, err)
	}
	if lock := fixture.manager.utxoLockerL1.GetLockedUtxoList()[fixture.input]; lock == nil {
		t.Fatal("wallet feedback released the reserved input")
	}
	checkHistory := func(want int) {
		t.Helper()
		views, err := fixture.manager.GetOperationViews()
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, view := range views {
			if view.RGBTransferID != pending.State.TransferID {
				continue
			}
			if view.Kind != "rgb_send" || view.Status != "failed" || view.ErrorCode != "recipient-rejected" {
				t.Fatalf("incorrect rejection history: %+v", view)
			}
			found++
		}
		if found != want {
			t.Fatalf("found %d rejection records, want %d", found, want)
		}
	}
	checkHistory(0)
	if err := fixture.manager.DeleteOperationHistory(); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.manager.rgbManager.acceptRGB11AddressACKDecoded(senderID, receiverID, messageID,
		RGB11AddressACK{Status: RGB11AddressACKRejected}); err != nil {
		t.Fatal(err)
	}
	checkHistory(0)
}

func TestRGBDirectPreview(t *testing.T) {
	sender, recipient, imported, _, _ := newRGB11GenericSendFixture(t)
	pendingKeys := func() map[string]bool {
		t.Helper()
		records, err := sender.rgbManager.projectionStore.ExportSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		keys := make(map[string]bool)
		for _, record := range records {
			if strings.HasPrefix(record.Key, "pending-") {
				keys[record.Key] = true
			}
		}
		return keys
	}
	operationIDs := func() map[string]bool {
		t.Helper()
		logs, err := sender.GetOperationLogs()
		if err != nil {
			t.Fatal(err)
		}
		ids := make(map[string]bool, len(logs))
		for _, log := range logs {
			ids[log.ID] = true
		}
		return ids
	}
	beforePending := pendingKeys()
	beforeLocks := sender.utxoLockerL1.GetLockedUtxoList()
	beforeLogs := operationIDs()

	ctx := context.Background()
	destination, asset, amount := recipient.wallet.GetAddress(), imported.AssetName.String(), "20000"
	preview, err := sender.PreviewAssetSend(ctx, destination, asset, amount, 2)
	if err != nil {
		t.Fatalf("prepare direct address preview: %v", err)
	}
	if preview == nil || preview.Mode != "exact" || preview.FeeSats == "" || preview.FeeSats == "0" {
		t.Fatalf("direct preview did not return its fee: %+v", preview)
	}
	assertUnchanged := func(phase string) {
		t.Helper()
		if after := pendingKeys(); !reflect.DeepEqual(beforePending, after) {
			t.Fatalf("%s changed pending records: before=%v after=%v", phase, beforePending, after)
		}
		if after := sender.utxoLockerL1.GetLockedUtxoList(); !reflect.DeepEqual(beforeLocks, after) {
			t.Fatalf("%s changed lock reasons or reservations: before=%v after=%v", phase, beforeLocks, after)
		}
		if after := operationIDs(); !reflect.DeepEqual(beforeLogs, after) {
			t.Fatalf("%s created or changed operation logs: before=%v after=%v", phase, beforeLogs, after)
		}
	}
	assertUnchanged("preview")

	sender.DiscardAssetSendPreview(preview.ID)
	assertUnchanged("cancel preview")
	if _, err := sender.ConfirmAssetSend(ctx, preview.ID, destination, asset, amount, 2); err == nil {
		t.Fatal("confirmation after preview cancellation unexpectedly succeeded")
	}
	assertUnchanged("confirm cancelled preview")
}

func TestRGBDirectPreviewConflict(t *testing.T) {
	sender, recipient, imported, evidence, _ := newRGB11GenericSendFixtureWithCarrier(t, 1_000)
	ctx := context.Background()
	destination, asset, amount := recipient.wallet.GetAddress(), imported.AssetName.String(), "20000"
	preview, err := sender.PreviewAssetSend(ctx, destination, asset, amount, 2)
	if err != nil || preview == nil {
		t.Fatalf("prepare direct address preview: result=%+v err=%v", preview, err)
	}
	_, rawID, tokenOK := strings.Cut(preview.ID, "/")
	require.True(t, tokenOK)
	value, ok := sender.rgbDirectPreviews.Load(rawID)
	if !ok || len(value.(*rgb11DirectPreview).inputs) == 0 {
		t.Fatal("preview did not retain its selected inputs in memory")
	}
	locksBefore := sender.utxoLockerL1.GetLockedUtxoList()
	var reservedInput string
	for _, input := range value.(*rgb11DirectPreview).inputs {
		if locksBefore[input] == nil {
			reservedInput = input
			break
		}
	}
	if reservedInput == "" {
		t.Fatalf("preview has no unreserved input for a competing-spend check: inputs=%v locks=%v",
			value.(*rgb11DirectPreview).inputs, locksBefore)
	}
	const competingReservation = "competing-direct-send"
	if err := sender.utxoLockerL1.TryReserve([]string{reservedInput},
		sdkcommon.UtxoLockRGBPending, competingReservation); err != nil {
		t.Fatalf("reserve preview input as competing operation: %v", err)
	}
	defer func() {
		_ = sender.utxoLockerL1.ReleaseReservation([]string{reservedInput}, competingReservation)
	}()
	beforePending, err := sender.rgbManager.projectionStore.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	beforeLogs, err := sender.GetOperationLogs()
	if err != nil {
		t.Fatal(err)
	}
	evidence.rgb11FlowEvidence.mu.Lock()
	broadcastsBefore := evidence.rgb11FlowEvidence.broadcastCount
	evidence.rgb11FlowEvidence.mu.Unlock()
	if _, err := sender.ConfirmAssetSend(ctx, preview.ID, destination, asset, amount, 2); err == nil {
		t.Fatal("confirmation succeeded despite a competing input reservation")
	}
	afterPending, err := sender.rgbManager.projectionStore.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforePending, afterPending) {
		t.Fatal("failed input reservation created a pending transfer")
	}
	afterLogs, err := sender.GetOperationLogs()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeLogs, afterLogs) {
		t.Fatal("failed input reservation created an operation log")
	}
	evidence.rgb11FlowEvidence.mu.Lock()
	broadcastsAfter := evidence.rgb11FlowEvidence.broadcastCount
	evidence.rgb11FlowEvidence.mu.Unlock()
	if broadcastsAfter != broadcastsBefore {
		t.Fatalf("failed input reservation broadcast: before=%d after=%d", broadcastsBefore, broadcastsAfter)
	}
	lock := sender.utxoLockerL1.GetLockedUtxoList()[reservedInput]
	if lock == nil || lock.ReservationID != competingReservation {
		t.Fatalf("failed confirmation changed competing reservation: %+v", lock)
	}
	sender.DiscardAssetSendPreview(preview.ID)
}

func TestRGBDirectConfirmOriginal(t *testing.T) {
	sender, recipient, imported, evidence, rpc := newRGB11GenericSendFixtureWithCarrier(t, 1_000)
	sender.rgbManager.evidence = newRGB11AcceptedEvidence(evidence, rpc)
	oldChain := indexer.CHAIN
	indexer.CHAIN = "testnet"
	t.Cleanup(func() { indexer.CHAIN = oldChain })
	chainAsset := seedRGB11Name(t, sender, imported.AssetName, "SEND")
	operationIDs := func() map[string]bool {
		t.Helper()
		logs, err := sender.GetOperationLogs()
		if err != nil {
			t.Fatal(err)
		}
		ids := make(map[string]bool, len(logs))
		for _, log := range logs {
			ids[log.ID] = true
		}
		return ids
	}
	beforeLogs := operationIDs()
	ctx := context.Background()
	destination, asset, amount := recipient.wallet.GetAddress(), chainAsset.String(), "20000"
	preview, err := sender.PreviewAssetSend(ctx, destination, asset, amount, 2)
	if err != nil || preview == nil || preview.Mode != "exact" {
		t.Fatalf("prepare direct preview: result=%+v err=%v", preview, err)
	}
	_, rawID, tokenOK := strings.Cut(preview.ID, "/")
	require.True(t, tokenOK)
	value, ok := sender.rgbDirectPreviews.Load(rawID)
	if !ok {
		t.Fatal("SDK did not retain the preview candidate")
	}
	candidate := value.(*rgb11DirectPreview)
	originalTxID := candidate.pending[0].State.WitnessTxID
	originalInputs := append([]string(nil), candidate.pending[0].State.InputOutPoints...)
	if preview.TxID != originalTxID || len(originalInputs) == 0 {
		t.Fatalf("preview identity mismatch: view=%+v candidate=%+v", preview, candidate.pending[0].State)
	}
	if !reflect.DeepEqual(beforeLogs, operationIDs()) {
		t.Fatal("preview created an operation log")
	}

	// No unused fee UTXOs are available for reselection. Signing still has
	// access to the chain evidence for the preview's already chosen inputs.
	savedPlain := rpc.plain
	rpc.plain = nil
	defer func() { rpc.plain = savedPlain }()
	evidence.rgb11FlowEvidence.mu.Lock()
	broadcastsBefore := evidence.rgb11FlowEvidence.broadcastCount
	evidence.rgb11FlowEvidence.mu.Unlock()

	confirmed, err := sender.ConfirmAssetSend(ctx, preview.ID, destination, asset, amount, 2)
	if err != nil || confirmed != originalTxID {
		t.Fatalf("confirm did not broadcast the original preview: result=%+v err=%v", confirmed, err)
	}
	stored, err := sender.rgbManager.projectionStore.LoadPendingTransfer(rawID)
	if err != nil || stored.State.WitnessTxID != originalTxID ||
		!reflect.DeepEqual(stored.State.InputOutPoints, originalInputs) || !rgb11BroadcastCompleteStatus(stored.State.Status) || stored.State.DeliveryAcknowledged {
		t.Fatalf("confirmation changed preview transaction/input set: state=%+v err=%v", stored, err)
	}
	evidence.rgb11FlowEvidence.mu.Lock()
	broadcastsAfterConfirm := evidence.rgb11FlowEvidence.broadcastCount
	evidence.rgb11FlowEvidence.mu.Unlock()
	if broadcastsAfterConfirm != broadcastsBefore+1 {
		t.Fatalf("Direct broadcast count after Core commit: before=%d after=%d", broadcastsBefore, broadcastsAfterConfirm)
	}
	if reflect.DeepEqual(beforeLogs, operationIDs()) {
		t.Fatal("broadcast was not recorded in operation history")
	}

	// Simulate the wallet closing after its first confirmation. The existing
	// mailbox worker receives later wallet feedback without rebroadcasting.
	received, err := recipient.SyncConfiguredRGB11AddressMailbox(
		context.Background(), dkvsindexer.RecordVerificationOptions{},
	)
	if err != nil || received == nil || received.Received != 1 {
		t.Fatalf("recipient did not accept direct delivery: result=%+v err=%v", received, err)
	}
	sent, err := sender.SyncConfiguredRGB11AddressMailbox(
		context.Background(), dkvsindexer.RecordVerificationOptions{},
	)
	if err != nil || sent == nil || sent.ACKs != 1 {
		t.Fatalf("sender did not consume direct ACK: result=%+v err=%v", sent, err)
	}
	stored, err = sender.rgbManager.projectionStore.LoadPendingTransfer(rawID)
	if err != nil || stored.State.WitnessTxID != originalTxID ||
		!reflect.DeepEqual(stored.State.InputOutPoints, originalInputs) ||
		!rgb11BroadcastCompleteStatus(stored.State.Status) {
		t.Fatalf("ACK continuation did not broadcast the preview transaction: state=%+v err=%v", stored, err)
	}
	evidence.rgb11FlowEvidence.mu.Lock()
	broadcastsAfterACK := evidence.rgb11FlowEvidence.broadcastCount
	evidence.rgb11FlowEvidence.mu.Unlock()
	if broadcastsAfterACK != broadcastsBefore+1 {
		t.Fatalf("ACK continuation broadcast count: before=%d after=%d", broadcastsBefore, broadcastsAfterACK)
	}
	logs, err := sender.GetOperationLogs()
	if err != nil {
		t.Fatal(err)
	}
	foundBroadcastLog := false
	for _, log := range logs {
		if log.Result["rgb_id"] == rawID {
			if log.TxID != originalTxID {
				t.Fatalf("Direct operation log references %q instead of preview tx %q", log.TxID, originalTxID)
			}
			foundBroadcastLog = true
		}
	}
	if !foundBroadcastLog {
		t.Fatal("background ACK broadcast did not create a Direct operation log")
	}
}

func TestCommonAssetSendAdoptsOnlyTheReviewedRGBTransfer(t *testing.T) {
	sender, recipient, imported, evidence, _ := newRGB11GenericSendFixture(t)
	ctx := context.Background()
	address, asset, amount := recipient.wallet.GetAddress(), imported.AssetName.String(), "20000"
	const feeRate = 2
	before := sender.utxoLockerL1.GetLockedUtxoList()
	preview, err := sender.PreviewAssetSend(ctx, address, asset, amount, feeRate)
	require.NoError(t, err)
	require.NotEmpty(t, preview.ID)
	require.NotEmpty(t, preview.FeeSats)
	require.Equal(t, before, sender.utxoLockerL1.GetLockedUtxoList())
	_, rawID, tokenOK := strings.Cut(preview.ID, "/")
	require.True(t, tokenOK)
	value, ok := sender.rgbDirectPreviews.Load(rawID)
	require.True(t, ok)
	built := value.(*rgb11DirectPreview).pending[0]
	require.NotEmpty(t, built.State.WitnessTxID)
	broadcastCount := func() int {
		evidence.mu.Lock()
		defer evidence.mu.Unlock()
		return evidence.broadcastCount
	}
	beforeBroadcasts := broadcastCount()
	assertUncommitted := func() {
		t.Helper()
		_, err := sender.rgbManager.projectionStore.LoadPendingTransfer(rawID)
		require.ErrorIs(t, err, indexer.ErrKeyNotFound, "rejected confirmation must not adopt the preview")
		require.Equal(t, before, sender.utxoLockerL1.GetLockedUtxoList())
		require.Equal(t, beforeBroadcasts, broadcastCount(), "rejected confirmation must never broadcast")
	}
	_, err = sender.PrepareRGBTransfer(ctx, RGBSendRequest{Invoices: []string{address}, FeeRate: feeRate})
	require.Error(t, err, "the invoice-only API must not create a competing address preview")
	_, err = sender.ConfirmRGBTransfer(ctx, rawID, nil)
	require.ErrorContains(t, err, "RGB transfer not found in current wallet",
		"a memory-only address preview is not a durable invoice/log transfer")
	assertUncommitted()

	_, err = sender.ConfirmAssetSend(ctx, preview.ID, address, asset, amount, feeRate+1)
	require.ErrorIs(t, err, ErrInvalidAssetSendPreview)
	assertUncommitted()
	_, err = sender.ConfirmRGBTransfer(ctx, rawID, nil)
	require.ErrorContains(t, err, "RGB transfer not found in current wallet")
	assertUncommitted()

	txid, err := sender.ConfirmAssetSend(ctx, preview.ID, address, asset, amount, feeRate)
	if err == nil {
		require.Equal(t, built.State.WitnessTxID, txid)
	} else {
		var pending *RGB11SendPendingError
		require.ErrorAs(t, err, &pending)
		require.Equal(t, rawID, pending.TransferID)
		require.Equal(t, built.State.WitnessTxID, pending.TxID)
	}
	saved, err := sender.rgbManager.projectionStore.LoadPendingTransfer(rawID)
	require.NoError(t, err)
	require.Equal(t, built.State.WitnessTxID, saved.State.WitnessTxID)

	sender.DiscardAssetSendPreview(preview.ID)
	_, err = sender.ConfirmAssetSend(ctx, preview.ID, address, asset, amount, feeRate)
	require.ErrorIs(t, err, ErrInvalidAssetSendPreview)
	_, err = sender.rgbManager.projectionStore.LoadPendingTransfer(rawID)
	require.NoError(t, err, "discarding a consumed preview cannot cancel its saved transfer")
}
