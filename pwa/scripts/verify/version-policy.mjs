import assert from 'node:assert/strict'
import {readFile} from 'node:fs/promises'
import ts from 'typescript'
const transpile=s=>ts.transpileModule(s,{compilerOptions:{target:ts.ScriptTarget.ES2022,module:ts.ModuleKind.ES2022}}).outputText
const url=s=>`data:text/javascript;base64,${Buffer.from(s).toString('base64')}`
const source=await readFile(new URL('../../utils/versionPolicy.ts',import.meta.url),'utf8')
const policyURL=url(transpile(source));const {VersionPolicy}=await import(policyURL)
const wasmErrorSource=await readFile(new URL('../../utils/wasmError.ts',import.meta.url),'utf8')
globalThis.fixtureWasmError=await import(url(transpile(wasmErrorSource)))
const make=()=>new VersionPolicy('1.2.3','20260909T010000Z')
const release={version:'1.2.3',buildId:'20260909T010000Z',minVersion:'1.0.0',forceUpdate:false}
let p=make();assert.equal(p.blocked,false);p.begin(false)(); // first unknown retains capability
assert.equal(p.accept({...release,minVersion:'2.0.0'}),true);assert.equal(p.blocked,true)
assert.equal(p.accept({version:'bad'}),false);assert.equal(p.blocked,true) // invalid/offline never clears known
const newerBuild={...release,buildId:'20260909T020000Z'}
const newerVersion={...release,version:'1.2.4'}
for(const info of [newerBuild,newerVersion]){
 p=make();assert.equal(p.accept(info),true);assert.equal(p.isNew(info),true)
 assert.equal(p.blocked,false,'a normal update must allow wallet writes');p.begin(false)()
}
for(const [build,blocked] of [['20260909T020000Z',true],['20260909T000000Z',false],['garbage',false],['20260230T010000Z',false],['20260909T010000Z',false]]){p=make();p.accept({...release,buildId:build,forceUpdate:true});assert.equal(p.blocked,blocked)}
p=make();p.accept({...release,version:'1.2.4',forceUpdate:true});assert.equal(p.blocked,true)
p=make();const finish=p.begin(false);let updated=false;const wait=p.waitForUpdate().then(()=>{updated=true});assert.throws(()=>p.begin(false));assert.equal(updated,false);finish();await wait;assert.equal(updated,true);p.updateFailed();assert.equal(p.updating,false)
// Exercise the actual shared cache module across reload/environment/release.
const values=new Map();globalThis.localStorage={getItem:k=>values.get(k)??null,setItem:(k,v)=>values.set(k,v)}
const sharedSource=await readFile(new URL('../../utils/pwaVersionPolicy.ts',import.meta.url),'utf8')
const shared=async(build='20260909T010000Z',mode='production',nonce='')=>{
 let text=transpile(sharedSource).replace(/import \{ ref \} from 'vue';/, 'const ref=value=>({value});').replace("from './versionPolicy'",`from '${policyURL}'`).replaceAll('__SAT20_APP_VERSION__',"'1.2.3'").replaceAll('__SAT20_BUILD_ID__',JSON.stringify(build)).replaceAll('import.meta.env.VITE_SAT20_VERSION_URL',"''").replaceAll('import.meta.env.BASE_URL',"'/pwa/'").replaceAll('import.meta.env.MODE',JSON.stringify(mode));
 return import(url(text+'\n//'+nonce))
}
const singleton=await shared();singleton.acceptVersionPolicy(newerBuild)
const reloaded=await shared(undefined,undefined,'optional-reload')
assert.equal(reloaded.versionPolicy.blocked,false)
assert.equal(reloaded.versionPolicy.isNew(reloaded.versionPolicy.remote),true)
singleton.acceptVersionPolicy({...release,minVersion:'2.0.0'})
assert.equal((await shared(undefined,undefined,'reload')).versionPolicy.blocked,true)
assert.equal((await shared('20260909T030000Z')).versionPolicy.blocked,false)
assert.equal((await shared(undefined,'development')).versionPolicy.blocked,false)
// Real facade modules; only WASM and browser diagnostics are replaced.
globalThis.fixturePolicy=singleton
let calls=0
const helpers=`const {beginVersionDispatch}=globalThis.fixturePolicy;
const tryit=fn=>async(...args)=>{try{return [undefined,await fn(...args)]}catch(e){return [e,undefined]}};
const walletRequestSessionGuard=()=>()=>{};
const beginWalletAwaitTrace=()=>()=>{};
const noteWasmOperation=()=>{};\n`
const facades=[]
for(const name of ['sat20','stp','accountManagement']){
 let text=transpile(await readFile(new URL(`../../utils/${name}.ts`,import.meta.url),'utf8'))
 text=text.replace(/^import \{([^}]+)\} from '@\/utils\/wasmError';?$/gm,'const {$1} = globalThis.fixtureWasmError')
 text=text.replace(/^import .*?;\n/gm,'')
 facades.push((await import(url(helpers+text))).default)
}
const mutations=[()=>facades[0].sendAssets('a','::','330',1),()=>facades[1].openChannel('a','1','1'),
 ()=>facades[0].prepareRGB11Transfer({}),()=>facades[0].confirmRGB11Transfer('transfer'),
 ()=>facades[0].cancelRGB11Transfer('transfer'),()=>facades[0].importRGB11Contract('fixture'),
 ()=>facades[2].fundAutopay({}),()=>facades[0].switchWallet('1'),()=>facades[0].switchAccount(1)]
globalThis.sat20wallet_wasm=new Proxy({}, {get:()=>async()=>{calls++;return {code:0,data:{ok:true}}}})
globalThis.sat20account_wasm=globalThis.sat20wallet_wasm
globalThis.sat20stp_wasm=globalThis.sat20wallet_wasm
for(const info of [{...release,minVersion:'2.0.0'},{...newerBuild,forceUpdate:true}]){
 singleton.acceptVersionPolicy(info)
 for(const mutate of mutations){
  const before=calls
  const error=await Promise.resolve().then(mutate).then(result=>result?.[0],error=>error)
  assert.match(error?.message ?? '',/update required/)
  assert.equal(calls,before)
 }
}
await facades[0].getVersion();await facades[2].getAccountView();assert.equal(calls,2)
singleton.acceptVersionPolicy(newerBuild)
for(const mutate of mutations){
 const before=calls
 const result=await mutate()
 assert.deepEqual(result?.ok ? result : result?.[1],{ok:true})
 assert.equal(calls,before+1)
}
// Once dispatched, an update waits for the original result and preserves it.
singleton.acceptVersionPolicy(release)
let resolveWasm
let resolveQueries
const pendingQuery=new Promise(r=>resolveQueries=r)
globalThis.sat20wallet_wasm={
 sendAssets:async()=>{calls++;return new Promise(r=>resolveWasm=r)},
 getAssetSummary:()=>pendingQuery,
 getAssetTickerCatalog:()=>pendingQuery,
 getRGB11View:()=>pendingQuery,
}
globalThis.sat20account_wasm={getAccountView:()=>pendingQuery}
const reads=[facades[0].getAssetSummary('a'),facades[0].getAssetTickerCatalog('rgb11'),facades[0].getRGB11View(),facades[2].getAccountView()]
const inFlight=mutations[0]();await new Promise(r=>setTimeout(r,0))
assert.equal(singleton.versionPolicy.activeWrites,1)
singleton.acceptVersionPolicy({...release,minVersion:'2.0.0'})
let drained=false;const drain=singleton.versionPolicy.waitForUpdate().then(()=>drained=true)
assert.equal(drained,false)
reads.push(facades[2].getAccountView())
resolveWasm({code:0,data:{txId:'preserved'}})
const [error,result]=await inFlight;await drain
assert.equal(error,undefined);assert.equal(result.txId,'preserved');assert.equal(drained,true)
assert.equal(singleton.versionPolicy.activeWrites,0,'pending reads must not delay activation')
resolveQueries({code:0,data:{ok:true}})
const results=await Promise.all(reads)
assert.deepEqual(results,[[undefined,{ok:true}],[undefined,{ok:true}],[undefined,{ok:true}],{ok:true},{ok:true}])
// Unlock can run before an enforced update starts, but it can write durable
// recovery state, so activation must wait for the original WASM call.
let finishUnlock
let unlockCalls = 0
globalThis.sat20wallet_wasm.unlockWallet = () => {
 unlockCalls++
 return new Promise(resolve => { finishUnlock = resolve })
}
singleton.versionPolicy.updateFailed()
const unlocking = facades[0].unlockWallet('fixture')
await Promise.resolve()
assert.equal(unlockCalls, 1, 'a known required update must not prevent unlock before activation')
let unlockDrained = false
const unlockDrain = singleton.versionPolicy.waitForUpdate().then(() => { unlockDrained = true })
await Promise.resolve()
assert.equal(unlockDrained, false, 'update must wait for the in-flight wallet unlock')
const [duplicateUnlock] = await facades[0].unlockWallet('fixture')
assert.match(duplicateUnlock?.message ?? '', /update required/)
assert.equal(unlockCalls, 1, 'no new unlock may start during update')
finishUnlock({code: 0, data: {walletId: '1'}})
assert.deepEqual(await unlocking, [undefined, {walletId: '1'}])
await unlockDrain
assert.equal(singleton.versionPolicy.activeWrites, 0)
console.log('Version policy, cache and current facade boundary checks passed')
