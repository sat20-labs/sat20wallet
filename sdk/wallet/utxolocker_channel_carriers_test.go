package wallet

import (
	"errors"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

func TestSTPTypedChannelClaimsTrackOnlyActualFundingAndAtomicOwners(t *testing.T) {
	database := &failProtectedInputFlushDB{memoryKVDB: newMemoryKVDB()}
	writer := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	reader := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	manager := &Manager{db: database, utxoLockerL1: writer}
	const protocol = "rgb11"
	channel := &Channel{ChannelInDB: *NewChannelInDB()}
	channel.ChannelId, channel.FundingTime = "typed-funding-test", 88
	carrierPoint, feePoint := wire.OutPoint{Index: 8}, wire.OutPoint{Index: 9}
	carrier, fee := carrierPoint.String(), feePoint.String()
	private := AssetName{AssetName: indexer.AssetName{Protocol: protocol, Type: indexer.ASSET_TYPE_FT, Ticker: "asset@abcd"}}
	output := indexer.NewTxOutput(330)
	output.OutPointStr = carrier
	channel.FundingUtxos[private] = []*TxOutput{output}
	// A signed funding parent can mention the same point without counting it
	// twice, and white fee inputs are ordinary reservations, never carriers.
	parent := wire.NewMsgTx(2)
	parent.AddTxIn(wire.NewTxIn(&carrierPoint, nil, nil))
	parent.AddTxIn(wire.NewTxIn(&feePoint, nil, nil))
	channel.FundingParents = []*wire.MsgTx{parent}
	claims := collectSTPChannelInputClaims(&channel.ChannelInDB)
	mainKey, preparedKey := GetChannelKey(channel.ChannelId), string(stpPreparedRecoveryKey(channel))
	save := func(key string) error {
		return putSTPChannelOwnedRecord(database, writer, []byte(key), []byte("durable channel authorization"), claims)
	}
	read := func(locker *UtxoLocker, point string) (string, []string) {
		t.Helper()
		locker.mutex.Lock()
		defer locker.mutex.Unlock()
		if err := locker.reload(); err != nil {
			t.Fatal(err)
		}
		return locker.requiredInputProofProtocol(point), locker.activeChannelCarrierOwners(point, protocol)
	}
	database.fail = true
	if err := save(mainKey); err == nil {
		t.Fatal("failed channel commit published carrier custody")
	}
	if actual, owners := read(writer, carrier); actual != "" || len(owners) != 0 || writer.IsLocked(carrier) {
		t.Fatal("failed atomic write changed in-memory carrier index")
	}
	if _, err := database.Read([]byte(mainKey)); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("failed atomic write persisted the channel: %v", err)
	}
	database.fail = false
	if err := save(mainKey); err != nil {
		t.Fatal(err)
	}
	if actual, owners := read(reader, carrier); actual != protocol || !reflect.DeepEqual(owners, []string{mainKey}) {
		t.Fatalf("cold/cross-context typed ownership not exact: %q, %v", actual, owners)
	}
	if actual, owners := read(reader, fee); actual != "" || len(owners) != 0 || !reader.IsLocked(fee) {
		t.Fatal("signed white fee lost ordinary protection or became a private carrier")
	}
	if err := manager.CheckSTPBaseInputs([]string{carrier}); err == nil {
		t.Fatal("explicit ordinary input accepted a known channel carrier")
	}
	if err := manager.CheckSTPBaseInputs([]string{fee}); err != nil {
		t.Fatalf("an ordinary fee was forced through a private proof: %v", err)
	}
	if err := save(preparedKey); err != nil {
		t.Fatal(err)
	}
	if err := manager.DeleteChannelInDB(channel.ChannelId); err != nil {
		t.Fatal(err)
	}
	if actual, owners := read(reader, carrier); actual != protocol || !reflect.DeepEqual(owners, []string{preparedKey}) {
		t.Fatalf("removing the main owner erased or misbound an independent prepared owner: %q, %v", actual, owners)
	}
	spend := wire.NewMsgTx(2)
	spend.AddTxIn(wire.NewTxIn(&carrierPoint, nil, nil))
	if _, err := writer.checkBitcoinBlock([]*btcutil.Tx{btcutil.NewTx(spend)}, 9); err != nil {
		t.Fatal(err)
	}
	if actual, owners := read(reader, carrier); actual != "" || len(owners) != 0 {
		t.Fatal("confirmed spend still exposed active channel carrier custody")
	}
	if spent, unavailable := reader.l1InputState(carrier); !spent || !unavailable || !reader.IsLocked(carrier) {
		t.Fatalf("confirmed-spent carrier became available to stale coin selection: spent=%t unavailable=%t", spent, unavailable)
	}
	if err := writer.rewindConfirmedInputs(8); err != nil {
		t.Fatal(err)
	}
	if actual, owners := read(reader, carrier); actual != protocol || !reflect.DeepEqual(owners, []string{preparedKey}) {
		t.Fatal("reorg did not restore the exact durable carrier owner")
	}
	batch, err := NewAtomicWriteBatch(database)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close()
	if err := batch.Delete([]byte(preparedKey)); err != nil {
		t.Fatal(err)
	}
	if err := batch.Put([]byte(mainKey), []byte("terminal channel snapshot")); err != nil {
		t.Fatal(err)
	}
	if err := manager.flushChannelInputClaims(batch, mainKey, nil, preparedKey); err != nil {
		t.Fatal(err)
	}
	if actual, owners := read(reader, carrier); actual != "" || len(owners) != 0 || reader.IsLocked(carrier) || reader.IsLocked(fee) {
		t.Fatal("retiring the last prepared owner left stale protection")
	}
}
