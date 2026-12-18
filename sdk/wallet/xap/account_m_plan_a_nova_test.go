//go:build xap_m_account_research && xap_m_nova && !xap_m_compact && (darwin || linux)

package xap_test

import (
	"io"
	"os"
	"os/exec"
	"testing"
)

func incomePipes(t *testing.T) (io.Writer, io.Reader) {
	t.Helper()
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("../../../../xaplib/.cache/mnova/release/xap-mnova")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	ck(err)
	out, err := cmd.StdoutPipe()
	ck(err)
	ck(cmd.Start())
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	return in, out
}
