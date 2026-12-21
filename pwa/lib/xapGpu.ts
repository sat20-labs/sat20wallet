// Only the regtest app installs this provider. The WASM module keeps the
// original CPU prover until hardware is available for an approved payment.
type ProverModule = typeof import('virtual:xap-webgpu')
type Prover = Awaited<ReturnType<ProverModule['prepare']>>
export type WarmProofs = () => Promise<Prover | null>

async function start(load: () => Promise<ProverModule>): ReturnType<WarmProofs> {
  if (!('gpu' in navigator)) return null
  const start = performance.now()
  try {
    const { prepare } = await load()
    const hw = await prepare()
    const { initMs, pipelineMs, vendor, architecture } = hw.info
    performance.measure('xap-gpu-ready', { start, detail: { initMs, pipelineMs, vendor, architecture } })
    return hw
  } catch {
    // An unavailable adapter must not prevent balance recovery or a CPU payment.
    console.warn('XAP WebGPU unavailable, using the wallet WASM prover')
    return null
  }
}

export function warmXapProofs(load: () => Promise<ProverModule>): WarmProofs {
  let pending: ReturnType<WarmProofs> | undefined
  return () => (pending ??= start(load))
}

export async function withXapGpu<T>(hw: Prover | null, confirm: () => Promise<T>): Promise<T> {
  if (!hw || hw.info.errors) return confirm()
  const host = globalThis as typeof globalThis & { xapHardware?: Prover }
  if (host.xapHardware) throw new Error('XAP prover already active')
  hw.info.high = hw.info.alloc
  hw.info.proofMs = 0
  hw.info.uploadBytes = hw.info.uploadCalls = hw.info.uploadAllocs = 0
  host.xapHardware = hw
  const start = performance.now()
  try {
    return await confirm()
  } finally {
    delete host.xapHardware
    hw.release()
    const { high, alloc, ntt, errors, size, proofMs, uploadBytes, uploadCalls, uploadAllocs } = hw.info
    performance.clearMeasures('xap-gpu-confirm')
    performance.measure('xap-gpu-confirm', { start, detail: {
      high, alloc, ntt, errors, size, proofMs, uploadBytes, uploadCalls, uploadAllocs,
    } })
  }
}
