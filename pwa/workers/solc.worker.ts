declare const __SAT20_SOLC_PATH__: string

type Compiler = { version(): string; compile(input: string): string }
let loading: Promise<{ default: Compiler }> | undefined
self.onmessage = async ({ data }: MessageEvent<{ id: number; input: string }>) => {
  if (!Number.isSafeInteger(data?.id) || typeof data.input !== 'string') return
  try {
    // Some dedicated workers lack WorkerNavigator.serviceWorker. The virtual
    // asset has no file on the server and older SWs reject unknown assets.
    if ('serviceWorker' in navigator && !navigator.serviceWorker?.controller) {
      throw new Error('Solidity compiler requires a controlling service worker')
    }
    const base = new URL(import.meta.env.BASE_URL, self.location.origin).pathname
    const url = base.replace(/\/$/, '') + __SAT20_SOLC_PATH__
    loading ??= import(/* @vite-ignore */ url)
    const { default: compiler } = await loading
    const version = compiler.version()
    const output = compiler.compile(data.input)
    self.postMessage({ id: data.id, version, output })
  } catch (error) {
    self.postMessage({ id: data.id, error: error instanceof Error ? error.message : 'Solidity compiler failed' })
  }
}
