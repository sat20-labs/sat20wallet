//go:build stp_local_migrate && !wasm && !badger && (darwin || linux)

package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	db "github.com/sat20-labs/indexer/common"
	"golang.org/x/sys/unix"
)

// Pebble's stock Unix VFS takes its lock using os.Create (which truncates
// LOCK). Acquire the same kernel lock without creating/truncating anything.
type migrateLockFS struct{ vfs.FS }

func (migrateLockFS) Lock(name string) (io.Closer, error) {
	f, err := os.OpenFile(name, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("migration requires an existing regular database lock")
	}
	l := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart}
	if err := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &l); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("database is in use: %w", err)
	}
	return f, nil
}

func openMigrateDB(path string) (string, *pebble.Lock, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
		return "", nil, errors.New("provide the absolute path to an existing SDK/Core database")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != filepath.Clean(path) {
		return "", nil, errors.New("database path must exist and must not use a symbolic link")
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return "", nil, errors.New("database directory does not exist")
	}
	for _, name := range []string{"CURRENT", "LOCK"} {
		info, err := os.Lstat(filepath.Join(real, name))
		if err != nil || !info.Mode().IsRegular() {
			return "", nil, errors.New("expected existing Pebble database (CURRENT and LOCK); Badger is not supported")
		}
	}
	lock, err := pebble.LockDirectory(real, migrateLockFS{vfs.Default})
	return real, lock, err
}

type migrateKV struct {
	db.KVDB // Only private read/stage helpers are allowed to consume this adapter.
	peb     *pebble.DB
}

func (m *migrateKV) Read(key []byte) ([]byte, error) {
	b, closer, err := m.peb.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, db.ErrKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	return bytes.Clone(b), nil
}

func (m *migrateKV) BatchRead(prefix []byte, reverse bool, fn func(k, v []byte) error) error {
	if reverse {
		return errors.New("reverse migration scan is not supported")
	}
	it, err := m.peb.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if err != nil {
		return err
	}
	defer it.Close()
	for ok := it.First(); ok && bytes.HasPrefix(it.Key(), prefix); ok = it.Next() {
		if err := fn(bytes.Clone(it.Key()), bytes.Clone(it.Value())); err != nil {
			return err
		}
	}
	return it.Error()
}

type migrateStage struct {
	db.WriteBatch
	rows map[string][]byte
}

func (b *migrateStage) Put(k, v []byte) error {
	if old, ok := b.rows[string(k)]; ok && !bytes.Equal(old, v) {
		return errors.New("migration stages conflicting values")
	}
	b.rows[string(k)] = bytes.Clone(v)
	return nil
}

type migrateOverlay struct {
	db.KVDB
	rows map[string][]byte
}

func (m migrateOverlay) Read(k []byte) ([]byte, error) {
	if v, ok := m.rows[string(k)]; ok {
		return bytes.Clone(v), nil
	}
	if m.KVDB == nil {
		return nil, db.ErrKeyNotFound
	}
	return m.KVDB.Read(k)
}

func applyMigrateBatch(kv *migrateKV, rows map[string][]byte) error {
	b := kv.peb.NewBatch()
	defer b.Close()
	for k, v := range rows {
		if err := b.Set([]byte(k), v, nil); err != nil {
			return err
		}
	}
	return b.Commit(pebble.Sync)
}
