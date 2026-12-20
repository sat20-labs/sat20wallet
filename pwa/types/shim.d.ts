declare const __SAT20_APP_VERSION__: string
declare const __SAT20_BUILD_ID__: string

interface WindowEventMap {
  'sat20:wasm-runtime-error': CustomEvent<Error>
}

declare const __ETH_DEV_GENESIS__: string
declare const __XAP_DEV_INSTANCE__: string
declare const __XAP_DEV_VERIFY__: { proofs: string; files: Record<string, string> }
