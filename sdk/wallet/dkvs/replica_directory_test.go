package dkvs

import (
	"testing"

	indexerdb "github.com/sat20-labs/indexer/indexer/db"
	"github.com/sat20-labs/satoshinet/btcec"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

func TestListSubscriptionRecordsUnderOnlyDecodesRequestedDirectory(t *testing.T) {
	database := indexerdb.NewKVDB(t.TempDir())
	if database == nil {
		t.Fatal("NewKVDB returned nil")
	}
	defer database.Close()
	const namespace = "mailbox-prefix"
	recipient, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	sender, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := dkvsindexer.AccountID(recipient.PubKey().SerializeCompressed())
	from := dkvsindexer.AccountID(sender.PubKey().SerializeCompressed())
	dir := "/mail/" + to + "/msg"
	for _, id := range []string{"b", "a"} {
		key, err := dkvsindexer.MailMsgKey(to, from, id)
		if err != nil {
			t.Fatal(err)
		}
		record := &dkvsindexer.Record{Version: dkvsindexer.Version, Key: key, Value: []byte("fixture"), Seq: 1, IssueHeight: 1}
		encoded, err := dkvsindexer.MarshalRecord(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.Write(dkvsSubscriptionRecordKey(namespace, key), encoded); err != nil {
			t.Fatal(err)
		}
	}
	// An unrelated row or a lexical sibling must not even be decoded.
	for _, key := range []string{"/personal/" + to + "/account/state", dir + "-other/row", dir} {
		if err := database.Write(dkvsSubscriptionRecordKey(namespace, key), []byte{0}); err != nil {
			t.Fatal(err)
		}
	}
	store := NewReplicaStore(database)
	records, err := store.ListSubscriptionRecordsUnder(namespace, dir)
	if err != nil || len(records) != 2 {
		t.Fatalf("scoped records=%d err=%v", len(records), err)
	}
	if records[0].Key >= records[1].Key {
		t.Fatal("mailbox records are not in key order")
	}
	if _, err := store.ListSubscriptionRecords(namespace); err == nil {
		t.Fatal("unscoped read must detect the malformed row")
	}
}
