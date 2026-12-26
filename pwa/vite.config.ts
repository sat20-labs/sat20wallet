import { defineConfig, loadEnv } from 'vite'
import { solcModulePlugin } from './build-plugins/solcModule'
import { xapGpu } from './build-plugins/xapGpu'
import vue from '@vitejs/plugin-vue'
import path from 'path'
import fs from 'node:fs'
import crypto from 'node:crypto'

const buildDir = process.env.SAT20_PWA_BUILD_DIR
if (buildDir && !path.isAbsolute(buildDir)) {
  throw new Error('SAT20_PWA_BUILD_DIR must be an absolute private directory')
}

const readVersionInfo = () => {
  try {
    return JSON.parse(fs.readFileSync(path.resolve(buildDir || __dirname, 'public/version.json'), 'utf8'))
  } catch {
    return {}
  }
}

const collectBuildAssets = (dir: string, distRoot: string): string[] => {
  if (!fs.existsSync(dir)) return []
  return fs.readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const absolute = path.join(dir, entry.name)
    if (entry.isDirectory()) return collectBuildAssets(absolute, distRoot)
    if (!/\.(?:js|css)$/.test(entry.name)) return []
    return [`/${path.relative(distRoot, absolute).split(path.sep).join('/')}`]
  })
}

const collectFiles = (dir: string, distRoot: string): string[] => {
  if (!fs.existsSync(dir)) return []
  return fs.readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const absolute = path.join(dir, entry.name)
    if (entry.isDirectory()) return collectFiles(absolute, distRoot)
    return [`/${path.relative(distRoot, absolute).split(path.sep).join('/')}`]
  })
}

const sha256File = (file: string) => crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex')

const mimeForPath = (assetPath: string) => {
  if (assetPath.endsWith('.wasm')) return 'application/wasm'
  if (assetPath.endsWith('.js')) return 'text/javascript'
  if (assetPath.endsWith('.css')) return 'text/css'
  if (assetPath.endsWith('.html')) return 'text/html'
  throw new Error(`No release MIME policy for ${assetPath}`)
}

const releaseBuildPlugin = (versionInfo: Record<string, any>, outputDirectory: string) => ({
  name: 'sat20-pwa-release',
  closeBundle() {
    const distRoot = path.resolve(__dirname, outputDirectory)
    const serviceWorkerPath = path.join(distRoot, 'service-worker.js')
    const assetMarker = '/* __SAT20_BUILD_ASSETS__ */ []'
    const releaseMarker = '/* __SAT20_RELEASE_MANIFEST__ */ {}'
    const buildAssets = collectBuildAssets(path.join(distRoot, 'assets'), distRoot).sort()
    const expectedReleaseId = `${versionInfo.version}-${versionInfo.buildId}`
    const wasmManifest = JSON.parse(
      fs.readFileSync(path.join(distRoot, 'integrity-manifest.json'), 'utf8')
    )

    if (wasmManifest.releaseId !== expectedReleaseId) {
      throw new Error(`WASM integrity release ${wasmManifest.releaseId} does not match ${expectedReleaseId}`)
    }
    if (!buildAssets.some((asset) => asset.endsWith('.js')) ||
        !buildAssets.some((asset) => asset.endsWith('.css'))) {
      throw new Error(`PWA release expected emitted JS and CSS assets: ${buildAssets.join(', ')}`)
    }

    const criticalPaths = [
      '/index.html',
      ...buildAssets,
      ...wasmManifest.assets.map((asset: { path: string }) => `/${asset.path}`),
    ]
    const assets = criticalPaths.map((assetPath) => {
      const file = path.join(distRoot, assetPath.replace(/^\//, ''))
      if (!fs.existsSync(file)) throw new Error(`PWA release asset is missing: ${assetPath}`)
      return {
        path: assetPath,
        mime: mimeForPath(assetPath),
        size: fs.statSync(file).size,
        sha256: sha256File(file),
      }
    })
    for (const expected of wasmManifest.assets) {
      const actual = assets.find((asset) => asset.path === `/${expected.path}`)
      if (!actual || actual.sha256 !== expected.sha256 || actual.size !== expected.size) {
        throw new Error(`Built ${expected.path} does not match generated integrity metadata`)
      }
    }

    const forbiddenArtifacts = collectFiles(distRoot, distRoot)
      .filter((asset) => /(?:\.map|\.symbols|\.debug)$/i.test(asset))
    if (forbiddenArtifacts.length) {
      throw new Error(`Public build contains internal symbol artifacts: ${forbiddenArtifacts.join(', ')}`)
    }

    const releaseManifest = {
      schemaVersion: 1,
      releaseId: expectedReleaseId,
      version: versionInfo.version,
      buildId: versionInfo.buildId,
      commit: versionInfo.commit || '',
      publishedAt: versionInfo.publishedAt || '',
      serviceWorker: versionInfo.serviceWorker || {},
      assets,
    }
    fs.writeFileSync(
      path.join(distRoot, 'release-manifest.json'),
      `${JSON.stringify(releaseManifest, null, 2)}\n`
    )

    const serviceWorker = fs.readFileSync(serviceWorkerPath, 'utf8')
    if (!serviceWorker.includes(assetMarker) || !serviceWorker.includes(releaseMarker)) {
      throw new Error('PWA service worker release markers are missing')
    }
    fs.writeFileSync(
      serviceWorkerPath,
      serviceWorker
        .replace(assetMarker, JSON.stringify(buildAssets, null, 2))
        .replace(releaseMarker, JSON.stringify(releaseManifest, null, 2))
    )
  },
})

const productionOrigin = (value: string, directive: 'frame-src' | 'connect-src') => {
  const parsed = new URL(value)
  const allowedSchemes = directive === 'connect-src' ? ['https:', 'wss:'] : ['https:']
  const hostname = parsed.hostname.toLowerCase()
  if (!allowedSchemes.includes(parsed.protocol) ||
      hostname === 'localhost' || hostname === '127.0.0.1' || hostname === '::1') {
    throw new Error(`Production CSP rejects ${directive} origin: ${value}`)
  }
  return parsed.origin
}

const configuredOrigins = (values: Array<string | undefined>, directive: 'frame-src' | 'connect-src') => {
  const tokens = values.flatMap((value) => (value || '').split(/[\s,]+/)).filter(Boolean)
  return Array.from(new Set(tokens.map((value) => productionOrigin(value, directive)))).sort()
}

const productionCspPlugin = (env: Record<string, string>, releaseId: string) => {
  const frameOrigins = configuredOrigins([
    'https://app.ordx.market',
    'https://satsnet.ordx.market',
    'https://test-satsnet.ordx.market',
    env.VITE_SAT20_MARKET_URL,
    env.VITE_SAT20_DAPP_ALLOWED_ORIGINS,
    env.VITE_CSP_FRAME_SRC,
  ], 'frame-src')
  const connectOrigins = configuredOrigins([
    'https://apiprd.sat20.org',
    'https://apiprd.ordx.market',
    'https://proxy.iriswallet.com',
    'https://api.iconify.design',
    'https://api.simplesvg.com',
    'https://api.unisvg.com',
    'https://mempool.space',
    'https://api.blockchair.com',
    'https://api.blockchain.info',
    env.VITE_SAT20_VERSION_URL,
    env.VITE_CSP_CONNECT_SRC,
  ], 'connect-src')
  const content = [
    "default-src 'self'",
    "base-uri 'none'",
    "object-src 'none'",
    "script-src 'self' blob: 'wasm-unsafe-eval'",
    "style-src 'self' 'unsafe-inline'",
    "img-src 'self' data: blob:",
    "font-src 'self' data:",
    `frame-src 'self' ${frameOrigins.join(' ')}`,
    `connect-src 'self' ${connectOrigins.join(' ')}`,
    "worker-src 'self' blob:",
    "manifest-src 'self'",
    "form-action 'self'",
    "frame-ancestors 'none'",
    'upgrade-insecure-requests',
  ].join('; ')

  return {
    name: 'sat20-production-csp',
    transformIndexHtml(html: string) {
      return {
        html,
        tags: [
          { tag: 'meta', attrs: { 'http-equiv': 'Content-Security-Policy', content }, injectTo: 'head-prepend' as const },
          { tag: 'meta', attrs: { name: 'sat20-release', content: releaseId }, injectTo: 'head-prepend' as const },
        ],
      }
    },
  }
}

// soljson.js is an Emscripten universal build. Its Node-only branch contains
// static require("path") / require("fs") calls even though that branch is never
// entered in browsers. Resolve only those two imports, and only for soljson,
// so Vite does not externalize Node modules or affect unrelated dependencies.
const solcBrowserNodeShims = () => {
  const virtualID = '\0sat20-solc-node-shim'
  return {
    name: 'sat20-solc-browser-node-shims',
    enforce: 'pre' as const,
    resolveId(source: string, importer?: string) {
      const normalizedImporter = importer?.split(path.sep).join('/') || ''
      if ((source === 'path' || source === 'fs') &&
          normalizedImporter.endsWith('/node_modules/solc/soljson.js')) {
        return virtualID
      }
      return null
    },
    load(id: string) {
      if (id !== virtualID) return null
      return `
        const unavailable = () => { throw new Error('Node filesystem APIs are unavailable in the PWA') }
        export const dirname = (value) => value
        export const normalize = (value) => value
        export const readFileSync = unavailable
        export const readFile = unavailable
        export default { dirname, normalize, readFileSync, readFile }
      `
    },
  }
}

// https://vitejs.dev/config/
export default defineConfig(({ command, mode }) => {
  const versionInfo = readVersionInfo()
  const env = loadEnv(mode, __dirname, '')
  const releaseId = `${versionInfo.version || '0.0.0'}-${versionInfo.buildId || ''}`
  const productionBuild = command === 'build' && mode === 'production'
  const xapTestnet = mode === 'xap-testnet'
  const xapBuild = mode === 'regtest' || xapTestnet
  const localData = buildDir && fs.existsSync(path.join(buildDir, 'xap'))
    ? path.join(buildDir, 'xap') : path.resolve(__dirname, '../../xap-indexer/data', xapTestnet ? 'testnet' : '.')
  const localPin = (name: string) => {
    if (!xapBuild) return ''
    const file = path.join(localData, name)
    if (!fs.existsSync(file)) return ''
    const value = fs.readFileSync(file, 'utf8').trim()
    if (!/^[0-9a-f]{64}$/.test(value)) throw new Error('Invalid local network pin in ' + name)
    return value
  }
  const instance = localPin('plan-dev.instance')
  const genesis = xapTestnet ? '25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9' : localPin('eth-dev.genesis')
  const localVerifiers = () => {
    const files: Record<string, string> = {}
    const dir = path.join(localData, 'plan')
    const config = path.join(dir, 'plan.json')
    if (!instance && !fs.existsSync(config)) return { proofs: '', files }
    if (!xapBuild) return { proofs: '', files }
    if (!instance || !fs.existsSync(config)) throw new Error('Incomplete XAP instance configuration')
    const pins = JSON.parse(fs.readFileSync(config, 'utf8'))
    const proofs = pins.Proofs
    if (pins.Instance !== instance || pins.Genesis !== genesis || (proofs && !/^[0-9a-f]{64}$/.test(proofs)))
      throw new Error('Inconsistent local XAP instance, genesis or proof catalog')
    if (!proofs) return { proofs: '', files }
    // Select only public verifier files. Never copy the provisioning directory.
    const read = (name: string, limit: number) => {
      const file = path.join(dir, 'proofs', name)
      const stat = fs.lstatSync(file)
      if (!stat.isFile() || !stat.size || stat.size > limit) throw new Error('Invalid XAP verifier file')
      const raw = fs.readFileSync(file)
      files[name] = raw.toString('base64')
      return raw
    }
    const manifest = read('parameters.json', 1 << 20)
    if (crypto.createHash('sha256').update(manifest).digest('hex') !== proofs)
      throw new Error('Local XAP catalog digest mismatch')
    const catalog = JSON.parse(manifest.toString('utf8'))
    for (const { Verifier } of catalog.Keys) {
      if (typeof Verifier !== 'string' || !/^[0-9a-f]{64}$/.test(Verifier)) throw new Error('Invalid verifier name')
      read(Verifier + '.vk', catalog.Layouts.Universal ? 2 << 20 : 64 << 10)
    }
    return { proofs, files }
  }
  const outputDirectory = buildDir ? path.join(buildDir, 'dist') : xapBuild ? 'dist-' + mode : 'dist'

  return {
    ...(buildDir ? { publicDir: path.join(buildDir, 'public'), cacheDir: path.join(buildDir, 'vite-cache') } : {}),
    base: process.env.VITE_PWA_BASE_PATH || (mode === 'production' ? '/pwa/' : '/'),
    define: {
      __ETH_DEV_GENESIS__: JSON.stringify(genesis),
      __XAP_DEV_INSTANCE__: JSON.stringify(instance),
      __XAP_DEV_VERIFY__: JSON.stringify(localVerifiers()),
      __SAT20_APP_VERSION__: JSON.stringify(versionInfo.version || '0.0.0'),
      __SAT20_BUILD_ID__: JSON.stringify(versionInfo.buildId || ''),
    },
    plugins: [
      xapGpu(xapBuild),
      solcModulePlugin(),
      solcBrowserNodeShims(),
      vue(),
      ...(productionBuild ? [productionCspPlugin(env, releaseId)] : []),
      releaseBuildPlugin(versionInfo, outputDirectory),
    ],
    worker: {
      format: 'es',
      plugins: () => [solcModulePlugin(), solcBrowserNodeShims()],
    },
    build: {
      sourcemap: false,
      outDir: outputDirectory,
    },
    server: {
      host: xapBuild ? '127.0.0.1' : undefined,
      port: xapBuild ? 5179 : 5173,
      strictPort: true,
    },
    preview: {
      host: xapBuild ? '127.0.0.1' : undefined,
      port: xapBuild ? 4179 : 4173,
      strictPort: true,
    },
    resolve: {
      alias: [
        ...(buildDir ? [{ find: /^@\/generated\/wasm-integrity$/, replacement: path.join(buildDir, 'generated/wasm-integrity.ts') }] : []),
        // The PWA only needs local standard-JSON compilation. Avoid the
        // Node-oriented solc wrapper (remote loader, http/stream/fs helpers)
        // and keep the compiler in the lazy Tools chunk.
        { find: /^solc$/, replacement: path.resolve(__dirname, './utils/solc-browser.ts') },
        { find: '@', replacement: path.resolve(__dirname, './') },
        { find: '~', replacement: path.resolve(__dirname, './') },
      ],
    },
  }
})
