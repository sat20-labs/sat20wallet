import { execFileSync } from 'node:child_process'
import { existsSync, readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import type { Plugin } from 'vite'

// Use the SDK's selected xaplib, with the same pinned shader sources as
// the browser acceptance build. No source downloads at wallet runtime.
export function xapGpu(enabled: boolean): Plugin {
  const id = 'virtual:xap-webgpu'
  return {
    name: 'xap-webgpu',
    resolveId(name) {
      if (name === id) return '\0' + id
    },
    async load(name) {
      if (name !== '\0' + id) return
      if (!enabled) return 'export const prepare = () => null'
      const require = createRequire(import.meta.url)
      const lib = execFileSync('go', ['list', '-mod=readonly', '-m', '-f', '{{.Dir}}', 'github.com/sat20-labs/xaplib'],
        { cwd: resolve(__dirname, '../../sdk'), encoding: 'utf8' }).trim()
      const dir = join(lib, 'research/wasmprover')
      // These are shader sources. Running go mod download on every build
      // triggers toolchain discovery even when the module is already local.
      const cache = execFileSync('go', ['env', 'GOMODCACHE'], { encoding: 'utf8' }).trim()
      const module = 'github.com/consensys/gnark'
      const version = 'v0.16.5'
      const source = join(cache, module + '@' + version, 'backend/accelerated/webgpu')
      const digest = join(cache, 'cache/download', module, '@v', version + '.ziphash')
      if (!existsSync(source) || !existsSync(digest)) {
        execFileSync('go', ['mod', 'download', module + '@' + version], { cwd: tmpdir() })
      }
      if (readFileSync(digest, 'utf8').trim() !== 'h1:5usqHH6/rjb9nYvm5/97ht2F2cpC0kZXJBn7VtanyGo=')
        throw Error('Invalid gnark sources')
      const bundle = join(dir, 'bundle.cjs')
      this.addWatchFile(bundle)
      this.addWatchFile(join(dir, 'gpu.mjs'))
      const { code, shaders } = await require(bundle)(require('esbuild'), dir, source)
      return code + '\nexport function prepare() { return gpuPart.prepare(' + JSON.stringify(shaders) + ', true, false, false) }'
    },
  }
}
