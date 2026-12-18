//go:build xap_m_account_research && xap_m_nova && (darwin || linux)

package xap_test

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"

	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Explicit opt-in only. This local prover receives throwaway test witnesses.
// Never use a real wallet, a remote prover or a downloaded executable.
func TestAccountMTickerNova(t *testing.T) {
	cmd := exec.Command("../../../../xaplib/.cache/mnova/release/xap-mnova")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
		if cmd.ProcessState != nil {
			usage := cmd.ProcessState.SysUsage().(*syscall.Rusage)
			rss := float64(usage.Maxrss) / 1024
			if runtime.GOOS == "darwin" {
				rss /= 1024
			}
			t.Logf("Nova process peak RSS %.1f MiB", rss)
		}
	}()
	sys, err := m.NewFoldedTicker(in, out)
	if err != nil {
		t.Fatal(err)
	}
	runTickerPayments(t, sys, true, 1)
}
