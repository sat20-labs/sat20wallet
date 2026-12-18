package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/indexer/share/btclucky"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
	"golang.org/x/sync/singleflight"
	"lukechampine.com/uint128"

	db "github.com/sat20-labs/indexer/common"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/indexer/indexer/runes/runestone"
)

// //////
// only use in testing
var ENABLE_TESTING bool = false
var NOT_SEND_TX = false
var NOT_INVOKE_BLOCK = false

////////

type Node struct {
	client   NodeRPCClient
	Host     string // ip:port
	NodeType string
	NodeId   *secp256k1.PublicKey // same as Pubkey
	Pubkey   *secp256k1.PublicKey
}

func NewNode(client NodeRPCClient, host, nodeType string, nodeId, pubkey *secp256k1.PublicKey) *Node {
	return &Node{
		client:   client,
		Host:     host,
		NodeType: nodeType,
		NodeId:   nodeId,
		Pubkey:   pubkey,
	}
}

func (p *Node) RPCClient() NodeRPCClient {
	if p == nil {
		return nil
	}
	return p.client
}

func (p *Node) SetRPCClient(client NodeRPCClient) {
	if p != nil {
		p.client = client
	}
}

type WalletInfo struct {
	WalletInDB
	Wallet          common.Wallet
	catalogMaterial walletCatalogMaterial
}

type NotifyCB func(string, interface{})

const (
	ACTION_STATUS_EVENT_COMPLETED = "completed"
	ACTION_STATUS_EVENT_FAILED    = "failed"
)

type ActionStatusEvent struct {
	Event      string
	Resv       Reservation
	ResvType   string
	Action     string
	Status     ResvStatus
	Err        error
	SendTxInL1 bool
}

type ActionStatusCallback func(*ActionStatusEvent)
type MonitorTickCallback func(sendTxInL1 bool)
type ChannelBackupHandler interface {
	BackupChannel(channel *Channel, data []byte) error
}

type noopChannelBackupHandler struct{}

func (noopChannelBackupHandler) BackupChannel(*Channel, []byte) error {
	return nil
}

// 密码只有一个，助记词可以有多组，对应不同的wallet
type Manager struct {
	recoverySessions   recoverySessions
	rgbDirectPreviews  sync.Map
	mutex              sync.RWMutex
	rgbOperationMu     sync.RWMutex
	settingsUTXOMu     sync.Mutex
	settingsUTXOIntent *settingsUTXOReleaseIntent
	channelIdentityMu  sync.RWMutex
	// Exact returned FundingCreated results, scoped to live recovery owners only.
	closedFundingCreatedReturns sync.Map
	// Serializes L1 wallet coin selection through broadcast or input reservation.
	// UtxoLocker protects recorded inputs, but cannot cover concurrent selectors.
	l1SendMu sync.Mutex
	// Shared by all RGB scope views of this manager; never held for network I/O.
	rgbReservationMu       sync.RWMutex
	rgbSpliceOriginFlights map[int64]rgbSpliceOriginFlight
	rgbSpliceEndsPending   atomic.Bool
	rgbSpliceEndJobs       sync.Map
	rgbSpliceRepairs       sync.Map

	cfg                    *common.Config
	bInited                bool
	status                 *Status
	walletInfoMap          map[int64]*WalletInfo
	wallet                 common.Wallet
	msgCallbackMu          sync.RWMutex
	msgCallback            NotifyCB
	actionCallback         ActionStatusCallback
	channelStatusCallback  ActionStatusCallback
	monitorTicks           []MonitorTickCallback
	channelBackupHandler   ChannelBackupHandler
	tickerInfoMap          map[string]*indexer.TickerInfo // 缓存数据, key: AssetName.String()
	tickerMintRefresh      map[string]tickerMintRefresh
	tickerMintRefreshGroup singleflight.Group
	tickerCacheEpoch       uint64
	// An in-process trust-root override for isolated SDK fixtures. Production
	// managers leave this nil and use the network's fixed Core public key.
	rgb11RegistryVerifier dkvsindexer.SystemVerifier

	db              db.KVDB
	http            HttpClient
	l1IndexerClient *IndexerRPCClientMgr
	l2IndexerClient *IndexerRPCClientMgr

	bootstrapNode      []*Node // 引导节点，全网目前唯一，以后由基金会提供至少3个，通过MPC管理密钥
	serverNode         *Node   // 服务节点，由引导节点更新维护，一般情况下，用户只跟一个服务节点打交道
	accountServiceMu   sync.RWMutex
	accountServiceNode *Node // Optional account transport, independent of the channel signer.

	utxoLockerL1 *UtxoLocker
	utxoLockerL2 *UtxoLocker
	xapSessionMu sync.Mutex
	xapSessions  map[string]*xapSession
	xapRuntime   xapRuntimeState
	rgbManager   *rgb11Manager
	watchTower   *WatchTower
	dkvsInitMu   sync.Mutex
	dkvs         *dkvsManager

	accountProfile              *accountManagementProfile
	walletCatalogUpdateCallback func() // Protected by mutex; called after publication.
	l1AssetSummaryMu            sync.RWMutex
	l1AssetSummaryBases         map[string]l1SummaryBase
	l1AssetAddressIndex         map[string]localRGB11AddressScope
	l1AssetScopeIndex           map[string]localRGB11AddressScope
	l1AssetAddressGeneration    uint64
	localL1AssetUpdateCallback  func()
	localL1AssetEventPending    bool
	rootCheck                   accountRootCheck
	accountSecret               []byte
	accountPassword             string
	accountSyncMu               sync.Mutex
	accountSyncActive           bool
	accountSyncDone             chan struct{}
	accountBackupWakeMu         sync.Mutex
	accountBackupWake           chan struct{}
	accountDBFault              atomic.Pointer[error]
	accountGeneration           uint64
	accountAppliedResults       map[string]*accountScopeResult // undelivered results of the current session, guarded by mutex
	debugID                     uint64
	messageSendMu               sync.Mutex
	rgbMailboxMu                sync.Mutex
	accountStorageMu            sync.Mutex
	accountStorageAuthorization *accountStorageAuthorizationSession
	accountStorageStopped       bool
	accountAutopayFundingActive bool
	accountAutopayLogIndex      operationAutopayLogIndex
	accountAutopayView          accountAutopayViewCache // guarded by mutex

	managedDataMu            sync.RWMutex
	managedDataProviders     map[string]AccountManagedDataProvider
	rgbManagedExecutionMu    sync.RWMutex
	accountBackgroundMu      sync.Mutex
	accountBackgroundStop    chan struct{}
	accountBackgroundWG      sync.WaitGroup
	accountBackgroundStopped bool

	feeRateL1             int64 // sat/vkb
	refreshTimeL1         int64
	feeRateL2             int64 // sat/vkb
	refreshTimeL2         int64
	serverOnline          bool
	refreshTimeServerNode int64

	inscibeMap map[int64]*InscribeResv // key: timestamp

	paymentChannelMap  map[int64]*PaymentReservation  // key: timestamp
	fundingChannelMap  map[int64]*FundingReservation  // key: funding id (timestamp)
	closingChannelMap  map[int64]*ClosingReservation  // key: closing id (timestamp)
	splicingChannelMap map[int64]*SplicingReservation // key: timestamp

	localActionPerformMap  map[int64]Reservation
	remoteActionPerformMap map[int64]Reservation
	resvMap                map[int64]Reservation

	nodeMap    map[string]string   // key: peer address + local address -> channelId
	stpArchive stpChannelArchive   // admitted, local channel proof history only
	channelMap map[string]*Channel // key: channelId. 活跃的channel，维持状态是最新的

	localReadyChannelsInitialized bool // local DB initialization after keys become available
	deferChannelStartupRestore    bool // embedded STP runs restoration after its legacy schema migration

	actionMonitorLock    sync.Mutex
	actionMonitorL1Lock  sync.Mutex
	actionMonitorL2Lock  sync.Mutex
	actionMonitorStop    chan struct{}
	actionMonitorContext context.Context
	actionMonitorCancel  context.CancelFunc
	actionMonitorWG      sync.WaitGroup
	actionMonitorRunning bool
	actionMonitorDrain   chan struct{}
	l1CarrierFrontierMu  sync.Mutex
	l1CarrierReorgEpoch  atomic.Uint64
	// Shared local handoff between this wallet's block consumer and new
	// physical asset publication; none of these gates cover network I/O.
	l1CarrierApplyGeneration       uint64
	l1CarrierPublicationGeneration atomic.Uint64
	l1CarrierApplyActive           int
	l1CarrierHighestApplied        int64
	l1CarrierAppliedEffect         l1CarrierPoint
	coreSpliceTracks               *coreSpliceState // frontier lock; nil until first load
	coreSpliceApplied              *coreSpliceApply
	l1CarrierRewinds               int // guarded by l1CarrierFrontierMu
	l1CarrierForkWriteFailed       atomic.Bool
	l1CarrierUnrecordedSource      atomic.Pointer[string]
	l1RGBPublicationWriteFailed    atomic.Bool
	channelHeartbeatMu             sync.Mutex
	channelHeartbeatStop           chan struct{}
	channelHeartbeatWake           chan struct{}
	channelHeartbeatCancel         context.CancelFunc
	channelHeartbeatWG             sync.WaitGroup
	channelHeartbeatRunning        bool
	channelRebuildNotices          map[string]string
	statusBootstrapMu              sync.Mutex
	statusBootstrapGeneration      uint64

	btcLuckyMiner          *btclucky.Miner
	btcLuckyHistory        btcLuckyHistoryCache
	btcLuckySettlement     btcLuckySettlement
	btcLuckySettlementRun  <-chan struct{}
	btcLuckySettlementBusy atomic.Bool
}

// captureWalletIdentity freezes the currently selected signing identity.  A
// clone is required because SwitchAccount mutates the live Wallet object.
func (p *Manager) captureWalletIdentity() (common.Wallet, error) {
	if p == nil {
		return nil, fmt.Errorf("wallet manager is unavailable")
	}
	p.channelIdentityMu.RLock()
	defer p.channelIdentityMu.RUnlock()
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.wallet == nil || p.status == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	if err := p.checkAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
		return nil, err
	}
	wallet := p.wallet.Clone()
	if wallet == nil {
		return nil, fmt.Errorf("wallet identity is unavailable")
	}
	return wallet, nil
}

func (p *Manager) init() error {
	if p.bInited {
		return nil
	}

	p.initResvMap()
	err := p.initNode()
	if err != nil {
		Log.Errorf("initNode failed. %v", err)
		return err
	}

	err = p.initDB()
	if err != nil {
		Log.Errorf("initDB failed. %v", err)
		return err
	}

	p.watchTower = NewWatchTower(p)
	p.bInited = true

	return nil
}

func (p *Manager) GetWatchTower() *WatchTower {
	return p.watchTower
}

func (p *Manager) SetStatus(status *Status) {
	if status == nil {
		return
	}
	p.status = status
}

func (p *Manager) GetIndexerRPCClient() IndexerRPCClient {
	return p.l1IndexerClient
}

// GetBitcoinPrevOutput supplies the value and script committed by a Bitcoin signature.
func (p *Manager) GetBitcoinPrevOutput(point string) (*wire.TxOut, error) {
	out, err := p.l1IndexerClient.getIndexedTxOutput(point)
	if err != nil {
		return nil, err
	}
	if out == nil || out.OutPointStr != point {
		return nil, fmt.Errorf("missing Bitcoin previous output %s", point)
	}
	return &out.OutValue, nil
}

func (p *Manager) SetIndexerHttpClient(client IndexerRPCClient) {
	p.l1IndexerClient.SetMaster(client)
	p.utxoLockerL1.rpcClient = client
}

func (p *Manager) GetIndexerRPCClient_SatsNet() IndexerRPCClient {
	return p.l2IndexerClient
}

func (p *Manager) SetIndexerHttpClient_SatsNet(client IndexerRPCClient) {
	p.l2IndexerClient.SetMaster(client)
	p.utxoLockerL2.rpcClient = client
}

// SetDKVSHttpClient replaces only the primary SatoshiNet DKVS transport. It is
// primarily useful for deterministic in-process environments that already
// inject a fake L2 indexer client before Manager.Start.
func (p *Manager) SetDKVSHttpClient(http HttpClient) {
	if p == nil || http == nil || p.cfg == nil || p.cfg.IndexerL2 == nil {
		return
	}
	manager := p.ensureDKVSManager()
	config := p.cfg.IndexerL2
	client := NewSatsNetDKVSClient(config.Scheme, config.Host, config.Proxy, http)
	client.manager = manager
	client.replicaNamespace = p.dkvsReplicaNamespace()

	manager.mu.Lock()
	manager.clients[dkvsEndpointKey(config.Scheme, config.Host, config.Proxy)] = client
	manager.configMu.Lock()
	delete(manager.subscriptionConfigs, subscriptionConfigKey(client))
	manager.configMu.Unlock()
	manager.mu.Unlock()
}

func (p *Manager) SetServerNodeHttpClient(client NodeRPCClient) {
	p.serverNode.client = client
}

func (p *Manager) SetServerNode(node *Node) {
	p.serverNode = node
}

func (p *Manager) GetServerNode() *Node {
	return p.serverNode
}

func (p *Manager) GetBootstrapNodes() []*Node {
	return p.bootstrapNode
}

func GetBootstrapPubKey() *secp256k1.PublicKey {
	keyBytes, err := hex.DecodeString(indexer.GetBootstrapPubKey())
	if err != nil {
		Log.Panic("GetBootstrapPubKey failed")
	}
	r, err := utils.BytesToPublicKey(keyBytes)
	if err != nil {
		Log.Panic("BytesToPublicKey failed")
	}
	return r
}

// 初始化服务节点
func (p *Manager) initNode() error {
	// 第一个node，是bootstrap，第二个是服务节点。如果有两个，nodeId不能相同
	nodes := p.cfg.Peers
	bootstrappubkey := GetBootstrapPubKey()
	for _, n := range nodes {
		parts := strings.Split(n, "@")
		if len(parts) != 3 {
			Log.Errorf("invalid peers config item: %s", n)
			continue
		}
		parsedPubkey, err := utils.ParsePubkey(parts[1])
		if err != nil {
			return fmt.Errorf("invalid AddPeers config item: %s", n)
		}

		var scheme, host, proxy string
		// http://host[:port]/stp/testnet
		if strings.HasPrefix(parts[2], "http://") {
			scheme = "http"
			host = strings.TrimPrefix(parts[2], "http://")
		} else if strings.HasPrefix(parts[2], "https://") {
			scheme = "https"
			host = strings.TrimPrefix(parts[2], "https://")
		} else {
			scheme = "http"
			host = parts[2]
		}
		if strings.HasSuffix(host, "/stp/testnet") {
			host = strings.TrimSuffix(host, "/stp/testnet")
			proxy = "stp/testnet"
		} else if strings.HasSuffix(host, "/stp/mainnet") {
			host = strings.TrimSuffix(host, "/stp/mainnet")
			proxy = "stp/mainnet"
		} else {
			h, p, bfound := strings.Cut(host, "/")
			host = h
			if bfound {
				proxy = p
			}
		}

		switch parts[0] {
		case "b":
			if bytes.Equal(parsedPubkey.SerializeCompressed(), bootstrappubkey.SerializeCompressed()) {
				node := NewNode(NewNodeClient(scheme, host, proxy, p.http), host, BOOTSTRAP_NODE, bootstrappubkey, bootstrappubkey)
				p.bootstrapNode = append(p.bootstrapNode, node)
			} else {
				return fmt.Errorf("invalid bootstrap pubkey")
			}

		case "s":
			if p.serverNode != nil {
				return fmt.Errorf("too many server node setting")
			}
			p.serverNode = NewNode(NewNodeClient(scheme, host, proxy, p.http), host, SERVER_NODE, parsedPubkey, parsedPubkey)
		default:
			Log.Errorf("not support type %s", n)
		}
	}

	if len(p.bootstrapNode) == 0 {
		Log.Warnf("no bootstrap node setting, use default setting")
		host := "apiprd.sat20.org"
		var proxy string
		if IsTestNet() {
			proxy = "/stp/testnet"
		} else {
			proxy = "/stp/mainnet"
		}

		p.bootstrapNode = []*Node{
			NewNode(NewNodeClient("https", host, proxy, p.http), host, BOOTSTRAP_NODE, bootstrappubkey, bootstrappubkey),
		}
	}

	if p.serverNode == nil {
		p.serverNode = p.bootstrapNode[0]
	}

	Log.Infof("server node id: %s", hex.EncodeToString(p.serverNode.NodeId.SerializeCompressed()))

	return nil
}

func (p *Manager) checkSelf() error {

	return nil
}

func (p *Manager) dbStatistic() bool {

	return false
}

func (p *Manager) GetWallet() common.Wallet {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return p.wallet
}

func IsTestNet() bool {
	return _chain != "mainnet"
}

func (p *Manager) checkSuperNodeStatus() bool {
	err := p.serverNode.client.SendActionResultNfty(nil, 0, "", 0, "")
	return err == nil
}

func (p *Manager) CheckSuperNodeStatus() bool {
	return p.checkSuperNodeStatus()
}

func (p *Manager) ServerIsBootstrapNode() bool {
	if p.serverNode == nil || p.serverNode.Pubkey == nil {
		return false
	}
	pubkey := p.serverNode.Pubkey
	return hex.EncodeToString(pubkey.SerializeCompressed()) == indexer.GetBootstrapPubKey()
}

func (p *Manager) HasStaked(pubkey []byte) bool {
	channelAddr, err := indexer.GetCoreNodeChannelAddress(pubkey, GetChainParam())
	if err != nil {
		return false
	}

	if ENABLE_TESTING && p.wallet != nil {
		switch p.wallet.GetAddress() {
		case "tb1p62gjhywssq42tp85erlnvnumkt267ypndrl0f3s4sje578cgr79sekhsua":
			return true
		case "tb1pdw8xjqphyntnvgl3w0vmzkzd7dx266jwcprzwt0qen62pyzpdqhsdvr26h":
			return true
		case "tb1pz747l0qfnt3q2w3ppd45u607rzse0ga85l9vvjtcj8qhcajneqsszqg7z9":
			return true
		}
	}

	amt := indexer.GetStakeAssetAmt(p.GetSyncHeightL1())
	ticker := indexer.NewAssetNameFromString(indexer.GetStakeAssetName(p.GetSyncHeightL1()))
	outputs := p.GetIndexerRPCClient().GetUtxoListWithTicker(channelAddr, ticker)
	value := int64(0)
	for _, u := range outputs {
		value += u.Value
	}
	return value >= amt
}

func (p *Manager) IsPeerOnline(_ []byte) bool {
	now := time.Now().Unix()
	if now-p.refreshTimeServerNode > 3*60 {
		err := p.serverNode.client.SendActionResultNfty(nil, 0, "", 0, "")
		p.serverOnline = err == nil
		p.refreshTimeServerNode = now
	}
	return p.serverOnline
}

func (p *Manager) initResvMap() {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	p.resetResvMapsLocked()
	p.nodeMap = make(map[string]string)
	p.channelMap = make(map[string]*Channel)
}

func (p *Manager) ResetResvMaps() {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.resetResvMapsLocked()
}

func (p *Manager) resetResvMapsLocked() {
	p.closedFundingCreatedReturns.Clear()
	p.inscibeMap = make(map[int64]*InscribeResv)
	p.paymentChannelMap = make(map[int64]*PaymentReservation)
	p.fundingChannelMap = make(map[int64]*FundingReservation)
	p.closingChannelMap = make(map[int64]*ClosingReservation)
	p.resetAssetReservations()
	p.splicingChannelMap = make(map[int64]*SplicingReservation)
	p.localActionPerformMap = make(map[int64]Reservation)
	p.remoteActionPerformMap = make(map[int64]Reservation)
	p.resvMap = make(map[int64]Reservation)
}

func (p *Manager) GenerateNewResvId() int64 {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	id := time.Now().UnixMicro()
	for {
		_, ok := p.resvMap[id]
		if ok {
			id++
			continue
		}
		break
	}
	return id
}

func (p *Manager) GetInscribeResv(id int64) *InscribeResv {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	r, ok := p.inscibeMap[id]
	if ok {
		return r
	}
	return nil
}

func (p *Manager) GetResv(id int64) Reservation {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.resvMap[id]
}

func (p *Manager) GetRemoteAction(id int64) *RemoteActionPerformReservation {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	resv, ok := p.remoteActionPerformMap[id].(*RemoteActionPerformReservation)
	if !ok {
		return nil
	}
	return resv
}

func (p *Manager) GetRemoteActionReservation(id int64) (Reservation, bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	resv, ok := p.remoteActionPerformMap[id]
	return resv, ok
}

func (p *Manager) GetRemoteActionReservations() map[int64]Reservation {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	result := make(map[int64]Reservation, len(p.remoteActionPerformMap))
	for id, resv := range p.remoteActionPerformMap {
		if resv == nil || resv.GetStatus() <= RS_CLOSED {
			continue
		}
		result[id] = resv
	}
	return result
}

func (p *Manager) GetLocalActionReservation(id int64) (Reservation, bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	resv, ok := p.localActionPerformMap[id]
	return resv, ok
}

func (p *Manager) GetLocalActionReservations() map[int64]Reservation {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	result := make(map[int64]Reservation, len(p.localActionPerformMap))
	for id, resv := range p.localActionPerformMap {
		if resv == nil || resv.GetStatus() <= RS_CLOSED {
			continue
		}
		result[id] = resv
	}
	return result
}

func (p *Manager) GetAllResv() map[int64]Reservation {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	result := make(map[int64]Reservation, len(p.resvMap))
	for id, resv := range p.resvMap {
		result[id] = resv
	}
	return result
}

func (p *Manager) addResv(r Reservation) {
	if r == nil {
		return
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.addResvLocked(r)
}

func (p *Manager) AddResv(r Reservation) {
	p.addResv(r)
}

func (p *Manager) addResvLocked(r Reservation) {
	id := r.GetId()
	if id == 0 {
		return
	}
	p.resvMap[id] = r
	switch r.GetType() {
	case RESV_TYPE_INSC:
		p.inscibeMap[id] = r.(*InscribeResv)
	case RESV_TYPE_PAYMENT:
		p.paymentChannelMap[id] = r.(*PaymentReservation)
	case RESV_TYPE_OPEN:
		p.fundingChannelMap[id] = r.(*FundingReservation)
	case RESV_TYPE_CLOSE:
		p.closingChannelMap[id] = r.(*ClosingReservation)
		p.indexAssetReservation(id, r)
	case RESV_TYPE_SPLICING:
		p.splicingChannelMap[id] = r.(*SplicingReservation)
		p.indexAssetReservation(id, r)
	case RESV_TYPE_LOCALACTION:
		p.localActionPerformMap[id] = r
	case RESV_TYPE_REMOTEACTION:
		p.remoteActionPerformMap[id] = r
	}
}

func (p *Manager) DelResvWithId(id int64) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	resv := p.resvMap[id]
	if resv == nil {
		return
	}
	delete(p.resvMap, id)
	switch resv.GetType() {
	case RESV_TYPE_INSC:
		delete(p.inscibeMap, id)
	case RESV_TYPE_PAYMENT:
		delete(p.paymentChannelMap, id)
	case RESV_TYPE_OPEN:
		delete(p.fundingChannelMap, id)
	case RESV_TYPE_CLOSE:
		delete(p.closingChannelMap, id)
		p.indexAssetReservation(id, nil)
	case RESV_TYPE_SPLICING:
		delete(p.splicingChannelMap, id)
		p.indexAssetReservation(id, nil)
	case RESV_TYPE_LOCALACTION:
		delete(p.localActionPerformMap, id)
	case RESV_TYPE_REMOTEACTION:
		delete(p.remoteActionPerformMap, id)
	}
}

func (p *Manager) GetFeeRate() int64 {
	if IsTestNet() {
		return 1
	}
	now := time.Now().Unix()
	if now-p.refreshTimeL1 > 3*60 {
		fr := p.l1IndexerClient.GetFeeRate()
		if fr == 0 {
			fr = 10
		} else {
			p.refreshTimeL1 = now
		}
		p.feeRateL1 = fr
	}
	return p.feeRateL1
}

// L2 费率，计算出来的fee再除以10
func (p *Manager) GetFeeRate_SatsNet() int64 {
	now := time.Now().Unix()
	if now-p.refreshTimeL2 > 60 {
		fr := p.l2IndexerClient.GetFeeRate()
		if fr == 0 {
			fr = 1
		} else {
			p.refreshTimeL2 = now
		}
		p.feeRateL2 = fr
	}
	return p.feeRateL2
}

func (p *Manager) getRuneIdFromName(name *swire.AssetName) (*runestone.RuneId, error) {

	if name.Protocol != indexer.PROTOCOL_NAME_RUNES {
		return nil, fmt.Errorf("not runes")
	}
	tickerInfo := p.getTickerInfo(name)
	if tickerInfo == nil {
		return nil, fmt.Errorf("not found ticker %s", name.String())
	}

	if strings.Contains(tickerInfo.DisplayName, ":") {
		return runestone.RuneIdFromString(tickerInfo.DisplayName)
	}

	return runestone.RuneIdFromString(tickerInfo.AssetName.Ticker)
}

func (p *Manager) getTickerInfo(name *swire.AssetName) *indexer.TickerInfo {
	return p.lookupTickerInfo(name, false)
}

// Callers that may fetch RGB metadata must be outside the wallet's read and
// mutation gates. Internal projection code uses the cache without network I/O.
func (p *Manager) lookupTickerInfo(name *swire.AssetName, fetchRGB bool) *indexer.TickerInfo {
	if name == nil || (name.Protocol == rgb11wallet.Protocol && !rgb11wallet.IsCanonicalAssetName(*name)) {
		return nil
	}
	if name.String() == ASSET_PLAIN_SAT.String() ||
		name.String() == db.ASSET_ALL_SAT.String() {
		return &indexer.TickerInfo{
			AssetName:    *name,
			MaxSupply:    "21000000000000000", //  sats
			Divisibility: 0,
			N:            1,
		}
	}

	p.mutex.RLock()
	info, ok := p.tickerInfoMap[name.String()]
	if !ok && name.Protocol == indexer.PROTOCOL_NAME_RUNES && name.Type == indexer.ASSET_TYPE_FT &&
		strings.Contains(name.Ticker, ":") {
		// A Rune ID is stored as a second key for the canonical ticker.
		info, ok = p.tickerInfoMap[name.Ticker]
	}
	p.mutex.RUnlock()
	if ok {
		return info
	}

	// TODO 还在铸造中的ticker，需要每个区块更新一次数据
	info, err := loadTickerInfo(p.db, name)
	if err == nil && info != nil {
		p.cacheTickerInfo(info)
		return info
	}
	if name.Protocol == rgb11wallet.Protocol {
		if !fetchRGB || !errors.Is(err, indexer.ErrKeyNotFound) {
			return nil
		}
		info, err = p.fetchRGB11TickerInfo(name)
		if err != nil || info == nil {
			return nil
		}
		if err := p.saveRebuiltRGB11Ticker(info); err != nil {
			Log.Warningf("save RGB11 ticker %s: %v", name, err)
			return nil
		}
		return info
	} else {
		info = p.l1IndexerClient.GetTickInfo(name)
		if info == nil {
			Log.Errorf("GetTickInfo %s failed", name.String())
			return nil
		}
		saveTickerInfo(p.db, info)
	}

	p.cacheTickerInfo(info)
	return info
}

func (p *Manager) cacheTickerInfo(info *indexer.TickerInfo) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.cacheTickerInfoLocked(info)
}

func (p *Manager) cacheTickerInfoLocked(info *indexer.TickerInfo) {
	if p.tickerInfoMap == nil {
		p.tickerInfoMap = make(map[string]*indexer.TickerInfo)
	}
	p.tickerInfoMap[info.AssetName.String()] = info
	if info.AssetName.Protocol == indexer.PROTOCOL_NAME_RUNES {
		p.tickerInfoMap[info.DisplayName] = info
	}
}

func (p *Manager) GetTickerInfoFromRuneId(runeId string) *indexer.TickerInfo {
	return p.getTickerInfo(&indexer.AssetName{
		Protocol: indexer.PROTOCOL_NAME_RUNES,
		Type:     indexer.ASSET_TYPE_FT,
		Ticker:   runeId,
	})
}

func (p *Manager) RemoveAllTickerInfo() {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	p.tickerInfoMap = make(map[string]*indexer.TickerInfo)
	p.tickerMintRefresh = nil
	p.tickerCacheEpoch++
	deleteAllTickerInfoFromDB(p.db)
}

// 一聪最多绑定的资产数量
func (p *Manager) getBindingSat(name *swire.AssetName) uint32 {
	info := p.getTickerInfo(name)
	if info == nil {
		return 0
	}
	return uint32(info.N)
}

// amt的资产需要多少聪
func (p *Manager) getBindingSatNum(name *swire.AssetName, amt *Decimal) int64 {
	return indexer.GetBindingSatNum(amt, (p.getBindingSat(name)))
}

func newAssetInfo(name *AssetName, amt *Decimal) *swire.AssetInfo {
	return &swire.AssetInfo{
		Name:       name.AssetName,
		Amount:     *amt.Clone(),
		BindingSat: STPAssetBindingSat(name),
	}
}

func (p *Manager) GetMaxSupplyWithRune(name *swire.AssetName) (uint128.Uint128, int, error) {
	info := p.getTickerInfo(name)
	if info == nil {
		return uint128.Uint128{}, 0, fmt.Errorf("can't find ticker %s", name)
	}
	maxSupply, err := uint128.FromString(info.MaxSupply)
	if err != nil {
		return uint128.Uint128{}, 0, err
	}
	return maxSupply, info.Divisibility, nil
}

func (p *Manager) GetTxOutFromRawTx(utxo string) (*TxOutput, error) {
	parts := strings.Split(utxo, ":")
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid utxo %s", utxo)
	}
	vout, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, err
	}
	txHex, err := p.l1IndexerClient.GetRawTx(parts[0])
	if err != nil {
		Log.Errorf("GetRawTx %s failed, %v", parts[0], err)
		return nil, err
	}
	tx, err := DecodeMsgTx(txHex)
	if err != nil {
		return nil, err
	}
	if vout >= len(tx.TxOut) {
		return nil, fmt.Errorf("invalid index of utxo %s", utxo)
	}
	return &TxOutput{
		OutPointStr: utxo,
		OutValue: wire.TxOut{
			Value:    tx.TxOut[vout].Value,
			PkScript: tx.TxOut[vout].PkScript,
		},
	}, nil
}

func (p *Manager) GetUtxosForFee(address string, value int64,
	excludedUtxoMap map[string]bool, excludeRecentBlock bool) ([]string, error) {

	if address == "" {
		address = p.wallet.GetAddress()
	}

	outputs, err := p.SelectUtxosForFeeV2(address, excludedUtxoMap, value, excludeRecentBlock, false)
	if err != nil {
		return nil, err
	}

	result := make([]string, len(outputs))
	for i, output := range outputs {
		result[i] = output.OutPointStr
	}
	return result, nil
}

func (p *Manager) GetUtxosForStubs(address string, n int, excludedUtxoMap map[string]bool) ([]string, error) {
	if address == "" {
		address = p.wallet.GetAddress()
	}

	utxos := p.l1IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	if err := p.utxoLockerL1.Reload(address); err != nil {
		return nil, err
	}

	// 有序的utxo列表，直接放最后一个
	result := make([]string, 0)
	i := len(utxos) - 1

	for i >= 0 {
		u := utxos[i]
		i--
		utxo := u.OutPoint
		if _, ok := excludedUtxoMap[utxo]; ok {
			continue
		}
		if p.isL1SendInputProtected(utxo) {
			continue
		}
		if u.Value > 330 {
			continue
		}
		result = append(result, utxo)
		if len(result) == n {
			break
		}
	}

	if len(result) < n {
		return result, fmt.Errorf("need %d utxos for fee, but only %d found", n, len(result))
	}

	return result, nil
}

func (p *Manager) GetUtxosForFee_SatsNet(address string, value int64,
	excludedUtxoMap map[string]bool) ([]string, error) {

	return p.SelectUtxosForFeeV2_SatsNet(address, excludedUtxoMap, value)
}

func (p *Manager) GetUtxosWithAsset(address string, amt *Decimal, assetName *swire.AssetName,
	excludedUtxoMap map[string]bool) ([]string, error) {
	if address == "" {
		address = p.wallet.GetAddress()
	}
	if adapter := walletL1AssetProtocol(assetName); adapter != nil {
		return adapter.selectWalletL1Asset(p, address, assetName, amt, excludedUtxoMap)
	}
	return p.SelectUtxosForAssetV2(address, excludedUtxoMap, assetName, amt, false)
}

func (p *Manager) GetUtxosWithAsset_SatsNet(address string, amt *Decimal,
	assetName *swire.AssetName, excludedUtxoMap map[string]bool) ([]string, error) {
	if address == "" {
		address = p.wallet.GetAddress()
	}
	return p.SelectUtxosForAssetV2_SatsNet(address, excludedUtxoMap, assetName, amt)
}

func (p *Manager) GetUtxosWithAssetV2(address string, plainSats int64,
	amt *Decimal, assetName *swire.AssetName,
	excludedUtxoMap map[string]bool, excludeRecentBlock bool) ([]string, []string, error) {
	if address == "" {
		address = p.wallet.GetAddress()
	}

	var resultAssets []string
	var err error
	if adapter := walletL1AssetProtocol(assetName); adapter != nil {
		resultAssets, err = adapter.selectWalletL1Asset(p, address, assetName, amt, excludedUtxoMap)
	} else {
		resultAssets, err = p.SelectUtxosForAssetV2(address, excludedUtxoMap, assetName, amt, excludeRecentBlock)
	}
	if err != nil {
		return nil, nil, err
	}

	outputs, err := p.SelectUtxosForFeeV2(address, excludedUtxoMap, plainSats, excludeRecentBlock, false)
	if err != nil {
		return nil, nil, err
	}
	resultPlains := make([]string, len(outputs))
	for i, output := range outputs {
		resultPlains[i] = output.OutPointStr
	}

	return resultAssets, resultPlains, nil
}

// 这里白聪，是指额外的白聪，不包含绑定了指定资产的聪
func (p *Manager) GetUtxosWithAssetV2_SatsNet(address string, plainSats int64,
	amt *Decimal, assetName *swire.AssetName, excludedUtxoMap map[string]bool) ([]string, []string, error) {

	if address == "" {
		address = p.wallet.GetAddress()
	}
	utxos := p.l2IndexerClient.GetUtxoListWithTicker(address, assetName)

	expectedAssetAmt := amt.Clone()
	if indexer.IsPlainAsset(assetName) {
		expectedAssetAmt = expectedAssetAmt.Add(indexer.NewDefaultDecimal(plainSats))
	}

	resultAssets := make([]string, 0)
	resultPlains := make([]string, 0)
	var totalAssets *Decimal
	var totalPlainSats int64
	p.utxoLockerL2.Reload(address)
	for _, u := range utxos {
		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.utxoLockerL2.IsLocked(u.OutPoint) {
			continue
		}
		output := OutputInfoToOutput_SatsNet(u)
		totalPlainSats += output.GetPlainSat()
		num := output.GetAsset(assetName)
		totalAssets = totalAssets.Add(num)

		resultAssets = append(resultAssets, output.OutPointStr)
		if totalAssets.Cmp(expectedAssetAmt) >= 0 && totalPlainSats >= plainSats {
			break
		}
	}
	if totalAssets.Cmp(expectedAssetAmt) < 0 {
		return nil, nil, fmt.Errorf("no enough utxo for %s, require %s but only %s",
			assetName.String(), expectedAssetAmt.String(), totalAssets.String())
	}

	if totalPlainSats < plainSats && !indexer.IsPlainAsset(assetName) {
		// 所有包含了白聪的utxo都在这里，即使utxo中有其他资产
		utxos := p.l2IndexerClient.GetUtxoListWithTicker(address, &ASSET_PLAIN_SAT)
		p.utxoLockerL2.Reload(address)
		for _, u := range utxos {
			if _, ok := excludedUtxoMap[u.OutPoint]; ok {
				continue
			}
			if p.utxoLockerL2.IsLocked(u.OutPoint) {
				continue
			}
			output := OutputInfoToOutput_SatsNet(u)
			num := output.GetAsset(assetName)
			if num.Sign() > 0 {
				// 在上面已经包含
				continue
			}
			totalPlainSats += output.GetPlainSat()
			resultPlains = append(resultPlains, output.OutPointStr)
			if totalPlainSats >= plainSats {
				break
			}
		}
	}

	if totalPlainSats < plainSats {
		return nil, nil, fmt.Errorf("no enough utxo for plain sats, require %d but only %d, ", plainSats, totalPlainSats)
	}

	return resultAssets, resultPlains, nil
}

// available, locked
func (p *Manager) GetAssetAmount(address string, name *swire.AssetName,
	excludedUtxoMap map[string]bool) (*Decimal, *Decimal) {
	if address == "" {
		address = p.wallet.GetAddress()
	}
	if adapter := walletL1AssetProtocol(name); adapter != nil {
		available, locked, err := p.checkedLocalL1AssetAmount(adapter, address, name, excludedUtxoMap)
		if err != nil {
			Log.Warningf("read local L1 asset amounts: %v", err)
			// The legacy two-value signature denotes an unknown amount by
			// nil. Only a successfully read empty asset is a real zero.
			return nil, nil
		}
		return available, locked
	}
	outputs := p.l1IndexerClient.GetUtxoListWithTicker(address, name)
	return p.l1AssetAmountFromOutputs(address, name, outputs, excludedUtxoMap)
}

func (p *Manager) checkedLocalL1AssetAmount(adapter localL1AssetProtocol, address string, name *swire.AssetName,
	excluded map[string]bool) (*Decimal, *Decimal, error) {
	available, locked, err := adapter.walletL1AssetAmounts(p, address, name, excluded, true)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrL1AssetBalanceUnavailable, err)
	}
	if available == nil {
		available = indexer.NewDefaultDecimal(0)
	}
	if locked == nil {
		locked = indexer.NewDefaultDecimal(0)
	}
	return available, locked, nil
}

func (p *Manager) l1AssetAmountFromOutputs(address string, name *swire.AssetName,
	outputs []*indexerwire.TxOutputInfo, excludedUtxoMap map[string]bool) (*Decimal, *Decimal) {
	bPlainAsset := indexer.IsPlainAsset(name)
	var availableSats, lockedSats int64
	var available, locked *Decimal
	locker := p.utxoLockerL1
	locker.Reload(address)
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	for _, u := range outputs {
		if locker.confirmedL1InputSpent(u.OutPoint) {
			continue // an out-of-date indexer must not add spent history to current totals
		}
		if bPlainAsset && locker.knownRGB11Carrier(u.OutPoint) {
			continue
		}
		_, ok := excludedUtxoMap[u.OutPoint]
		if ok || locker.inputLocked(u.OutPoint) {
			if bPlainAsset {
				lockedSats += u.Value
			} else {
				assets := u.ToTxAssets()
				asset, _ := assets.Find(name)
				if asset != nil {
					if locked == nil {
						locked = &asset.Amount
					} else {
						locked = locked.Add(&asset.Amount)
					}
				}
			}
		} else {
			if bPlainAsset {
				availableSats += u.Value
			} else {
				assets := u.ToTxAssets()
				asset, _ := assets.Find(name)
				if asset != nil {
					if available == nil {
						available = &asset.Amount
					} else {
						available = available.Add(&asset.Amount)
					}
				}
			}
		}
	}

	if bPlainAsset {
		return indexer.NewDefaultDecimal(availableSats), indexer.NewDefaultDecimal(lockedSats)
	}

	return available, locked
}

func (p *Manager) GetAssetAmount_SatsNet(address string, name *swire.AssetName,
	excludedUtxoMap map[string]bool) (*Decimal, *Decimal) {
	if address == "" {
		address = p.wallet.GetAddress()
	}
	bPlainAsset := indexer.IsPlainAsset(name)

	var availableSats, lockedSats int64
	var available, locked *Decimal
	outputs := p.l2IndexerClient.GetUtxoListWithTicker(address, name)

	p.utxoLockerL2.Reload(address)
	for _, u := range outputs {
		output := OutputInfoToOutput_SatsNet(u)
		_, ok := excludedUtxoMap[u.OutPoint]
		if ok || p.utxoLockerL2.IsLocked(u.OutPoint) {
			if bPlainAsset {
				lockedSats += output.GetPlainSat()
			} else {
				assets := u.ToTxAssets()
				asset, _ := assets.Find(name)
				if asset != nil {
					locked = locked.Add(&asset.Amount)
				}
			}
		} else {
			if bPlainAsset {
				availableSats += output.GetPlainSat()
			} else {
				assets := u.ToTxAssets()
				asset, _ := assets.Find(name)
				if asset != nil {
					available = available.Add(&asset.Amount)
				}
			}
		}
	}

	if bPlainAsset {
		return indexer.NewDefaultDecimal(availableSats), indexer.NewDefaultDecimal(lockedSats)
	}

	return available, locked
}

func (p *Manager) GetAssetBalance(address string, name *swire.AssetName) *Decimal {
	if address == "" {
		address = p.wallet.GetAddress()
	}
	if name == nil {
		return nil
	}
	if adapter := walletL1AssetProtocol(name); adapter != nil {
		available, locked, err := adapter.walletL1AssetAmounts(p, address, name, nil, false)
		if err != nil {
			Log.Warningf("read local L1 balance: %v", err)
			return nil
		}
		return available.AddAlignPrecision(locked)
	}

	var assets *indexerwire.AssetSummary
	if name.Protocol != "" {
		// A public protocol's single-asset balance does not depend on the
		// local RGB index. Native sat queries still need carrier accounting.
		assets = p.l1IndexerClient.getActiveIndexer().GetAssetSummaryWithAddress(address)
	} else {
		assets = p.l1IndexerClient.GetAssetSummaryWithAddress(address)
	}
	if assets != nil {
		for _, u := range assets.Data {
			if u.Name == *name {
				return u.Amount.Clone()
			}
		}
	}

	return nil
}

func (p *Manager) GetAssetBalance_SatsNet(address string, name *swire.AssetName) *Decimal {
	if address == "" {
		address = p.wallet.GetAddress()
	}

	assets := p.l2IndexerClient.GetAssetSummaryWithAddress(address)
	if assets != nil {
		for _, u := range assets.Data {
			if u.Name == *name {
				return u.Amount.Clone()
			}
		}
	}

	return nil
}

func (p *Manager) BroadcastTx(tx *wire.MsgTx) (string, error) {
	if ENABLE_TESTING && NOT_SEND_TX {
		return tx.TxID(), nil
	}

	txId, err := p.l1IndexerClient.BroadCastTx(tx)
	if err != nil {
		Log.Errorf("BroadCastTx %s failed. %v", tx.TxID(), err)
		return "", err
	}
	if txId == tx.TxID() {
		p.utxoLockerL1.recordAcceptedBitcoinBroadcast(tx)
	} else {
		p.utxoLockerL1.LockUtxos(bitcoinTxInputPoints(tx), common.UtxoLockBroadcasted)
	}
	// tx确认后自动解锁
	return txId, nil
}

func (p *Manager) BroadcastTxs(txs []*wire.MsgTx) error {
	return p.BroadcastTxsContext(context.Background(), txs)
}

func (p *Manager) BroadcastTxsContext(ctx context.Context, txs []*wire.MsgTx) error {
	if ENABLE_TESTING && NOT_SEND_TX {
		return nil
	}

	err := p.l1IndexerClient.BroadCastTxsContext(ctx, txs)
	if err != nil {
		Log.Errorf("BroadCastTxs failed. %v", err)
		return err
	}
	for _, tx := range txs {
		p.utxoLockerL1.recordAcceptedBitcoinBroadcast(tx)
		// tx确认后自动解锁
	}
	return nil
}

func (p *Manager) BroadcastTx_SatsNet(tx *swire.MsgTx) (string, error) {
	return p.broadcastTxSatsNetWithScopes(tx, nil)
}

func (p *Manager) broadcastTxSatsNetWithScopes(tx *swire.MsgTx, scopes map[string]string) (string, error) {
	if ENABLE_TESTING && NOT_SEND_TX {
		return tx.TxID(), nil
	}

	txId, err := p.l2IndexerClient.BroadCastTx_SatsNet(tx)
	if err != nil {
		Log.Errorf("BroadCastTx_SatsNet %s failed. %v", tx.TxID(), err)
		return "", err
	}
	if err := p.utxoLockerL2.recordAcceptedSatsNetBroadcast(tx, scopes, txId); err != nil {
		Log.Warningf("persist SatsNet broadcast protection for %s: %v", tx.TxID(), err)
	}
	return txId, nil
}

func (p *Manager) BroadcastTxs_SatsNet(txs []*swire.MsgTx) error {
	if ENABLE_TESTING && NOT_SEND_TX {
		return nil
	}

	for _, tx := range txs {
		if _, err := p.BroadcastTx_SatsNet(tx); err != nil {
			return err
		}
	}
	return nil
}

func (p *Manager) GetUtxoLocker() *UtxoLocker {
	return p.utxoLockerL1
}

func (p *Manager) GetUtxoLocker_SatsNet() *UtxoLocker {
	return p.utxoLockerL2
}

func (p *Manager) IsRecentBlockUtxo(utxoId uint64) bool {
	h, _, _ := indexer.FromUtxoId(utxoId)
	return p.status.SyncHeight == h
}

func (p *Manager) IsBootstrapMode() bool {
	// TODO 需要检查钱包公钥和资产 ?
	return p.cfg.Mode == BOOTSTRAP_NODE
}

func (p *Manager) IsServerMode() bool {
	return p != nil && p.cfg != nil && (p.cfg.Mode == SERVER_NODE || p.cfg.Mode == BOOTSTRAP_NODE)
}

func (p *Manager) IsBootstrapNode() bool {
	pubkey := p.wallet.GetPaymentPubKey()
	return hex.EncodeToString(pubkey.SerializeCompressed()) == indexer.GetBootstrapPubKey()
}

func (p *Manager) IsCoreNode() bool {
	pubkey := p.wallet.GetPaymentPubKey().SerializeCompressed()
	pkStr := hex.EncodeToString(pubkey)
	if pkStr == indexer.GetBootstrapPubKey() || pkStr == indexer.GetCoreNodePubKey() {
		return true
	}

	b, _ := p.l2IndexerClient.IsCoreNode(pubkey)
	return b
}

func (p *Manager) GetCoreChannelAddr() string {
	var coreChannelId string
	var err error
	if p.IsServerMode() {
		coreChannelId, err = GetP2WSHaddress(p.serverNode.Pubkey.SerializeCompressed(),
			p.wallet.GetPaymentPubKey().SerializeCompressed())
	} else {
		bootstrapPubkey, _ := hex.DecodeString(indexer.GetBootstrapPubKey())
		coreChannelId, err = GetP2WSHaddress(p.serverNode.Pubkey.SerializeCompressed(),
			bootstrapPubkey)
	}
	if err != nil {
		return ""
	}
	return coreChannelId
}

func (p *Manager) GetSyncHeightL1() int {
	return p.l1IndexerClient.GetSyncHeight()
}
