import { xapBTC, xapSN } from '@/utils/networkMode'
import type { RGBView, RGBSendRequest, RGBTransferView, RGBInvoiceRequest, RGBReceiveView, RGBIssueRequest, RGBAssetView, RGBTransferFile, ExportFile, TickerInfoResult } from './walletViews'
import { beginWalletAwaitTrace } from '@/utils/walletAwaitTrace'
import { beginVersionDispatch } from '@/utils/pwaVersionPolicy'
import { tryit } from 'radash'
import { walletRequestSessionGuard } from '@/lib/walletSession'
import { noteWasmOperation } from '@/utils/wasmRuntimeDiagnostics'
import { wasmResponseError } from '@/utils/wasmError'

export interface MnemonicValidation {
  normalized: string
  language: 'english'
  wordCount: string
  fingerprint: string
  accountId: string
  address: string
}
export interface SettingsUTXORelease {
  token: string
  chain: 'btc' | 'satsnet'
  outpoint: string
  reason: string
  account_index: number
  rgb: boolean
  discard_rgb?: boolean
  damaged: boolean
  independent_guard: boolean
}
export interface MarketOrder {
  Template: 'amm.tc' | 'limitorder.tc'
  Contract: string
  Ticker: string
  Action: 'buy' | 'sell' | 'add' | 'remove' | 'deploy' | 'cancel' | 'close'
  Mode: string
  Amount: string
  Price: string
  Sats: string
  Minimum: string
  Order: string
}
export interface MarketRow extends Pick<MarketOrder, 'Contract' | 'Template' | 'Ticker' | 'Order' | 'Price' | 'Amount' | 'Mode' | 'Sats'> {
  Mine: boolean
  Ready: boolean
  Creator: boolean
  Closed: boolean
  Side: string
  Reserve: string
  Shares: string
  Owned: string
}
export interface MarketReview extends MarketOrder {
  Side: string
  Remaining: string
  UnitPrice: string
  Owner: string
  Height: number
  ExecutionGas: string
  ResultGas: string
  NetworkGas: string
  FundingSats: string
  ServiceSats: string
  ContractID: string
}
export interface XAPActivity {
  txid: string
  height: number
  position: number
  action: string
  state: string
  index?: number
  destination?: number
  anchor?: string
}
export interface DevPaymentView {
  inputCount?: number
  changeAssets?: number
  address: string
  balance?: string
  to?: string
  amount?: string
  satFee?: number
  recipientSat?: number
  gasFee?: string
  anchor?: string
  maxFee?: string
  state?: string
  txid?: string
  height?: string
  fee?: string
}
export interface XAPTAccount {
  chain: number
  address: string
  ready: boolean
  reason?: string
  assets: Array<{ ticker: string; deploy_id: string; spendable: string; immature: string; incoming?: string }>
}
export type AssetAction = {
  action: 'deploy' | 'mint' | 'burn'
  ticker: string
  amount: string
  precision: number
  supply: string
  selfMint: boolean
}
export type MOpening = { point: string; proof: string; amount: string; ticker: string }
export type XAPMode = 'C' | 'M' | 'F'
export interface PrivateView {
  chain: number
  mode: XAPMode
  snapshot?: string
  assets?: Array<{ ticker: string; spendable: string; immature: string }>
  recipient?: string
}
type DevResult<T> = Promise<[Error | undefined, T | undefined]>

class WalletManager {
  getDevETHAddress(): DevResult<DevPaymentView> {
    return this._handleRequest('getDevETHAddress', '{}')
  }
  getDevETH(txid = ''): DevResult<DevPaymentView> {
    return this._handleRequest('getDevETH', JSON.stringify({ genesis: __ETH_DEV_GENESIS__, txid }))
  }
  previewDevETH(to: string, amount: string): DevResult<{id: string; payment: DevPaymentView}> {
    return this._handleRequest('previewDevETH', JSON.stringify({ genesis: __ETH_DEV_GENESIS__, to, amount }))
  }
  confirmDevPayment(id: string): DevResult<DevPaymentView> {
    return this._handleRequest('confirmDevPayment', JSON.stringify({ id }))
  }
  previewDevXAPT(source: number, ticker: string, deployID: string, destination: number, to: string, amount: string, merge = false): DevResult<{ id: string; payment: DevPaymentView }> {
    const payment = { instance: __XAP_DEV_INSTANCE__, genesis: __ETH_DEV_GENESIS__, source, ticker, deployID, destination, to, amount }
    return this._handleRequest('previewDevXAPT', JSON.stringify({ payment, merge, ...(source === xapSN ? __XAP_DEV_VERIFY__ : {}) }))
  }
  previewDevAsset(asset: AssetAction): DevResult<{ id: string; payment: DevPaymentView }> {
    return this._handleRequest('previewDevAsset', JSON.stringify({ instance: __XAP_DEV_INSTANCE__, chain: xapBTC, asset }))
  }
  devDisclosure(chain: number, point: string, incoming: boolean, disclosure: string): DevResult<MOpening> {
    return this._handleRequest('devDisclosure', JSON.stringify({ instance: __XAP_DEV_INSTANCE__, chain,
      point, incoming, disclosure, ...__XAP_DEV_VERIFY__ }))
  }
  getXAPMarkets(): DevResult<{ rows: MarketRow[]; height: number; enabled: boolean }> {
    return this._handleRequest('getXAPMarkets', JSON.stringify({ instance: __XAP_DEV_INSTANCE__, ticker: '*' }))
  }
  previewXAPMarket(market: MarketOrder): DevResult<{ issue?: 'funds'; id?: string; review?: MarketReview; relation?: string; reuse?: boolean }> {
    return this._handleRequest('previewXAPMarket', JSON.stringify({ instance: __XAP_DEV_INSTANCE__, chain: xapSN, market, ...__XAP_DEV_VERIFY__ }))
  }
  getXAPActivity(chain: number): DevResult<XAPActivity[]> {
    return this._handleRequest('getXAPActivity', JSON.stringify({ instance: __XAP_DEV_INSTANCE__, chain, ...__XAP_DEV_VERIFY__ }))
  }
  trackDevXAPT(chain: number, txid: string, register = false, index?: number): DevResult<DevPaymentView> {
    return this._handleRequest(register ? 'registerDevXAPT' : 'trackDevXAPT',
      JSON.stringify({ instance: __XAP_DEV_INSTANCE__, genesis: __ETH_DEV_GENESIS__, chain, txid, index, ...__XAP_DEV_VERIFY__ }))
  }
  previewDevPrivate(chain: number, mode: XAPMode | 'T', destination: number, target: XAPMode | 'T', deployID: string, ticker: string, amount: string, to: string, satFee: number, merge: boolean, relation = '', data?: Uint8Array, snapshot?: string):
    DevResult<{ issue?: 'mergeNeeded' | 'missingLayout'; relation?: string; reuse?: boolean; id?: string; payment?: DevPaymentView }> {
    const request = { chain, mode, destination, target, deployID, ticker, amount, to, satFee, merge, relation, instance: __XAP_DEV_INSTANCE__, genesis: __ETH_DEV_GENESIS__, ...(snapshot ? { snapshot } : __XAP_DEV_VERIFY__) }
    return this._handleRequest('previewDevPrivate', JSON.stringify(request), ...(data ? [data] : []))
  }
  prepareDevPrivate(id: string, data?: Uint8Array): DevResult<{ id: string }> {
    if (!data) return this._handleRequest('previewDevPrivate', JSON.stringify({ id }))
    return this._handleRequest('previewDevPrivate', JSON.stringify({ id, ...__XAP_DEV_VERIFY__ }), data)
  }
  discardDevPayment(id: string): DevResult<{ id: string }> {
    return this._handleRequest('discardDevPayment', JSON.stringify({ id }))
  }
  getDevPrivate(chain: number, mode: XAPMode, ticker: string, receive = false, crossBTC = false): DevResult<PrivateView> {
    const request = { chain, mode, ticker, crossBTC, instance: __XAP_DEV_INSTANCE__, genesis: __ETH_DEV_GENESIS__, ...__XAP_DEV_VERIFY__ }
    return this._handleRequest(receive ? 'createDevRecipient' : 'getDevPrivate', JSON.stringify(request))
  }
  getDevXAPT(chain: number): DevResult<XAPTAccount> {
    return this._handleRequest('getDevXAPT', JSON.stringify({ chain, instance: __XAP_DEV_INSTANCE__, ...(chain === xapSN || chain === xapBTC ? __XAP_DEV_VERIFY__ : {}) }))
  }

  private initTask?: Promise<[Error | undefined, any | undefined]>

  private async _handleRequest(
    methodName: string,
    ...args: any[]
  ): Promise<[Error | undefined, any | undefined]> {
    return tryit(async () => {
      const checkSession = walletRequestSessionGuard(methodName)
      const trace = beginWalletAwaitTrace(methodName)
      noteWasmOperation(methodName, 'request-start')


      let finishVersion: (() => void) | undefined
      try {
        checkSession()
        const method = (globalThis as any).sat20wallet_wasm[methodName]
        finishVersion = beginVersionDispatch(methodName)
        trace('dispatch')
        noteWasmOperation(methodName, 'dispatch')
        const response = await method(...args) as SatsnetResponse | undefined
        noteWasmOperation(methodName, 'returned')
        trace('returned')
        checkSession()
        if (response && response.code !== 0) throw wasmResponseError(response.msg, response.error_code)


        trace('finished')
        noteWasmOperation(methodName, 'finished')
        checkSession()
        return response?.data
      } catch (error) {
        // Never log arguments/results: they can contain wallet credentials.
        console.error(`${methodName} failed`)
        noteWasmOperation(methodName, 'failed')
        const failure = error instanceof Error ? error : new Error(String(error))


        trace('failed')
        throw failure
      } finally { finishVersion?.() }
    })()
  }

  async createWallet(
    password: string
  ): Promise<
    [Error | undefined, { walletId: string; mnemonic: string } | undefined]
  > {
    return this._handleRequest('createWallet', password.toString())
  }

  async importWallet(
    mnemonic: string,
    password: string,
    signal?: AbortSignal
  ): Promise<[Error | undefined, { walletId: string } | undefined]> {
    return this._handleRequest('importWallet', mnemonic, password.toString(), ...(signal ? [signal] : []))
  }

  async validateMnemonic(
	mnemonic: string,
	password: string,
  ): Promise<[Error | undefined, MnemonicValidation | undefined]> {
    return this._handleRequest('validateMnemonic', mnemonic, password)
  }

  async recoverAccountManagementFromRootMnemonic(
    mnemonic: string,
    password: string,
    signal?: AbortSignal
  ): Promise<[Error | undefined, RootAccountRecoveryResult | undefined]> {
    return this._handleRequest(
      'recoverAccountManagementFromRootMnemonic',
      mnemonic,
      password.toString(),
      ...(signal ? [signal] : [])
    )
  }
  async recoverAccountManagementFromCurrentWallet(
    password: string
  ): Promise<[Error | undefined, RootAccountRecoveryResult | undefined]> {
    return this._handleRequest(
      'recoverAccountManagementFromCurrentWallet',
      password.toString()
    )
  }
  async changePassword(
    oldPassword: string,
    newPassword: string
  ): Promise<[Error | undefined, void | undefined]> {
    return this._handleRequest('changePassword', oldPassword, newPassword)
  }
  async unlockWallet(
    password: string
  ): Promise<[Error | undefined, { walletId: number } | undefined]> {
    return this._handleRequest('unlockWallet', password.toString())
  }

  async getChannelAddrByPeerPubkey(peerPubkey: string): Promise<[Error | undefined, { channelAddr: string, peerAddr: string } | undefined]> {
    return this._handleRequest('getChannelAddrByPeerPubkey', peerPubkey)
  }

  async validateBitcoinAddress(address: string): Promise<[Error | undefined, { valid: boolean } | undefined]> {
    return this._handleRequest('validateBitcoinAddress', address)
  }

  async validateSatsNetAddress(address: string): Promise<[Error | undefined, { valid: boolean } | undefined]> {
    return this._handleRequest('validateSatsNetAddress', address)
  }

  async getAllWallets(): Promise<
    [Error | undefined, Map<number, number> | undefined]
  > {
    return this._handleRequest('getAllWallets')
  }

  async getWalletCatalog(): Promise<
    [Error | undefined, {
      current_wallet_id: string
      current_account_index: number
      root_account_id: string
      wallets: Array<{
        id: number
        name: string
        fingerprint?: string
        accounts: Array<{
          index: number
          name: string
          did?: string
          address: string
          pub_key: string
          account_id?: string
          sp_enabled?: boolean
        }>
      }>
    } | undefined]
  > {
    return this._handleRequest('getWalletCatalog')
  }

  async deleteWallet(id: string) {
    return this._handleRequest('deleteWallet', id)
  }

  async updateWalletName(id: string, name: string) {
    return this._handleRequest('updateWalletName', id, name)
  }

  async enableSilentPay(id: string, index: number): Promise<[Error | undefined, { enabled: boolean; address: string } | undefined]> {
    return this._handleRequest('enableSilentPay', id, index)
  }

  async getSilentPayAccount(id: string, index: number): Promise<[Error | undefined, { enabled: boolean; address: string } | undefined]> {
    return this._handleRequest('getSilentPayAccount', id, index)
  }

  async syncSilentPayLive(): Promise<[Error | undefined, { accounts: Array<{wallet_id: number; account_index: number; balance: number; complete: boolean}> } | undefined]> {
    return this._handleRequest('syncSilentPayLive')
  }

  async getSilentPayBalance(id: string, index: number): Promise<[Error | undefined, { balance: {wallet_id: number; account_index: number; balance: number; complete: boolean} } | undefined]> {
    return this._handleRequest('getSilentPayBalance', id, index)
  }

  async sendSilentPayment(address: string, amountSats: string | number, feeRate: string | number): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('sendSilentPayment', address, String(amountSats), String(feeRate))
  }

  async ensureAccount(id: string, index: number, name: string, did = '') {
    return this._handleRequest('ensureAccount', id, index, name, did)
  }

  async updateAccountMetadata(id: string, index: number, name: string, did = '') {
    return this._handleRequest('updateAccountMetadata', id, index, name, did)
  }

  async switchWallet(
    id: string
  ): Promise<[Error | undefined, void | undefined]> {
    // The SDK no longer uses this legacy password argument.
    return this._handleRequest('switchWallet', id, '')
  }

  async switchAccount(
    accountIndex: number
  ): Promise<[Error | undefined, void | undefined]> {
    return this._handleRequest('switchAccount', accountIndex)
  }

  async switchChain(
    chain: string,
    password: string
  ): Promise<[Error | undefined, void | undefined]> {
    return this._handleRequest('switchChain', chain, password)
  }

  async getChain(): Promise<[Error | undefined, string | undefined]> {
    return this._handleRequest('getChain')
  }

  async getMnemonice(
    id: number,
    password: string
  ): Promise<[Error | undefined, { mnemonic: string } | undefined]> {
    return this._handleRequest('getMnemonice', id.toString(), password)
  }

  async signMessage(
    msg: string
  ): Promise<[Error | undefined, { signature: string } | undefined]> {
    return this._handleRequest('signMessage', msg)
  }

  async signData(
    data: string
  ): Promise<[Error | undefined, { signature: string } | undefined]> {
    return this._handleRequest('signData', data)
  }

  async signPsbt(
    psbtHex: string,
    bool: boolean
  ): Promise<[Error | undefined, { psbt: string } | undefined]> {
    return this._handleRequest('signPsbt', psbtHex, bool)
  }

  async signPsbts(
    psbtHexs: string[],
    bool: boolean
  ): Promise<[Error | undefined, { psbts: string[] } | undefined]> {
    return this._handleRequest('signPsbts', psbtHexs, bool)
  }



  async extractTxFromPsbt(
    psbtHex: string
  ): Promise<[Error | undefined, { tx: string } | undefined]> {
    return this._handleRequest('extractTxFromPsbt', psbtHex)
  }

  async signPsbt_SatsNet(
    psbtHex: string,
    bool: boolean
  ): Promise<[Error | undefined, { psbt: string } | undefined]> {
    return this._handleRequest('signPsbt_SatsNet', psbtHex, bool)
  }

  async extractTxFromPsbt_SatsNet(
    psbtHex: string
  ): Promise<[Error | undefined, { tx: string } | undefined]> {
    return this._handleRequest('extractTxFromPsbt_SatsNet', psbtHex)
  }

  async extractUnsignedTxFromPsbt(
    psbtHex: string
  ): Promise<[Error | undefined, { tx: string } | undefined]> {
    return this._handleRequest('extractUnsignedTxFromPsbt', psbtHex)
  }

  async extractUnsignedTxFromPsbt_SatsNet(
    psbtHex: string
  ): Promise<[Error | undefined, { tx: string } | undefined]> {
    return this._handleRequest('extractUnsignedTxFromPsbt_SatsNet', psbtHex)
  }

  async sendUtxos_SatsNet(
    destAddr: string,
    utxos: string[],
    fees: string[]
  ): Promise<[Error | undefined, string | undefined]> {
    return this._handleRequest('sendUtxos_SatsNet', destAddr, utxos, fees)
  }

  async sendAssets_SatsNet(
    destAddr: string,
    assetName: string,
    amt: string | number,
    memo: string = ""
  ): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('sendAssets_SatsNet', destAddr, assetName, String(amt), String(memo))
  }

  async previewAssetSend(address: string, assetName: string, amount: string, feeRate: string | number):
    Promise<[Error | undefined, { mode: string, previewId?: string, feeSats?: string, warning?: string } | undefined]> {
    return this._handleRequest('previewAssetSend', address, assetName, amount, String(feeRate))
  }

  async discardAssetSendPreview(id: string) {
    return this._handleRequest('discardAssetSendPreview', id)
  }

  async sendAssets(
    address: string,
    assetName: string,
    amt: string | number,
    feeRate: string | number,
    previewId?: string
  ): Promise<[Error | undefined, any | undefined]> {
    const base = [address, assetName, String(amt), String(feeRate)]
    return this._handleRequest('sendAssets', ...base, ...(previewId === undefined ? [] : [previewId]))
  }

  async batchSendAssetsV2_SatsNet(
    destAddr: string[],
    assetName: string,
    amtList: string[]
  ): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('batchSendAssetsV2_SatsNet', destAddr, assetName, amtList)
  }

  async init(
    config: any,
    logLevel: number
  ): Promise<[Error | undefined, void | undefined]> {
    if (!this.initTask) {
      const task = this._handleRequest('init', config, logLevel)
      this.initTask = task
      void task.then(
        ([error]) => { if (error && this.initTask === task) this.initTask = undefined },
        () => { if (this.initTask === task) this.initTask = undefined },
      )
    }
    return this.initTask
  }

  async start(): Promise<[Error | undefined, void | undefined]> {
    return this._handleRequest('start')
  }

  async release(): Promise<[Error | undefined, void | undefined]> {
    const result = await this._handleRequest('release')
    if (!result[0]) this.initTask = undefined
    return result
  }

  async isWalletExist(): Promise<
    [Error | undefined, { exists: boolean } | undefined]
  > {
    return this._handleRequest('isWalletExist')
  }

  async getVersion(): Promise<
    [Error | undefined, { version: string; rgb_protocol_version: string } | undefined]
  > {
    return this._handleRequest('getVersion')
  }

  async getRGB11View(): Promise<[Error | undefined, RGBView | undefined]> {
    return this._handleRequest('getRGB11View')
  }
  async refreshRGB11State(): Promise<[Error | undefined, RGBView | undefined]> {
    return this._handleRequest('refreshRGB11State')
  }
  async prepareRGB11Transfer(request: RGBSendRequest): Promise<[Error | undefined, RGBTransferView | undefined]> {
    return this._handleRequest('prepareRGB11Transfer', JSON.stringify(request))
  }
  async prepareRGB11Inflation(invoice: string, feeRate: number): Promise<[Error | undefined, RGBTransferView | undefined]> {
    return this._handleRequest('prepareRGB11Inflation', JSON.stringify({invoice, fee_rate: feeRate}))
  }
  async confirmRGB11Transfer(id: string, receipts: string[] = []): Promise<[Error | undefined, RGBTransferView | undefined]> {
    return this._handleRequest('confirmRGB11Transfer', JSON.stringify({id, receipts}))
  }
  async cancelRGB11Transfer(id: string): Promise<[Error | undefined, RGBTransferView | undefined]> {
    return this._handleRequest('cancelRGB11Transfer', JSON.stringify({id}))
  }
  async exportRGB11Transfer(id: string): Promise<[Error | undefined, RGBTransferFile[] | undefined]> {
    return this._handleRequest('exportRGB11Transfer', JSON.stringify({id}))
  }
  async createRGB11Invoice(request: RGBInvoiceRequest): Promise<[Error | undefined, RGBReceiveView | undefined]> {
    return this._handleRequest('createRGB11Invoice', JSON.stringify(request))
  }
  async prepareRGB11Consignment(id: string, data: string): Promise<[Error | undefined, RGBReceiveView | undefined]> {
    return this._handleRequest('prepareRGB11Consignment', JSON.stringify({id, data}))
  }
  async acceptRGB11Consignment(id: string): Promise<[Error | undefined, RGBReceiveView | undefined]> {
    return this._handleRequest('acceptRGB11Consignment', JSON.stringify({id}))
  }
  async issueRGB11Asset(request: RGBIssueRequest): Promise<[Error | undefined, RGBAssetView | undefined]> {
    return this._handleRequest('issueRGB11Asset', JSON.stringify(request))
  }
  async importRGB11Contract(data: string): Promise<[Error | undefined, RGBAssetView | undefined]> {
    return this._handleRequest('importRGB11Contract', JSON.stringify({data}))
  }
  async exportRGB11Contract(contract_id: string): Promise<[Error | undefined, ExportFile[] | undefined]> {
    return this._handleRequest('exportRGB11Contract', JSON.stringify({contract_id}))
  }
  async exportPublicRGB11Contract(contractId: string): Promise<
    [Error | undefined, { result: string } | undefined]
  > {
    return this._handleRequest('exportPublicRGB11Contract', contractId)
  }

  async verifyRGB11PublicContract(contractId: string, contentBase64: string): Promise<
    [Error | undefined, { result: string } | undefined]
  > {
    return this._handleRequest('verifyRGB11PublicContract', contractId, contentBase64)
  }


  async startBTCLuckyMining(config: {
    rewardAddress?: string
    jobs: string
    lowPriority: boolean
    lowPrioritySleep: string
  }): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('startBTCLuckyMining', config)
  }

  async stopBTCLuckyMining(): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('stopBTCLuckyMining')
  }

  async getBTCLuckyMiningStatus(): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getBTCLuckyMiningStatus')
  }

  async getBTCLuckyRewards(address = ''): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getBTCLuckyRewards', address)
  }

  async registerCallback(
    callback: Function
  ): Promise<[Error | undefined, void | undefined]> {
    return this._handleRequest('registerCallback', callback)
  }

  async getWalletAddress(
    accountId: number
  ): Promise<[Error | undefined, { address: string } | undefined]> {
    return this._handleRequest('getWalletAddress', accountId)
  }

  async getWalletPubkey(
    accountId: number
  ): Promise<[Error | undefined, { pubKey: string } | undefined]> {
    return this._handleRequest('getWalletPubkey', accountId)
  }

  async getPaymentPubKey(): Promise<[Error | undefined, string | undefined]> {
    return this._handleRequest('getPaymentPubKey')
  }

  async getPublicKey(
    id: number
  ): Promise<[Error | undefined, Uint8Array | undefined]> {
    return this._handleRequest('getPublicKey', id)
  }

  async getNodePubKey(): Promise<[Error | undefined, Uint8Array | undefined]> {
    return this._handleRequest('getNodePubKey')
  }

  async buildBatchSellOrder_SatsNet(
    utxos: string[],
    address: string,
    network: string
  ): Promise<[Error | undefined, { orderId: string } | undefined]> {
    return this._handleRequest('buildBatchSellOrder_SatsNet', utxos, address, network)
  }

  async splitBatchSignedPsbt(
    signedHex: string,
    network: string
  ): Promise<[Error | undefined, { psbts: string[] } | undefined]> {
    return this._handleRequest('splitBatchSignedPsbt', signedHex, network)
  }

  async splitBatchSignedPsbt_SatsNet(
    signedHex: string,
    network: string
  ): Promise<[Error | undefined, { psbts: string[] } | undefined]> {
    return this._handleRequest('splitBatchSignedPsbt_SatsNet', signedHex, network)
  }

  async finalizeSellOrder_SatsNet(
    psbtHex: string,
    utxos: string[],
    buyerAddress: string,
    serverAddress: string,
    network: string,
    serviceFee: number,
    networkFee: number
  ): Promise<[Error | undefined, { psbt: string } | undefined]> {
    return this._handleRequest(
      'finalizeSellOrder_SatsNet',
      psbtHex,
      utxos,
      buyerAddress,
      serverAddress,
      network,
      serviceFee,
      networkFee
    )
  }
  async mergeBatchSignedPsbt_SatsNet(
    psbts: string[],
    network: string
  ): Promise<[Error | undefined, { psbt: string } | undefined]> {
    return this._handleRequest('mergeBatchSignedPsbt_SatsNet', psbts, network)
  }
  async addInputsToPsbt(
    psbtHex: string,
    utxos: string[]
  ): Promise<[Error | undefined, { psbt: string } | undefined]> {
    return this._handleRequest('addInputsToPsbt', psbtHex, utxos)
  }

  async addOutputsToPsbt(
    psbtHex: string,
    utxos: string[]
  ): Promise<[Error | undefined, { psbt: string } | undefined]> {
    return this._handleRequest('addOutputsToPsbt', psbtHex, utxos)
  }

  // --- UTXO Management Methods ---
  async prepareSettingsUTXORelease(chain: 'btc' | 'satsnet', point: string): Promise<[Error | undefined, SettingsUTXORelease | undefined]> {
    const [err, data] = await this._handleRequest('prepareSettingsUTXORelease', chain, point)
    if (err) return [err, undefined]
    try { return [undefined, JSON.parse(data) as SettingsUTXORelease] }
    catch { return [new Error('Invalid lock review response'), undefined] }
  }

  async confirmSettingsUTXORelease(token: string, discardRGB: boolean) {
    return discardRGB ? this._handleRequest('confirmSettingsUTXORelease', token, true)
      : this._handleRequest('confirmSettingsUTXORelease', token)
  }

  clearSettingsUTXORelease() {
    // Invalidating a challenge must also work while the PWA session is locked.
    ;(globalThis as any).sat20wallet_wasm?.clearSettingsUTXORelease?.()
  }

  async lockUtxo(
    address: string,
    utxo: any,
    reason: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('lockUtxo', address, utxo, reason)
  }

  async lockUtxoForOwner(
    address: string,
    utxo: any,
    reason: string,
    owner: Record<string, unknown>
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('lockUtxoForOwner', address, utxo, reason, JSON.stringify(owner))
  }

  async lockUtxo_SatsNet(
    address: string,
    utxo: any,
    reason: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('lockUtxo_SatsNet', address, utxo, reason)
  }

  async lockUtxoForOwner_SatsNet(
    address: string,
    utxo: any,
    reason: string,
    owner: Record<string, unknown>
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('lockUtxoForOwner_SatsNet', address, utxo, reason, JSON.stringify(owner))
  }

  async unlockUtxo(
    address: string,
    utxo: any
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('unlockUtxo', address, utxo)
  }

  async unlockUtxoForOwner(
    address: string,
    utxo: any,
    owner: Record<string, unknown>
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('unlockUtxoForOwner', address, utxo, JSON.stringify(owner))
  }

  async unlockUtxo_SatsNet(
    address: string,
    utxo: any
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('unlockUtxo_SatsNet', address, utxo)
  }

  async unlockUtxoForOwner_SatsNet(
    address: string,
    utxo: any,
    owner: Record<string, unknown>
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('unlockUtxoForOwner_SatsNet', address, utxo, JSON.stringify(owner))
  }

  async getAllLockedUtxo(
    address: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getAllLockedUtxo', address)
  }

  async getAllLockedUtxo_SatsNet(
    address: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getAllLockedUtxo_SatsNet', address)
  }

  // --- UTXO Getter Methods ---
  async getUtxos(): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getUtxos')
  }

  async getUtxos_SatsNet(): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getUtxos_SatsNet')
  }

  async getUtxosWithAsset(
    address: string,
    amt: string | number,
    assetName: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getUtxosWithAsset', address, String(amt), assetName)
  }

  async getUtxosWithAsset_SatsNet(
    address: string,
    amt: string | number,
    assetName: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getUtxosWithAsset_SatsNet', address, String(amt), assetName)
  }

  async getUtxosWithAssetV2(
    address: string,
    amt: string | number,
    assetName: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getUtxosWithAssetV2', address, String(amt), assetName)
  }

  async getUtxosWithAssetV2_SatsNet(
    address: string,
    amt: string | number,
    assetName: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getUtxosWithAssetV2_SatsNet', address, String(amt), assetName)
  }

  // --- Asset Amount Methods ---
  async getAssetAmount(address: string, assetName: string): Promise<[Error | undefined, {
    availableAmt: number,
    lockedAmt: number
  } | undefined]> {
    return this._handleRequest('getAssetAmount', address, assetName);
  }

  async getAssetAmount_SatsNet(address: string, assetName: string): Promise<[Error | undefined, {
    availableAmt: number,
    lockedAmt: number
  } | undefined]> {
    return this._handleRequest('getAssetAmount_SatsNet', address, assetName);
  }

  async getAssetSummary(address: string, cachedOnly = false): Promise<[Error | undefined, {
    public_status: 'fresh' | 'cached' | 'unavailable'
    local_status: 'known' | 'unavailable'
    total_sats: string | null
    white_pending?: boolean
    assets: Array<{
      Name: { Protocol: string; Type: string; Ticker: string }
      Amount: string
      Precision: number
      available_amount?: string
      locked_amount?: string
    }>
  } | undefined]> {
    return cachedOnly ? this._handleRequest('getAssetSummary', address, true) : this._handleRequest('getAssetSummary', address)
  }

  async getAssetTickerCatalog(protocol: string): Promise<[Error | undefined, AssetTickerCatalogEntry[] | undefined]> {
    return this._handleRequest('getAssetTickerCatalog', protocol)
  }

  // --- Contract Methods ---
  async getSupportedContracts(): Promise<[Error | undefined, { contractContents: any[] } | undefined]> {
    return this._handleRequest('getSupportedContracts')
  }

  async getDeployedContractsInServer(): Promise<[Error | undefined, { contractURLs: any[] } | undefined]> {
    return this._handleRequest('getDeployedContractsInServer')
  }

  async prepareAssetOperation(operation: string, network: string, asset: string, channel = ''):
    Promise<[Error | undefined, { status: string; destination: string; precision: number; maximumAmount?: string; suggestedMaxAmount?: string; serviceFeeSats?: string; exitReserveSats?: string; withdrawalFeeNotice?: boolean; advancedSend?: boolean } | undefined]> {
    return this._handleRequest('prepareAssetOperation', operation, network, asset, channel)
  }

  async quoteAssetMarket(asset: string, feeRate: string):
    Promise<[Error | undefined, { serviceFee: string; networkFee: string; totalFee: string } | undefined]> {
    return this._handleRequest('quoteAssetMarket', asset, feeRate)
  }

  async deployAssetMarket(asset: string, feeRate: string, serviceFee: string):
    Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('deployAssetMarket', asset, feeRate, serviceFee)
  }

  async getCrossLayerContractURL(asset: string): Promise<[Error | undefined, { url: string } | undefined]> {
    return this._handleRequest('getCrossLayerContractURL', asset)
  }

  async getDeployedContractStatus(url: string): Promise<[Error | undefined, { contractStatus: any } | undefined]> {
    return this._handleRequest('getDeployedContractStatus', url)
  }

  async getFeeForDeployContract(
    templateName: string,
    content: string,
    feeRate: string
  ): Promise<[Error | undefined, { fee: number; networkFeeSatsNet?: number } | undefined]> {
    return this._handleRequest('getFeeForDeployContract', templateName, content, String(feeRate))
  }

  async deployContract_Remote(
    templateName: string,
    content: string,
    feeRate: string,
    bol: boolean
  ): Promise<[Error | undefined, { txId: string; resvId: string } | undefined]> {
    return this._handleRequest('deployContract_Remote', templateName, content, String(feeRate), bol)
  }

  async queryContract(req: Record<string, unknown>): Promise<[Error | undefined, { result: string } | undefined]> {
    return this._handleRequest('queryContract', JSON.stringify(req))
  }

  async deployUnifiedContract(req: Record<string, unknown>): Promise<
    [Error | undefined, {
      contractType: string,
      txid: string,
      contractAddress?: string,
      caller?: string,
      gasAssetAmount?: string,
      gasFeeAmount?: string,
      gasFundAmount?: string,
      gasLimit?: string,
      nonce?: string,
    } | undefined]
  > {
    return this._handleRequest('deployUnifiedContract', JSON.stringify(req))
  }

  async estimateDeployUnifiedContract(req: Record<string, unknown>): Promise<
    [Error | undefined, {
      contractType: string,
      contractAddress?: string,
      caller?: string,
      gasAssetAmount?: string,
      gasFeeAmount?: string,
      gasFundAmount?: string,
      gasLimit?: string,
      nonce?: string,
    } | undefined]
  > {
    return this._handleRequest('estimateDeployUnifiedContract', JSON.stringify(req))
  }

  async buildUnifiedContractContent(
    contractType: string,
    subtype: string,
    jsonContent: string
  ): Promise<[Error | undefined, { content: string; contentEncoding: string } | undefined]> {
    return this._handleRequest('buildUnifiedContractContent', contractType, subtype, jsonContent)
  }

  async invokeUnifiedContract(req: Record<string, unknown>): Promise<
    [Error | undefined, {
      contractType: string,
      txid: string,
      contractAddress?: string,
      caller?: string,
      gasAssetAmount?: string,
      gasFeeAmount?: string,
      gasFundAmount?: string,
      gasLimit?: string,
      nonce?: string,
    } | undefined]
  > {
    return this._handleRequest('invokeUnifiedContract', JSON.stringify(req))
  }

  async getParamForInvokeUnifiedContract(
    contractType: string,
    subtype: string,
    action: string
  ): Promise<[Error | undefined, { parameter: any } | undefined]> {
    return this._handleRequest('getParamForInvokeUnifiedContract', contractType, subtype, action)
  }

  async getFeeForInvokeUnifiedContract(
    req: Record<string, unknown>
  ): Promise<[Error | undefined, { fee: any } | undefined]> {
    return this._handleRequest('getFeeForInvokeUnifiedContract', JSON.stringify(req))
  }

  async getParamForInvokeContract(
    templateName: string,
    action: string
  ): Promise<[Error | undefined, { parameter: any } | undefined]> {
    return this._handleRequest('getParamForInvokeContract', templateName, action)
  }

  async getFeeForInvokeContract(
    url: string,
    invoke: string
  ): Promise<[Error | undefined, { fee: any } | undefined]> {
    return this._handleRequest('getFeeForInvokeContract', url, invoke)
  }

  async invokeContract_SatsNet(
    url: string,
    invoke: string,
    feeRate: string
  ): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('invokeContract_SatsNet', url, invoke, String(feeRate))
  }

  async invokeContractV2_SatsNet(
    url: string,
    invoke: string,
    assetName: string,
    amt: string | number,
    feeRate: string | number
  ): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('invokeContractV2_SatsNet', url, invoke, assetName, String(amt), String(feeRate))
  }

  async invokeContractV2(
    url: string,
    invoke: string,
    assetName: string,
    amt: string | number,
    feeRate: string | number
  ): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('invokeContractV2', url, invoke, assetName, String(amt), String(feeRate))
  }

  async getContractInvokeHistoryInServer(url: string, start: number, limit: number): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getContractInvokeHistoryInServer', url, start, limit)
  }

  async getContractInvokeHistoryByAddressInServer(url: string, address: string, start: number, limit: number): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getContractInvokeHistoryByAddressInServer', url, address, start, limit)
  }

  async getAllAddressInContract(url: string, start: number, limit: number): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getAllAddressInContract', url, start, limit)
  }

  async getAddressStatusInContract(url: string, address: string): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getAddressStatusInContract', url, address)
  }

  // --- Referrer Methods ---
  async getAllRegisteredReferrerName(
    pubkey: string
  ): Promise<[Error | undefined, { names: string[] } | undefined]> {
    return this._handleRequest('getAllRegisteredReferrerName', pubkey)
  }

  async registerAsReferrer(
    name: string,
    feeRate: string | number
  ): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('registerAsReferrer', name, String(feeRate))
  }

  async bindReferrerForServer(
    referrerName: string,
    serverPubKey: string
  ): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('bindReferrerForServer', referrerName, serverPubKey)
  }

  async deposit(
    destAddr: string,
    assetName: string,
    amt: string | number,
    utxos: string[],
    fees: string[],
    feeRate: string | number
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest(
      'deposit',
      destAddr,
      assetName,
      String(amt),
      utxos,
      fees,
      String(feeRate)
    )
  }

  async withdraw(
    destAddr: string,
    assetName: string,
    amt: string | number,
    utxos: string[],
    fees: string[],
    feeRate: string | number
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest(
      'withdraw',
      destAddr,
      assetName,
      String(amt),
      utxos,
      fees,
      String(feeRate)
    )
  }

  async getTxAssetInfoFromPsbt(
    psbtHex: string,
    network: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getTxAssetInfoFromPsbt', psbtHex, network)
  }

  async getTxAssetInfoFromPsbt_SatsNet(
    psbtHex: string,
    network: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getTxAssetInfoFromPsbt_SatsNet', psbtHex, network)
  }

  async getCommitTxAssetInfo(
    channelId: string
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('getCommitTxAssetInfo', channelId)
  }

  async getTickerInfo(
    asset: string, refreshMint = false, includeRgbDetails = false
  ): Promise<[Error | undefined, TickerInfoResult | undefined]> {
    if (includeRgbDetails) {
      return this._handleRequest('getTickerInfo', asset, refreshMint, true)
    }
    return refreshMint
      ? this._handleRequest('getTickerInfo', asset, true)
      : this._handleRequest('getTickerInfo', asset)
  }

  async batchSendAssets_SatsNet(
    destAddr: string,
    assetName: string,
    amt: string | number,
    n: number
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('batchSendAssets_SatsNet', destAddr, assetName, String(amt), n)
  }

  async batchSendAssets(
    destAddr: string,
    assetName: string,
    amt: string | number,
    n: number,
    feeRate: string | number
  ): Promise<[Error | undefined, any | undefined]> {
    return this._handleRequest('batchSendAssets', destAddr, assetName, String(amt), n, String(feeRate))
  }

  async stakeToBeMiner(bCoreNode: boolean, btcFeeRate: string | number): Promise<
    [Error | undefined, {
      txId: string,
      resvId: string,
      assetName: string,
      amt: string
    } | undefined]
  > {
    return this._handleRequest('stakeToBeMiner', bCoreNode, String(btcFeeRate))
  }

  async minerUnstake(btcFeeRate: string | number): Promise<
    [Error | undefined, {
      txId: string,
      resvId: string,
    } | undefined]
  > {
    return this._handleRequest('minerUnstake', String(btcFeeRate))
  }

  async DeployRunes_Remote(
    assetName: string,
    symbol: number,
    maxSupply: string,
    limit: string,
    selfMint: boolean,
    destAddr: string,
    divisibility: string | number,
    feeRate: string
  ): Promise<
    [Error | undefined, {
      txId: string,
      resvId: string,
      result: string,
    } | undefined]
  > {
    return this._handleRequest(
      'DeployRunes_Remote',
      assetName,
      symbol,
      String(maxSupply),
      String(limit),
      selfMint,
      destAddr,
      String(divisibility),
      String(feeRate)
    )
  }

  async deployTickerOrdx(
    ticker: string,
    max: string,
    limit: string,
    bindingSat: number,
    feeRate: string
  ): Promise<[Error | undefined, { txId: string; commitTxId: string; revealTxId: string; resvId: string } | undefined]> {
    return this._handleRequest('deployTickerOrdx', ticker, String(max), String(limit), bindingSat, String(feeRate))
  }

  async mintAssetOrdx(
    ticker: string,
    amount: string,
    feeRate: string
  ): Promise<[Error | undefined, { txId: string; commitTxId: string; revealTxId: string; resvId: string } | undefined]> {
    return this._handleRequest('mintAssetOrdx', ticker, String(amount), String(feeRate))
  }

  async mintAssetRunes(
    ticker: string,
    feeRate: string
  ): Promise<[Error | undefined, { txId: string } | undefined]> {
    return this._handleRequest('mintAssetRunes', ticker, String(feeRate))
  }

  async deployTickerBrc20(
    ticker: string,
    max: string,
    limit: string,
    decimal: string | number,
    feeRate: string
  ): Promise<[Error | undefined, { txId: string; commitTxId: string; revealTxId: string; resvId: string } | undefined]> {
    return this._handleRequest('deployTickerBrc20', ticker, String(max), String(limit), String(decimal), String(feeRate))
  }

  async mintAssetBrc20(
    ticker: string,
    amount: string,
    feeRate: string
  ): Promise<[Error | undefined, { txId: string; commitTxId: string; revealTxId: string; resvId: string } | undefined]> {
    return this._handleRequest('mintAssetBrc20', ticker, String(amount), String(feeRate))
  }

  async checkDIDName(name: string): Promise<[Error | undefined, { status: 'available' | 'registered' | 'submitted' | 'invalid' } | undefined]> {
    return this._handleRequest('checkDIDName', name)
  }

  async inscribeName(
    name: string,
    feeRate: string
  ): Promise<[Error | undefined, { txId: string; commitTxId: string; revealTxId: string; resvId: string } | undefined]> {
    return this._handleRequest('inscribeName', name, String(feeRate))
  }
}

export default new WalletManager()
