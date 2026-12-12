//go:build stp_local_migrate && !wasm && !badger && (darwin || linux)

package wallet

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
)

func TestSTPMigrationStockWriter(t *testing.T) {
	path := os.Getenv("STP_MIGRATION_TEST_HOLD")
	if path == "" {
		t.Skip("only the lock test starts this stock Pebble writer")
	}
	disk, err := pebble.Open(path, &pebble.Options{ErrorIfNotExists: true})
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	fmt.Println("stock Pebble write lock held")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

type migrationFileState struct {
	Digest [32]byte
	Mode   fs.FileMode
	Edited int64
}

func captureMigrationFiles(path string) (map[string]migrationFileState, error) {
	result := make(map[string]migrationFileState)
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		state := migrationFileState{Mode: info.Mode(), Edited: info.ModTime().UnixNano()}
		if !d.IsDir() {
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			state.Digest = sha256.Sum256(raw)
		}
		result[p] = state
		return nil
	})
	return result, err
}

func migrationFileDigest(t *testing.T, path string) map[string]migrationFileState {
	t.Helper()
	result, err := captureMigrationFiles(path)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func stockMigrationFiles(t *testing.T, path string) map[string]migrationFileState {
	t.Helper()
	// Stock Pebble may remove old OPTIONS asynchronously after acquiring the
	// lock. Sample only once that fixture activity has stabilized.
	deadline := time.Now().Add(3 * time.Second)
	var previous map[string]migrationFileState
	for time.Now().Before(deadline) {
		state, err := captureMigrationFiles(path)
		if err == nil && reflect.DeepEqual(state, previous) {
			return state
		}
		if err == nil {
			previous = state
		} else {
			previous = nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("stock Pebble files did not stabilize")
	return nil
}

func TestSTPMigrationReadOnlyLock(t *testing.T) {
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	disk, err := pebble.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := disk.Set([]byte("ordinary-unrelated-data"), []byte("untouched"), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err := disk.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSTPMigrationStockWriter$")
	cmd.Env = append(os.Environ(), "STP_MIGRATION_TEST_HOLD="+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	scan := bufio.NewScanner(stdout)
	for scan.Scan() && scan.Text() != "stock Pebble write lock held" {
	}
	if scan.Text() != "stock Pebble write lock held" {
		t.Fatal("stock writer did not acquire the normal lock")
	}
	before := stockMigrationFiles(t, path)
	for _, apply := range []bool{false, true} {
		if _, written, err := runLocalMigration(path, "regtest", apply); err == nil || written != 0 {
			t.Fatal("migration bypassed the stock writer lock")
		}
	}
	if !reflect.DeepEqual(before, stockMigrationFiles(t, path)) {
		t.Fatal("blocked migration changed stock writer files")
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	// stock Pebble's lock helper would truncate this file even for a
	// read-only open. Verify every file and directory entry remains intact.
	if err := os.WriteFile(filepath.Join(path, "LOCK"), []byte("existing LOCK bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	before = migrationFileDigest(t, path)
	for _, apply := range []bool{false, false, true} {
		if plan, written, err := runLocalMigration(path, "regtest", apply); err != nil || written != 0 || plan.Convert != 0 {
			t.Fatalf("empty migration plan changed unrelated data: %+v %d %v", plan, written, err)
		}
	}
	if !reflect.DeepEqual(before, migrationFileDigest(t, path)) {
		t.Fatal("dry-run or no-op apply changed files or directory entries")
	}
}
