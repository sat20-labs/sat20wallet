package wallet

import (
	"fmt"
	"strings"
	"time"

	"github.com/sat20-labs/indexer/share/btclucky"
	"github.com/sat20-labs/satoshinet/chaincfg"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

type BTCLuckyMiningConfig struct {
	RewardAddress    string `json:"rewardAddress"`
	Jobs             string `json:"jobs"`
	LowPriority      bool   `json:"lowPriority"`
	LowPrioritySleep string `json:"lowPrioritySleep"`
}

func (p *Manager) StartBTCLuckyMining(req BTCLuckyMiningConfig) (opValue0 *btclucky.MinerStatus, opErr error) {
	opLogID := p.beginWalletLog("mining", "start_lucky_mining", "Start BTC lucky mining")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	if p == nil {
		return nil, fmt.Errorf("wallet is not initialized")
	}
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	if p.btcLuckyMiner != nil && p.btcLuckyMiner.IsMining() {
		return nil, fmt.Errorf("btc lucky mining is already running")
	}

	if p.cfg == nil || p.l1IndexerBaseURL() == "" {
		return nil, fmt.Errorf("BTC lucky template service is not configured")
	}
	walletAddress, err := p.btcLuckyWalletAddress()
	if err != nil {
		return nil, err
	}
	rewardAddr, rewardScript, err := btcLuckyMiningPayout(req.RewardAddress, walletAddress, GetChainParam_SatsNet())
	if err != nil {
		return nil, err
	}

	lowPrioritySleep := time.Second
	if strings.TrimSpace(req.LowPrioritySleep) != "" {
		lowPrioritySleep, err = time.ParseDuration(req.LowPrioritySleep)
		if err != nil {
			return nil, err
		}
	}
	jobs := strings.TrimSpace(req.Jobs)
	if jobs == "" {
		jobs = "1"
	}

	backend := btclucky.NewHTTPTemplateBackend(p.l1IndexerBaseURL(), 10*time.Second)
	if backup := p.cfg.SlaveIndexerL1; backup != nil && strings.TrimSpace(backup.Host) != "" {
		scheme := strings.TrimSpace(backup.Scheme)
		if scheme == "" {
			scheme = "https"
		}
		endpoint := scheme + "://" + strings.TrimRight(backup.Host, "/")
		if proxy := strings.Trim(backup.Proxy, "/"); proxy != "" {
			endpoint += "/" + proxy
		}
		backend.SetSubmitURLs([]string{endpoint + "/v3/bitcoin/block/submit"})
	}
	miner, err := btclucky.NewMiner(btclucky.BTCLuckyMinerConfig{
		Enabled:          true,
		Backend:          btclucky.BTCLuckyBackendHTTPTemplate,
		RewardAddr:       rewardAddr,
		RewardScript:     rewardScript,
		Jobs:             jobs,
		LowPriority:      req.LowPriority,
		LowPrioritySleep: lowPrioritySleep,
		Network:          p.cfg.Chain,
	}, backend)
	if err != nil {
		return nil, err
	}
	if err := miner.Start(); err != nil {
		return nil, err
	}
	p.btcLuckyMiner = miner
	st := miner.Status()
	return &st, nil
}

func (p *Manager) StopBTCLuckyMining() (opValue0 *btclucky.MinerStatus) {
	opLogID := p.beginWalletLog("mining", "stop_lucky_mining", "Stop BTC lucky mining")
	defer func() { p.finishWalletLog(opLogID, nil, nil) }()

	if p == nil {
		return &btclucky.MinerStatus{}
	}
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	if p.btcLuckyMiner != nil {
		p.btcLuckyMiner.Stop()
	}
	return p.luckyStatus()
}

func (p *Manager) clearLuckyMiner() {
	if p.btcLuckyMiner != nil {
		p.btcLuckyMiner.Stop()
		p.btcLuckyMiner = nil
	}
}

func (p *Manager) GetBTCLuckyMiningStatus() *btclucky.MinerStatus {
	if p == nil {
		return &btclucky.MinerStatus{}
	}
	p.channelIdentityMu.RLock()
	defer p.channelIdentityMu.RUnlock()
	return p.luckyStatus()
}

func (p *Manager) luckyStatus() *btclucky.MinerStatus {
	if p.btcLuckyMiner != nil {
		st := p.btcLuckyMiner.Status()
		return &st
	}
	st := btclucky.MinerStatus{}
	addr, err := p.btcLuckyWalletAddress()
	if err != nil {
		st.LastError = err.Error()
	} else {
		st.RewardAddress = addr
	}
	return &st
}

// GetBTCLuckyWalletAddress returns the selected wallet's SatoshiNet payout
// address, independent of the address pinned by an active mining session.
func (p *Manager) GetBTCLuckyWalletAddress() string {
	if p == nil {
		return ""
	}
	p.channelIdentityMu.RLock()
	defer p.channelIdentityMu.RUnlock()
	addr, _ := p.btcLuckyWalletAddress()
	return addr
}

func (p *Manager) btcLuckyWalletAddress() (string, error) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not initialized")
	}
	if pubKey := p.wallet.GetPubKey(); pubKey != nil {
		if address := PublicKeyToP2TRAddress_SatsNet(pubKey); address != "" {
			return address, nil
		}
	}
	return "", fmt.Errorf("wallet has no SatoshiNet receiving address")
}

// The L1 template controls the coinbase's Bitcoin payout. The miner's
// receiving address is only committed as a standard SatoshiNet payment script.
func btcLuckyMiningPayout(request, walletAddress string, network *chaincfg.Params) (string, []byte, error) {
	addr := strings.TrimSpace(request)
	if addr == "" {
		addr = walletAddress
	}
	script, err := sindexer.BTCLuckyPaymentScript(addr, network)
	if err != nil {
		return "", nil, fmt.Errorf("invalid SatoshiNet reward address for the current network: %w", err)
	}
	canonical, err := sindexer.BTCLuckyPaymentAddress(script, network)
	if err != nil {
		return "", nil, err
	}
	return canonical, script, nil
}

func (p *Manager) l1IndexerBaseURL() string {
	if p == nil || p.cfg == nil || p.cfg.IndexerL1 == nil {
		return ""
	}
	scheme := strings.TrimSpace(p.cfg.IndexerL1.Scheme)
	if scheme == "" {
		scheme = "https"
	}
	host := strings.TrimRight(strings.TrimSpace(p.cfg.IndexerL1.Host), "/")
	if host == "" {
		return ""
	}
	proxy := strings.Trim(strings.TrimSpace(p.cfg.IndexerL1.Proxy), "/")
	if proxy == "" {
		return fmt.Sprintf("%s://%s", scheme, host)
	}
	return fmt.Sprintf("%s://%s/%s", scheme, host, proxy)
}
