package xap_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	indexerdb "github.com/sat20-labs/indexer/common"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// compactXAPStore uses the SDK's real isolated KVDB backend while retaining
// exactly the LocalStore boundary used by the asset cache and sUTXO locker.
type compactXAPStore struct {
	db     indexerdb.KVDB
	path   string
	prefix string
	writes [][]byte
}

func openCompactXAPStore(t *testing.T, path, prefix string) *compactXAPStore {
	t.Helper()
	db := satwallet.NewKVDB(path)
	if db == nil {
		t.Fatal("open isolated wallet XAP KVDB")
	}
	return &compactXAPStore{db: db, path: path, prefix: prefix}
}

func (s *compactXAPStore) Load(key string) ([]byte, error) {
	if s == nil || s.db == nil || !strings.HasPrefix(key, "xap-") {
		return nil, indexapi.ErrRequest
	}
	raw, err := s.db.Read([]byte(s.prefix + key))
	if errors.Is(err, indexerdb.ErrKeyNotFound) {
		return nil, nil
	}
	return raw, err
}

func (s *compactXAPStore) Save(key string, raw []byte) error {
	if s == nil || s.db == nil || !strings.HasPrefix(key, "xap-") || len(raw) == 0 {
		return indexapi.ErrRequest
	}
	if err := s.db.Write([]byte(s.prefix+key), raw); err != nil {
		return err
	}
	s.writes = append(s.writes, bytes.Clone(raw))
	return nil
}

type compactFailSaveStore struct {
	xapsdk.LocalStore
	err error
}

func (s compactFailSaveStore) Save(string, []byte) error { return s.err }

func (c *compactLive) compactLockerScope(account uint32) xapsdk.LockerScope {
	c.t.Helper()
	node := c.root.GetNodePubKey()
	if node == nil {
		c.t.Fatal("wallet node identity unavailable")
	}
	fingerprint := sha256.Sum256(node.SerializeCompressed())
	return xapsdk.LockerScope{
		Wallet: indexapi.Hex(fingerprint), Account: account, Network: "regtest",
		Universe: indexapi.Hex(compactUniverse),
	}
}

func (c *compactLive) compactAppXAPConfig() satwallet.XAPAssetConfig {
	c.t.Helper()
	registration, err := c.manifest.Gas.Registration.Encode(65536)
	compactOK(c.t, err)
	gas := c.manifest.Gas
	return satwallet.XAPAssetConfig{
		XAPConfig: satwallet.XAPConfig{Endpoint: c.endpoint, Instance: c.instance, Universe: indexapi.Hex(compactUniverse)},
		Gas: satwallet.XAPGasConfig{
			Registration: base64.StdEncoding.EncodeToString(registration),
			PoolOwner:    indexapi.Hex(gas.Pool.Owner),
		},
	}
}

func (c *compactLive) appManagerConfig(path string) *walletcommon.Config {
	return &walletcommon.Config{
		Env: "test", Chain: "regtest", Mode: satwallet.CLIENT_NODE, DB: path,
		IndexerL1: &walletcommon.Indexer{Scheme: "http"},
		IndexerL2: &walletcommon.Indexer{Scheme: "http"},
		// The isolated manager is never started. This explicit loopback peer
		// prevents any bootstrap/default endpoint inference if initialization
		// changes; no request is sent to it by these XAP read calls.
		Peers: []string{"b@" + indexerdb.GetBootstrapPubKey() + "@http://127.0.0.1:1/stp/testnet"},
	}
}

func (c *compactLive) openAppManager(importWallet bool) {
	c.t.Helper()
	if c.appDBPath == "" {
		c.appDBPath = filepath.Join(c.dir, "wallet-xap-manager-db")
		previousChain := indexerdb.CHAIN
		indexerdb.CHAIN = "regtest"
		c.t.Cleanup(func() { indexerdb.CHAIN = previousChain })
		c.appWalletConfig = c.appManagerConfig(c.appDBPath)
	}
	// Each owned Indexer restart chooses a new random port. Reopen the Manager
	// on its same database to explicitly rebind that endpoint, not its cache.
	c.appXAPConfig = c.compactAppXAPConfig()
	db := satwallet.NewKVDB(c.appDBPath)
	if db == nil {
		c.t.Fatal("open isolated Manager database")
	}
	m := satwallet.NewManager(c.appWalletConfig, db)
	if m == nil {
		_ = db.Close()
		c.t.Fatal("construct isolated Manager")
	}
	if importWallet {
		if _, err := m.ImportWallet(personalTestMnemonic, "xap-e2e-password"); err != nil {
			m.Close()
			_ = db.Close()
			c.t.Fatalf("import isolated local HD wallet: %v", err)
		}
		// Keep the real existing default account. Creating a new catalog entry
		// is separately blocked by the account-management discovery gate and
		// must not be bypassed by injected metadata or a fake online permit.
	} else {
		if _, err := m.UnlockWallet("xap-e2e-password"); err != nil {
			m.Close()
			_ = db.Close()
			c.t.Fatalf("unlock isolated Manager after wallet DB reopen: %v", err)
		}
	}
	c.appDB, c.appManager = db, m
	if !c.appCleanupRegistered {
		c.appCleanupRegistered = true
		c.t.Cleanup(func() {
			if c.appManager != nil {
				c.appManager.Close()
			}
			if c.appDB != nil {
				_ = c.appDB.Close()
			}
		})
	}
}

func (c *compactLive) reopenAppManager() {
	c.t.Helper()
	if c.appManager != nil {
		c.appManager.Close()
		c.appManager = nil
	}
	if c.appDB != nil {
		compactOK(c.t, c.appDB.Close())
		c.appDB = nil
	}
	c.openAppManager(false)
}

func (c *compactLive) initXAPLocker() {
	c.t.Helper()
	path := filepath.Join(c.dir, "wallet-xap-lock-db")
	c.xapScope = c.compactLockerScope(3)
	c.xapStore = openCompactXAPStore(c.t, path, satwallet.GetDBKeyPrefix()+"xap-test/")
	locker, err := xapsdk.NewSUTXOLocker(c.xapStore, c.xapScope)
	compactOK(c.t, err)
	c.xapLocker = locker
	c.t.Cleanup(func() {
		if c.xapStore != nil && c.xapStore.db != nil {
			_ = c.xapStore.db.Close()
		}
	})
}

func (c *compactLive) reopenXAPLockers() {
	c.t.Helper()
	old := c.xapStore
	if old == nil || old.db == nil {
		c.t.Fatal("XAP locker DB unavailable for reopen")
	}
	compactOK(c.t, old.db.Close())
	store := openCompactXAPStore(c.t, old.path, old.prefix)
	store.writes = old.writes
	c.xapStore = store
	var err error
	c.xapLocker, err = xapsdk.NewSUTXOLocker(store, c.xapScope)
	compactOK(c.t, err)
	account4 := c.xapScope
	account4.Account = 4
	c.xapLocker4, err = xapsdk.NewSUTXOLocker(store, account4)
	compactOK(c.t, err)
}

func (c *compactLive) assertXAPStoreHasNoSecrets(keys ...*xapsdk.PersonalKeys) {
	c.t.Helper()
	if c.xapStore == nil || len(c.xapStore.writes) == 0 {
		c.t.Fatal("no persisted XAP store values to inspect")
	}
	for _, raw := range c.xapStore.writes {
		for _, token := range []string{"SpendSecret", "ViewSecret", "SenderRecovery"} {
			if bytes.Contains(raw, []byte(token)) {
				c.t.Fatalf("XAP local record contains private field name %q", token)
			}
		}
		if bytes.Contains(raw, []byte(personalTestMnemonic)) {
			c.t.Fatal("XAP local record contains wallet mnemonic")
		}
		compactOK(c.t, c.xapCoinSecretsAbsent(raw))
		for _, key := range keys {
			if key == nil {
				continue
			}
			for _, secret := range [][]byte{key.SpendSecret[:], key.ViewSecret[:], key.SenderRecovery[:]} {
				if bytes.Contains(raw, secret) {
					c.t.Fatal("XAP local record contains a personal secret")
				}
			}
		}
	}
}

// Test actual private Note values, not short field-name substrings that can
// occur by chance inside accepted ciphertext.
func (c *compactLive) xapCoinSecretsAbsent(raw []byte) error {
	for _, coins := range []map[byte]xapsdk.CompactCoin{c.business, c.secondary, c.gasCoins, {0: c.appCoin, 1: c.appGasCoin}} {
		for _, coin := range coins {
			for _, secret := range [][32]byte{coin.SUTXO.Seed, coin.SUTXO.Rho} {
				if secret != ([32]byte{}) && bytes.Contains(raw, secret[:]) {
					return errors.New("XAP cache contains a private Note seed or rho")
				}
			}
		}
	}
	return nil
}

func (c *compactLive) assertXAPSnapshotCoin(snapshot xapsdk.AssetSnapshot, coin xapsdk.CompactCoin, ref asset.Ref) {
	c.t.Helper()
	key := indexapi.Hex(c.assets[ref].Key)
	var balance *xapsdk.AssetBalance
	for i := range snapshot.Balances {
		if snapshot.Balances[i].AssetKey == key && snapshot.Balances[i].SpendChain == coin.SUTXO.SpendChain {
			balance = &snapshot.Balances[i]
			break
		}
	}
	if balance == nil {
		c.t.Fatalf("asset snapshot omitted owned coin %s on chain %d", key, coin.SUTXO.SpendChain)
	}
	want := c.amount(coin, ref).String()
	if balance.Total != want {
		c.t.Fatalf("asset balance %s/%d=%s want actual owned Note amount %s", key, coin.SUTXO.SpendChain, balance.Total, want)
	}
	items, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{IDs: []string{indexapi.Hex(coin.ID)}})
	compactOK(c.t, err)
	if len(items.Items) != 1 || items.Items[0].Error != nil || items.Items[0].SUTXO == nil || items.Items[0].SUTXO.Spent {
		c.t.Fatalf("expected current owned coin missing/spent: %+v", items.Items)
	}
	member := items.Items[0].SUTXO
	if member.Spendable {
		if balance.Immature != "0" || balance.Available != want || balance.Reserved != "0" {
			c.t.Fatalf("mature balance bucket mismatch: %+v", balance)
		}
	} else if balance.Immature != want || balance.Available != "0" || balance.Reserved != "0" {
		c.t.Fatalf("immature balance bucket mismatch: %+v", balance)
	}
	found := false
	for _, basket := range snapshot.Baskets {
		if basket.ID == indexapi.Hex(coin.ID) {
			found = true
			if basket.SpendChain != member.SpendChain || basket.Spendable != member.Spendable || basket.Reserved {
				c.t.Fatalf("basket view does not match current SUTXO: %+v / %+v", basket, member)
			}
		}
	}
	if !found {
		c.t.Fatal("balance projection omitted owned basket")
	}
}

func (c *compactLive) assertXAPJSONHasNoSecrets(snapshot xapsdk.AssetSnapshot) {
	c.t.Helper()
	raw, err := json.Marshal(snapshot)
	compactOK(c.t, err)
	text := strings.ToLower(string(raw))
	for _, token := range []string{"spendsecret", "viewsecret", "senderrecovery", "seed", "rho"} {
		if strings.Contains(text, token) {
			c.t.Fatalf("XAP public balance DTO contains private field %q", token)
		}
	}
}

// A service reopen/replay may require more than one 1000-block batch. Complete
// the same controlled view explicitly; never expose partial balances or hide a
// stalled cursor behind an unbounded retry.
func (c *compactLive) syncManagerXAPComplete() (xapsdk.SyncProgress, error) {
	c.t.Helper()
	var previous xapsdk.SyncProgress
	for round := 0; round < 4; round++ {
		progress, err := c.appManager.XAPSyncAssets(c.ctx, c.appXAPConfig, 1000)
		if err != nil {
			return progress, err
		}
		if progress.Blocks < 0 || progress.Blocks > 1000 {
			c.t.Fatalf("asset scan exceeded its explicit batch budget: %+v", progress)
		}
		if round > 0 {
			if !progress.View.Equal(previous.View) || len(progress.Next) != len(previous.Next) {
				c.t.Fatal("controlled asset scan changed view between batches")
			}
			var advanced uint64
			for chain, next := range progress.Next {
				before, ok := previous.Next[chain]
				if !ok || next < before {
					c.t.Fatal("asset scan cursor regressed or changed host", chain)
				}
				advanced += next - before
			}
			if advanced != uint64(progress.Blocks) {
				c.t.Fatal("asset scan repeated or skipped blocks between batches", advanced, progress.Blocks)
			}
		}
		if progress.Complete {
			return progress, nil
		}
		if progress.Blocks != 1000 {
			c.t.Fatal("incomplete asset scan did not exhaust its bounded batch", progress.Blocks)
		}
		if _, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig); !errors.Is(err, indexapi.ErrNotReady) {
			c.t.Fatal("partial rebuild returned a balance instead of not-ready", err)
		}
		previous = progress
	}
	c.t.Fatal("asset scan did not complete within bounded rounds")
	return previous, indexapi.ErrNotReady
}

func (c *compactLive) checkManagerXAPInitial() xapsdk.AssetSnapshot {
	c.t.Helper()
	c.openAppManager(true)
	if c.appManager.GetCurrentAccountId() != 0 {
		c.t.Fatal("isolated Manager did not retain its existing default account")
	}
	config := c.appXAPConfig
	got, err := c.appManager.XAPRecipient(config.Universe)
	compactOK(c.t, err)
	want, err := xapsdk.CompactRecipient(c.keys[0])
	compactOK(c.t, err)
	if got.Universe != config.Universe || got.OwnerRoot != indexapi.Hex(want.OwnerRoot) || got.ViewPublicKey != indexapi.Hex(want.View) {
		c.t.Fatal("Manager XAP recipient diverges from real HD subaccount")
	}
	if _, err := new(satwallet.Manager).XAPRecipient(config.Universe); err == nil {
		c.t.Fatal("Manager XAP recipient accepted a cold runtime without wallet keys")
	}
	if _, err := c.appManager.XAPAssetBalances(c.ctx, config); !errors.Is(err, indexapi.ErrChanged) {
		c.t.Fatal("fresh cache did not return an explicit stale/not-ready error", err)
	}
	progress, err := c.appManager.XAPSyncAssets(c.ctx, config, 1)
	compactOK(c.t, err)
	if progress.Complete || progress.Blocks != 1 {
		c.t.Fatalf("bounded initial scan did not remain explicitly incomplete: %+v", progress)
	}
	if _, err := c.appManager.XAPAssetBalances(c.ctx, config); !errors.Is(err, indexapi.ErrNotReady) {
		c.t.Fatal("partial scan returned a balance instead of not-ready", err)
	}
	progress, err = c.syncManagerXAPComplete()
	compactOK(c.t, err)
	if !progress.Complete {
		c.t.Fatal("asset scan did not complete within bounded rounds")
	}
	snapshot, err := c.appManager.XAPAssetBalances(c.ctx, config)
	compactOK(c.t, err)
	if !snapshot.View.Equal(progress.View) || snapshot.Scope.Account != 0 || snapshot.Scope.Universe != config.Universe {
		c.t.Fatal("Manager balance scope/view did not match complete scan")
	}
	if len(snapshot.Balances) != 0 || len(snapshot.Baskets) != 0 {
		c.t.Fatal("unfunded default account inherited another HD account's assets")
	}
	c.assertXAPJSONHasNoSecrets(snapshot)
	again, err := c.appManager.XAPSyncAssets(c.ctx, config, 1000)
	compactOK(c.t, err)
	if !again.Complete || again.Blocks != 0 {
		c.t.Fatalf("no-op sync duplicated or reread confirmed blocks: %+v", again)
	}
	stable, err := c.appManager.XAPAssetBalances(c.ctx, config)
	compactOK(c.t, err)
	if !reflect.DeepEqual(snapshot, stable) {
		c.t.Fatal("no-op sync changed complete balances")
	}
	locks, err := c.appManager.XAPLockSnapshot(c.ctx, config.XAPConfig)
	compactOK(c.t, err)
	if !locks.Ready || locks.Scope.Account != 0 || len(locks.LockedInputs) != 0 {
		c.t.Fatalf("initial Manager locker snapshot incorrect: %+v", locks)
	}
	c.assertAppXAPStoreHasNoSecrets(c.keys[0])
	c.t.Log("XAP_DEFAULT_ACCOUNT_API_READY: real imported account 0, no DKVS endpoint, recipient/unlocked-runtime guard, bounded scan and correctly empty balance")
	return snapshot
}

func (c *compactLive) assertAppXAPStoreHasNoSecrets(keys ...*xapsdk.PersonalKeys) {
	c.t.Helper()
	if c.appDB == nil {
		c.t.Fatal("Manager XAP database unavailable")
	}
	count := 0
	prefix := []byte(satwallet.GetDBKeyPrefix() + "xap-")
	if err := c.appDB.BatchRead(prefix, false, func(_, value []byte) error {
		count++
		if bytes.Contains(value, []byte(personalTestMnemonic)) {
			return errors.New("XAP cache contains wallet mnemonic")
		}
		for _, token := range []string{"SpendSecret", "ViewSecret", "SenderRecovery"} {
			if bytes.Contains(value, []byte(token)) {
				return errors.New("XAP cache contains private field name")
			}
		}
		if err := c.xapCoinSecretsAbsent(value); err != nil {
			return err
		}
		for _, key := range keys {
			if key == nil {
				continue
			}
			for _, secret := range [][]byte{key.SpendSecret[:], key.ViewSecret[:], key.SenderRecovery[:]} {
				if bytes.Contains(value, secret) {
					return errors.New("XAP cache contains personal secret")
				}
			}
		}
		return nil
	}); err != nil {
		c.t.Fatal("inspect isolated XAP cache records", err)
	}
	if count == 0 {
		c.t.Fatal("Manager did not persist XAP cache records")
	}
}

// Validate independent HD asset/locker scopes without pretending that the
// separate upper-wallet catalog-creation gate has been fixed.
func (c *compactLive) checkXAPAccountScopes() {
	c.t.Helper()
	for _, sub := range []uint32{3, 4} {
		locker := c.xapLocker
		if sub == 4 {
			var err error
			locker, err = xapsdk.NewSUTXOLocker(c.xapStore, c.compactLockerScope(4))
			compactOK(c.t, err)
		}
		manager, err := xapsdk.NewAssetManager(c.client, locker, c.network)
		compactOK(c.t, err)
		var progress xapsdk.SyncProgress
		for attempts := 0; !progress.Complete && attempts < 4; attempts++ {
			progress, err = manager.Sync(c.ctx, c.keys[sub], 1000)
			compactOK(c.t, err)
		}
		if !progress.Complete {
			c.t.Fatal("account-scope asset scan incomplete", sub)
		}
		snapshot, err := manager.Balances(c.ctx, c.keys[sub])
		compactOK(c.t, err)
		if snapshot.Scope.Account != sub || !snapshot.View.Equal(progress.View) {
			c.t.Fatal("asset scope or view crossed HD accounts", sub)
		}
		coin, other := c.business[1], c.secondary[1]
		if sub == 4 {
			coin, other = other, coin
		}
		c.assertXAPSnapshotCoin(snapshot, coin, c.businessRef(coin))
		for _, basket := range snapshot.Baskets {
			if basket.ID == indexapi.Hex(other.ID) || basket.ID == indexapi.Hex(c.appCoin.ID) {
				c.t.Fatal("asset scope included another account's basket", sub)
			}
		}
		c.assertXAPJSONHasNoSecrets(snapshot)
		if sub == 4 {
			c.checkMixedTransferPreview(locker, coin)
		}
	}
	progress, err := c.syncManagerXAPComplete()
	compactOK(c.t, err)
	if !progress.Complete {
		c.t.Fatal("default account scan incomplete after other accounts' activity")
	}
	snapshot, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(c.t, err)
	if snapshot.Scope.Account != 0 || len(snapshot.Baskets) != 1 {
		c.t.Fatal("default account inherited other scopes' baskets")
	}
	c.assertXAPSnapshotCoin(snapshot, c.appCoin, c.businessRef(c.appCoin))
	c.assertAppXAPStoreHasNoSecrets(c.keys[0])
	c.t.Log("XAP_ASSET_ACCOUNT_SCOPE_PASS: lower SDK accounts 3/4 and real Manager account 0 stayed isolated; upper catalog creation remains separately blocked")
}

func (c *compactLive) createAccount4LockerOffer() {
	c.t.Helper()
	coin := c.secondary[1]
	if coin.SUTXO.SpendChain != c.chain(1) || len(coin.SUTXO.Assets) != 2 {
		c.t.Fatal("account 4 mixed basket unavailable for locker scope test")
	}
	sell := c.businessRef(coin)
	want := c.businessRef(c.business[0])
	gas := c.amount(coin, c.gasRef)
	outputs := []txcore.OutputWitness{
		c.out(1, 4, c.entry(sell, new(big.Int).Sub(c.amount(coin, sell), big.NewInt(1))), c.entry(c.gasRef, gas)),
		c.one(want, big.NewInt(1), 1, 4),
	}
	proof := c.psxtProof(txcore.PSXTMaker, []int{2}, []int{2, 1})
	scope4 := c.compactLockerScope(4)
	locker, err := xapsdk.NewSUTXOLocker(c.xapStore, scope4)
	compactOK(c.t, err)
	packet, err := locker.CreatePSXT(c.ctx, c.client, xapsdk.PSXTOfferRequest{
		SellKey: c.assets[sell].Key, WantKey: c.assets[want].Key, Chain: c.chain(1), Sell: sell, Want: want,
		SellAmount: big.NewInt(1), WantAmount: big.NewInt(1), Expiry: c.tip(1) + 10000,
		Inputs: []xapsdk.CompactSpend{c.spend(coin, 4)}, Outputs: outputs, Sender: c.keys[4].SenderRecovery,
	}, c.network, proof.p, proof.v)
	compactOK(c.t, err)
	if len(packet) == 0 {
		c.t.Fatal("account 4 locker returned an empty PSXT packet")
	}
	c.xap4ReservationID = indexapi.Hex(sha256.Sum256(packet))
	snapshot, err := locker.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !snapshot.Ready || !snapshot.Active[c.xap4ReservationID] || len(snapshot.LockedInputs) != 1 || snapshot.LockedInputs[0] != indexapi.Hex(coin.ID) {
		c.t.Fatalf("account 4 locker did not reserve its complete mixed basket: %+v", snapshot)
	}
	c.xapLocker4 = locker
	manager, err := xapsdk.NewAssetManager(c.client, locker, c.network)
	compactOK(c.t, err)
	request := c.transferPreviewRequest(coin, 3)
	if _, err = manager.PlanTransfer(c.ctx, c.keys[4], request); !errors.Is(err, xapsdk.ErrSUTXOLocked) {
		c.t.Fatal("manual transfer preview accepted an exported whole-basket PSXT reservation", err)
	}
	request.Inputs = nil
	if _, err = manager.PlanTransfer(c.ctx, c.keys[4], request); !errors.Is(err, xapsdk.ErrPersonalFunds) {
		c.t.Fatal("automatic transfer preview selected a reserved mixed basket", err)
	}
	other, err := c.xapLocker.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !other.Ready || len(other.LockedInputs) != 0 {
		c.t.Fatalf("account 4 reservation leaked into account 3 locker scope: %+v", other)
	}
	c.assertXAPStoreHasNoSecrets(c.keys[3], c.keys[4])
}

// Request one business-asset unit, or one Gas unit for a Gas-only basket.
// The remaining whole basket stays with its actual owner.
func (c *compactLive) transferPreviewRequest(coin xapsdk.CompactCoin, recipient uint32) xapsdk.TransferRequest {
	c.t.Helper()
	cap := c.cap(recipient)
	payment := xapsdk.TransferPayment{Universe: indexapi.Hex(compactUniverse), SpendChain: c.chain(1), OwnerRoot: indexapi.Hex(cap.OwnerRoot), ViewPublicKey: indexapi.Hex(cap.View)}
	for _, a := range coin.SUTXO.Assets {
		if len(coin.SUTXO.Assets) > 1 && a.Ref == c.gasRef {
			continue
		}
		payment.Assets = append(payment.Assets, xapsdk.TransferAmount{AssetKey: indexapi.Hex(a.Asset.Key), Amount: "1"})
	}
	return xapsdk.TransferRequest{Chain: coin.SUTXO.SpendChain, Inputs: []string{coin.ID.String()}, Payments: []xapsdk.TransferPayment{payment}, ExtraFee: "0"}
}

// Independently recompute per-asset conservation and feed the preview through
// the original proof/verification path. This intentionally does not submit it.
func (c *compactLive) checkTransferPreviewProof(client *xapsdk.IndexClient, plan xapsdk.TransferPlan, coin xapsdk.CompactCoin, sub uint32) *xapsdk.PreparedAction {
	c.t.Helper()
	if plan.Scope.Account != sub || len(plan.Inputs) != 1 || plan.Inputs[0].ID != coin.ID.String() || plan.Chain != coin.SUTXO.SpendChain || len(plan.Outputs) != 2 || plan.Outputs[0].Change || !plan.Outputs[1].Change {
		c.t.Fatalf("preview scope/whole-basket outputs mismatch: %+v", plan)
	}
	sums := make(map[string]*big.Int)
	for _, a := range coin.SUTXO.Assets {
		sums[indexapi.Hex(a.Asset.Key)] = new(big.Int).Set(a.Amount)
	}
	var outputs []txcore.OutputWitness
	for _, output := range plan.Outputs {
		owner, err := indexapi.ParseID(output.OwnerRoot)
		compactOK(c.t, err)
		view, err := indexapi.ParseID(output.ViewPublicKey)
		compactOK(c.t, err)
		witness := txcore.OutputWitness{SpendChain: output.SpendChain, Recipient: txcore.Recipient{OwnerRoot: owner, View: view}}
		for _, a := range output.Assets {
			ref, err := indexapi.DecimalUint(a.Ref)
			compactOK(c.t, err)
			amount, ok := new(big.Int).SetString(a.Amount, 10)
			if !ok || amount.Sign() <= 0 || sums[a.AssetKey] == nil {
				c.t.Fatal("preview returned invalid/unfunded output", a)
			}
			sums[a.AssetKey].Sub(sums[a.AssetKey], amount)
			entry := c.entry(asset.Ref(ref), amount)
			if indexapi.Hex(entry.Asset.Key) != a.AssetKey || uint8(entry.Asset.Mode) != a.Mode || entry.Asset.Precision != a.Precision || a.SpendChain != output.SpendChain {
				c.t.Fatal("preview changed asset identity/mode/precision", a)
			}
			witness.Assets = append(witness.Assets, entry)
		}
		outputs = append(outputs, witness)
	}
	fee, ok := new(big.Int).SetString(plan.GasFee.Amount, 10)
	if !ok || fee.Sign() <= 0 || plan.GasFee.AssetKey != indexapi.Hex(c.network.Policy.AssetKey()) || sums[plan.GasFee.AssetKey] == nil {
		c.t.Fatal("preview returned invalid Gas fee", plan.GasFee)
	}
	sums[plan.GasFee.AssetKey].Sub(sums[plan.GasFee.AssetKey], fee)
	for key, remaining := range sums {
		if remaining.Sign() != 0 {
			c.t.Fatal("preview did not preserve the entire basket", key, remaining)
		}
	}
	extra, ok := new(big.Int).SetString(plan.ExtraFee, 10)
	if !ok {
		c.t.Fatal("invalid preview extra fee")
	}
	proof, found := c.proofs[plan.Relation]
	if !found {
		c.t.Fatal("preview selected a relation without the existing offline proof", plan.Relation)
	}
	fingerprint, err := proof.v.Fingerprint()
	compactOK(c.t, err)
	if plan.VerifierFingerprint != indexapi.Hex(fingerprint) || plan.Relation != shape(envelope.Transfer, 0, plan.ShapeInputs, plan.ShapeOutputs).Relation() {
		c.t.Fatal("preview relation/fingerprint mismatch")
	}
	prepared, err := client.PrepareCompact(c.ctx, xapsdk.CompactRequest{Query: indexapi.Query{ExpectedView: &plan.View}, Chain: plan.Chain, Inputs: []xapsdk.CompactSpend{c.spend(coin, sub)}, Outputs: outputs, ExtraFee: extra, Sender: c.keys[sub].SenderRecovery}, c.network, proof.p, proof.v)
	compactOK(c.t, err)
	if c.feeForAction(prepared).Cmp(fee) != 0 {
		c.t.Fatal("original proof verified a different fee than the preview")
	}
	raw, err := json.Marshal(plan)
	compactOK(c.t, err)
	for _, forbidden := range []string{"spendsecret", "viewsecret", "senderrecovery", "seed", "rho"} {
		if strings.Contains(strings.ToLower(string(raw)), forbidden) {
			c.t.Fatal("preview DTO exposed a private field", forbidden)
		}
	}
	return prepared
}

func (c *compactLive) checkMixedTransferPreview(locker *xapsdk.SUTXOLocker, coin xapsdk.CompactCoin) {
	c.t.Helper()
	client, probe := c.orderedPackageClient(false)
	manager, err := xapsdk.NewAssetManager(client, locker, c.network)
	compactOK(c.t, err)
	beforeWrites, beforePublications := len(c.xapStore.writes), len(c.publications)
	request := c.transferPreviewRequest(coin, 3)
	manual, err := manager.PlanTransfer(c.ctx, c.keys[4], request)
	compactOK(c.t, err)
	request.Inputs = nil
	auto, err := manager.PlanTransfer(c.ctx, c.keys[4], request)
	compactOK(c.t, err)
	if !reflect.DeepEqual(manual, auto) {
		c.t.Fatal("mixed basket manual/automatic preview differed")
	}
	c.checkTransferPreviewProof(client, auto, coin, 4)
	c.checkTransferPreparation(manager, client, request, auto, 4)
	// Paying only Gas must return the entire non-payment business asset, not
	// silently drop it merely because it was not part of the requested payment.
	request.Payments[0].Assets = []xapsdk.TransferAmount{{AssetKey: indexapi.Hex(c.network.Policy.AssetKey()), Amount: "1"}}
	gasOnly, err := manager.PlanTransfer(c.ctx, c.keys[4], request)
	compactOK(c.t, err)
	c.checkTransferPreviewProof(client, gasOnly, coin, 4)
	c.checkTransferPreparation(manager, client, request, gasOnly, 4)
	if probe.calls != 0 || len(c.xapStore.writes) != beforeWrites || len(c.publications) != beforePublications {
		c.t.Fatal("read-only mixed transfer preview wrote/reserved or broadcast")
	}
	c.t.Log("XAP_MIXED_TRANSFER_PREVIEW_PASS: actual recovered basket, deterministic manual/auto inputs, complete change, exact fee, original proof, no writes/broadcast")
	c.t.Log("XAP_TRANSFER_PREPARATION_PASS: original cached witnesses, reviewed recipients/assets/fee, complete change, tampered preview rejected, no writes/locks/broadcast")
}

func (c *compactLive) checkTransferPreparation(manager *xapsdk.AssetManager, client *xapsdk.IndexClient, request xapsdk.TransferRequest, plan xapsdk.TransferPlan, sub uint32) {
	c.t.Helper()
	proof, found := c.proofs[plan.Relation]
	if !found {
		c.t.Fatal("transfer preparation requires its existing offline proof")
	}
	// The plan is only a reviewed preview. Altering it must not change the
	// user's request or let callers supply their own witnesses/fee decisions.
	changed := plan
	changed.GasFee.Amount = "0"
	if _, err := manager.PrepareTransfer(c.ctx, c.keys[sub], request, changed, proof.p, proof.v); !errors.Is(err, indexapi.ErrChanged) {
		c.t.Fatal("transfer preparation accepted an altered preview fee", err)
	}
	changed = plan
	changed.Outputs = append([]xapsdk.PlannedOutput(nil), plan.Outputs...)
	changed.Outputs[0].OwnerRoot = indexapi.Hex(c.cap(0).OwnerRoot)
	if _, err := manager.PrepareTransfer(c.ctx, c.keys[sub], request, changed, proof.p, proof.v); !errors.Is(err, indexapi.ErrChanged) {
		c.t.Fatal("transfer preparation accepted a changed reviewed recipient", err)
	}
	prepared, err := manager.PrepareTransfer(c.ctx, c.keys[sub], request, plan, proof.p, proof.v)
	compactOK(c.t, err)
	if !prepared.View().Equal(plan.View) || prepared.Context().Chain != plan.Chain || len(prepared.InputIDs()) != len(plan.Inputs) {
		c.t.Fatal("transfer preparation changed the reviewed view/chain/inputs")
	}
	for i, id := range prepared.InputIDs() {
		if id.String() != plan.Inputs[i].ID {
			c.t.Fatal("transfer preparation selected a different whole basket")
		}
	}
	if c.feeForAction(prepared).String() != plan.GasFee.Amount {
		c.t.Fatal("transfer preparation changed the reviewed Gas fee")
	}
	// Open each known recipient's own output independently. The sender
	// cannot reconstruct other recipients from the published ciphertext.
	byID := make(map[envelope.OutPoint]xapsdk.CompactCoin)
	for _, key := range c.keys {
		if key == nil {
			continue
		}
		got, err := client.RecoverPreparedAction(c.ctx, prepared, c.network, key)
		compactOK(c.t, err)
		for _, coin := range got {
			if _, exists := byID[coin.ID]; exists {
				c.t.Fatal("prepared output recovered by multiple distinct recipients")
			}
			byID[coin.ID] = coin
		}
	}
	var coins []xapsdk.CompactCoin
	for _, id := range prepared.SUTXOIDs() {
		coin, ok := byID[id]
		if !ok {
			c.t.Fatal("prepared output not recovered by its recipient", id)
		}
		coins = append(coins, coin)
	}
	if len(coins) != len(plan.Outputs) {
		c.t.Fatal("transfer preparation lost a payment or whole-basket change")
	}
	for i, coin := range coins {
		out := plan.Outputs[i]
		if coin.SUTXO.SpendChain != out.SpendChain || indexapi.Hex(coin.SUTXO.OwnerRoot) != out.OwnerRoot || len(coin.SUTXO.Assets) != len(out.Assets) {
			c.t.Fatal("transfer preparation changed an output destination or basket")
		}
		for j, entry := range coin.SUTXO.Assets {
			a := out.Assets[j]
			if indexapi.Hex(entry.Asset.Key) != a.AssetKey || indexapi.RefText(entry.Ref) != a.Ref || uint8(entry.Asset.Mode) != a.Mode || entry.Asset.Precision != a.Precision || entry.Amount.String() != a.Amount {
				c.t.Fatal("transfer preparation changed an asset identity or amount")
			}
		}
	}
}

func (c *compactLive) runTransferPlanChecks() {
	c.t.Helper()
	// Give the real default account a real Gas receipt after the original
	// one-basket isolation/reorg checks, using an existing [1] -> [1,1] shape.
	gas := c.gasCoins[1]
	c.mature(gas)
	fee := c.fee(1, envelope.Transfer, []int{1}, []int{1, 1}, 0, 1)
	// A same-chain output is immediately usable. Birth on SN and consumption
	// on ETH exercises the actual cross-chain output maturity lock instead.
	funding := c.prepare(xapsdk.CompactRequest{Chain: c.chain(1), Inputs: []xapsdk.CompactSpend{c.spend(gas, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(1000), 2, 0), c.one(c.gasRef, new(big.Int).Sub(c.amount(gas, c.gasRef), new(big.Int).Add(big.NewInt(1000), fee)), 1, 3)}})
	_, received := c.post(1, funding)
	c.appGasCoin, c.gasCoins[1] = received[0], received[1]
	_, err := c.syncManagerXAPComplete()
	compactOK(c.t, err)
	request := c.transferPreviewRequest(c.appGasCoin, 3)
	if _, err = c.appManager.XAPPlanTransfer(c.ctx, c.appXAPConfig, request); !errors.Is(err, xapsdk.ErrPersonalImmature) {
		c.t.Fatal("explicit preview accepted an immature actual Gas receipt", err)
	}
	if _, err = new(satwallet.Manager).XAPPlanTransfer(c.ctx, c.appXAPConfig, request); err == nil {
		c.t.Fatal("transfer preview accepted a cold runtime without wallet keys")
	}
	c.mature(c.appGasCoin)
	_, err = c.syncManagerXAPComplete()
	compactOK(c.t, err)
	before, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(c.t, err)
	beforeLocks, err := c.appManager.XAPLockSnapshot(c.ctx, c.appXAPConfig.XAPConfig)
	compactOK(c.t, err)
	manual, err := c.appManager.XAPPlanTransfer(c.ctx, c.appXAPConfig, request)
	compactOK(c.t, err)
	request.Inputs = nil
	auto, err := c.appManager.XAPPlanTransfer(c.ctx, c.appXAPConfig, request)
	compactOK(c.t, err)
	if !reflect.DeepEqual(manual, auto) {
		c.t.Fatal("Manager manual/automatic preview differed")
	}
	client, probe := c.orderedPackageClient(false)
	beforePublications := len(c.publications)
	prepared := c.checkTransferPreviewProof(client, auto, c.appGasCoin, 0)
	after, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(c.t, err)
	afterLocks, err := c.appManager.XAPLockSnapshot(c.ctx, c.appXAPConfig.XAPConfig)
	compactOK(c.t, err)
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeLocks, afterLocks) || probe.calls != 0 || len(c.publications) != beforePublications {
		c.t.Fatal("Manager read-only preview changed assets/reservations or submitted the planned action")
	}
	c.assertAppXAPStoreHasNoSecrets(c.keys[0])
	c.t.Log("XAP_MANAGER_TRANSFER_PREVIEW_PASS: actual default-account Gas income, immature/cold-runtime rejection, manual/auto cross-chain output, original proof, unchanged assets and locks")
	c.checkPreparedAfterUnrelatedBlock(client, prepared, auto)
}

func (c *compactLive) checkLockerScopesAfterReorg() {
	c.t.Helper()
	account3, err := c.xapLocker.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !account3.Ready || account3.Active[c.xap3ReservationID] {
		c.t.Fatalf("spent account 3 PSXT reservation revived across unrelated deep reorg: %+v", account3)
	}
	account4, err := c.xapLocker4.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !account4.Ready || !account4.Active[c.xap4ReservationID] || len(account4.LockedInputs) != 1 {
		c.t.Fatalf("account 4 reservation did not revalidate against current reorged history: %+v", account4)
	}
	wrongUniverse := c.xapScope
	var other [32]byte
	other[0] = 1
	wrongUniverse.Universe = indexapi.Hex(other)
	isolated, err := xapsdk.NewSUTXOLocker(c.xapStore, wrongUniverse)
	compactOK(c.t, err)
	if _, err = isolated.Reconcile(c.ctx, c.client); !errors.Is(err, indexapi.ErrInstance) {
		c.t.Fatal("locker accepted a different Universe on this XAP instance", err)
	}
	if _, err = xapsdk.NewAssetManager(c.client, isolated, c.network); !errors.Is(err, indexapi.ErrRequest) {
		c.t.Fatal("asset manager accepted another Universe's locker", err)
	}
	if got := isolated.Snapshot(); len(got.LockedInputs) != 0 {
		c.t.Fatalf("different Universe inherited reservation inputs: %+v", got)
	}
	c.assertXAPStoreHasNoSecrets(c.keys[3], c.keys[4])
	c.t.Log("XAP_LOCKER_REORG_SCOPE_PASS: consumed and unrelated account locks were revalidated; other Universe rejected")
}

func (c *compactLive) mineBTC(ids ...string) string {
	c.t.Helper()
	if ids == nil {
		ids = []string{}
	}
	var b struct {
		Hash string `json:"hash"`
	}
	regtestRPC(c.t, c.btc, "generateblock", []any{c.mining, ids}, false, &b)
	if len(b.Hash) != 64 {
		c.t.Fatal("owned BTC block not generated")
	}
	return b.Hash
}
func (c *compactLive) entry(ref asset.Ref, q *big.Int) txcore.Entry {
	a, ok := c.assets[ref]
	if !ok {
		c.t.Fatal("test asset metadata missing", ref)
	}
	return txcore.Entry{Ref: ref, Asset: a, Amount: new(big.Int).Set(q)}
}
func (c *compactLive) out(slot byte, sub uint32, entries ...txcore.Entry) txcore.OutputWitness {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Ref < entries[j].Ref })
	return txcore.OutputWitness{SpendChain: c.chain(slot), Recipient: c.cap(sub), Assets: entries}
}
func (c *compactLive) one(ref asset.Ref, q *big.Int, slot byte, sub uint32) txcore.OutputWitness {
	return c.out(slot, sub, c.entry(ref, q))
}
func (c *compactLive) amount(coin xapsdk.CompactCoin, ref asset.Ref) *big.Int {
	for _, a := range coin.SUTXO.Assets {
		if a.Ref == ref {
			return new(big.Int).Set(a.Amount)
		}
	}
	c.t.Fatal("asset missing from actual Note", ref)
	return nil
}
func (c *compactLive) businessRef(coin xapsdk.CompactCoin) asset.Ref {
	for _, a := range coin.SUTXO.Assets {
		if a.Ref != c.gasRef {
			return a.Ref
		}
	}
	c.t.Fatal("no business asset")
	return 0
}
// feeHeightIn uses the next candidate inclusion height from a pinned view.
func (c *compactLive) feeHeightIn(view indexapi.View, chain uint32) uint64 {
	c.t.Helper()
	tip, ok := view.Tip(chain)
	if !ok || tip.Height < 0 || uint64(tip.Height) >= uint64(^uint32(0)) {
		c.t.Fatal("missing fee quotation height", chain)
	}
	return uint64(tip.Height)+1
}

func (c *compactLive) feeHeight(chain uint32) uint64 {
	c.t.Helper()
	s, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	return c.feeHeightIn(s.LiveView, chain)
}

func (c *compactLive) fee(slot byte, op envelope.Operation, ins, outs []int, extra int64, crossOutputs int) *big.Int {
	c.t.Helper()
	return c.feeAt(slot, c.feeHeight(c.chain(slot)), op, ins, outs, extra, crossOutputs)
}

func (c *compactLive) feeAt(slot byte, height uint64, op envelope.Operation, ins, outs []int, extra int64, crossOutputs int) *big.Int {
	c.t.Helper()
	q, e := c.network.Policy.Fees(c.gasRef).Quote(c.chain(slot), height, shape(op, 0, ins, outs), crossOutputs, big.NewInt(extra))
	compactOK(c.t, e)
	return q
}
func (c *compactLive) feeForAction(p *xapsdk.PreparedAction) *big.Int {
	return c.feeForActionAt(p, c.feeHeightIn(p.View(), p.Context().Chain))
}

func (c *compactLive) feeForActionAt(p *xapsdk.PreparedAction, height uint64) *big.Int {
	c.t.Helper()
	env, e := p.Envelope()
	compactOK(c.t, e)
	var bs []txcore.Body
	if txcore.PSXTRecognized(env.Data) {
		_, parts, e := txcore.DecodePSXT(env, c.network.Budget)
		compactOK(c.t, e)
		bs = parts[:]
	} else {
		b, e := txcore.Parse(env.Data, c.network.Budget)
		compactOK(c.t, e)
		bs = []txcore.Body{b}
	}
	if bs[0].Deployment != nil {
		k, e := bs[0].Deployment.Key(p.Context(), 64000)
		compactOK(c.t, e)
		if k == c.network.Policy.AssetKey() {
			return new(big.Int)
		}
	}
	if bs[0].Mint != nil && bs[0].Mint.Ref == c.gasRef {
		// Every accepted fixed GAS SelfMint is free.
		return new(big.Int)
	}
	s := shape(env.Operation, 0, nil, nil)
	q := indexapi.IDsRequest{}
	for _, id := range p.InputIDs() {
		q.IDs = append(q.IDs, indexapi.Hex(id))
	}
	cross := 0
	for _, b := range bs {
		for _, out := range b.Outputs {
			s.Outputs = append(s.Outputs, len(out.Assets))
			if out.SpendChain != b.Context.Chain {
				cross++
			}
		}
	}
	if len(q.IDs) > 0 {
		records, e := c.client.SUTXOs(c.ctx, q)
		compactOK(c.t, e)
		for _, r := range records.Items {
			if r.Error != nil {
				c.t.Fatal(r.Error)
			}
			s.Inputs = append(s.Inputs, len(r.SUTXO.Assets))
		}
	}
	fee, e := c.network.Policy.Fees(c.gasRef).Quote(p.Context().Chain, height, s, cross, bs[len(bs)-1].ExtraFee)
	compactOK(c.t, e)
	return fee
}
func (c *compactLive) mature(coin xapsdk.CompactCoin) {
	c.t.Helper()
	c.waitHeads()
	query := func() indexapi.SUTXO {
		r, e := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{IDs: []string{indexapi.Hex(coin.ID)}})
		compactOK(c.t, e)
		if r.Items[0].Error != nil {
			c.t.Fatal(r.Items[0].Error)
		}
		return *r.Items[0].SUTXO
	}
	n := query()
	if n.Spent {
		c.t.Fatal("test attempted to mature a spent Note")
	}
	if n.Spendable {
		return
	}
	slot := byte(0)
	found := false
	for s, chain := range c.network.Slots {
		if chain == n.BirthChain {
			slot = s
			found = true
		}
	}
	if !found {
		c.t.Fatal("unknown birth chain")
	}
	d, e := asset.MintDepth(n.BirthChain)
	compactOK(c.t, e)
	c.advance(slot, n.BirthHeight+d)
	n = query()
	if !n.Spendable {
		// A known legitimate cross-chain dependency may precede this output. Use
		// real confirmations on all three owned nodes, not synthetic source flags.
		for _, s := range []byte{0, 1, 2} {
			d, e := asset.MintDepth(c.chain(s))
			compactOK(c.t, e)
			c.advance(s, c.tip(s)+d)
		}
		n = query()
		if !n.Spendable {
			c.t.Fatal("confirmed real Note is not spendable", n.ID)
		}
	}
}
func (c *compactLive) register(ref asset.Ref, key [32]byte, d asset.Definition) {
	c.assets[ref] = txcore.Asset{Key: key, Mode: d.Mode, Precision: d.Precision}
}
func (c *compactLive) deploymentRef(slot byte, page indexapi.CompactBlock) asset.Ref {
	pos, e := indexapi.DecimalUint(page.Actions[0].Position)
	compactOK(c.t, e)
	height, tx, e := sutxo.SplitBirthPosition(pos)
	compactOK(c.t, e)
	if height != page.Height {
		c.t.Fatal("deployment position height mismatch", height, page.Height)
	}
	ref, e := asset.NewRef(slot, height, uint32(tx))
	compactOK(c.t, e)
	return ref
}
func (c *compactLive) runCore() {
	t := c.t
	c.deploymentBootstrap()
	var err error
	for _, slot := range []byte{0, 1, 2} {
		reg := c.manifest.Gas.Registration.Clone()
		reg.Ticker = []string{"pearl", "coral", "amber"}[slot]
		reg.Nonce = [32]byte{byte(20 + slot)}
		reg.Definition = asset.Definition{Mode: asset.Shielded, Precision: 2, MintAmount: big.NewInt(1000000), SelfMint: true, Supply: big.NewInt(2000000), Authority: c.cap(3).OwnerRoot}
		if slot == 1 {
			reg.Definition.Mode = asset.Transparent
		}
		reg, err = c.signer.AuthorizeNaming(envelope.Context{Universe: compactUniverse, Chain: 2}, reg)
		compactOK(t, err)
		c.namingTamper(reg, 0)
		gc := c.gasCoins[0]
		c.mature(gc)
		df := c.fee(0, envelope.Deploy, []int{1}, []int{1}, 0, 0)
		d := c.prepare(xapsdk.CompactRequest{Chain: 2, Deployment: &reg, Authority: c.keys[3].SpendSecret, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), df), 0, 3)}})
		page, changes := c.post(0, d)
		c.gasCoins[0] = changes[0]
		ref := c.deploymentRef(0, page)
		c.register(ref, d.AssetKey(), reg.Definition)
		depth, err := asset.MintDepth(2)
		compactOK(t, err)
		c.advance(0, page.Height+depth-1)
		gc = c.gasCoins[0]
		m := txcore.MintData{Ref: ref}
		crossOutputs := 0
		if slot != 0 {
			crossOutputs = 2
		}
		mf := c.fee(0, envelope.Mint, []int{1}, []int{1, 1, 1}, 3, crossOutputs)
		mint := c.prepare(xapsdk.CompactRequest{Chain: 2, Mint: &m, Authority: c.keys[3].SpendSecret, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, ExtraFee: big.NewInt(3), Outputs: []txcore.OutputWitness{c.one(ref, big.NewInt(600000), slot, 3), c.one(ref, big.NewInt(400000), slot, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), mf), 0, 3)}})
		mpage, coins := c.post(0, mint)
		if mpage.Height != page.Height+depth {
			t.Fatal("mint not on exact maturity boundary", page.Height, mpage.Height)
		}
		c.business[slot], c.secondary[slot], c.gasCoins[0] = coins[0], coins[1], coins[2]
		received, e := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, 2, mpage.Actions[0], c.network, c.keys[4])
		compactOK(t, e)
		if len(received) != 1 || c.amount(received[0], ref).Int64() != 400000 {
			t.Fatal("recipient recovery mismatch")
		}
		if mpage.Fee != nil || mpage.TotalFee != mf.String() {
			t.Fatal("current Mint protocol fee missing or inaccurate", mpage.TotalFee, mf)
		}
		c.absentFee(mpage.BlockHash + ":0")
		t.Logf("REAL_NOTEID_ISSUANCE issuance_chain=2 spend_chain=%d DEPLOY=%d MINT=%d current_pool_origin=%d", c.chain(slot), page.Height, mpage.Height, mpage.Height)
	}
	c.checkNames()
	c.checkNameConsensus()
	c.initXAPLocker()
	initialBalances := c.checkManagerXAPInitial()
	initialEpoch := initialBalances.View.ReplayEpoch
	// Fund the real default-account recipient through the same actual carrier,
	// proofs and Indexer used by the rest of the business flow. No wallet or
	// ledger records are injected to make the independent API checks pass.
	base, nativeGas := c.business[0], c.gasCoins[0]
	c.mature(base)
	c.mature(nativeGas)
	baseRef := c.businessRef(base)
	payFee := c.fee(0, envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0, 1)
	pay := c.prepare(xapsdk.CompactRequest{Chain: 2,
		Inputs: []xapsdk.CompactSpend{c.spend(base, 3), c.spend(nativeGas, 3)},
		Outputs: []txcore.OutputWitness{
			c.one(baseRef, new(big.Int).Sub(c.amount(base, baseRef), big.NewInt(1)), 0, 3),
			c.one(baseRef, big.NewInt(1), 1, 0),
			c.one(c.gasRef, new(big.Int).Sub(c.amount(nativeGas, c.gasRef), payFee), 0, 3),
		}})
	_, paid := c.post(0, pay)
	c.business[0], c.appCoin, c.gasCoins[0] = paid[0], paid[1], paid[2]
	paidProgress, err := c.syncManagerXAPComplete()
	compactOK(t, err)
	if !paidProgress.Complete || paidProgress.Blocks == 0 || paidProgress.View.ReplayEpoch != initialEpoch {
		t.Fatal("real default-account receipt was not incrementally scanned")
	}
	paidSnapshot, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(t, err)
	c.assertXAPSnapshotCoin(paidSnapshot, c.appCoin, baseRef)
	c.runOrderedPackageChecks()
	current := c.business[0]
	slot := byte(0)
	seen := map[[2]byte]bool{}
	for _, dest := range []byte{1, 2, 0, 2, 1, 0} {
		c.mature(current)
		gc := c.gasCoins[slot]
		c.mature(gc)
		ref := c.businessRef(current)
		crossOutputs := 0
		if dest != slot {
			crossOutputs = 2
		}
		fee := c.fee(slot, envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0, crossOutputs)
		p := c.prepare(xapsdk.CompactRequest{Chain: c.chain(slot), Inputs: []xapsdk.CompactSpend{c.spend(current, 3), c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{c.one(ref, new(big.Int).Sub(c.amount(current, ref), big.NewInt(1)), dest, 3), c.one(ref, big.NewInt(1), dest, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), slot, 3)}})
		_, coins := c.post(slot, p)
		c.gasCoins[slot] = coins[2]
		current = coins[0]
		seen[[2]byte{slot, dest}] = true
		slot = dest
	}
	if len(seen) != 6 {
		t.Fatal("missing route")
	}
	c.business[0] = current
	progress, err := c.syncManagerXAPComplete()
	compactOK(t, err)
	if !progress.Complete || progress.Blocks == 0 || progress.View.ReplayEpoch != initialEpoch {
		t.Fatalf("normal block advance changed epoch or was not incrementally scanned: %+v", progress)
	}
	snapshot, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(t, err)
	c.assertXAPSnapshotCoin(snapshot, c.appCoin, c.businessRef(c.appCoin))
	c.mature(current)
	c.mature(c.appCoin)
	for _, s := range []byte{0, 1, 2} {
		d, e := asset.MintDepth(c.chain(s))
		compactOK(t, e)
		c.advance(s, c.tip(s)+d)
	}
	progress, err = c.syncManagerXAPComplete()
	compactOK(t, err)
	if !progress.Complete || progress.Blocks == 0 || progress.View.ReplayEpoch != initialEpoch {
		t.Fatalf("maturity-only block advance changed replay epoch: %+v", progress)
	}
	snapshot, err = c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(t, err)
	c.assertXAPSnapshotCoin(snapshot, c.appCoin, c.businessRef(c.appCoin))
	before, e := c.client.Status(c.ctx)
	compactOK(t, e)
	c.stop()
	c.start()
	c.reopenAppManager()
	after, e := c.client.Status(c.ctx)
	compactOK(t, e)
	if before.LiveView.ReplayEpoch == after.LiveView.ReplayEpoch {
		t.Fatal("service restart did not change replay epoch")
	}
	oldFrontiers := before.LiveView
	oldFrontiers.ReplayEpoch = after.LiveView.ReplayEpoch
	if !oldFrontiers.Equal(after.LiveView) {
		t.Fatal("restart changed live/maturity frontiers beyond the replay epoch")
	}
	if _, e = c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig); !errors.Is(e, indexapi.ErrChanged) {
		t.Fatal("asset cache accepted a view from before service restart", e)
	}
	progress, e = c.syncManagerXAPComplete()
	compactOK(t, e)
	if !progress.Complete || progress.View.ReplayEpoch != after.LiveView.ReplayEpoch {
		t.Fatalf("asset cache did not rebuild after service restart: %+v", progress)
	}
	snapshot, e = c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(t, e)
	c.assertXAPSnapshotCoin(snapshot, c.appCoin, c.businessRef(c.appCoin))
	oldView := before.LiveView
	_, e = c.client.Assets(c.ctx, indexapi.IDsRequest{
		Query: indexapi.Query{ExpectedView: &oldView},
		IDs:   []string{indexapi.Hex(c.network.Policy.AssetKey())},
	})
	if !errors.Is(e, indexapi.ErrChanged) {
		t.Fatal("old pinned view remained valid after service restart", e)
	}
	c.checkNames()
	cold := compactHD(t, 3)
	found := false
	for _, pub := range c.publications {
		page, e := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: pub.Chain, Height: pub.Height, BlockHash: pub.Hash, Limit: 100})
		compactOK(t, e)
		for _, a := range page.Actions {
			got, e := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, pub.Chain, a, c.network, cold)
			compactOK(t, e)
			for _, n := range got {
				if n.ID == current.ID {
					current = n
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("fresh HD + HTTP did not recover current Note")
	}
	gc := c.gasCoins[0]
	ref := c.businessRef(current)
	fee := c.fee(0, envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0, 0)
	last := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{{Coin: current, Keys: cold}, c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{c.one(ref, new(big.Int).Sub(c.amount(current, ref), big.NewInt(1)), 0, 3), c.one(ref, big.NewInt(1), 0, 0), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), 0, 3)}})
	lastPage, lastCoins := c.post(0, last)
	progress, e = c.syncManagerXAPComplete()
	compactOK(t, e)
	if !progress.Complete {
		t.Fatal("wallet did not scan the actual soon-to-be-reverted receipt")
	}
	beforeReorg, e := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(t, e)
	c.assertXAPSnapshotCoin(beforeReorg, lastCoins[1], ref)
	var ignored any
	regtestRPC(t, c.btc, "invalidateblock", []any{lastPage.BlockHash}, false, &ignored)
	replacement := c.mineBTC()
	c.waitHeads()
	c.assertSpent(2, last.InputIDs(), false)
	_, err = c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: 2, Height: lastPage.Height, BlockHash: lastPage.BlockHash, Limit: 100})
	if !errors.Is(err, indexapi.ErrChanged) {
		t.Fatal("old branch still queried", err)
	}
	if _, e = c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig); !errors.Is(e, indexapi.ErrChanged) {
		t.Fatal("asset cache accepted a view from before history rewind", e)
	}
	progress, e = c.syncManagerXAPComplete()
	compactOK(t, e)
	if !progress.Complete {
		t.Fatalf("asset cache did not complete after history rewind: %+v", progress)
	}
	snapshot, e = c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(t, e)
	c.assertXAPSnapshotCoin(snapshot, c.appCoin, c.businessRef(c.appCoin))
	if len(snapshot.Baskets) != 1 {
		t.Fatal("rewound default-account cache retained the orphaned receipt")
	}
	for _, balance := range snapshot.Balances {
		if balance.AssetKey == indexapi.Hex(c.assets[ref].Key) && balance.SpendChain == 2 {
			t.Fatal("rewound default-account balance retained the orphaned BTC asset")
		}
	}
	c.reopenAppManager()
	if c.appManager.GetCurrentAccountId() != 0 {
		t.Fatal("wallet DB reopen lost account selection")
	}
	reopenedSnapshot, e := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(t, e)
	if !reflect.DeepEqual(snapshot, reopenedSnapshot) {
		t.Fatal("wallet DB reopen did not restore the complete XAP balance cache")
	}
	progress, e = c.appManager.XAPSyncAssets(c.ctx, c.appXAPConfig, 1000)
	compactOK(t, e)
	if !progress.Complete || progress.Blocks != 0 {
		t.Fatalf("wallet DB reopen repeated an already complete XAP scan: %+v", progress)
	}
	c.assertAppXAPStoreHasNoSecrets(c.keys[0])
	t.Log("XAP_ASSET_MANAGER_DEFAULT_ACCOUNT_PASS: actual receipt/maturity, incremental scan, replay-epoch rebuild, orphan removal and same-wallet DB reopen; no DKVS")
	// Keep the unspent original sources, never the reverted outputs. A new native
	// funding output will be selected before later BTC cases; orphan carriers are
	// deliberately not re-included by the test controller's exact block lists.
	c.business[0] = current
	t.Logf("NOTEID_CORE_PASS: actual issuance, six directions, pool spend, cold re-spend, shallow reorg=%s", replacement)
}
func (c *compactLive) assertSpent(chain uint32, ids []envelope.OutPoint, want bool) {
	q := indexapi.SpentRequest{Chain: chain}
	for _, id := range ids {
		q.IDs = append(q.IDs, indexapi.Hex(id))
	}
	r, e := c.client.Spent(c.ctx, q)
	compactOK(c.t, e)
	for _, item := range r.Items {
		if item.Spent != want {
			c.t.Fatalf("NoteID %s spent=%t want=%t", item.ID, item.Spent, want)
		}
	}
}
func (c *compactLive) runBasketFlow() {
	// Actual BTC issuance supplied both SN participants; no balance injection.
	t := c.t
	slot := byte(1)
	x := c.secondary[slot]
	gas := c.gasCoins[slot]
	ref := c.businessRef(x)
	splitFee := c.fee(slot, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
	split := c.prepare(xapsdk.CompactRequest{Chain: c.chain(slot), Inputs: []xapsdk.CompactSpend{c.spend(gas, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(1000), slot, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(gas, c.gasRef), new(big.Int).Add(big.NewInt(1000), splitFee)), slot, 3)}})
	_, g := c.post(slot, split)
	c.gasCoins[slot] = g[1]
	combineFee := c.fee(slot, envelope.Transfer, []int{1, 1}, []int{2}, 0, 0)
	combine := c.prepare(xapsdk.CompactRequest{Chain: c.chain(slot), Inputs: []xapsdk.CompactSpend{c.spend(x, 4), c.spend(g[0], 4)}, Outputs: []txcore.OutputWitness{c.out(slot, 4, c.entry(ref, c.amount(x, ref)), c.entry(c.gasRef, new(big.Int).Sub(big.NewInt(1000), combineFee)))}, Sender: c.keys[4].SenderRecovery})
	_, basket := c.post(slot, combine)
	fee := c.fee(slot, envelope.Transfer, []int{2}, []int{2, 2}, 0, 0)
	divide := c.prepare(xapsdk.CompactRequest{Chain: c.chain(slot), Inputs: []xapsdk.CompactSpend{c.spend(basket[0], 4)}, Outputs: []txcore.OutputWitness{c.out(slot, 3, c.entry(ref, big.NewInt(200000)), c.entry(c.gasRef, big.NewInt(100))), c.out(slot, 4, c.entry(ref, big.NewInt(200000)), c.entry(c.gasRef, new(big.Int).Sub(c.amount(basket[0], c.gasRef), new(big.Int).Add(big.NewInt(100), fee))))}, Sender: c.keys[4].SenderRecovery})
	page, parts := c.post(slot, divide)
	for _, sub := range []uint32{3, 4} {
		got, e := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(slot), page.Actions[0], c.network, c.keys[sub])
		compactOK(t, e)
		if len(got) != 1 || len(got[0].SUTXO.Assets) != 2 {
			t.Fatal("basket recipient lost entries")
		}
	}
	mf := c.fee(slot, envelope.Transfer, []int{2, 2}, []int{2}, 0, 0)
	remaining := new(big.Int).Add(c.amount(parts[0], c.gasRef), c.amount(parts[1], c.gasRef))
	remaining.Sub(remaining, mf)
	merge := c.prepare(xapsdk.CompactRequest{Chain: c.chain(slot), Inputs: []xapsdk.CompactSpend{c.spend(parts[0], 3), c.spend(parts[1], 4)}, Outputs: []txcore.OutputWitness{c.out(slot, 4, c.entry(ref, big.NewInt(400000)), c.entry(c.gasRef, remaining))}, Sender: c.keys[4].SenderRecovery})
	_, merged := c.post(slot, merge)
	rf := c.fee(slot, envelope.Transfer, []int{2}, []int{2}, 0, 0)
	again := c.prepare(xapsdk.CompactRequest{Chain: c.chain(slot), Inputs: []xapsdk.CompactSpend{c.spend(merged[0], 4)}, Outputs: []txcore.OutputWitness{c.out(slot, 4, c.entry(ref, big.NewInt(400000)), c.entry(c.gasRef, new(big.Int).Sub(remaining, rf)))}, Sender: c.keys[4].SenderRecovery})
	_, last := c.post(slot, again)
	c.secondary[slot] = last[0]
	c.mature(c.secondary[slot])
	c.checkXAPAccountScopes()
	c.createAccount4LockerOffer()
	t.Log("REAL_BASKET_PASS: actual inputs, mixed disclosed basket, two owners, split/merge/recovery/re-spend")
}


// checkPreparedAfterUnrelatedBlock records the approved normal-flow regression:
// an unrelated empty BTC block must not change the prepared ETH inputs or intent.
// This diagnostic expects the CURRENT ErrChanged bug, not successful sending.
func (c *compactLive) checkPreparedAfterUnrelatedBlock(client *xapsdk.IndexClient, prepared *xapsdk.PreparedAction, plan xapsdk.TransferPlan) {
	c.t.Helper()
	if prepared.Context().Chain != c.chain(2) {
		c.t.Fatal("normal-block diagnostic requires the existing ETH preparation")
	}
	request := indexapi.CompactRequest{Chain: plan.Chain}
	for _, input := range plan.Inputs {
		request.Inputs = append(request.Inputs, input.ID)
	}
	refs := make(map[string]bool)
	for _, output := range plan.Outputs {
		for _, item := range output.Assets {
			if !refs[item.Ref] {
				request.Refs = append(request.Refs, item.Ref)
				refs[item.Ref] = true
			}
		}
	}
	sort.Strings(request.Refs)
	before, beforeResponse, err := client.CompactSnapshot(c.ctx, request, c.network)
	compactOK(c.t, err)
	compactOK(c.t, client.CheckPrepared(c.ctx, prepared))
	originalBytes, originalID := prepared.Bytes(), prepared.TxID()
	publications := len(c.publications)
	blockHash := c.mineBTC()
	c.waitHeads()
	after, afterResponse, err := client.CompactSnapshot(c.ctx, request, c.network)
	compactOK(c.t, err)
	if beforeResponse.View.ReplayEpoch != afterResponse.View.ReplayEpoch || beforeResponse.View.Equal(afterResponse.View) {
		c.t.Fatal("diagnostic did not observe normal forward-only view change")
	}
	if !reflect.DeepEqual(before.Sources, after.Sources) || !reflect.DeepEqual(before.SUTXOs, after.SUTXOs) {
		c.t.Fatal("unrelated block changed actual input records or source anchors")
	}
	if len(beforeResponse.Members) == 0 || len(beforeResponse.Members) != len(afterResponse.Members) {
		c.t.Fatal("diagnostic input members missing")
	}
	for i, member := range beforeResponse.Members {
		next := afterResponse.Members[i]
		if member.Spent || next.Spent || !member.Spendable || !next.Spendable {
			c.t.Fatal("diagnostic input is spent or immature")
		}
		// Stable metadata can advance normally; identity and source facts cannot.
		member.BirthStable, next.BirthStable = false, false
		if !reflect.DeepEqual(member, next) {
			c.t.Fatal("diagnostic input identity/commitment/source changed")
		}
	}
	err = client.CheckPrepared(c.ctx, prepared)
	if !errors.Is(err, indexapi.ErrChanged) {
		c.t.Fatalf("expected current normal-block regression ErrChanged, got %v", err)
	}
	if !bytes.Equal(originalBytes, prepared.Bytes()) || originalID != prepared.TxID() || len(c.publications) != publications {
		c.t.Fatal("diagnostic changed prepared intent or published an action")
	}
	evidence := map[string]any{
		"result": "REPRODUCED_CURRENT_BUG", "error": err.Error(),
		"empty_btc_block": blockHash, "prepared_txid": indexapi.Hex(originalID),
		"before_view": beforeResponse.View, "after_view": afterResponse.View,
		"before_members": beforeResponse.Members, "after_members": afterResponse.Members,
		"source_anchors_unchanged": true, "input_records_unchanged": true,
		"prepared_bytes_unchanged": true, "broadcasts": 0,
	}
	raw, err := json.MarshalIndent(evidence, "", "  ")
	compactOK(c.t, err)
	safetySave(c.t, filepath.Join(c.dir, "prepared-normal-block-reproduction.json"), raw)
	c.t.Log("XAP_PREPARED_NORMAL_BLOCK_REPRODUCED: original prepared rejected with ErrChanged after unrelated BTC empty block; unchanged unspent mature inputs, commitments, sources/anchors and bytes; no broadcast")
}
