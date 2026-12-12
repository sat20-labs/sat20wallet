package wallet

import (
	"context"

	"encoding/json"
	"errors"
	"github.com/btcsuite/btcd/chaincfg"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"strings"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/stretchr/testify/require"
)

type rgb11IssueIndexerProbe struct {
	*rgb11FlowIndexer
	calls  *[]string
	before func()
	fail   error
}

func (p *rgb11IssueIndexerProbe) GetUtxoListWithTicker(address string, asset *indexer.AssetName) []*indexerwire.TxOutputInfo {
	*p.calls = append(*p.calls, "white list")
	return p.rgb11FlowIndexer.GetUtxoListWithTicker(address, asset)
}

func (p *rgb11IssueIndexerProbe) GetTxOutput(point string) (*TxOutput, error) {
	*p.calls = append(*p.calls, "txout")
	if p.before != nil {
		p.before()
	}
	if p.fail != nil {
		return nil, p.fail
	}
	return p.rgb11FlowIndexer.GetTxOutput(point)
}

type rgb11IssueNameProbe struct {
	*rgb11MemoryDKVSHTTP
	calls *[]string
}

func (p *rgb11IssueNameProbe) SendDKVSPostContext(ctx context.Context, path string, body []byte) ([]byte, error) {
	var req struct{ Prefix string }
	if path == "/v3/dkvs/prefixes/read" && json.Unmarshal(body, &req) == nil &&
		strings.HasPrefix(req.Prefix, "/contract/rgb11-name/") {
		*p.calls = append(*p.calls, "name")
	}
	return p.rgb11MemoryDKVSHTTP.SendDKVSPostContext(ctx, path, body)
}

func TestRGB11IssueUsesThreeQueries(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr string
		confirmed     bool
		mutate        string
	}{
		{name: "mempool"},
		{name: "confirmed", confirmed: true},
		{name: "concurrent-claim", confirmed: true, mutate: "claim"},
		{name: "concurrent-protected-spend", confirmed: true, mutate: "protected-spent"},
		{name: "spent", wantErr: "spent"},
		{name: "value-changed", wantErr: "changed or is not plain", mutate: "value"},
		{name: "locked", wantErr: "already reserved", mutate: "lock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRGB11NamingIssueFixture(t)
			var calls []string
			probe := &rgb11IssueIndexerProbe{rgb11FlowIndexer: f.rpc, calls: &calls}
			if tc.name == "spent" {
				probe.fail = errors.New("utxo is spent")
			}
			if tc.confirmed {
				f.rpc.outputs[f.outpoint].UtxoId = indexer.ToUtxoId(10, 1, 0)
			} else {
				f.rpc.outputs[f.outpoint].UtxoId = indexer.INVALID_ID
			}
			switch tc.mutate {
			case "value":
				probe.before = func() { f.rpc.outputs[f.outpoint].OutValue.Value++ }
			case "lock":
				probe.before = func() {
					require.NoError(t, f.manager.utxoLockerL1.TryReserve([]string{f.outpoint}, "other", "other-owner"))
				}
			case "claim", "protected-spent":
				probe.before = func() {
					locker := f.manager.utxoLockerL1
					require.NoError(t, locker.putWithProtectedInputs([]byte("issue-fixture-foreign"), []byte("existing owner"), map[string]struct{}{f.outpoint: {}}))
					if tc.mutate == "protected-spent" {
						locker.mutex.Lock()
						err := locker.persistProtectedSpendsLocked(map[string]int64{f.outpoint: 10})
						locker.mutex.Unlock()
						require.NoError(t, err)
					}
				}
			}
			f.manager.l1IndexerClient = NewIndexerRPCClientMgr()
			f.manager.l1IndexerClient.Set(probe)
			f.manager.SetDKVSHttpClient(&rgb11IssueNameProbe{rgb11MemoryDKVSHTTP: f.remote, calls: &calls})
			// Run the same inner entry used by the public managed operation,
			// without the separate account backup session readiness checks.
			f.manager.rgbManager.evidence = nil
			issued, err := f.manager.rgbManager.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
				Schema: "NIA", Ticker: "TIMED", Name: "Issue evidence test",
				Amounts: []uint64{100}, MinConfirmations: 6,
			})
			require.Equal(t, []string{"white list", "name", "txout"}, calls)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, issued)
				_, err = f.manager.rgbManager.projectionStore.LoadOutput(f.outpoint)
				require.ErrorIs(t, err, indexer.ErrKeyNotFound)
				if tc.mutate == "lock" {
					require.Equal(t, "other-owner", f.manager.utxoLockerL1.GetLockedUtxoList()[f.outpoint].ReservationID)
				} else {
					require.False(t, f.manager.utxoLockerL1.IsLocked(f.outpoint))
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, issued.Projected)
			require.Equal(t, []string{f.outpoint}, issued.OutPoints)
			proof, err := f.manager.rgbManager.projectionStore.LoadProof(f.outpoint, issued.AssetName)
			require.NoError(t, err)
			lock := f.manager.utxoLockerL1.GetLockedUtxoList()[f.outpoint]
			require.NotNil(t, lock)
			if tc.confirmed {
				require.Equal(t, int64(1), proof.Confirmations)
				require.Equal(t, sdkcommon.UtxoLockRGB, lock.Reason)
				if tc.mutate == "claim" || tc.mutate == "protected-spent" {
					require.Zero(t, lock.Value, "the face value must not change an independently claimed or consumed input")
				} else {
					require.Equal(t, f.rpc.outputs[f.outpoint].Value(), lock.Value)
				}
			} else {
				require.Zero(t, lock.Value)
				require.Zero(t, proof.Confirmations)
				require.Equal(t, sdkcommon.UtxoLockRGBPending, lock.Reason)
			}
		})
	}
}

func TestRGB11IssueRejectsDuplicateBaseTicker(t *testing.T) {
	previous := indexer.CHAIN
	indexer.CHAIN = "testnet"
	t.Cleanup(func() { indexer.CHAIN = previous })
	for _, tc := range []struct {
		name    string
		seq     uint64
		wantErr bool
	}{
		{name: "local", wantErr: true},
		{name: "registered-other-suffix", seq: dkvs.RGB11NameProofSeq, wantErr: true},
		{name: "claim-only", seq: dkvs.RGB11NameClaimSeq},
		{name: "similar-shorter-ticker", seq: dkvs.RGB11NameProofSeq},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRGB11NamingIssueFixture(t)
			var calls []string
			f.manager.l1IndexerClient = NewIndexerRPCClientMgr()
			f.manager.l1IndexerClient.Set(&rgb11IssueIndexerProbe{rgb11FlowIndexer: f.rpc, calls: &calls})
			f.manager.SetDKVSHttpClient(&rgb11IssueNameProbe{rgb11MemoryDKVSHTTP: f.remote, calls: &calls})
			id := strings.Repeat("a", 64)
			if tc.name == "local" {
				asset := indexer.AssetName{Protocol: "rgb11", Ticker: "timed@aaaa"}
				require.NoError(t, f.manager.db.Write(rgb11TickerBindingKey(asset), []byte(id)))
			} else {
				base := "timed"
				if tc.name == "similar-shorter-ticker" {
					base = "time"
				}
				short, err := dkvs.RGB11NameTicker(base, id)
				require.NoError(t, err)
				key, err := dkvs.RGB11NameKey(short)
				require.NoError(t, err)
				value, err := dkvs.RGB11NameValue(id)
				require.NoError(t, err)
				signer := NewInternalWalletWithMnemonic(testCoreMnemonic, "", &chaincfg.TestNet4Params)
				record, err := NewDKVSSignedRecord(signer, key, value, dkvs.RecordOptions{Seq: tc.seq, IssueHeight: 1})
				require.NoError(t, err)
				f.remote.mu.Lock()
				f.remote.records[key] = record
				f.remote.mu.Unlock()
			}
			issued, err := f.manager.rgbManager.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
				Schema: "NIA", Ticker: "TIMED", Name: "Duplicate test", Amounts: []uint64{10},
			})
			if tc.wantErr {
				require.ErrorIs(t, err, ErrRGB11TickerAlreadyExists)
				require.Nil(t, issued)
				_, err := f.manager.rgbManager.projectionStore.LoadOutput(f.outpoint)
				require.ErrorIs(t, err, indexer.ErrKeyNotFound)
				if tc.name == "local" {
					require.Empty(t, calls)
				} else {
					require.Equal(t, []string{"white list", "name"}, calls)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, issued.Projected)
			require.Equal(t, []string{"white list", "name", "txout"}, calls)
		})
	}
}
