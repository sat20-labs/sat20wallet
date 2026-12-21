const fs = require('node:fs'),
  path = require('node:path'),
  http = require('node:http'),
  assert = require('node:assert/strict'),
  { once } = require('node:events'),
  rl = require('node:readline')
const pwa = path.resolve('../../../pwa')
const [d, id, variant, dir, pin] = process.argv.slice(2)
const gpu = /^(gpu|g1)(-check)?$/.test(variant)
const useG2 = variant.startsWith('gpu')
const compare = variant.endsWith('-check')
const useMCL = variant === 'mcl' || (gpu && (compare || !useG2))
const wasm = gpu ? 'gpu' : useMCL ? 'mcl' : 'go'
const { chromium } = require(pwa + '/node_modules/playwright'),
  esbuild = require(pwa + '/node_modules/esbuild')

const files = {}
for (const n of fs.readdirSync(dir))
  if (n === 'parameters.json' || n.endsWith('.vk'))
    files[n] = fs.readFileSync(dir + '/' + n).toString('base64')
const cfg = JSON.parse(fs.readFileSync(dir + '/parameters.json', 'utf8'))
const ts = esbuild.buildSync({
  absWorkingDir: pwa,
  entryPoints: ['lib/xapProofs.ts'],
  bundle: true,
  write: false,
  globalName: 'proofs',
  format: 'iife',
  target: 'esnext',
  define: { 'import.meta.env.MODE': '"regtest"', __XAP_DEV_VERIFY__: JSON.stringify({ proofs: pin, files }) },
  tsconfig: 'tsconfig.json',
}).outputFiles[0].text
// stdout is the pipe to the Go fixture. Only emit aggregate measurements on stderr.
const site = http.createServer((req, res) => {
  if (req.url === '/' && req.method === 'GET') {
    res.writeHead(200, { 'Content-Type': 'text/html' })
    return res.end('<!doctype html><title>Local XAP</title><link rel="icon" href="data:,">')
  }
  if (req.url === '/pay.wasm' && req.method === 'GET') {
    res.writeHead(200, { 'Content-Type': 'application/wasm', 'Cache-Control': 'no-store' })
    return fs
      .createReadStream(d + '/' + wasm + '.wasm')
      .on('error', (e) => res.destroy(e))
      .pipe(res)
  }
  res.writeHead(404).end()
})
async function main() {
  let browser
  const input = rl.createInterface({ input: process.stdin }),
    ctrl = input[Symbol.asyncIterator]()
  try {
    await once(site.listen({ host: '127.0.0.1', port: 4179, exclusive: true }), 'listening')
    browser = await chromium.launch({
      channel: 'chrome',
      headless: true,
      args: ['--disable-background-networking'],
    })
    const ctx = await browser.newContext(),
      page = await ctx.newPage()
    const base = 'http://127.0.0.1:18088/v1/xap/'
    await ctx.route('**/*', (route) => {
      const url = route.request().url()
      return url.startsWith(base) || url.startsWith('http://127.0.0.1:4179/')
        ? route.continue()
        : route.abort()
    })
    let calls = [],
      broadcasts = 0,
      workers = 0
    page.on('worker', () => workers++)
    page.on('request', (r) => {
      if (r.url().startsWith(base + 'account/proving-key/')) calls.push(r.url())
      if (r.url() === base + 'broadcast' && r.method() === 'POST') broadcasts++
    })
    page.on('requestfailed', (r) =>
      console.error('request failed', new URL(r.url()).pathname.slice(0, 42), r.failure().errorText),
    )
    page.on('pageerror', (e) => console.error('page error', e.message.slice(0, 200)))
    await page.goto('http://127.0.0.1:4179/')
    await page.addScriptTag({
      path: path.join(
        require('node:child_process').execFileSync('go', ['env', 'GOROOT'], { encoding: 'utf8' }).trim(),
        'lib/wasm/wasm_exec.js',
      ),
    })
    await page.addScriptTag({ content: ts })
    if (gpu) {
      const { code, shaders } = await require(d + '/bundle.cjs')(esbuild, d)
      const { assetPage } = await import(pwa + '/scripts/diagnostic/xap-assets.mjs')
      await page.addScriptTag({ content: await assetPage(pin) })
      await page.addScriptTag({ content: code })
      await page.evaluate(
        ({ shaders, useG2, compare }) => {
          let pending
          globalThis.readHoldings = (chain, mode, ticker, receive, cross) =>
            new Promise((resolve) => {
              if (chain !== 2 || !['M', 'F'].includes(mode) || ticker || receive || cross || pending)
                throw Error('unexpected balance request')
              pending = { mode, resolve }
              advance('assets' + mode)
            })
          globalThis.showHoldings = (mode, raw, ms) => {
            if (pending?.mode !== mode) throw Error('unexpected balance result')
            globalThis.balanceMs = ms
            pending.resolve([undefined, { chain: 2, mode, assets: [JSON.parse(raw)] }])
            pending = undefined
          }
          globalThis.starts = 0
          globalThis.unmountAssets = assetPage.mount(() => {
            globalThis.openedAt = performance.now()
            if (globalThis.gpuReady) return
            starts++
            // Observe rejection immediately. A failed warmup leaves the
            // balance readable but must stop the payment before signing.
            globalThis.gpuReady = gpuPart.prepare(shaders, useG2, compare).then(
              (hw) => {
                globalThis.xapHardware = hw
                return hw.info
              },
              (err) => ({ failed: String(err).slice(0, 180) }),
            )
          })
        },
        { shaders, useG2, compare },
      )
    }
    const metrics = await ctx.newCDPSession(page)
    await metrics.send('Performance.enable', { timeDomain: 'threadTicks' })
    const cpu = async () =>
      (await metrics.send('Performance.getMetrics')).metrics.find((m) => m.name === 'ThreadTime').value
    if (useMCL) {
      const js = fs.readFileSync(d + '/deps/node_modules/mcl-wasm/browser/mcl.js')
      assert.equal(
        require('node:crypto').createHash('sha256').update(js).digest('hex'),
        '8eb8abab23f3d2b499c0b8c38e51ff463e7b68e0218357a14a5e9727be182d2c',
      )
      await page.addScriptTag({ content: js.toString('utf8') })
      await page.addScriptTag({
        content: esbuild.buildSync({
          entryPoints: [d + '/mcl.mjs'],
          bundle: true,
          write: false,
          globalName: 'prover',
          format: 'iife',
          target: 'esnext',
        }).outputFiles[0].text,
      })
    }
    console.error(variant, 'Chrome', browser.version())
    await page.evaluate(
      async ({ files, id, variant, gpu, useMCL }) => {
        globalThis.instanceID = id
        globalThis.catalog = JSON.stringify(files)
        globalThis.queue = []
        globalThis.report = (s) => queue.push(JSON.parse(s))
        const go = new Go()
        globalThis.compactHeap = variant !== 'go'
        let memory
        globalThis.mclTimes = []
        if (useMCL) {
          globalThis.backend = await prover.createBackend(mcl, () => memory.buffer)
          go.importObject.localprover = {
            sum: gpu
              ? (g, ...args) => {
                  const t = performance.now()
                  try {
                    return backend.sum(g, ...args)
                  } finally {
                    mclTimes.push({ g, n: args[2], ms: Math.round(performance.now() - t) })
                  }
                }
              : backend.sum,
          }
        } else if (gpu) {
          go.importObject.localprover = {
            sum() {
              throw Error('unexpected CPU MSM')
            },
          }
        }
        const result = await WebAssembly.instantiateStreaming(fetch('/pay.wasm'), go.importObject)
        memory = result.instance.exports.mem
        globalThis.linearBytes = () => memory.buffer.byteLength
        go.exit = (code) => {
          if (code !== 0) queue.push({ step: 'error', at: 'exit', reason: String(code) })
        }
        globalThis.ended = go.run(result.instance)
      },
      { files, id, variant, gpu, useMCL },
    )
    async function receive(step) {
      await page.waitForFunction(() => queue.length > 0, null, { timeout: 220000 })
      const m = await page.evaluate(() => queue.shift())
      if (m.step === 'error') throw Error(m.at + ' ' + m.reason)
      assert.equal(m.step, step)
      return m
    }
    const send = async (s) => page.evaluate((s) => advance(s), s)
    const command = async (want) => {
      const line = await ctrl.next()
      assert(!line.done)
      const m = JSON.parse(line.value)
      assert.equal(m.Action, want)
      return m
    }
    console.log(JSON.stringify(await receive('fund')))
    const funded = await command('funded')
    await page.evaluate((p) => (globalThis.plain = JSON.stringify(p)), funded.Plain)
    const button = (name) => page.getByRole('button', { name, exact: true })
    if (gpu) {
      await button('C').click()
      assert.equal(await page.evaluate(() => starts), 0)
    }
    async function openAssets(mode) {
      const count = calls.length
      await button(mode).click()
      await button('Recover balances').click()
      await button('Send').waitFor()
      assert.equal(await page.getByText('gas', { exact: true }).count(), 1)
      assert.equal(await page.getByText(/^100(\.0+)?$/).count(), 1)
      const balance = await page.evaluate(() => ({
        queryMs: balanceMs,
        visibleMs: Math.round(performance.now() - openedAt),
      }))
      await button('Send').click()
      await button('Review transfer').waitFor()
      const lead = await page.evaluate(() => Math.round(performance.now() - openedAt))
      assert.equal(await page.evaluate(() => starts), 1)
      assert.equal(calls.length, count)
      console.error(variant, mode, 'assets', JSON.stringify({ ...balance, lead }))
    }
    async function previewPayment(mode, start) {
      calls = []
      await send('prepare' + mode)
      const get = await receive('key')
      assert.equal(get.mode, mode)
      const key = cfg.Keys.find((k) => k.Relation === get.name)
      const dl = await page.evaluate(async (name) => {
        const now = performance.now(),
          data = await proofs.loadXapProof(name, new AbortController().signal)
        if (!data || !(await data.saved)) throw Error('cache failed')
        globalThis.webKey = data.bytes

        return Math.round(performance.now() - now)
      }, get.name)
      assert.deepEqual(calls, [base + 'account/proving-key/' + key.WebKey])
      await send('load' + mode)
      const review = await receive('review')
      assert.deepEqual(
        [review.mode, review.amount, review.change, review.fee],
        [mode, 75, 25, mode === 'M' ? 150 : 300],
      )
      const memLoad = await page.evaluate(() => {
        globalThis.webKey = undefined
        return linearBytes() / 1048576
      })
      const preview = Math.round(performance.now() - start)
      console.error(
        variant,
        mode,
        'selection',
        get.select,
        'download',
        dl,
        'load',
        review.load,
        'preview',
        preview,
        'MiB',
        memLoad,
      )
      return preview
    }
    for (const mode of ['M', 'F']) {
      if (gpu) await openAssets(mode)
      const start = performance.now()
      const preview = await previewPayment(mode, start)
      if (gpu) {
        const init = await page.evaluate(() => gpuReady)
        if (!init || init.failed) throw Error(init?.failed || 'missing hardware prover')
        const ready = Math.round(performance.now() - start)
        console.error(variant, 'WebGPU', init.vendor, init.architecture, 'initMs', init.initMs)
        console.error(variant, 'parallel pipeline ms', JSON.stringify(init.pipelines))
        console.error(variant, mode, 'readyMs', ready, 'afterPreviewMs', ready - preview)
      }
      const startcpu = await cpu()
      const t = performance.now()
      await send('confirm' + mode)
      const signed = await receive('signed')
      assert.equal(signed.mode, mode)
      const thread = ((await cpu()) - startcpu) * 1000
      const memory = await page.evaluate(() => ({
        go: linearBytes(),
        backend: globalThis.backend?.stats() ?? { bytes: 0, calls: 0 },
      }))
      assert.equal(memory.backend.calls, useMCL ? (gpu && !compare ? 1 : 5) : 0)
      if (gpu) {
        const info = await page.evaluate(() => {
          const info = xapHardware.info
          return {
            ...info,
            msm: info.msm.splice(0),
            matches: info.matches.splice(0),
            cpu: mclTimes.splice(0),
          }
        })
        const expected = useG2 ? [1, 1, 1, 1, 2] : [1, 1, 1, 1]
        assert.deepEqual(info.msm.map((m) => m.g).sort(), expected)
        assert.deepEqual(info.matches.sort(), compare ? expected : [])
        assert.equal(info.ntt, mode === 'M' ? 1 : 2)
        assert.equal(info.errors, 0)
        assert.ok(info.submits > 0)
        console.error(variant, mode, 'WebGPU', JSON.stringify(info))
      }
      assert.ok(signed.prove > 0 && signed.solve > 0)
      console.error(
        variant,
        mode,
        JSON.stringify({
          ...signed,
          proofMs: signed.prove + signed.solve,
          buildCpuMs: thread,
          goMiB: memory.go / 1048576,
          extraMiB: memory.backend.bytes / 1048576,
          totalMiB: (memory.go + memory.backend.bytes) / 1048576,
          calls: memory.backend.calls,
        }),
      )
      await send('submit' + mode)
      const result = await receive('sent')
      assert.equal(result.mode, mode)
      assert.equal(broadcasts, mode === 'M' ? 1 : 2)
      assert.equal(workers, 0)
      console.error(
        variant,
        mode,
        'submit',
        result.submit,
        'confirm total',
        Math.round(performance.now() - t),
      )
      console.log(JSON.stringify(result))
      await command('settle' + mode)
      await send('settle' + mode)
      console.log(JSON.stringify(await receive('verified')))
      if (gpu) await button('Hide').click()
    }
    await command('replay')
    await send('replay')
    const end = await receive('done')
    await page.evaluate(async () => {
      await ended
      globalThis.unmountAssets?.()
      globalThis.xapHardware?.close()
      globalThis.backend?.close()
    })
    assert.equal(broadcasts, 2)
    await ctx.close()
    console.log(JSON.stringify(end))
  } finally {
    input.close()
    if (browser) await browser.close()
    if (site.listening) {
      site.closeAllConnections()
      await new Promise((resolve) => site.close(resolve))
    }
  }
}
main().catch((e) => {
  console.error(e.stack.slice(0, 850))
  process.exitCode = 1
})
