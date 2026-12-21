//go:build js && wasm && xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package main

import (
	"bytes"
	"io"
	"io/fs"
	"strings"
	"syscall/js"
	"time"

	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type verifierFiles map[string][]byte
type verifierFile struct {
	io.Reader
	name string
	size int
}

func (f *verifierFile) Close() error               { return nil }
func (f *verifierFile) Stat() (fs.FileInfo, error) { return f, nil }
func (f *verifierFile) Name() string               { return f.name }
func (f *verifierFile) Size() int64                { return int64(f.size) }
func (f *verifierFile) Mode() fs.FileMode          { return 0444 }
func (f *verifierFile) ModTime() time.Time         { return time.Time{} }
func (f *verifierFile) IsDir() bool                { return false }
func (f *verifierFile) Sys() any                   { return nil }

func (m verifierFiles) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) || name != txcore.PlanCatalogName && !strings.HasSuffix(name, ".vk") {
		return nil, fs.ErrInvalid
	}
	data, ok := m[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return &verifierFile{bytes.NewReader(data), name, len(data)}, nil
}

// Only one key accompanies a private preview. LoadPlanKeys selects its
// digest from the pinned catalog and verifies the private Go buffer before
// reuse or decoding. Never decode or retain a view of mutable JS memory.
type proofFiles struct {
	verifierFiles
	data js.Value
	size int
}

func (m verifierFiles) withProof(data js.Value) (fs.FS, error) {
	if data.Type() != js.TypeObject || !data.InstanceOf(js.Global().Get("Uint8Array")) {
		return nil, indexapi.ErrRequest
	}
	size := data.Length()
	if size < 1 || size > 64<<20 {
		return nil, indexapi.ErrTooLarge
	}
	return proofFiles{m, data, size}, nil
}

func (p proofFiles) Open(name string) (fs.File, error) {
	id, ok := strings.CutSuffix(name, ".webpk")
	if !ok {
		return p.verifierFiles.Open(name)
	}
	if _, err := indexapi.ParseID(id); err != nil {
		return nil, fs.ErrInvalid
	}
	return &verifierFile{&proofReader{proofFiles: p}, name, p.size}, nil
}

type proofReader struct {
	proofFiles
	offset int
}

func (r *proofReader) Read(dst []byte) (int, error) {
	if r.offset == r.size {
		return 0, io.EOF
	}
	if r.data.Length() != r.size {
		return 0, indexapi.ErrRequest
	}
	// planFile normally supplies the full destination on its first read.
	src := r.data
	if r.offset != 0 {
		src = src.Call("subarray", r.offset)
	}
	n := js.CopyBytesToGo(dst, src)
	if n != min(len(dst), r.size-r.offset) {
		return 0, indexapi.ErrRequest
	}
	r.offset += n
	return n, nil
}
