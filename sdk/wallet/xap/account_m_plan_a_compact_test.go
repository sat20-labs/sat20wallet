//go:build xap_m_account_research && xap_m_compact && (darwin || linux)

package xap_test

import (
	"io"
	"sync"
	"testing"

	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

func incomePipes(t *testing.T) (io.Writer, io.Reader) { return nil, nil }

// A grouped regtest run can share the expensive immutable income and
// debit parameters in memory. Serialize their use, keep conversion keys
// and ledger instances separate, and release each test's accumulators.
var regtestParams struct {
	sync.Mutex
	sys *m.RunSystem
}

func regtestIncomeSystem(t *testing.T) *m.RunSystem {
	t.Helper()
	regtestParams.Lock()
	t.Cleanup(regtestParams.Unlock)
	if regtestParams.sys == nil {
		regtestParams.sys = localIncomeSystem(t)
	} else {
		t.Log("reusing this process's fixed income and debit parameters")
	}
	sys := regtestParams.sys
	t.Cleanup(func() {
		if err := sys.ResetIncome(); err != nil {
			t.Error(err)
		}
	})
	return sys
}
