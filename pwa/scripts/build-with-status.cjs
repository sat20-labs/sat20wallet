const fs = require('node:fs')
const path = require('node:path')
const { spawn } = require('node:child_process')

const root = path.resolve(__dirname, '..')
const buildDir = process.env.SAT20_PWA_BUILD_DIR
if (buildDir && !path.isAbsolute(buildDir)) {
  throw new Error('SAT20_PWA_BUILD_DIR must be an absolute private directory')
}
const profile = process.argv[2] || 'production'
if (!['production', 'root', 'skip-check', 'regtest', 'xap-testnet'].includes(profile)) {
  throw new Error(`Unsupported PWA build profile: ${profile}`)
}

const statusDir = path.resolve(process.env.SAT20_PWA_BUILD_STATUS_DIR || path.join(root, '.build-status'))
fs.mkdirSync(statusDir, { recursive: true })
const started = new Date()
const runId = started.toISOString().replace(/[:.]/g, '-')
const logPath = path.join(statusDir, `${profile}-${runId}.log`)
const statusPath = path.join(statusDir, 'latest.json')
const logFd = fs.openSync(logPath, 'a')
let activeChild

const writeStatus = (status, exitCode = null, error = '') => {
  const ended = status === 'RUNNING' ? null : new Date()
  const payload = {
    status,
    profile,
    startedAt: started.toISOString(),
    endedAt: ended?.toISOString() || null,
    durationMs: ended ? ended.getTime() - started.getTime() : null,
    exitCode,
    logPath,
    error,
  }
  const temporary = `${statusPath}.${process.pid}.tmp`
  fs.writeFileSync(temporary, `${JSON.stringify(payload, null, 2)}\n`)
  fs.renameSync(temporary, statusPath)
}

const writeChunk = (stream, chunk) => {
  stream.write(chunk)
  fs.writeSync(logFd, chunk)
}

const run = (label, argv, env = process.env, executable = process.execPath) => new Promise((resolve, reject) => {
  writeChunk(process.stdout, Buffer.from(`\n[${new Date().toISOString()}] ${label}\n`))
  activeChild = spawn(executable, argv, { cwd: root, env, stdio: ['inherit', 'pipe', 'pipe'] })
  activeChild.stdout.on('data', (chunk) => writeChunk(process.stdout, chunk))
  activeChild.stderr.on('data', (chunk) => writeChunk(process.stderr, chunk))
  activeChild.once('error', reject)
  activeChild.once('close', (code, signal) => {
    activeChild = undefined
    if (code === 0) resolve()
    else reject(new Error(`${label} failed with ${signal ? `signal ${signal}` : `exit code ${code}`}`))
  })
})

const stop = (signal) => {
  if (activeChild && !activeChild.killed) activeChild.kill(signal)
  writeStatus('FAILED', 128, `build interrupted by ${signal}`)
  fs.closeSync(logFd)
  process.exit(128)
}

process.once('SIGINT', () => stop('SIGINT'))
process.once('SIGTERM', () => stop('SIGTERM'))

const main = async () => {
  writeStatus('RUNNING')
  try {
    const typecheckArgs = ['--noEmit']
    if (buildDir) {
      // The release test prepares public inputs in a fresh private directory.
      // Exclusive directory/file creation rejects reused outputs and symlinks.
      fs.mkdirSync(path.join(buildDir, 'generated'))
      fs.mkdirSync(path.join(buildDir, 'dist'))
      const sourceConfig = path.join(root, 'tsconfig.json')
      const config = JSON.parse(fs.readFileSync(sourceConfig, 'utf8'))
      const typecheckConfig = path.join(buildDir, 'typecheck.json')
      fs.writeFileSync(typecheckConfig, `${JSON.stringify({
        extends: sourceConfig,
        compilerOptions: {
          paths: {
            ...config.compilerOptions.paths,
            '@/generated/wasm-integrity': [path.join(buildDir, 'generated/wasm-integrity.ts')],
          },
          typeRoots: [path.join(root, 'node_modules/@types'), path.join(root, 'node_modules')],
        },
      }, null, 2)}\n`, { flag: 'wx' })
      typecheckArgs.push('--project', typecheckConfig)
    }
    const wasmDir = path.join(buildDir || root, 'public', 'wasm').replace(/\$/g, () => '$$')
    // The WASM loader must not accept a trust anchor supplied by a download
    // or a JavaScript payment request. Use the same local pin as Vite.
    const xapTestnet = profile === 'xap-testnet'
    const xapBuild = profile === 'regtest' || xapTestnet
    const localData = buildDir && fs.existsSync(path.join(buildDir, 'xap'))
      ? path.join(buildDir, 'xap') : path.resolve(root, '../../xap-indexer/data', xapTestnet ? 'testnet' : '.')
    const pins = path.join(localData, 'plan/plan.json')
    const proofs = xapBuild && fs.existsSync(pins)
      ? JSON.parse(fs.readFileSync(pins, 'utf8')).Proofs ?? '' : ''
    if (typeof proofs !== 'string' || (proofs && !/^[a-f0-9]{64}$/.test(proofs))) {
      throw new Error('Invalid local XAP proof catalog pin')
    }
    await run('build wallet WASM', [
      '-C', path.resolve(root, '../sdk/wasm'), xapTestnet ? 'pwa-xap-testnet' : xapBuild ? 'pwa-xap-wasm' : 'pwa-wallet-wasm', 'PWA_WASM_DIR=' + wasmDir,
      ...(xapBuild ? ['XAP_PROOFS=' + proofs, 'XAP_PROOF_DIR=' + path.join(localData, 'plan/proofs').replace(/\$/g, () => '$$')] : []),
    ], process.env, 'make')
    await run('write version metadata', [path.join(root, 'scripts', 'write-version.cjs')])
    await run('write WASM integrity metadata', [path.join(root, 'scripts', 'write-integrity-manifest.cjs')])
    if (profile !== 'skip-check') {
      await run('typecheck', [path.join(root, 'node_modules', 'vue-tsc', 'bin', 'vue-tsc.js'), ...typecheckArgs])
    }
    const buildEnv = profile === 'root'
      ? { ...process.env, VITE_PWA_BASE_PATH: '/' }
      : process.env
    const modeArgs = xapBuild ? ['--mode', profile] : []
    await run('vite production build', [path.join(root, 'node_modules', 'vite', 'bin', 'vite.js'), 'build', ...modeArgs], buildEnv)
    writeStatus('PASSED', 0)
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error)
    writeChunk(process.stderr, Buffer.from(`\n${message}\n`))
    writeStatus('FAILED', 1, message)
    process.exitCode = 1
  } finally {
    fs.closeSync(logFd)
  }
}

void main()
