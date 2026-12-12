import { AsyncLocalStorage } from 'node:async_hooks'
import { ChildProcess } from 'node:child_process'
import { channel } from 'node:diagnostics_channel'
import { mkdtempSync, realpathSync, rmSync } from 'node:fs'
import { createRequire } from 'node:module'
import { tmpdir } from 'node:os'
import { isAbsolute, join } from 'node:path'
import { pathToFileURL } from 'node:url'
import * as util from 'node:util'

const unknownClose = problem => ({status:'unknown', problem, mayHoldRunnerOpen:true})
const closeContracts = {
 browser: {
  scope:'direct-browser-only',
  fields:['spawned','closeRequested','closeWriteSucceeded','ack','eof','childClosed'],
 },
 vite: {
  scope:'vite-watcher-http-ws-direct-esbuild-only',
  fields:['viteClosed','watcherClosed','httpClosed','wsClosed','stdinFlushed','spawned','childClosed'],
 },
}

function checkCloseReceipt(contract, receipt) {
 if(typeof contract!=='string' || !Object.hasOwn(closeContracts,contract)) return unknownClose('unrecognized-owner-contract')
 const spec=closeContracts[contract]
 if(receipt?.scope!==spec.scope || receipt.descendants!=='unknown' ||
    !['confirmed','unknown','notRun'].includes(receipt.status) ||
    typeof receipt.mayHoldRunnerOpen!=='boolean' || !spec.fields.every(key=>typeof receipt[key]==='boolean')) {
  return unknownClose('missing-or-invalid-owner-receipt')
 }
 if(receipt.status==='confirmed' && (!spec.fields.every(key=>receipt[key]) ||
    receipt.exitCode!==0 || receipt.signal!==null || receipt.problem ||
    receipt.mayHoldRunnerOpen)) return unknownClose('invalid-confirmed-owner-receipt')
 if(receipt.status==='notRun' && (spec.fields.some(key=>receipt[key]) ||
    receipt.mayHoldRunnerOpen)) return unknownClose('invalid-not-run-owner-receipt')
 return receipt
}

// Resources belong to this runner invocation. Never remove shared dependencies.
export function createRunnerResources({ preserveOnUnconfirmed = false, expected, retainEvidence = false } = {}) {
 const resources=[]
 const required=preserveOnUnconfirmed && expected && typeof expected==='object' && !Array.isArray(expected) ?
  Object.entries(expected) : []
 const root=mkdtempSync(join(tmpdir(),'sat20-pwa-vite-'))
 let closing
 return { cacheDir:join(root,'cache'), ...(preserveOnUnconfirmed ? {rootDir:root} : {}),
  own(name,resource){resources.push({name,resource});return resource},
  close(primary){return closing??=(async()=>{
   const failures=[]
   const roles=[]
   for(const {name,resource} of resources.reverse()) {
    const contract=preserveOnUnconfirmed ? resource.closeEvidenceContract : undefined
    try {
     const receipt=await resource.close()
     if(preserveOnUnconfirmed) {
      roles.push({name, contract, receipt:contract===undefined ? {status:'closed'} : checkCloseReceipt(contract,receipt)})
     }
    } catch(error) {
     if(preserveOnUnconfirmed) roles.push({name,contract,receipt:unknownClose('resource-close-error')})
     else failures.push(new Error(`cleanup ${name} failed`,{cause:error}))
    }
   }
   if(preserveOnUnconfirmed) {
    const owned=roles.filter(role=>role.contract!==undefined)
    const countRole=name=>roles.filter(role=>role.name===name).length
    const mismatched=!required.length || required.some(([name,contract])=>
     !name || !Object.hasOwn(closeContracts,contract) || countRole(name)!==1 ||
     !owned.some(role=>role.name===name && role.contract===contract)) ||
     roles.some(role=>!required.some(([name,contract])=>role.name===name && role.contract===contract)) ||
     new Set(required.map(([,contract])=>contract)).size!==required.length
    if(mismatched) roles.push({name:'runner-close-roles',receipt:unknownClose('missing-duplicate-or-unexpected-owner')})
    let status=roles.some(({receipt})=>receipt.status==='unknown') ? 'unknown' :
     owned.every(({receipt})=>receipt.status==='confirmed') ? 'confirmed' : 'notRun'
    let retained=true
    if(status==='confirmed' && !primary && !retainEvidence) {
     try {
      rmSync(root,{recursive:true,force:true})
      retained=false
     } catch {
      roles.push({name:'runner-directory',receipt:{status:'unknown',problem:'cache-removal-error',mayHoldRunnerOpen:false}})
      status='unknown'
     }
    }
    return {status,roles,retained,mayHoldRunnerOpen:roles.some(({receipt})=>receipt.mayHoldRunnerOpen)}
   }
   try {rmSync(root,{recursive:true,force:true})} catch(error){failures.push(new Error('cleanup cache failed',{cause:error}))}
   if(failures.length){
    if(primary) console.error(JSON.stringify({event:'runner-cleanup-errors',count:failures.length,primary_preserved:true}))
    else throw new AggregateError(failures,'runner cleanup failed')
   } else if (process.env.SAT20_PWA_ACCEPTANCE_CAPTURE === '1') {
    console.log(JSON.stringify({event:'runner-cleanup-confirmed',scope:'owned-runner-resources'}))
   }
  })()}
 }
}

const require = createRequire(import.meta.url)
const childChannel = channel('child_process')
const viteOrigin = new AsyncLocalStorage()
let viteClaimed = false

function pinnedEsbuild() {
  if (process.versions.node !== '22.22.3' || process.platform !== 'darwin' || process.arch !== 'x64' ||
      typeof util.getCallSites !== 'function' || require('vite/package.json').version !== '7.3.6') {
    throw new Error('owned Vite cleanup requires the pinned Office runtime')
  }
  const fromVite = createRequire(require.resolve('vite/package.json'))
  if (fromVite('esbuild/package.json').version !== '0.28.1' ||
      fromVite('@esbuild/darwin-x64/package.json').version !== '0.28.1') {
    throw new Error('owned Vite cleanup requires the pinned esbuild package')
  }
  const source = realpathSync(fromVite.resolve('esbuild'))
  return {
    source,
    sourceURL: pathToFileURL(source).href,
    executable: realpathSync(fromVite.resolve('@esbuild/darwin-x64/bin/esbuild')),
  }
}

// Opt in only from a runner Node that owns one Vite server for its lifetime.
// Register the handle before start(); Vite creation/listen must run here, not
// in a shared pre-existing server. Proof covers watcher, HTTP, WS and the one
// directly spawned esbuild process; other descendants are not attested.
export function createOwnedVite({ timeoutMs = 10000 } = {}) {
  if (!Number.isSafeInteger(timeoutMs) || timeoutMs <= 0) throw new Error('invalid owned Vite close timeout')
  const token = {}
  let server, watcher, http, ws, pinned, target, watcherClose, wsClose, starting, closing
  let attempted = false, subscribed = false, closeStarted = false, viteClosed = false
  let startupSettled = false, listenInvoked = false
  let watcherClosed = false, httpClosed = false, wsClosed = false, stdinFlushed = false
  let problem
  const mark = reason => { problem ??= reason }

  function onChild({ process: child } = {}) {
    if (viteOrigin.getStore() !== token) return
    try {
      // Node publishes this object at construction, synchronously in the
      // originating call stack. It is evidence of neither spawn nor exit.
      const ownsOrigin = util.getCallSites(20).some(frame => frame.functionName === 'ensureServiceIsRunning' &&
        (frame.scriptName === pinned.source || frame.scriptName === pinned.sourceURL))
      if (!ownsOrigin || !(child instanceof ChildProcess)) {
        mark('unattributed-vite-child')
        return
      }
      if (target) {
        mark('multiple-vite-esbuild-children')
        return
      }
      let onClose
      target = { child, spawned: false, closed: null, exit: new Promise(resolve => { onClose = resolve }) }
      child.once('spawn', () => {
        try {
          if (typeof child.spawnfile !== 'string' || !isAbsolute(child.spawnfile) ||
              realpathSync(child.spawnfile) !== pinned.executable || !child.stdin || !child.stdout) {
            mark('esbuild-spawn-not-pinned')
            return
          }
          target.spawned = true
          child.stdin.on('error', () => mark('esbuild-stdin-error'))
          child.stdout.on('error', () => mark('esbuild-stdout-error'))
        } catch {
          mark('esbuild-spawn-unverified')
        }
      })
      child.once('error', () => mark('esbuild-child-error'))
      child.once('close', (code, signal) => {
        target.closed = { code, signal }
        onClose()
      })
    } catch {
      // Never rethrow from a global synchronous diagnostic subscriber.
      mark('vite-child-observer-error')
    }
  }

  function observeClose(resource, remember) {
    const originalClose = resource.close
    resource.close = function (...args) {
      // Observe the actual instance's promise called by Vite. No second close.
      const result = Reflect.apply(originalClose, this, args)
      if (this === resource) {
        remember(result && typeof result.then === 'function' ?
          Promise.resolve(result).then(() => true, () => false) : Promise.resolve(false))
      }
      return result
    }
  }

  function start(create, listen) {
    if (attempted || closeStarted || viteClaimed) throw new Error('owned Vite is single-use in its runner Node')
    attempted = true
    pinned = pinnedEsbuild()
    viteClaimed = true
    childChannel.subscribe(onChild)
    subscribed = true
    starting = viteOrigin.run(token, async () => {
      try {
        server = await create()
        watcher = server?.watcher
        http = server?.httpServer
        ws = server?.ws
        if (typeof server?.close !== 'function' || typeof watcher?.close !== 'function' ||
            typeof http?.once !== 'function' || http.listening || typeof ws?.close !== 'function') {
          mark('vite-resources-not-owned-before-listen')
          throw new Error('owned Vite must provide an observed watcher, WS and unstarted HTTP server')
        }
        observeClose(watcher, receipt => { watcherClose ??= receipt })
        observeClose(ws, receipt => { wsClose ??= receipt })
        http.once('close', () => {
          if (closeStarted) httpClosed = true
          else mark('vite-http-closed-before-owner-close')
        })
        // If create completed late, observe cleanup of this same server but
        // never initiate a new listener after the owner's close latch.
        if (closeStarted) throw new Error('owned Vite stopped before listen')
        listenInvoked = true
        await listen(server)
        if (closeStarted || !http.listening) throw new Error('owned Vite listener did not stay open')
        return server
      } finally {
        startupSettled = true
      }
    })
    return starting
  }

  async function finishOwnedVite() {
    let timer, expired = false
    try {
      // This may outlive the public receipt. Once this one create/listen has
      // settled, close only its own server, with a fresh and bounded deadline.
      await starting?.catch(() => {})
      if (!server) {
        mark('vite-instance-unavailable')
        return
      }
      const deadline = new Promise(resolve => {
        timer = setTimeout(() => {
          expired = true
          mark('owned-vite-cleanup-timeout')
          resolve()
        }, timeoutMs)
      })
      await Promise.race([deadline, viteOrigin.run(token, async () => {
        try {
          await server.close()
          viteClosed = true
          const [watcherProof, wsProof] = await Promise.all([watcherClose, wsClose])
          watcherClosed = watcherProof === true
          wsClosed = wsProof === true
          if (expired) return
          // Vite skips the HTTP close callback when no listen was invoked.
          // This permits owned EOF cleanup, but cannot earn full proof.
          if (server.watcher !== watcher || server.httpServer !== http || !watcherClosed ||
              (listenInvoked && !httpClosed) || http?.listening !== false || server.ws !== ws || !wsClosed) {
            mark('vite-watcher-http-or-ws-close-unconfirmed')
          }
          if (problem) return
          if (!target?.spawned || target.closed || !target.child.stdin.writable ||
              !target.child.stdout.readableFlowing || target.child.exitCode !== null ||
              target.child.signalCode !== null) {
            mark('owned-esbuild-not-available-for-eof')
            return
          }
          // esbuild drains stdout in its original handler. end() flushes
          // its existing queue and sends EOF without a signal.
          const flushed = new Promise(resolve => target.child.stdin.end(error => {
            stdinFlushed = !error
            if (error) mark('esbuild-eof-error')
            resolve()
          }))
          await Promise.all([flushed, target.exit])
          if (target.closed?.code !== 0 || target.closed?.signal !== null) mark('esbuild-bad-exit')
        } catch {
          mark('owned-vite-close-error')
        }
      })])
    } finally {
      clearTimeout(timer)
      if (subscribed) childChannel.unsubscribe(onChild)
    }
  }

  function close() {
    closeStarted = true
    return closing ??= (async () => {
      let timer, receiptTimedOut = false
      const result = () => ({
        status: !attempted ? 'notRun' : !receiptTimedOut && !problem && viteClosed && watcherClosed && httpClosed && wsClosed &&
          stdinFlushed && target?.spawned && target.closed?.code === 0 && target.closed.signal === null ? 'confirmed' : 'unknown',
        scope: 'vite-watcher-http-ws-direct-esbuild-only', descendants: 'unknown',
        startupSettled, listenInvoked, viteClosed, watcherClosed, httpClosed, wsClosed, stdinFlushed,
        spawned: Boolean(target?.spawned),
        childClosed: Boolean(target?.closed), exitCode: target?.closed?.code, signal: target?.closed?.signal,
        problem: receiptTimedOut ? 'owned-vite-receipt-timeout' : problem,
        mayHoldRunnerOpen: attempted && (!startupSettled || !viteClosed || !watcherClosed || !httpClosed ||
          !wsClosed || !target?.closed),
      })
      try {
        if (!attempted) return result()
        const timeout = new Promise(resolve => {
          timer = setTimeout(() => {
            receiptTimedOut = true
            resolve()
          }, timeoutMs)
        })
        await Promise.race([timeout, finishOwnedVite().catch(() => mark('owned-vite-close-error'))])
        // An unknown receipt is final. The single cleanup continuation may
        // still finish, but does not rewrite this result or delete resources.
        return result()
      } finally {
        clearTimeout(timer)
      }
    })()
  }

  return { start, close, closeEvidenceContract: 'vite' }
}
