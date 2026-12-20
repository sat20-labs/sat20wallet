import { defineConfig, loadEnv } from 'vite'
import { solcArtifact } from './config/solc-artifact'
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

const releaseBuildPlugin = (versionInfo: Record<string, any>, outputDirectory: string, solc: ReturnType<typeof solcArtifact>) => ({
  name: 'sat20-pwa-release',
  closeBundle() {
    const distRoot = path.resolve(__dirname, outputDirectory)
    const serviceWorkerPath = path.join(distRoot, 'service-worker.js')
    const solcMarker = '/* __SAT20_SOLC__ */ null'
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
    if (!serviceWorker.includes(solcMarker) || !serviceWorker.includes(assetMarker) || !serviceWorker.includes(releaseMarker)) {
      throw new Error('PWA service worker release markers are missing')
    }
    fs.writeFileSync(
      serviceWorkerPath,
      serviceWorker
        .replace(solcMarker, JSON.stringify(solc))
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

// https://vitejs.dev/config/
export default defineConfig(({ command, mode }) => {
  const versionInfo = readVersionInfo()
  const solc = solcArtifact(versionInfo.buildId || '')
  const env = loadEnv(mode, __dirname, '')
  const releaseId = `${versionInfo.version || '0.0.0'}-${versionInfo.buildId || ''}`
  const productionBuild = command === 'build' && mode === 'production'
  const regtestBuild = mode === 'regtest'
  const outputDirectory = buildDir ? path.join(buildDir, 'dist') : regtestBuild ? 'dist-regtest' : 'dist'

  return {
    ...(buildDir ? { publicDir: path.join(buildDir, 'public'), cacheDir: path.join(buildDir, 'vite-cache') } : {}),
    base: process.env.VITE_PWA_BASE_PATH || (mode === 'production' ? '/pwa/' : '/'),
    define: {
      __SAT20_APP_VERSION__: JSON.stringify(versionInfo.version || '0.0.0'),
      __SAT20_SOLC_PATH__: JSON.stringify(solc.virtualPath),
      __SAT20_BUILD_ID__: JSON.stringify(versionInfo.buildId || ''),
    },
    plugins: [
      vue(),
      ...(productionBuild ? [productionCspPlugin(env, releaseId)] : []),
      releaseBuildPlugin(versionInfo, outputDirectory, solc),
    ],
    worker: {
      format: 'es',
    },
    build: {
      sourcemap: false,
      outDir: outputDirectory,
    },
    server: {
      host: regtestBuild ? '127.0.0.1' : undefined,
      port: regtestBuild ? 5179 : 5173,
      strictPort: true,
    },
    preview: {
      host: regtestBuild ? '127.0.0.1' : undefined,
      port: regtestBuild ? 4179 : 4173,
      strictPort: true,
    },
    resolve: {
      alias: [
        ...(buildDir ? [{ find: /^@\/generated\/wasm-integrity$/, replacement: path.join(buildDir, 'generated/wasm-integrity.ts') }] : []),
        { find: '@', replacement: path.resolve(__dirname, './') },
        { find: '~', replacement: path.resolve(__dirname, './') },
      ],
    },
  }
})
