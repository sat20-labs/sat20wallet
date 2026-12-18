package wallet

import "testing"

func TestRGB11ConflictCandidateReconfirmationResult(t *testing.T) {
	f := newRGB11ChainConflict(t, false)
	result, err := f.reorg()
	if err != nil || result == nil || result.Settled != 1 || result.Conflicted != 0 {
		t.Fatalf("committed reconfirmation result=%+v err=%v", result, err)
	}
}
