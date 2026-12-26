// Run the normal regtest release build against this test's public pins.
// Stdout carries only the TestWebMF control messages.
import { execFileSync } from 'node:child_process'
import { mkdirSync, readdirSync, symlinkSync, writeFileSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { createRequire } from 'node:module'

const [dir, instance, genesis, pin, timing] = process.argv.slice(2)
const root = resolve('../../../pwa')
const build = join(dir, 'pwa')
const files = join(build, 'public')
mkdirSync(join(files, 'wasm'), { recursive: true, mode: 0o700 })
for (const name of readdirSync(join(root, 'public'))) {
  if (['wasm', 'version.json', 'integrity-manifest.json'].includes(name)) continue
  symlinkSync(join(root, 'public', name), join(files, name))
}
const data = join(build, 'xap')
mkdirSync(join(data, 'plan'), { recursive: true })
if (pin) symlinkSync(join(dir, 'plan/proofs'), join(data, 'plan/proofs'))
writeFileSync(join(data, 'plan-dev.instance'), instance)
writeFileSync(join(data, 'eth-dev.genesis'), genesis)
writeFileSync(join(data, 'plan/plan.json'), JSON.stringify({ Proofs: pin, Instance: instance, Genesis: genesis }))
execFileSync('npm', ['run', timing === 'testnet' ? 'build:xap-testnet' : 'build:regtest'], {
  cwd: root, stdio: ['ignore', 2, 2],
  env: { ...process.env, SAT20_PWA_BUILD_DIR: build, SAT20_PWA_BUILD_STATUS_DIR: join(dir, 'status') },
})
const require = createRequire(join(root, 'package.json'))
const { preview } = await import(join(root, 'node_modules/vite/dist/node/index.js'))
const { run, testnet } = await import('./pwa-browser.mjs')
const server = await preview({
  configFile: false, root, logLevel: 'error', build: { outDir: join(build, 'dist') },
  preview: { host: '127.0.0.1', port: 4179, strictPort: true },
})
try {
  if (timing === 'testnet') {
    await testnet(require('playwright').chromium)
  } else if (timing === 'serve') {
    console.log(JSON.stringify({ Step: 'ready' }))
    process.stdin.resume()
    await new Promise(resolve => process.stdin.once('end', resolve))
  } else {
    await run(require('playwright').chromium, instance, timing)
  }
} finally {
  server.httpServer.closeAllConnections()
  await server.close()
}
