// Mount the private-asset component on the SDK's isolated regtest page.
// The fixture owns two disposable HD wallets. Only balance recovery is
// exposed to this component. Payment uses the SDK's existing test driver.
import { build } from 'vite'
import vue from '@vitejs/plugin-vue'
import { fileURLToPath } from 'node:url'

const root = fileURLToPath(new URL('../../', import.meta.url))
const entry = root + 'xap-asset-page.mjs'

export async function assetPage(pin) {
  const result = await build({
    configFile: false,
    publicDir: false,
    root,
    mode: 'regtest',
    logLevel: 'error',
    define: {
      'process.env.NODE_ENV': JSON.stringify('production'),
      __XAP_DEV_VERIFY__: JSON.stringify({ proofs: pin }),
    },
    resolve: { alias: { '@': root.slice(0, -1) } },
    plugins: [
      vue(),
      {
        name: 'xap-regtest-assets',
        resolveId(id) {
          if (id === entry) return id
        },
        load(id) {
          if (id === root + 'utils/sat20.ts')
            return 'export default { getDevPrivate(...args) { return globalThis.readHoldings(...args) } }'
          if (id === entry)
            return `
              import { createApp } from 'vue'
              import { createI18n } from 'vue-i18n'
              import en from './locales/en.json'
              import Assets from './components/wallet/XAPPrivate.vue'
              export function mount(warm) {
                const app = createApp(Assets, { chain: 2 })
                app.use(createI18n({ legacy: false, locale: 'en', messages: { en } }))
                app.provide('xapWarmProofs', warm)
                app.mount(document.body.appendChild(document.createElement('main')))
                return () => app.unmount()
              }`
        },
      },
    ],
    build: {
      write: false,
      target: 'esnext',
      lib: { entry, formats: ['iife'], name: 'assetPage' },
    },
  })
  return result[0].output[0].code
}
