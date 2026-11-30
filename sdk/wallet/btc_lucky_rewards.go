package wallet

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/indexer/share/btclucky"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

var errNotBTCLuckyReward = errors.New("outpoint is not a BTC lucky coinbase reward")

type invalidBTCLuckyCoinbase struct{ error }

type BTCLuckyReward struct {
	FundingUtxo      string `json:"fundingUtxo"`
	Amount           int64  `json:"amount"`
	ReceivingAddress string `json:"receivingAddress"`
	ReceivedAmount   int64  `json:"receivedAmount"`
	Confirmations    uint64 `json:"confirmations"`
	Maturity         uint64 `json:"maturity"`
	AnchorTxID       string `json:"anchorTxId,omitempty"`
	Status           string `json:"status"`
	BTCHeight        uint32 `json:"btcHeight"`
	BTCBlockHash     string `json:"btcBlockHash"`
	payment          []byte
}

func CheckBTCLuckyMaturity(confirmations, maturity uint64) error {
	if maturity == 0 || confirmations < maturity {
		return fmt.Errorf("BTC lucky reward is immature: %d/%d confirmations", confirmations, maturity)
	}
	return nil
}

func (p *Manager) BTCLuckyInfo() (*btclucky.InfoResponse, error) {
	return btclucky.NewHTTPTemplateBackend(p.l1IndexerBaseURL(), 10*time.Second).Info()
}

type luckyPublicChannel struct {
	address         string
	witness, script []byte
	core, bootstrap []byte
}

func newLuckyPublicChannel(core []byte) (luckyPublicChannel, error) {
	bootstrap, err := hex.DecodeString(indexer.GetBootstrapPubKey())
	if err != nil || len(core) != 33 || bytes.Equal(core, bootstrap) {
		return luckyPublicChannel{}, fmt.Errorf("invalid BTC lucky Core identity")
	}
	witness, script, err := GetP2WSHscript(core, bootstrap)
	if err != nil {
		return luckyPublicChannel{}, err
	}
	address, err := GetP2WSHaddressFromScript(script)
	if err != nil {
		return luckyPublicChannel{}, err
	}
	return luckyPublicChannel{address: address, witness: witness, script: script, core: core, bootstrap: bootstrap}, nil
}

func luckyChannelForService(info *btclucky.InfoResponse) (luckyPublicChannel, error) {
	if info == nil || info.Service.PublicChannelAddress == "" || info.Service.ServiceCorePubKey == "" {
		return luckyPublicChannel{}, fmt.Errorf("BTC lucky indexer has no bound public channel")
	}
	core, err := hex.DecodeString(info.Service.ServiceCorePubKey)
	if err != nil {
		return luckyPublicChannel{}, fmt.Errorf("invalid BTC lucky service Core identity")
	}
	public, err := newLuckyPublicChannel(core)
	if err != nil {
		return luckyPublicChannel{}, err
	}
	if public.address != info.Service.PublicChannelAddress {
		return luckyPublicChannel{}, fmt.Errorf("BTC lucky service address does not match Core and Bootstrap")
	}
	return public, nil
}

func (p *Manager) btcLuckyAscendData(utxo string) (*sindexer.AscendData, error) {
	return btcLuckyAscendData(p.GetIndexerRPCClient_SatsNet(), utxo)
}

func btcLuckyAscendData(client IndexerRPCClient, utxo string) (*sindexer.AscendData, error) {
	data, err := client.GetAscendData(utxo)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err == nil && data == nil {
		return nil, fmt.Errorf("missing BTC lucky ascend data")
	}
	return data, err
}

// Resolve the exact previous output. Never add fetched ancestors to the
// caller's proposal map or recurse into the coinbase's special null input.
func btcLuckySourceTransaction(client IndexerRPCClient, utxo string, parents map[string]*btcwire.MsgTx) (*btcwire.MsgTx, uint32, error) {
	txid, index, ok := strings.Cut(utxo, ":")
	vout, err := strconv.ParseUint(index, 10, 32)
	if !ok || err != nil || len(txid) != 64 || strconv.FormatUint(vout, 10) != index {
		return nil, 0, fmt.Errorf("invalid reward outpoint")
	}
	tx := parents[txid]
	if tx == nil {
		raw, err := client.GetRawTx(txid)
		if err != nil {
			return nil, 0, err
		}
		tx, err = DecodeMsgTx(raw)
		if err != nil {
			return nil, 0, err
		}
	}
	if tx == nil || tx.TxID() != txid || vout >= uint64(len(tx.TxOut)) || tx.TxOut[vout] == nil {
		return nil, 0, fmt.Errorf("BTC lucky reward outpoint mismatch")
	}
	return tx, uint32(vout), nil
}

// InspectBTCLuckyReward validates the current L1 view but does not wait for
// maturity. The caller can present a confirmed reward while it is maturing.
func (p *Manager) InspectBTCLuckyReward(utxo string, witness []byte) (*BTCLuckyReward, error) {
	script, err := sindexer.WitnessScriptHash(witness)
	if err != nil {
		return nil, err
	}
	return inspectBTCLuckyReward(p.GetIndexerRPCClient(), utxo, script, nil)
}

func inspectBTCLuckyReward(client IndexerRPCClient, utxo string, publicScript, addressFilter []byte) (*BTCLuckyReward, error) {
	tx, vout, err := btcLuckySourceTransaction(client, utxo, nil)
	if err != nil {
		return nil, err
	}
	if vout != 0 || !bytes.Equal(tx.TxOut[0].PkScript, publicScript) {
		return nil, errNotBTCLuckyReward
	}
	payment, amount, err := sindexer.BTCLuckyCoinbaseReward(tx, publicScript)
	if err != nil {
		return nil, invalidBTCLuckyCoinbase{err}
	}
	if payment == nil || addressFilter != nil && !bytes.Equal(payment, addressFilter) {
		return nil, errNotBTCLuckyReward
	}

	// The L1 UTXO endpoint checks unspent state, including the Bitcoin
	// mempool, and returns the output as seen by the indexer.
	// Any rare-sat or fee-derived overlay metadata stays on the BTC
	// collateral; Lucky settles only its native value.
	current, err := client.GetTxOutput(utxo)
	if err != nil {
		return nil, err
	}
	if current == nil || current.Value() != amount || !bytes.Equal(current.OutValue.PkScript, publicScript) {
		return nil, fmt.Errorf("BTC lucky unspent output mismatch")
	}

	info, err := client.GetTxInfo(tx.TxID())
	if err != nil {
		return nil, err
	}
	if info == nil || info.TxID != tx.TxID() || info.Confirmations == 0 || info.BlockHeight < 1 || info.BlockHeight > math.MaxUint32 {
		return nil, fmt.Errorf("BTC lucky reward is not confirmed on L1")
	}
	blockHash, err := client.GetBlockHash(int(info.BlockHeight))
	if err != nil {
		return nil, err
	}
	hash, err := chainhash.NewHashFromStr(blockHash)
	if err != nil || *hash == (chainhash.Hash{}) || hash.String() != info.BlockHash {
		return nil, fmt.Errorf("BTC lucky source block is not on the active chain")
	}
	address, err := sindexer.BTCLuckyPaymentAddress(payment, GetChainParam_SatsNet())
	if err != nil {
		return nil, err
	}
	return &BTCLuckyReward{
		FundingUtxo: utxo, Amount: amount, ReceivingAddress: address,
		Confirmations: info.Confirmations, Status: "confirmed", BTCHeight: uint32(info.BlockHeight),
		BTCBlockHash: hash.String(), payment: payment,
	}, nil
}

func (p *Manager) GetBTCLuckyRewards() ([]*BTCLuckyReward, error) {
	return p.GetBTCLuckyRewardsForAddress("")
}

func (p *Manager) GetBTCLuckyRewardsForAddress(address string) ([]*BTCLuckyReward, error) {
	if p == nil {
		return nil, fmt.Errorf("wallet manager is unavailable")
	}
	address = strings.TrimSpace(address)
	var defaultWallet *common.WalletId
	if address == "" {
		owner, err := p.captureWalletIdentity()
		if err != nil {
			return nil, err
		}
		if owner.GetPubKey() == nil {
			return nil, fmt.Errorf("wallet receiving key is unavailable")
		}
		id := owner.GetWalletId()
		defaultWallet = &id
		address = PublicKeyToP2TRAddress_SatsNet(owner.GetPubKey())
	}
	params := GetChainParam_SatsNet()
	payment, err := sindexer.BTCLuckyPaymentScript(address, params)
	if err != nil {
		return nil, err
	}
	address, err = sindexer.BTCLuckyPaymentAddress(payment, params)
	if err != nil {
		return nil, err
	}
	view, err := p.btcLuckyWalletHistory(address, payment)
	if err != nil {
		return nil, err
	}
	if defaultWallet != nil {
		p.mutex.RLock()
		current := p.wallet != nil && p.wallet.GetWalletId() == *defaultWallet
		p.mutex.RUnlock()
		if !current {
			return nil, fmt.Errorf("wallet receiving address changed during BTC lucky history refresh")
		}
	}
	return view.rewards(), nil
}

func (p *IndexerClient) getBTCLuckyBlocks(address string, start, limit int) (*sindexer.BTCLuckyBlocks, error) {
	endpoint := p.GetUrl("/v3/btc/lucky/blocks")
	endpoint.Query = map[string]string{"address": address, "start": strconv.Itoa(start), "limit": strconv.Itoa(limit)}
	body, err := p.Http.SendGetRequest(endpoint)
	if err != nil {
		return nil, err
	}
	var resp btclucky.APIResponse[*sindexer.BTCLuckyBlocks]
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	if resp.Code != 0 || resp.Data == nil {
		return nil, fmt.Errorf("BTC lucky history unavailable: %s", resp.Msg)
	}
	return resp.Data, nil
}

func scanBTCLuckyPending(l1 IndexerRPCClient, tip channelChainTip, public luckyPublicChannel, maturity uint64,
	payment []byte, skip map[string]bool) ([]BTCLuckyReward, error) {
	points, err := coinbaseCandidates(l1, public.address)
	if err != nil {
		return nil, err
	}
	var rewards []BTCLuckyReward
	for _, point := range points {
		if skip[point] || !strings.HasSuffix(point, ":0") {
			continue
		}
		reward, err := inspectBTCLuckyReward(l1, point, public.script, payment)
		var malformed invalidBTCLuckyCoinbase
		if errors.Is(err, errNotBTCLuckyReward) || errors.As(err, &malformed) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("BTC lucky output %s: %w", point, err)
		}
		confirmations := tip.height - int(reward.BTCHeight) + 1
		if confirmations <= 0 || reward.Confirmations != uint64(confirmations) {
			return nil, fmt.Errorf("Bitcoin tip changed while checking BTC lucky output %s", point)
		}
		reward.Maturity = maturity
		reward.Status = "immature"
		if reward.Confirmations >= maturity {
			reward.Status = "settling"
		}
		payouts, err := sindexer.BTCLuckyPayoutOutputs(reward.Amount, reward.payment, public.core, public.bootstrap, GetChainParam_SatsNet())
		if err != nil {
			return nil, err
		}
		reward.ReceivedAmount = payouts[0].Value
		rewards = append(rewards, *reward)
	}
	return rewards, nil
}

func matchesBTCLuckyAnchor(anchor *sindexer.AscendData, reward *BTCLuckyReward) bool {
	return anchor.FundingUtxo == reward.FundingUtxo && anchor.Value == reward.Amount && anchor.AnchorTxId != "" &&
		anchor.BTCLucky != nil && anchor.BTCLucky.BlockHeight == reward.BTCHeight &&
		anchor.BTCLucky.BlockHash.String() == reward.BTCBlockHash
}

func (p *Manager) buildBTCLuckyAnchor(reward *BTCLuckyReward, public luckyPublicChannel, owner common.Wallet) (*swire.MsgTx, error) {
	blockHash, err := chainhash.NewHashFromStr(reward.BTCBlockHash)
	if err != nil {
		return nil, err
	}
	marker, err := (sindexer.BTCLuckyMetadata{Version: sindexer.BTCLuckyVersion, BlockHeight: reward.BTCHeight, BlockHash: *blockHash}).Script()
	if err != nil {
		return nil, err
	}
	output := indexer.NewTxOutput(reward.Amount)
	output.OutPointStr = reward.FundingUtxo
	ticker := p.getTickerInfo(&indexer.ASSET_PLAIN_SAT)
	tx, err := CreateAnchorTx(output, GetAssetName(ticker), ticker, public.witness, nil, nil, true)
	if err != nil {
		return nil, err
	}
	payouts, err := sindexer.BTCLuckyPayoutOutputs(reward.Amount, reward.payment, public.core, public.bootstrap, GetChainParam_SatsNet())
	if err != nil {
		return nil, err
	}
	// Keep the existing plain ASCENDING ticker, but not the private-channel
	// payout or channel-operation marker.
	tx.TxOut = append(payouts, tx.TxOut[1], swire.NewTxOut(0, nil, marker))
	_, err = signAnchorTx(tx, true, func(invoice []byte) ([]byte, error) {
		return owner.SignMessageWithIndex(invoice, 0)
	})
	if err != nil {
		return nil, err
	}
	return tx, nil
}

// ValidateBTCLuckyAnchorSource is used only by the ordinary Anchor signer. A
// marked Anchor never enters the generic signer; the Core constructs it after
// checking maturity and source facts. Private witnesses need no BTC lookup.
func (p *Manager) ValidateBTCLuckyAnchorSource(tx *swire.MsgTx, witness []byte) (*BTCLuckyReward, error) {
	if tx == nil || len(tx.TxIn) != 1 || tx.TxIn[0] == nil {
		return nil, fmt.Errorf("invalid anchor source")
	}
	marker, err := sindexer.BTCLuckyMetadataFromOutputs(tx.TxOut)
	if err != nil {
		return nil, err
	}
	if marker != nil {
		return nil, fmt.Errorf("BTC lucky reward requires automatic Core settlement")
	}
	if !IsBootstrapChannelWitness(witness) {
		return nil, nil
	}
	data, err := ParseStandardAnchorScript(tx.TxIn[0].SignatureScript)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(data.WitnessScript, witness) {
		return nil, fmt.Errorf("public Anchor witness mismatch")
	}
	script, err := sindexer.WitnessScriptHash(witness)
	if err != nil {
		return nil, err
	}
	source, vout, err := btcLuckySourceTransaction(p.GetIndexerRPCClient(), data.Utxo, nil)
	if err != nil {
		return nil, err
	}
	if vout == 0 && bytes.Equal(source.TxOut[0].PkScript, script) {
		payment, _, err := sindexer.BTCLuckyCoinbaseReward(source, script)
		if err != nil {
			return nil, err
		}
		if payment != nil {
			return nil, fmt.Errorf("BTC lucky reward requires automatic Core settlement")
		}
	}
	return nil, nil
}

func (p *Manager) pendingBTCLuckyCollateral(point string, parent *btcwire.MsgTx, vout uint32) (bool, error) {
	if vout != 0 {
		return false, nil
	}
	payment, amount, err := sindexer.BTCLuckyCoinbaseReward(parent, parent.TxOut[0].PkScript)
	if err != nil || payment == nil {
		return false, err
	}
	anchor, err := p.btcLuckyAscendData(point)
	if err != nil || anchor == nil {
		return true, err
	}
	if anchor.FundingUtxo != point || anchor.Value != amount || anchor.BTCLucky == nil || anchor.AnchorTxId == "" {
		return true, fmt.Errorf("BTC lucky collateral has no matching settlement")
	}
	address, err := GetP2WSHaddressFromScript(parent.TxOut[0].PkScript)
	if err != nil || address != anchor.Address {
		return true, fmt.Errorf("BTC lucky collateral channel does not match Anchor")
	}
	hash, err := p.GetIndexerRPCClient().GetBlockHash(int(anchor.BTCLucky.BlockHeight))
	if err != nil {
		return true, err
	}
	return hash != anchor.BTCLucky.BlockHash.String(), nil
}

func (p *Manager) excludeBTCLuckyL1Outputs(address string, excluded map[string]bool) error {
	points, err := p.l1IndexerClient.getCoinbaseCandidates(address)
	if err != nil {
		return err
	}
	script, err := GetPkScriptFromAddress(address)
	if err != nil {
		return err
	}
	l1 := p.GetIndexerRPCClient()
	for _, point := range points {
		if excluded[point] || !strings.HasSuffix(point, ":0") {
			continue
		}
		tx, vout, err := btcLuckySourceTransaction(l1, point, nil)
		if err != nil {
			return err
		}
		if !bytes.Equal(tx.TxOut[vout].PkScript, script) {
			return fmt.Errorf("public channel funding output script mismatch")
		}
		pending, err := p.pendingBTCLuckyCollateral(point, tx, vout)
		if err != nil {
			return err
		}
		if pending {
			excluded[point] = true
		}
	}
	return nil
}

// RejectPendingBTCLuckyL1Inputs gates only actual inputs spending the
// authenticated public channel script. Source records in the request are
// used only for direct lookups; the caller's map remains unchanged.
func (p *Manager) RejectPendingBTCLuckyL1Inputs(tx *btcwire.MsgTx, parents map[string]*btcwire.MsgTx, witness []byte) error {
	if !IsBootstrapChannelWitness(witness) {
		return nil
	}
	if tx == nil {
		return fmt.Errorf("missing public L1 signing transaction")
	}
	script, err := sindexer.WitnessScriptHash(witness)
	if err != nil {
		return err
	}
	l1 := p.GetIndexerRPCClient()
	for _, input := range tx.TxIn {
		if input == nil {
			return fmt.Errorf("missing public L1 signing input")
		}
		point := input.PreviousOutPoint
		if point.Index != 0 {
			// Lucky rewards are always at output zero.
			continue
		}
		parent, vout, err := btcLuckySourceTransaction(l1, point.String(), parents)
		if err != nil {
			return fmt.Errorf("inspect public L1 signing source: %w", err)
		}
		if !bytes.Equal(parent.TxOut[vout].PkScript, script) {
			continue
		}
		pending, err := p.pendingBTCLuckyCollateral(point.String(), parent, vout)
		if err != nil {
			return err
		}
		if pending {
			return fmt.Errorf("unsettled BTC lucky reward cannot enter ordinary public channel spending")
		}
	}
	return nil
}

// Keep the indexer's account-based balances and exclude only pending Lucky
// collateral from the public L1 view. Settled payouts are ordinary L2 outputs.
func (p *Manager) channelAssetSummaryWithoutLucky(address string, l2 bool) ([]*indexer.AssetInfo, error) {
	rpc := p.GetIndexerRPCClient()
	excluded := make(map[string]bool)
	if l2 {
		rpc = p.GetIndexerRPCClient_SatsNet()
	} else if err := p.excludeBTCLuckyL1Outputs(address, excluded); err != nil {
		return nil, err
	}
	summary := rpc.GetAssetSummaryWithAddress(address)
	if summary == nil {
		return nil, fmt.Errorf("can't get channel asset summary %s", address)
	}
	assets := make([]*indexer.AssetInfo, 0, len(summary.Data))
	for _, asset := range summary.Data {
		if asset != nil {
			assets = append(assets, asset.Clone())
		}
	}
	for point := range excluded {
		output, err := rpc.GetTxOutput(point)
		if err != nil {
			return nil, err
		}
		if output == nil {
			return nil, fmt.Errorf("missing Lucky output %s", point)
		}
		for _, asset := range assets {
			amount := output.GetAsset(&asset.Name)
			if asset.Name == indexer.ASSET_ALL_SAT || asset.Name == indexer.ASSET_PLAIN_SAT && !output.HasAsset() {
				amount = indexer.NewDefaultDecimal(output.Value())
			}
			remaining := asset.Amount.SubAlignPrecision(amount)
			if remaining.Sign() < 0 {
				return nil, fmt.Errorf("Lucky output exceeds channel summary for %s", asset.Name.String())
			}
			asset.Amount = *remaining
		}
	}
	return assets, nil
}

func (p *Manager) channelAssetBalanceWithoutLucky(address string, name *indexer.AssetName, l2 bool) (*Decimal, error) {
	assets, err := p.channelAssetSummaryWithoutLucky(address, l2)
	if err != nil {
		return nil, err
	}
	for _, asset := range assets {
		if asset.Name == *name {
			return asset.Amount.Clone(), nil
		}
	}
	return indexer.NewDefaultDecimal(0), nil
}
