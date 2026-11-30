package wallet

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/stretchr/testify/require"
)

type luckyHistoryProbe struct {
	*luckySettlementRPC
	pages        []int
	anchorReads  int
	orphanAnchor string
	unavailable  bool
	onPage       func()
	onAnchor     func()
}

func (p *luckyHistoryProbe) GetBestHeight() int64 {
	if p.unavailable {
		return -1
	}
	return p.luckySettlementRPC.GetBestHeight()
}

func (p *luckyHistoryProbe) getBTCLuckyBlocks(address string, start, limit int) (*sindexer.BTCLuckyBlocks, error) {
	p.pages = append(p.pages, start)
	if p.onPage != nil {
		p.onPage()
	}
	return p.luckySettlementRPC.getBTCLuckyBlocks(address, start, limit)
}

func (p *luckyHistoryProbe) GetTxInfo(txID string) (*indexerwire.TxSimpleInfo, error) {
	p.anchorReads++
	if p.onAnchor != nil {
		p.onAnchor()
	}
	if txID != p.orphanAnchor {
		for _, row := range p.history {
			if row.AnchorTxID == txID && row.L2Height <= p.height {
				return &indexerwire.TxSimpleInfo{TxID: txID, BlockHeight: int64(row.L2Height), Confirmations: uint64(p.height - row.L2Height + 1)}, nil
			}
		}
	}
	return nil, fmt.Errorf("transaction not on the current SatoshiNet branch")
}

func luckyHistoryRow(address string, height, id int) sindexer.BTCLuckyBlock {
	return sindexer.BTCLuckyBlock{RewardAddress: address, L2Height: height, BTCHeight: uint32(id),
		FundingUtxo: fmt.Sprintf("%064x:0", id), AnchorTxID: fmt.Sprintf("%064x", id+5000),
		RewardSats: 200, MinerRewardSats: 170}
}

func luckyHistoryFixture(t *testing.T) (*Manager, *luckySettlementBitcoinRPC, *luckyHistoryProbe, string) {
	t.Helper()
	p, _, l1, l2, address := luckySettlementFixture(t)
	rpc := &luckyHistoryProbe{luckySettlementRPC: l2}
	p.l2IndexerClient.active = rpc
	return p, l1, rpc, address
}

func TestBTCLuckyWalletHistoryContinuesAtCheckpoint(t *testing.T) {
	p, l1, l2, address := luckyHistoryFixture(t)
	l1.spent = true
	l2.height = 300
	for i := 210; i > 0; i-- {
		l2.history = append(l2.history, luckyHistoryRow(address, i, i))
	}
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 210)
	require.Equal(t, []int{0, 100, 200}, l2.pages)
	require.Equal(t, 210, l2.anchorReads, "cold alignment verifies each history Anchor once")
	require.Equal(t, 1, l1.reads)

	original := rewards[0].AnchorTxID
	rewards[0].AnchorTxID = "client must not mutate cache"
	rewards, err = p.GetBTCLuckyRewardsForAddress(strings.ToUpper(address))
	require.NoError(t, err)
	require.Equal(t, original, rewards[0].AnchorTxID)
	require.Len(t, l2.pages, 3, "same actual L2 tip has no history reads, even with alternate address spelling")
	require.Equal(t, 1, l1.reads)

	l2.height++
	l2.history = append([]sindexer.BTCLuckyBlock{luckyHistoryRow(address, l2.height, 212), luckyHistoryRow(address, l2.height, 211)}, l2.history...)
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 212)
	require.Equal(t, []int{0, 100, 200, 0}, l2.pages, "stops on the first page reaching the previous checkpoint")
	require.Equal(t, 212, l2.anchorReads, "only the two new credits require live Anchor status")
	require.Equal(t, 1, l1.reads, "a normal L2-only change must not reread Bitcoin pending inputs")

	l1.height, l1.confirmations = 2, 2
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 212)
	require.Len(t, l2.pages, 4, "Bitcoin-only changes must not reload confirmed L2 history")
	require.Equal(t, 2, l1.reads)
	require.Equal(t, int32(1), l1.infoReads.Load())
}

func TestBTCLuckyWalletHistoryRejectsStaleViewsAfterL2ReplaceAndRewind(t *testing.T) {
	p, l1, l2, address := luckyHistoryFixture(t)
	old := luckyHistoryRow(address, l2.height, 2)
	old.FundingUtxo = l1.output.OutPointStr
	l2.history = []sindexer.BTCLuckyBlock{old}
	l2.orphanAnchor = old.AnchorTxID
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.ErrorContains(t, err, "not on the current SatoshiNet branch")
	require.Nil(t, rewards, "cold start must not cache a stale old-branch credit at equal height")
	l2.orphanAnchor = ""
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1)
	require.Equal(t, "settled", rewards[0].Status)
	require.Zero(t, l1.proofReads, "confirmed funding is not read again to assemble pending")

	l2.hashes[l2.height] = luckyTestBlockHash(nil, 521)
	l2.orphanAnchor = old.AnchorTxID
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.ErrorContains(t, err, "not on the current SatoshiNet branch")
	require.Nil(t, rewards, "an equal indexed height must not make an orphaned cached row fresh")

	l2.history = nil
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1)
	require.Equal(t, "immature", rewards[0].Status, "the orphaned credit is pending again on its unchanged BTC branch")
	require.Empty(t, rewards[0].AnchorTxID)
	require.Equal(t, 1, l1.proofReads)
	newAtFork := luckyHistoryRow(address, l2.height, 4)
	l2.history = []sindexer.BTCLuckyBlock{newAtFork}
	prevCalls := len(l2.pages)
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1, "a known fork's empty view isn't reread immediately")
	require.Len(t, l2.pages, prevCalls)
	p.btcLuckyHistory.entries[0].emptyForkReadAt = time.Now().Add(-time.Second)
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Equal(t, newAtFork.AnchorTxID, rewards[0].AnchorTxID)
	require.Len(t, l2.pages, prevCalls+1, "one bounded reread of an empty fork can observe the aligned projection")
	require.Equal(t, 1, l1.proofReads, "delayed L2 alignment must not reread unchanged BTC data")
	_, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, l2.pages, prevCalls+1, "only one additional read on the same fork tip")
	prevCalls = len(l2.pages)

	l2.height--
	l2.history = []sindexer.BTCLuckyBlock{luckyHistoryRow(address, l2.height, 3)}
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Equal(t, prevCalls+1, len(l2.pages), "rewind requires realignment, not an incremental merge")
	require.Equal(t, l2.history[0].AnchorTxID, rewards[0].AnchorTxID)
	for _, reward := range rewards {
		require.NotEqual(t, old.AnchorTxID, reward.AnchorTxID)
	}
	l2.unavailable = true
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.Error(t, err)
	require.Nil(t, rewards, "L2 unavailable is not a fresh successful refresh")
}

func TestBTCLuckyWalletHistoryRealignsWhenContinuationCountDisagrees(t *testing.T) {
	p, l1, l2, address := luckyHistoryFixture(t)
	l1.spent = true
	ancestor := luckyHistoryRow(address, l2.height-1, 6)
	l2.history = []sindexer.BTCLuckyBlock{ancestor}
	_, err := p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	// The old credit is still valid on a replacement at the same height,
	// but the indexer's briefly stale page omitted another valid credit.
	l2.hashes[l2.height] = luckyTestBlockHash(nil, 888)
	_, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	l2.history = append([]sindexer.BTCLuckyBlock{luckyHistoryRow(address, l2.height, 7)}, ancestor)
	l2.height++
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 2)
	require.Equal(t, []int{0, 0, 0, 0}, l2.pages, "one incremental read then one full repair on disagreement")
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 2)
	require.Len(t, l2.pages, 4, "continued same tip uses the repaired checkpoint")
}

func TestBTCLuckyWalletHistoryRejectsOrphanedDeltaAboveCommonCheckpoint(t *testing.T) {
	p, l1, l2, address := luckyHistoryFixture(t)
	l1.spent = true
	ancestor := luckyHistoryRow(address, l2.height, 12)
	l2.history = []sindexer.BTCLuckyBlock{ancestor}
	_, err := p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Equal(t, 1, l2.anchorReads)
	l2.height++
	stale := luckyHistoryRow(address, l2.height, 13)
	l2.history = append([]sindexer.BTCLuckyBlock{stale}, ancestor)
	l2.orphanAnchor = stale.AnchorTxID
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.ErrorContains(t, err, "not on the current SatoshiNet branch")
	require.Nil(t, rewards, "a shared checkpoint and matching totals do not authenticate a new credit")
	require.Equal(t, 2, l2.anchorReads, "previously proven ancestor was not queried again")
	current := luckyHistoryRow(address, l2.height, 14)
	l2.history[0], l2.orphanAnchor = current, ""
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 2)
	require.Equal(t, current.AnchorTxID, rewards[0].AnchorTxID)
	require.Equal(t, ancestor.AnchorTxID, rewards[1].AnchorTxID)
	require.Equal(t, 3, l2.anchorReads)
}

func TestBTCLuckyWalletHistoryAcceptsHarmlessForwardProgressDuringFullRead(t *testing.T) {
	p, l1, l2, address := luckyHistoryFixture(t)
	l1.spent = true
	l2.history = []sindexer.BTCLuckyBlock{luckyHistoryRow(address, l2.height, 7)}
	pinnedHeight := l2.height
	l2.onAnchor = func() { l2.height++ }
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1)
	require.Equal(t, pinnedHeight, p.btcLuckyHistory.entries[0].tip.height)
	require.Equal(t, 1, l2.anchorReads)
	_, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Equal(t, 1, l2.anchorReads, "the next canonical tip should reuse the prior Anchor proof")
}

func TestBTCLuckyWalletHistoryDoesNotDependOnBitcoin(t *testing.T) {
	p, l1, l2, address := luckyHistoryFixture(t)
	l2.history = []sindexer.BTCLuckyBlock{luckyHistoryRow(address, l2.height, 5)}
	l1.infoUnavailable.Store(true)
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1, "cold SatoshiNet history is visible even when Bitcoin cannot initialize")
	require.Equal(t, "settled", rewards[0].Status)

	l1.infoUnavailable.Store(false)
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 2, "Bitcoin pending data can recover independently")
	require.Equal(t, "immature", rewards[1].Status)
	require.Equal(t, []int{0}, l2.pages)

	l1.tipErr = fmt.Errorf("Bitcoin network unreachable")
	l2.height++
	l2.history = append([]sindexer.BTCLuckyBlock{luckyHistoryRow(address, l2.height, 6)}, l2.history...)
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 2, "L1 tip error cannot hide new L2 progress or publish stale pending data")
	require.Equal(t, l2.history[0].AnchorTxID, rewards[0].AnchorTxID)
	for _, reward := range rewards {
		require.Equal(t, "settled", reward.Status)
	}
}

func TestBTCLuckyWalletHistorySkipsOnlyMalformedCoinbaseCandidates(t *testing.T) {
	p, public, l1, _, address := luckySettlementFixture(t)
	minerScript, err := sindexer.BTCLuckyPaymentScript(address, GetChainParam_SatsNet())
	require.NoError(t, err)
	malformed, err := btcscript.NewScriptBuilder().AddInt64(1).AddData([]byte("satoshinet")).
		AddData(make([]byte, 7)).AddData(minerScript).Script()
	require.NoError(t, err)
	coinbase := btcwire.NewMsgTx(2)
	coinbase.AddTxIn(btcwire.NewTxIn(&btcwire.OutPoint{Index: ^uint32(0)}, malformed, nil))
	coinbase.AddTxOut(btcwire.NewTxOut(1000, public.script))
	bad := indexer.GenerateTxOutput(coinbase, 0)
	badRaw, err := EncodeMsgTx(coinbase)
	require.NoError(t, err)
	l1.outputs = map[string]*TxOutput{bad.OutPointStr: bad, l1.output.OutPointStr: l1.output}
	l1.rawByID = map[string]string{coinbase.TxID(): badRaw, l1.output.OutPoint().Hash.String(): l1.raw}
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1)
	require.Equal(t, l1.output.OutPointStr, rewards[0].FundingUtxo)
	l1.height++
	l1.confirmations++
	l1.rawErr = fmt.Errorf("temporary source read failure")
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.ErrorContains(t, err, "temporary source read failure")
	require.Nil(t, rewards)
}

func TestBTCLuckyWalletHistoryIsIsolatedByReceivingAddressAndSource(t *testing.T) {
	p, l1, first, address := luckyHistoryFixture(t)
	l1.spent = true
	first.history = []sindexer.BTCLuckyBlock{luckyHistoryRow(address, first.height, 10)}
	otherKey, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{44}, 32))
	other := PublicKeyToP2TRAddress_SatsNet(otherKey.PubKey())
	first.history = append(first.history, luckyHistoryRow(other, first.height, 11))
	for _, target := range []string{address, other, address} {
		rewards, err := p.GetBTCLuckyRewardsForAddress(target)
		require.NoError(t, err)
		require.Len(t, rewards, 1)
		require.Equal(t, target, rewards[0].ReceivingAddress)
	}
	require.Equal(t, []int{0, 0}, first.pages)

	second := &luckyHistoryProbe{luckySettlementRPC: &luckySettlementRPC{height: first.height,
		history: []sindexer.BTCLuckyBlock{luckyHistoryRow(address, first.height, 12)}}}
	second.orphanAnchor = second.history[0].AnchorTxID
	// Force a provider switch during an otherwise valid network response.
	first.height++
	first.onPage = func() { p.l2IndexerClient.active = second }
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.ErrorContains(t, err, "source changed")
	require.Nil(t, rewards)
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.ErrorContains(t, err, "not on the current SatoshiNet branch", "first read after switching also needs live membership")
	require.Nil(t, rewards)
	second.orphanAnchor = ""
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1)
	require.Equal(t, second.history[0].AnchorTxID, rewards[0].AnchorTxID)
}
