package wallet

import (
	"bytes"
	"encoding/json"
	"testing"

	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

func TestLegacySTPRecoveryWire(t *testing.T) {
	prev := [][][][]byte{{{{1}}}}
	sweep := [][][]byte{{{2}}}
	for _, partial := range []struct {
		value    any
		expected []byte
	}{
		{&wwire.CommitSigInfo{CommitOtherPrevTxSig: prev, CommitOtherTxSig: sweep},
			[]byte(`"commitOtherPrevTxSig":[[["AQ=="]]],"commitOtherTxSig":[["Ag=="]]`)},
		{&wwire.LockCommitSigAndRevokeResp{RecoveryOnly: true, CommitOtherPrevTxSig: prev, CommitOtherTxSig: sweep},
			[]byte(`"commitOtherPrevTxSig":[[["AQ=="]]],"commitOtherTxSig":[["Ag=="]]`)},
		{&wwire.RevokeAndAck{Revocation: [32]byte{1}}, []byte(`"revocation":[1,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0]`)},
	} {
		raw, err := json.Marshal(partial.value)
		if err != nil || !bytes.Contains(raw, partial.expected) || bytes.Contains(raw, []byte("auxiliaryRecovery")) ||
			bytes.Contains(raw, []byte("otherTxs")) || bytes.Contains(raw, []byte("rgbRecoveryTxs")) ||
			bytes.Contains(raw, []byte("commitRGBRecovery")) {
			t.Fatalf("invalid signed envelope: %s / %v", raw, err)
		}
	}
	req := &wwire.CommitSigInfo{RecoveryOnly: true, RecoveryCommitTxID: "test",
		CommitOtherPrevTxSig: prev, CommitPrevTxSig: [][][]byte{{{1}}}}
	if ValidateRecoveryOnly(req) == nil {
		t.Fatal("parent predecessor authorization escaped the dependent signature group")
	}
}
