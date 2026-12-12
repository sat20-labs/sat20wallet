//go:build pwa

package e2e

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Build current production WASM and its matching Go runtime from this checkout,
// writing release outputs only to the owned test directory.
func TestPWAProductionReleaseE2E(t *testing.T) {
	runPWAReleaseE2E(t, false, "")
}

func TestPWARegtestReleaseE2E(t *testing.T) {
	runPWAReleaseE2E(t, true, "")
}

func runPWAReleaseE2E(t *testing.T, regtest bool, fundedFixture string) {
	_, source, _, ok := runtime.Caller(0)
	require.True(t, ok)
	sdk := filepath.Dir(filepath.Dir(source))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if deadline, ok := t.Deadline(); ok {
		var deadlineCancel context.CancelFunc
		ctx, deadlineCancel = context.WithDeadline(ctx, deadline.Add(-30*time.Second))
		defer deadlineCancel()
	}
	args := []string{"scripts/verify/pwa-release-e2e.mjs", testCaseDirectory(t)}
	if regtest {
		args = append(args, "--regtest")
		switch os.Getenv("SAT20_PWA_RELEASE_CONTINUE") {
		case "after-build":
			args = append(args, "--continue-after-build")
		case "page-errors":
			args = append(args, "--page-errors-only")
		}
	}
	if fundedFixture != "" {
		require.True(t, regtest)
		args = append(args, "--owned-funded")
	}
	command := exec.CommandContext(ctx, "node", args...)
	command.Dir = filepath.Join(sdk, "..", "pwa")
	if fundedFixture != "" {
		command.Env = append(os.Environ(), "SAT20_PWA_FUNDED_RELEASE_FIXTURE="+fundedFixture)
		evidence := filepath.Join(os.Getenv("SAT20_REAL_REGTEST_RUNTIME"), "pwa-browser-evidence")
		require.NoError(t, os.MkdirAll(evidence, 0o700))
		log, err := os.CreateTemp(evidence, "pwa-release-funded-*.jsonl")
		require.NoError(t, err)
		defer log.Close()
		path := log.Name()
		command.Stdout = log
		command.Stderr = log
		done := e2ePhase(t, "pwa_browser")
		err = command.Run()
		done()
		require.NoError(t, log.Close(), "could not close funded release evidence; private JSON log: %s", path)
		require.NoError(t, err, "funded Regtest release runner failed; private JSON log: %s", path)
		t.Logf("funded Regtest release runner exit=0; private JSON log: %s", path)
		return
	}
	var output bytes.Buffer
	command.Stdout = io.MultiWriter(&output, os.Stdout)
	command.Stderr = command.Stdout
	err := command.Run()
	require.NoError(t, err, "production PWA release gate failed:\n%s", output.String())
}
