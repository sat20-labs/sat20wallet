import { ref } from 'vue'
import { useToast } from '@/components/ui/toast-new'
import { storeToRefs } from 'pinia'
import { useWalletStore } from '@/store'
import { useChannelStore } from '@/store/channel'
import { useAssetOperations } from '@/composables/useAssetOperations'
import walletManager from '@/utils/sat20'
import satsnetStp, { parseLockExpandRequiredAmount } from '@/utils/stp'
import { useQueryClient } from '@tanstack/vue-query'
import { useI18n } from 'vue-i18n'
import { toast as sonner } from 'vue-sonner'

export function useAssetActions() {
  const walletStore = useWalletStore()
  const channelStore = useChannelStore()
  const queryClient = useQueryClient()
  const { toast } = useToast()
  const { t } = useI18n()
  const { address, feeRate, btcFeeRate } = storeToRefs(walletStore)

  // const { handleAssetOperation } = useAssetOperations()

  const loading = ref(false)

  const refreshL1Assets = () => {
    queryClient.invalidateQueries({ queryKey: ['summary-l1'] })
  }

  const refreshL2Assets = () => {
    queryClient.invalidateQueries({ queryKey: ['summary-l2'] })
  }

  const refreshChannelAfterSubmission = () => {
    void channelStore.getCurrentChannel().catch((error) => {
      console.warn('Channel refresh after submission failed', error)
    })
  }

  // 错误处理函数
  const handleError = (message: string) => {
    toast({
      title: t('common.error'),
      description: message,
    })
  }

  const splicingIn = async ({
    chanid,
    utxos = [],
    amt,
    feeUtxos = [],
    feeRate = btcFeeRate.value,
    asset_name,
  }: any): Promise<void> => {
    loading.value = true
    const id = sonner.loading(t('pwaUi.assetActions.submittingSpliceIn'))
    try {
      const [err, result] = await satsnetStp.splicingIn(chanid?.toString(), asset_name, utxos, feeUtxos, feeRate, amt)
      if (err) throw err
      if (!result?.txId) throw new Error(t('walletComponents.operationFailed'))

    } catch (error) {
      sonner.error(error instanceof Error ? error.message : t('walletComponents.operationFailed'), { id })
      return
    } finally {
      loading.value = false
    }

    sonner.success(t('pwaUi.assetActions.spliceInSubmitted'), { id, duration: 5000 })
    refreshL1Assets()
    refreshChannelAfterSubmission()
  }

  const splicingOut = async ({
    chanid,
    toAddress,
    amt,
    feeRate = btcFeeRate.value,
    asset_name,
  }: any): Promise<void> => {
    loading.value = true
    try {
      const [err] = await satsnetStp.splicingOut(chanid, toAddress, asset_name, [], feeRate, amt)
      if (err) {
        handleError(err.message)
        return
      }
      toast({
        title: t('common.success'),
        description: t('pwaUi.assetActions.spliceOut'),
        duration: 1500,
      })
      refreshL1Assets()
      refreshChannelAfterSubmission()
    } finally {
      loading.value = false
    }
  }

  const deposit = async ({ toAddress, asset_name, amt, utxos = [], fees = [] }: any) => {
    loading.value = true
    try {
      const [err] = await walletManager.deposit(toAddress, asset_name, amt, utxos, fees, btcFeeRate.value)
      if (err) {
        handleError(err.message)
        return
      }
      toast({ title: t('common.success'), description: t('pwaUi.assetActions.deposit'), duration: 1500 })
      refreshL1Assets()
      refreshChannelAfterSubmission()
    } finally {
      loading.value = false
    }
  }

  // Withdraw 操作
  const withdraw = async ({
    toAddress,
    asset_name,
    amt,
    utxos = [],
    fees = [],
  }: any) => {
    loading.value = true
    const id = sonner.loading(t('pwaUi.assetActions.preparingWithdrawal'))
    try {
      const [err] = await walletManager.withdraw(
        toAddress,
        asset_name,
        amt,
        utxos,
        fees,
        btcFeeRate.value
      )
      if (err) throw err
    } catch (error) {
      const description = error instanceof Error ? error.message : String(error)
      sonner.error(t('common.error'), {
        id,
        description,
        duration: 7000,
      })
      return
    } finally {
      loading.value = false
    }

    sonner.success(t('pwaUi.assetActions.withdraw'), {
      id,
      duration: 4500,
    })
    refreshL2Assets()
    refreshL1Assets()
    refreshChannelAfterSubmission()
  }

  const refreshAfterChannelTransfer = () => {
    refreshL2Assets()
    refreshChannelAfterSubmission()
  }

  const unlockUtxo = async ({ chanid, amt, feeUtxos = [], asset_name }: any) => {
    loading.value = true
    try {
      const [err] = await satsnetStp.unlockFromChannel(chanid, asset_name, amt, feeUtxos)
      if (err) {
        handleError(err.message === 'channel is not ready' ? t('pwaUi.assetActions.channelUnconfirmed') : err.message)
        return
      }
      toast({ title: t('common.success'), description: t('pwaUi.assetActions.unlock'), duration: 1500 })
      refreshAfterChannelTransfer()
    } finally {
      loading.value = false
    }
  }

  const lockUtxo = async ({ chanid, amt, feeUtxos = [], asset_name }: any) => {
    loading.value = true
    try {
      const [err] = await satsnetStp.lockToChannel(chanid, asset_name, amt, [], feeUtxos)
      if (err) {
        const expandRequiredAmount = parseLockExpandRequiredAmount(err.message)
        if (expandRequiredAmount === undefined) handleError(err.message)
        return { ok: false as const, error: err.message, expandRequiredAmount }
      }
      toast({ title: t('common.success'), description: t('pwaUi.assetActions.lock'), duration: 1500 })
      refreshAfterChannelTransfer()
      return { ok: true as const }
    } finally {
      loading.value = false
    }
  }

  const lockUtxoWithExpand = async ({ chanid, amt, asset_name, feeRate = btcFeeRate.value }: any) => {
    loading.value = true
    try {
      const [err, result] = await satsnetStp.lockToChannelWithExpand(chanid, asset_name, amt, feeRate)
      if (err) {
        handleError(err.message)
        return { ok: false as const, error: err.message }
      }
      const reservationId = result?.id ?? null
      const lockTxId = result?.lockTxId ?? null
      toast({
        title: t('tools.messages.txSubmitted'),
        description: reservationId !== null
          ? t('assetOperationDialog.lockExpandSubmittedWithId', { id: reservationId })
          : t('assetOperationDialog.lockExpandSubmitted'),
        duration: 3000,
      })
      refreshAfterChannelTransfer()
      return { ok: true as const, status: 'pending' as const, reservationId, lockTxId }
    } finally {
      loading.value = false
    }
  }

  // L1 发送操作
  const l1Send = async ({ toAddress, asset_name, amt }: any) => {
    loading.value = true
    console.log('UseAssetAction l1Send:', toAddress, asset_name, amt,  btcFeeRate.value)
    let err: Error | undefined
    if (/^(sp1|tsp1)/i.test(String(toAddress).trim())) {
      if (asset_name !== '::') {
        err = new Error(t('pwaUi.assetActions.spBtcOnly'))
      } else {
        [err] = await walletManager.sendSilentPayment(toAddress, amt, btcFeeRate.value)
      }
    } else {
      [err] = await walletManager.sendAssets(toAddress, asset_name, amt, btcFeeRate.value)
    }
    if (err) {
      handleError(err.message)
      loading.value = false
      return
    }
    refreshL1Assets()
    toast({
      title: t('common.success'),
      description: t('pwaUi.assetActions.l1Send'),
      duration:1500,
    })
    loading.value = false
  }

  // L2 发送操作
  const l2Send = async ({ toAddress, asset_name, amt }: any) => {
    loading.value = true
    console.log('UseAssetAction l2Send:', toAddress, asset_name, amt)
    const [err] = await walletManager.sendAssets_SatsNet(toAddress, asset_name, amt, "")
    if (err) {
      handleError(err.message)
      loading.value = false
      return
    }
    refreshL2Assets()
    toast({
      title: t('common.success'),
      description: t('pwaUi.assetActions.l2Send'),
      duration:1500,
    })
    loading.value = false
  }

  return {
    splicingIn,
    splicingOut,
    deposit,
    withdraw,
    unlockUtxo,
    lockUtxo,
    lockUtxoWithExpand,
    l1Send,
    l2Send,
    handleError,
    loading,
  }
}
