package wallet

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

// A warm unlock must finish while the real account or Bitcoin read waits.
func TestPWAWarmUnlockDuringRGBNetworkWait(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit-mailbox/wrong-password=%t", wrong), func(t *testing.T) {
			oldChain := _chain
			_chain = "testnet"
			defer func() { _chain = oldChain }()
			manager, syncedRemote, _, _ := accountTTLNoopFixture(t)
			manager.accountBackgroundWG.Wait()
			mailboxID, err := accountWalletID(manager.wallet)
			if err != nil {
				t.Fatal(err)
			}
			mailboxPrefix, err := mailboxSubscriptionTarget(mailboxID)
			if err != nil {
				t.Fatal(err)
			}
			remote := newAccountActiveSyncGateHTTP(syncedRemote, func(req dkvsindexer.ActiveSyncRequest) bool { return req.Scope.Prefix == mailboxPrefix })
			remote.armed.Store(true)
			var once sync.Once
			release := func() { once.Do(func() { close(remote.release) }) }
			defer release()
			manager.http = remote
			client, err := manager.accountDKVSClient()
			if err != nil {
				t.Fatal(err)
			}
			client.Http = remote

			runtimeWallet := manager.wallet
			selected := manager.status.CurrentWallet
			generation := manager.accountGeneration
			rgbDone := make(chan error, 1)
			go func() {
				_, err := manager.SyncConfiguredRGB11AddressMailbox(context.Background(), dkvsindexer.RecordVerificationOptions{})
				rgbDone <- err
			}()
			select {
			case <-remote.started:
			case err := <-rgbDone:
				t.Fatalf("setup: real RGB mailbox sync ended before remote boundary: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("setup: remote boundary not reached")
			}
			if !manager.channelIdentityMu.TryLock() {
				t.Fatal("RGB network request retained identity lock")
			}
			manager.channelIdentityMu.Unlock()
			if !manager.mutex.TryLock() {
				t.Fatal("setup: unexpected manager data lock owner")
			}
			manager.mutex.Unlock()
			unlocked := make(chan error, 1)
			password := "password"
			if wrong {
				password = "wrong-password"
			}
			go func() { _, err := manager.UnlockWallet(password); unlocked <- err }()
			var result error
			finished := false
			select {
			case result = <-unlocked:
				finished = true
			case <-time.After(2 * time.Second):
				stack := make([]byte, 128*1024)
				n := runtime.Stack(stack, true)
				for _, line := range strings.Split(string(stack[:n]), "\n") {
					if strings.Contains(line, "UnlockWallet(") || strings.Contains(line, "runRGB11ManagedOperationWithManager") || strings.Contains(line, "blockedAccountConfigHTTP).DKVSClientConfig(") {
						t.Log(line)
					}
				}
				t.Error("warm reauthentication waited for RGB remote request instead of checking local persisted credentials")
			}
			// Network access must not retain the lifecycle lock after reauthentication.
			if !manager.channelIdentityMu.TryLock() {
				t.Error("RGB request still retained identity lock")
			} else {
				manager.channelIdentityMu.Unlock()
			}
			release()
			select {
			case err := <-rgbDone:
				if err != nil {
					t.Errorf("RGB mailbox sync failed after releasing the response: %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("RGB cleanup stalled")
			}
			if !finished {
				select {
				case result = <-unlocked:
				case <-time.After(4 * time.Second):
					t.Fatal("unlock did not resume after network release")
				}
			}
			if wrong {
				require.ErrorIs(t, result, ErrWalletPassword, "incorrect persisted password must be rejected locally")
			} else {
				require.NoError(t, result, "correct persisted password must be accepted")
			}
			if manager.wallet != runtimeWallet || manager.status.CurrentWallet != selected || manager.accountGeneration != generation {
				t.Error("reauthentication changed live wallet/selection/account generation")
			}
		})
	}
	t.Run("public-refresh", func(t *testing.T) {
		for _, wrong := range []bool{false, true} {
			t.Run(fmt.Sprintf("wrong-password=%t", wrong), func(t *testing.T) {
				testWarmUnlockPublicRefresh(t, wrong)
			})
		}
	})
}

func testWarmUnlockPublicRefresh(t *testing.T, wrong bool) {
	t.Helper()
	fixture := newRGB11PendingReceiveFixture(t)
	manager := fixture.manager
	// Bitcoin sees the original witness confirmed while the local receipt
	// still awaits its foreground refresh.
	fixture.setConfirmations(6)
	runtimeWallet := manager.wallet
	require.NotNil(t, runtimeWallet, "setup: the runtime wallet must already be unlocked")
	selected := manager.status.CurrentWallet
	generation := manager.accountGeneration

	gate := &warmUnlockEvidenceGate{BitcoinEvidenceProvider: fixture.probe,
		started: make(chan struct{}), release: make(chan struct{})}
	manager.rgbManager.evidence = gate
	refreshDone := make(chan struct{})
	var refreshErr error
	var unlockDone chan struct{}
	defer func() {
		close(gate.release)
		select {
		case <-refreshDone:
			if refreshErr != nil && !t.Failed() {
				t.Errorf("public refresh failed after releasing Bitcoin evidence: %v", refreshErr)
			}
		case <-time.After(4 * time.Second):
			t.Error("RGB cleanup stalled")
		}
		if unlockDone != nil {
			select {
			case <-unlockDone:
			case <-time.After(4 * time.Second):
				t.Error("unlock did not resume after network release")
			}
		}
	}()
	go func() {
		_, refreshErr = manager.RefreshRGB11State(context.Background())
		close(refreshDone)
	}()
	select {
	case <-gate.started:
	case <-refreshDone:
		t.Fatalf("setup: public refresh ended before reading the Bitcoin tip: %v", refreshErr)
	case <-time.After(3 * time.Second):
		t.Fatal("setup: public refresh did not reach the Bitcoin tip")
	}
	if !manager.channelIdentityMu.TryLock() {
		t.Fatal("RGB network request retained identity lock")
	}
	manager.channelIdentityMu.Unlock()
	if !manager.mutex.TryLock() {
		t.Fatal("RGB network request retained manager data lock")
	}
	manager.mutex.Unlock()

	password := "password"
	if wrong {
		password = "wrong-password"
	}
	unlockDone = make(chan struct{})
	var unlockErr error
	go func() {
		_, unlockErr = manager.UnlockWallet(password)
		close(unlockDone)
	}()
	select {
	case <-unlockDone:
	case <-time.After(2 * time.Second):
		t.Fatal("warm reauthentication waited for the Bitcoin tip")
	}
	if wrong {
		require.ErrorIs(t, unlockErr, ErrWalletPassword, "incorrect persisted password must be rejected locally")
	} else {
		require.NoError(t, unlockErr, "correct persisted password must be accepted")
	}
	if !manager.channelIdentityMu.TryLock() {
		t.Fatal("RGB request still retained identity lock")
	}
	manager.channelIdentityMu.Unlock()
	if !manager.mutex.TryLock() {
		t.Fatal("RGB request still retained manager data lock")
	}
	unchanged := manager.wallet == runtimeWallet && manager.status.CurrentWallet == selected &&
		manager.accountGeneration == generation
	manager.mutex.Unlock()
	require.True(t, unchanged, "reauthentication changed live wallet/selection/account generation")
}

type warmUnlockEvidenceGate struct {
	rgb11wallet.BitcoinEvidenceProvider
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *warmUnlockEvidenceGate) GetTip() (*rgb11wallet.BitcoinTip, error) {
	g.once.Do(func() { close(g.started) })
	<-g.release
	return g.BitcoinEvidenceProvider.GetTip()
}

func TestRGB11HealthyPublicRefreshSkipsChainEvidenceReads(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	defer func() { _chain = oldChain }()

	ctx := context.Background()
	manager, _, _, _ := accountTTLWithSeed(t, func(owner *Manager, remote *rgb11MemoryDKVSHTTP) {
		prepareWarmUnlockRGBEvidence(t, owner, remote)
	})
	require.NoError(t, manager.SyncAccountManagementState(ctx))
	// Measure only the foreground SDK refresh, not independent account or
	// chain workers started by activation.
	manager.stopAccountBackgroundTasks()
	manager.rgbManager.scopeStates.stopReconciliations()
	_, err := manager.rgbManager.publishedView()
	require.NoError(t, err, "setup: healthy RGB view must already be published")
	before, err := manager.GetRGB11State()
	require.NoError(t, err)
	require.Len(t, before.TickerInfos, 1)
	name := before.TickerInfos[0].AssetName
	ticker, _, _ := strings.Cut(name.Ticker, "@")
	require.True(t, strings.EqualFold(ticker, "WARM"), "setup: expected the issued WARM asset")
	require.Equal(t, uint64(25), rgb11AssetAmount(before.AvailableAssets, name))

	evidence := manager.rgbManager.evidence
	reads := &reviewRGB11EvidenceReads{BitcoinEvidenceProvider: evidence}
	manager.rgbManager.evidence = reads
	result, err := manager.RefreshRGB11State(ctx)
	manager.rgbManager.evidence = evidence

	require.NoError(t, err)
	require.Equal(t, &RGB11RefreshResult{}, result)
	require.Zero(t, reads.tips+reads.raw+reads.statuses+reads.utxos+reads.outspends,
		"idle refresh read Bitcoin evidence: tip=%d raw=%d status=%d UTXO=%d outspend=%d",
		reads.tips, reads.raw, reads.statuses, reads.utxos, reads.outspends)
	after, err := manager.GetRGB11State()
	require.NoError(t, err)
	require.Equal(t, before.AvailableAssets, after.AvailableAssets)
}

func prepareWarmUnlockRGBEvidence(t *testing.T, manager *Manager, remote *rgb11MemoryDKVSHTTP) rgb11wallet.BitcoinEvidenceProvider {
	t.Helper()
	chain := newCoreE2EChain()
	rpc := &coreE2EL1Indexer{chain: chain}
	manager.l1IndexerClient = NewIndexerRPCClientMgr()
	manager.l1IndexerClient.Set(rpc)
	manager.rgbManager.evidence = chain
	wallet := cloneWalletAtAccountZero(manager.wallet)
	chain.fund(t, wallet.GetAddress(), 6)
	source := newRGB11FlowManager(t, wallet, rpc, chain, 1661, accountGroupUnprepared)
	prepareRGBEndpoint(t, source, remote)
	issued, err := source.rgbManager.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "WARM", Name: "Warm unlock fixture", Amounts: []uint64{25},
	})
	require.NoError(t, err)
	installRGB11PublicContractFixture(t, source, remote, issued.ContractID)
	useRGB11TestCoreAuthority(t, manager)
	sourceCatalog, err := source.accountManagedDataCatalog()
	require.NoError(t, err)
	payloads, err := (&rgb11AccountManagedDataProvider{owner: source}).Export(sourceCatalog)
	require.NoError(t, err)
	catalog, err := manager.accountManagedDataCatalog()
	require.NoError(t, err)
	require.NoError(t, (&rgb11AccountManagedDataProvider{owner: manager}).Import(catalog, payloads))
	// The enclosing TTL fixture activates and performs the final real sync after this seed phase.
	manager.accountBackgroundWG.Wait()
	return chain
}
