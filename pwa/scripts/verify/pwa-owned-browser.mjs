import { spawn } from 'node:child_process'
import { mkdirSync, realpathSync, statSync, writeSync } from 'node:fs'
import { createRequire } from 'node:module'
import { homedir } from 'node:os'
import { dirname, isAbsolute, join } from 'node:path'
// Node writes only to the anonymous pipe inherited from this Go invocation.
export async function registerOwnedBrowser(browser) {
 const raw=process.env.SAT20_PWA_BROWSER_OWNER_FD
 if(!raw) return
 const fd=Number(raw)
 if(!Number.isInteger(fd)||fd<3) throw new Error('invalid owner pipe descriptor')
 const session=await browser.newBrowserCDPSession()
 try {
  const {processInfo}=await session.send('SystemInfo.getProcessInfo')
  const pid=Number(processInfo.find(p=>p.type==='browser')?.id)
  if(!Number.isSafeInteger(pid)||pid<=1) throw new Error('missing owned browser PID')
  writeSync(fd,JSON.stringify({node:process.pid,browser:pid,pids:processInfo.map(p=>Number(p.id))})+'\n')
 } finally { await session.detach() }
}

const require = createRequire(import.meta.url)
const closeID = 2147483647
const maxFrame = 64 * 1024 * 1024

function isRecord(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function isCDPFrame(message) {
  if (!isRecord(message) || (Object.hasOwn(message, 'sessionId') &&
      (typeof message.sessionId !== 'string' || !message.sessionId.trim()))) return false
  const hasResult = Object.hasOwn(message, 'result')
  const hasError = Object.hasOwn(message, 'error')
  if (Object.hasOwn(message, 'id')) {
    return Number.isSafeInteger(message.id) && message.id > 0 && !Object.hasOwn(message, 'method') &&
      hasResult !== hasError &&
      (hasResult ? isRecord(message.result) : isRecord(message.error) &&
        Number.isInteger(message.error.code) && typeof message.error.message === 'string')
  }
  return !hasResult && !hasError && typeof message.method === 'string' && Boolean(message.method.trim()) &&
    (!Object.hasOwn(message, 'params') || isRecord(message.params))
}

// Pinned Playwright 1.61.1 Chromium defaults for the existing headless,
// non-persistent launch. No new browser, security or networking flags.
const disabledFeatures = [
  'AvoidUnnecessaryBeforeUnloadCheckSync', 'BoundaryEventDispatchTracksNodeRemoval',
  'DestroyProfileOnBrowserClose', 'DialMediaRouteProvider', 'GlobalMediaControls',
  'HttpsUpgrades', 'LensOverlay', 'MediaRouter', 'PaintHolding',
  'ThirdPartyStoragePartitioning', 'Translate', 'AutoDeElevate', 'RenderDocument',
  'OptimizationHints', 'msForceBrowserSignIn', 'msEdgeUpdateLaunchServicesPreferredVersion',
]
function pinnedArgs(profileDir) {
  return [
    '--disable-field-trial-config', '--disable-background-networking',
    '--disable-background-timer-throttling', '--disable-backgrounding-occluded-windows',
    '--disable-back-forward-cache', '--disable-breakpad', '--disable-client-side-phishing-detection',
    '--disable-component-extensions-with-background-pages', '--disable-component-update',
    '--no-default-browser-check', '--disable-default-apps', '--disable-dev-shm-usage',
    '--disable-edgeupdater', '--disable-extensions',
    '--disable-features=' + disabledFeatures.join(','),
    ...(process.env.PLAYWRIGHT_LEGACY_SCREENSHOT ? [] : ['--enable-features=CDPScreenshotNewSurface']),
    '--allow-pre-commit-input', '--disable-hang-monitor', '--disable-ipc-flooding-protection',
    '--disable-popup-blocking', '--disable-prompt-on-repost', '--disable-renderer-backgrounding',
    '--force-color-profile=srgb', '--metrics-recording-only', '--no-first-run',
    '--password-store=basic', '--use-mock-keychain', '--no-service-autorun', '--export-tagged-pdf',
    '--disable-search-engine-choice-screen', '--unsafely-disable-devtools-self-xss-warnings',
    '--edge-skip-compat-layer-relaunch', '--disable-infobars', '--disable-search-engine-choice-screen',
    '--disable-sync', '--enable-unsafe-swiftshader', '--headless', '--hide-scrollbars', '--mute-audio',
    '--blink-settings=primaryHoverType=2,availableHoverTypes=2,primaryPointerType=4,availablePointerTypes=4',
    '--no-sandbox', `--user-data-dir=${profileDir}`, '--remote-debugging-pipe', '--no-startup-window',
  ]
}

function pinnedShell(executablePath) {
  if (process.platform !== 'darwin' || process.arch !== 'x64' ||
      require('playwright/package.json').version !== '1.61.1' ||
      require('playwright-core/package.json').version !== '1.61.1') {
    throw new Error('private Chromium pipe not approved for this runtime')
  }
  const expected = join(homedir(), 'Library', 'Caches', 'ms-playwright',
    'chromium_headless_shell-1228', 'chrome-headless-shell-mac-x64', 'chrome-headless-shell')
  const selected = executablePath ?? expected
  if (!isAbsolute(selected) || realpathSync(selected) !== realpathSync(expected) ||
      !statSync(selected).isFile()) throw new Error('private Chromium pipe requires the pinned Headless Shell')
  return selected
}

// Register this handle with the runner before connect(). Only connect() spawns,
// and all shutdown claims concern the direct ChildProcess, never descendants.
export function startOwnedPipeBrowser({ executablePath, profileDir, artifactsDir, timeoutMs = 10000 }) {
  if (typeof profileDir !== 'string' || typeof artifactsDir !== 'string' ||
      !isAbsolute(profileDir) || !isAbsolute(artifactsDir) || profileDir === artifactsDir ||
      dirname(profileDir) !== dirname(artifactsDir) || !Number.isSafeInteger(timeoutMs) || timeoutMs <= 0) {
    throw new Error('private Chromium pipe requires fresh sibling resource directories and a timeout')
  }
  let child, input, output, detached = false, attempted = false, closing
  let spawned = false, closeRequested = false, closeWriteSucceeded = false, ack = false, eof = false, ended, problem
  let buffer = [], bufferSize = 0
  let changed = () => {}

  function detach(reason) {
    if (detached) return
    detached = true
    const notify = transport.onclose
    transport.onmessage = undefined
    if (notify) queueMicrotask(() => notify(reason))
  }
  function fail(reason) {
    problem ??= reason
    detach('private Chrome pipe unavailable')
    changed()
  }
  function write(message, onWrite) {
    if (!input?.writable || eof || ended || problem) throw new Error('private Chrome pipe is not writable')
    input.write(JSON.stringify(message) + '\0', error => {
      if (onWrite) onWrite(error)
      else if (error) fail('pipe-write')
    })
  }
  const transport = {
    send(message) {
      if (detached || message.id === closeID) throw new Error('private Chrome CDP attachment unavailable')
      write(message)
    },
    close() { detach('Playwright detached') },
    onmessage: undefined,
    onclose: undefined,
  }

  function consume(chunk) {
    // Keep draining even after the Playwright attachment has detached. A
    // control reply on the same private pipe belongs only to this owner.
    if (problem) return
    let start = 0
    while (start < chunk.length) {
      const delimiter = chunk.indexOf(0, start)
      const part = chunk.subarray(start, delimiter === -1 ? chunk.length : delimiter)
      bufferSize += part.length
      if (bufferSize > maxFrame) {
        fail('pipe-frame-too-large')
        return
      }
      buffer.push(part)
      if (delimiter === -1) return
      let message
      try {
        message = JSON.parse(Buffer.concat(buffer, bufferSize).toString('utf8'))
        if (!isCDPFrame(message)) throw new Error()
      } catch {
        fail('pipe-frame-invalid')
        return
      }
      buffer = []
      bufferSize = 0
      start = delimiter + 1
      if (message.id === closeID) {
        if (!closeRequested || ack || !Object.hasOwn(message, 'result') || Object.hasOwn(message, 'sessionId')) {
          fail('browser-close-not-acknowledged')
          return
        }
        ack = true
        changed()
      } else if (!detached) {
        // Mirror Playwright's dispatch on a later turn, not inside stream I/O.
        setImmediate(() => transport.onmessage?.(message))
      }
    }
  }

  async function connect(chromium) {
    if (attempted || closing) throw new Error('private Chromium owner is single-use')
    attempted = true
    if (typeof chromium?.connectOverCDP !== 'function') throw new Error('Chromium CDP transport is unavailable')
    const shell = pinnedShell(executablePath)
    mkdirSync(profileDir, { mode: 0o700 })
    mkdirSync(artifactsDir, { mode: 0o700 })
    child = spawn(shell, pinnedArgs(profileDir), { stdio: ['ignore', 'ignore', 'ignore', 'pipe', 'pipe'] })
    child.once('spawn', () => { spawned = true })
    child.once('error', () => fail('browser-child-error'))
    child.once('close', (code, signal) => {
      ended = { code, signal }
      changed()
    })
    input = child.stdio[3]
    output = child.stdio[4]
    if (!input || !output) {
      fail('private-pipes-unavailable')
      throw new Error('private Chromium pipes were not created')
    }
    input.on('error', () => fail('pipe-write'))
    output.on('error', () => fail('pipe-read'))
    output.on('data', consume)
    output.once('end', () => {
      eof = true
      if (bufferSize) fail('pipe-truncated-frame')
      detach('private Chrome pipe reached EOF')
      changed()
    })
    return chromium.connectOverCDP(transport, { noDefaults: true, artifactsDir, timeout: timeoutMs })
  }

  function close() {
    return closing ??= new Promise(resolve => {
      const receipt = () => ({
        status: !attempted ? 'notRun' : spawned && closeWriteSucceeded && ack && eof && ended?.code === 0 &&
          ended.signal === null && !problem ? 'confirmed' : 'unknown',
        scope: 'direct-browser-only', descendants: 'unknown', spawned, closeRequested, closeWriteSucceeded,
        ack, eof, childClosed: Boolean(ended), exitCode: ended?.code, signal: ended?.signal, problem,
        // Other handles and descendants are not attested by this receipt.
        mayHoldRunnerOpen: Boolean(child && !ended || input && !input.destroyed || output && !output.destroyed),
      })
      const finish = () => {
        clearTimeout(timer)
        changed = () => {}
        resolve(receipt())
      }
      const timer = setTimeout(() => {
        problem ??= closeRequested && !closeWriteSucceeded ? 'browser-close-write-unconfirmed' : 'browser-close-timeout'
        finish()
      }, timeoutMs)
      changed = () => {
        if (problem) finish()
        else if (closeWriteSucceeded && eof && ended) {
          if (!ack) problem = 'browser-close-not-acknowledged'
          else if (!spawned || ended.code !== 0 || ended.signal !== null) problem = 'browser-bad-exit'
          finish()
        }
      }
      detach('private Chromium owner closing')
      if (!child || problem || eof || ended) {
        if (attempted) problem ??= 'browser-unavailable-before-owner-close'
        finish()
        return
      }
      try {
        closeRequested = true
        write({ id: closeID, method: 'Browser.close' }, error => {
          if (error) fail('browser-close-write-error')
          else {
            closeWriteSucceeded = true
            changed()
          }
        })
      } catch {
        fail('browser-close-not-sent')
      }
    })
  }

  return { connect, close, closeEvidenceContract: 'browser' }
}
