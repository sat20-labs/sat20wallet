declare const __SAT20_APP_VERSION__: string
declare const __SAT20_BUILD_ID__: string

interface WindowEventMap {
  'sat20:wasm-runtime-error': CustomEvent<Error>
}

declare const __ETH_DEV_GENESIS__: string
declare const __XAP_DEV_INSTANCE__: string
declare const __XAP_DEV_VERIFY__: { proofs: string; files: Record<string, string> }

declare module 'virtual:xap-webgpu' {
  export function prepare(): Promise<{
    info: {
      errors: number; initMs: number; pipelineMs: number; high: number; alloc: number; ntt: number
      vendor: string; architecture: string; size: number; proofMs: number
      uploadBytes: number; uploadCalls: number; uploadAllocs: number
    }
    release(): void
    close(): void
  }>
}
