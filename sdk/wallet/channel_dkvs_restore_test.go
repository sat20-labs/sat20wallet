package wallet

import (
	"bytes"
	"errors"
	"testing"
)

func TestDKVSRestoreDoesNotDiscardExistingChannelOnFailure(t *testing.T) {
	p, current := newSignedChannelSyncState(t, &channelHeartbeatTestClient{})
	db := p.db
	key := []byte(GetChannelKey(current.ChannelId))
	before, err := db.Read(key)
	if err != nil {
		t.Fatal(err)
	}
	// Installation receives a detached, authenticated snapshot. Channel.Clone
	// is a fee-estimation copy and does not retain commitments or Merkle roots.
	var snapshot ChannelInDB
	if err := DecodeFromBytes(before, &snapshot); err != nil {
		t.Fatal(err)
	}
	if !snapshot.CheckData() || !equalSTPCommitmentPackage(snapshot.LocalCommitment, current.LocalCommitment) ||
		!equalSTPCommitmentPackage(snapshot.RemoteCommitment, current.RemoteCommitment) {
		t.Fatal("valid signed channel snapshot was not restored exactly")
	}
	owner := current.LocalWallet()
	candidate := newPeerSnapshotChannel(&snapshot, p, owner.Clone())
	oldHeight := current.CommitHeight
	candidate.CommitHeight++
	assertUnchanged := func() {
		t.Helper()
		after, err := db.Read(key)
		if err != nil || !bytes.Equal(after, before) || p.GetChannel(current.ChannelId) != current || current.CommitHeight != oldHeight {
			t.Fatalf("failed restore lost or changed the live/durable channel: %v", err)
		}
	}
	if _, err := p.installDKVSChannel(candidate, current, owner, []byte("old generation")); err == nil {
		t.Fatal("a stale baseline replaced current channel")
	}
	assertUnchanged()
	failed := errors.New("channel backup write failure")
	p.db = &channelWriteFailDB{KVDB: db, err: failed}
	if _, err := p.installDKVSChannel(candidate, current, owner, before); !errors.Is(err, failed) {
		t.Fatalf("write failure: %v", err)
	}
	assertUnchanged()
	p.db = db
	remoteKey := stpCommitmentKey(current, "remote")
	if err := db.Write(remoteKey, []byte("damaged current remote authorization")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.installDKVSChannel(candidate, current, owner, before); !errors.Is(err, errInvalidSTPReadyJournal) {
		t.Fatalf("newer backup ignored the previous generation's remote recovery damage: %v", err)
	}
	assertUnchanged()
	if err := p.replaceChannelFromPeer(candidate, owner); !errors.Is(err, errInvalidSTPReadyJournal) {
		t.Fatalf("same-generation peer update buried damaged remote recovery: %v", err)
	}
	assertUnchanged()
	candidate.CommitHeight = oldHeight - 1
	if _, err := p.installDKVSChannel(candidate, current, owner, before); err == nil {
		t.Fatal("old backup rolled back a current commitment")
	}
	assertUnchanged()
}
