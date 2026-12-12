package wallet

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/wire"

	indexer "github.com/sat20-labs/indexer/common"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// The admission expected below owns the current runtime channel, so
// accepted peer funding can get through its exact local context check.
// External I/O, however, must not run to decide a known layout conflict.
type stpAdmissionNoIODB struct {
	indexer.KVDB
	calls int
}

func (p *stpAdmissionNoIODB) Read([]byte) ([]byte, error) {
	p.calls++
	return nil, errors.New("unexpected admission database read")
}

func (p *stpAdmissionNoIODB) Write([]byte, []byte) error {
	p.calls++
	return errors.New("unexpected admission database write")
}

func (p *stpAdmissionNoIODB) NewAtomicWriteBatch() indexer.WriteBatch {
	p.calls++
	panic("unexpected admission database transaction")
}

type stpAdmissionNoIOIndexer struct {
	IndexerRPCClient
	calls int
}

func (p *stpAdmissionNoIOIndexer) GetTxOutput(string) (*TxOutput, error) {
	p.calls++
	return nil, errors.New("unexpected admission transaction lookup")
}

func (p *stpAdmissionNoIOIndexer) GetAscendData(utxo string) (*sindexer.AscendData, error) {
	p.calls++
	return nil, errors.New("unexpected admission ascend lookup for " + utxo)
}

func (p *stpAdmissionNoIOIndexer) BroadCastTx(*wire.MsgTx) (string, error) {
	p.calls++
	return "", errors.New("unexpected admission broadcast")
}

func TestSTPChannelAdmissionBeforeIO(t *testing.T) {
	rune := AssetName{AssetName: indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_RUNES, Type: indexer.ASSET_TYPE_FT, Ticker: "TOKEN"}}
	ticker, err := dkvs.RGB11NameTicker("RGB", strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	rgb := AssetName{AssetName: indexer.AssetName{Protocol: "rgb11", Type: indexer.ASSET_TYPE_FT, Ticker: ticker}, N: 0}
	steps := []struct {
		name string
		run  func(*Manager, *Channel, *AssetName, *TxOutput) error
	}{
		{"client splice-in", func(manager *Manager, channel *Channel, incoming *AssetName, input *TxOutput) error {
			_, _, err := manager.FunderInitSplicingInProcess(channel, &incoming.AssetName, indexer.NewDefaultDecimal(1), 1, []*TxOutput{input}, nil, nil, nil, "")
			return err
		}},
		{"client expansion", func(manager *Manager, channel *Channel, incoming *AssetName, input *TxOutput) error {
			_, _, _, err := manager.FunderInitExpandingProcess(channel, &incoming.AssetName, input.OutPointStr, "", nil)
			return err
		}},
		{"peer expansion", func(manager *Manager, channel *Channel, incoming *AssetName, input *TxOutput) error {
			resv := &SplicingReservation{}
			resv.Channel = channel
			resv.AssetName = incoming
			return manager.AllowExpand(resv, input.OutPointStr)
		}},
		{"prepare funding", func(manager *Manager, channel *Channel, incoming *AssetName, input *TxOutput) error {
			_, err := manager.PrepareSTPChannelFunding(channel, incoming, []*TxOutput{input})
			return err
		}},
		{"accept peer funding", func(manager *Manager, channel *Channel, incoming *AssetName, input *TxOutput) error {
			return manager.AcceptSTPChannelFunding(channel, incoming, []*TxOutput{input}, nil, [32]byte{1})
		}},
	}
	for _, pair := range [][2]AssetName{{rune, rgb}, {rgb, rune}} {
		t.Run(pair[0].Protocol+"-then-"+pair[1].Protocol, func(t *testing.T) {
			for _, step := range steps {
				t.Run(step.name, func(t *testing.T) {
					channel := &Channel{ChannelInDB: *NewChannelInDB()}
					channel.ChannelId, channel.Status = "active-mixed-admission", CS_READY
					carrier := indexer.NewTxOutput(1000)
					carrier.OutPointStr = strings.Repeat("11", 32) + ":0"
					carrier.Assets = indexer.TxAssets{{Name: pair[0].AssetName, Amount: *indexer.NewDefaultDecimal(1)}}
					channel.FundingUtxos[pair[0]] = []*TxOutput{carrier}
					incoming := pair[1]
					input := indexer.NewTxOutput(1000)
					input.OutPointStr = strings.Repeat("22", 32) + ":0"
					input.OutValue = *wire.NewTxOut(1000, []byte{0x51})
					input.Assets = indexer.TxAssets{{Name: incoming.AssetName, Amount: *indexer.NewDefaultDecimal(1)}}
					db := &stpAdmissionNoIODB{}
					rpc := &stpAdmissionNoIOIndexer{}
					l1 := NewIndexerRPCClientMgr()
					l1.Set(rpc)
					manager := &Manager{db: db, l1IndexerClient: l1, channelMap: map[string]*Channel{channel.ChannelId: channel}}
					channel.manager = manager
					before, err := EncodeToBytes(&channel.ChannelInDB)
					if err != nil {
						t.Fatal(err)
					}
					// Isolate each entry point so a missing admission check cannot
					// prevent the remaining entry points from being exercised.
					defer func() {
						if failure := recover(); failure != nil {
							t.Fatalf("expected admission conflict before I/O, panicked: %v", failure)
						}
					}()
					if err := step.run(manager, channel, &incoming, input); !errors.Is(err, ErrSTPAssetConflict) {
						t.Fatalf("expected admission conflict before I/O, got %v", err)
					}
					after, err := EncodeToBytes(&channel.ChannelInDB)
					if err != nil || !bytes.Equal(before, after) || len(channel.AssetFunding) != 0 ||
						channel.AssetEntropy != ([32]byte{}) || channel.ResvId != 0 {
						t.Fatal("rejected admission changed channel state")
					}
					if db.calls != 0 || rpc.calls != 0 {
						t.Fatalf("layout admission accessed DB %d or L1 endpoint %d times", db.calls, rpc.calls)
					}
				})
			}
		})
	}
}

func TestSTPChannelAdmissionRejectsMissingContext(t *testing.T) {
	asset := &AssetName{AssetName: indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_RUNES, Type: indexer.ASSET_TYPE_FT, Ticker: "TOKEN"}}
	var manager *Manager
	for _, test := range []struct {
		name string
		run  func() error
		want string
	}{
		{"client splice-in missing channel", func() error {
			_, _, err := manager.FunderInitSplicingInProcess(nil, &asset.AssetName, indexer.NewDefaultDecimal(1), 1, nil, nil, nil, nil, "")
			return err
		}, "missing STP channel"},
		{"client splice-in missing asset", func() error {
			_, _, err := manager.FunderInitSplicingInProcess(&Channel{}, nil, indexer.NewDefaultDecimal(1), 1, nil, nil, nil, nil, "")
			return err
		}, "nil STP asset"},
		{"peer expansion missing channel", func() error {
			resv := &SplicingReservation{}
			resv.AssetName = asset
			return manager.AllowExpand(resv, "unused:0")
		}, "missing STP channel"},
		{"peer expansion missing asset", func() error {
			resv := &SplicingReservation{}
			resv.Channel = &Channel{}
			return manager.AllowExpand(resv, "unused:0")
		}, "missing channel expansion context"},
		{"prepare funding missing channel", func() error {
			_, err := manager.PrepareSTPChannelFunding(nil, asset, nil)
			return err
		}, "missing channel funding context"},
		{"prepare funding missing asset", func() error {
			_, err := manager.PrepareSTPChannelFunding(&Channel{}, nil, nil)
			return err
		}, "missing channel funding context"},
		{"accept peer funding missing channel", func() error {
			return manager.AcceptSTPChannelFunding(nil, asset, nil, nil, [32]byte{})
		}, "missing channel funding context"},
		{"accept peer funding missing asset", func() error {
			return manager.AcceptSTPChannelFunding(&Channel{}, nil, nil, nil, [32]byte{})
		}, "missing channel funding context"},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer func() {
				if failure := recover(); failure != nil {
					t.Fatalf("missing context must be rejected before I/O, panicked: %v", failure)
				}
			}()
			if err := test.run(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected context error containing %q, got %v", test.want, err)
			}
		})
	}
}
