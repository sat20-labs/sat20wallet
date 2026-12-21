import { execFileSync } from 'node:child_process'
import { createRequire } from 'node:module'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import type { Plugin } from 'vite'

// Use the SDK's selected xaplib, with the same pinned shader sources as
// the browser acceptance build. No source downloads at wallet runtime.
export function xapGpu(regtest: boolean): Plugin {
  const id = 'virtual:xap-webgpu'
  return {
    name: 'xap-regtest-gpu',
    resolveId(name) {
      if (name === id) return '\0' + id
    },
    async load(name) {
      if (name !== '\0' + id) return
      if (!regtest) return 'export const prepare = () => null'
      const require = createRequire(import.meta.url)
      const lib = execFileSync('go', ['list', '-mod=readonly', '-m', '-f', '{{.Dir}}', 'github.com/sat20-labs/xaplib'],
        { cwd: resolve(__dirname, '../../sdk'), encoding: 'utf8' }).trim()
      const dir = join(lib, 'research/wasmprover')
      const pkg = JSON.parse(execFileSync('go',
        ['mod', 'download', '-json', 'github.com/consensys/gnark@v0.16.5'],
        { cwd: tmpdir(), encoding: 'utf8' }))
      if (pkg.Sum !== 'h1:5usqHH6/rjb9nYvm5/97ht2F2cpC0kZXJBn7VtanyGo=') throw Error('Invalid gnark sources')
      const bundle = join(dir, 'bundle.cjs')
      this.addWatchFile(bundle)
      this.addWatchFile(join(dir, 'gpu.mjs'))
      const { code, shaders } = await require(bundle)(require('esbuild'), dir, join(pkg.Dir, 'backend/accelerated/webgpu'))
      return code + '\nexport function prepare() { return gpuPart.prepare(' + JSON.stringify(shaders) + ', true, false, false) }'
    },
  }
}
