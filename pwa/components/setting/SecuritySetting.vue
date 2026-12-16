<template>
  <div class="w-full px-2  bg-zinc-700/40 rounded-lg">
    <button @click="isExpanded = !isExpanded"
      class="flex items-center justify-between w-full p-2 text-left text-primary font-medium rounded-lg">
      <div>
        <h2 class="text-lg font-bold text-zinc-200">{{ $t('securitySetting.title') }}</h2>
        <p class="text-muted-foreground">{{ $t('securitySetting.subtitle') }}</p>
      </div>
      <div class="mr-2">
        <Icon v-if="isExpanded" icon="lucide:chevrons-up" class="mr-2 h-4 w-4" />
        <Icon v-else icon="lucide:chevrons-down" class="mr-2 h-4 w-4" />
      </div>
    </button>
    <div v-if="isExpanded" class="space-y-6 px-2 py-4">
      <div class="flex items-center justify-between border-t border-zinc-900/30 pt-4">
        <div class="space-y-0.5">
          <Label>{{ $t('securitySetting.autoLockTimer') }}</Label>
          <div class="text-sm text-muted-foreground">
            {{ $t('securitySetting.autoLockDescription') }}
          </div>
        </div>
        <Select v-model="autoLockTime">
          <SelectTrigger class="w-[180px] bg-gray-900/30">
            <SelectValue :placeholder="$t('securitySetting.selectTime')" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="1">{{ $t('securitySetting.oneMinute') }}</SelectItem>
            <SelectItem value="5">{{ $t('securitySetting.fiveMinutes') }}</SelectItem>
            <SelectItem value="15">{{ $t('securitySetting.fifteenMinutes') }}</SelectItem>
            <SelectItem value="30">{{ $t('securitySetting.thirtyMinutes') }}</SelectItem>
          </SelectContent>
        </Select>
      </div>

      <div class="flex items-center justify-between border-t border-zinc-900/30 pt-4">
        <div class="space-y-0.5 mb-4">
          <Label>{{ $t('securitySetting.hideBalance') }}</Label>
          <div class="text-sm text-muted-foreground">
            {{ $t('securitySetting.hideBalanceDescription') }}
          </div>
        </div>
        <Button
          variant="outline"
          size="sm"
          @click="toggleHideBalance"
          class="w-24"
        >
          {{ hideBalance ? $t('securitySetting.showBalance') : $t('securitySetting.hideBalance') }}
        </Button>
      </div>

      <!-- 指纹识别设置 -->
      <div class="border-t border-zinc-900/30 pt-4">
        <div class="space-y-4">
          <div class="flex items-center justify-between">
            <div class="space-y-0.5">
              <Label>{{ $t('securitySetting.biometricUnlock') }}</Label>
              <div class="text-sm text-muted-foreground">
                {{ $t('securitySetting.biometricUnlockDescription', { network: networkLabel }) }}
              </div>
            </div>
            <Button
              variant="outline"
              size="sm"
              @click="handleBiometricToggle(!biometricEnabled)"
              :disabled="biometricLoading || (!biometricEnabled && biometricExplicitlyUnavailable)"
              class="w-24"
            >
              <Icon v-if="biometricLoading" icon="mdi:loading" class="mr-1 h-4 w-4 animate-spin" />
              <Icon v-else-if="biometricEnabled" icon="mdi:fingerprint" class="mr-1 h-4 w-4" />
              <Icon v-else icon="mdi:fingerprint-off" class="mr-1 h-4 w-4" />
              {{ biometricLoading ? $t('common.processing') : (biometricEnabled ? $t('common.disable') : $t('common.enable')) }}
            </Button>
          </div>

          <!-- 生物识别状态信息 -->
          <div v-if="biometricStatus.supported && biometricStatus.available" class="text-sm text-muted-foreground bg-zinc-800/50 p-3 rounded-lg mb-4">
            <div v-if="hasCredentials" class="text-green-400">
              <Icon icon="mdi:fingerprint" class="inline h-4 w-4 mr-2" />
              {{ biometricStatus.biometryType === 'faceID' ? t('securitySetting.faceAuth') :
                 biometricStatus.biometryType === 'touchID' ? t('securitySetting.fingerprintAuth') :
                 biometricStatus.biometryType === 'fingerprint' ? t('securitySetting.fingerprintAuth') :
                 t('securitySetting.biometricAuth') }} {{ $t('securitySetting.deviceSupportsBiometric') }}
            </div>
            <div v-else class="text-yellow-400">
              <Icon icon="mdi:alert" class="inline h-4 w-4 mr-2" />
              {{ $t('securitySetting.createCredentialPrompt', { biometryType: t('securitySetting.biometricAuth') }) }}
            </div>
          </div>

          <div v-else-if="biometricStatus.supported && !biometricStatus.available" class="text-sm text-yellow-400 bg-zinc-800/50 p-3 rounded-lg mb-4">
            <Icon icon="mdi:alert" class="inline h-4 w-4 mr-2" />
            {{ biometricStatus.error || t('securitySetting.biometricUnavailable') }}
          </div>

        <!-- 指纹识别操作按钮 -->
          <div v-if="biometricEnabled" class="space-y-2">
            <Button
              v-if="!hasCredentials"
              @click="createBiometricCredential"
              :disabled="biometricLoading || biometricExplicitlyUnavailable"
              variant="outline"
              class="h-10 w-full"
            >
              <Icon v-if="!biometricLoading" icon="mdi:fingerprint-plus" class="mr-2 h-4 w-4" />
              <Icon v-else icon="mdi:loading" class="mr-2 h-4 w-4 animate-spin" />
              {{ $t('securitySetting.createBiometricCredential') }}
            </Button>

            <Button
              v-if="hasCredentials"
              @click="deleteBiometricCredential"
              :disabled="biometricLoading"
              variant="destructive"
              class="h-10 w-full"
            >
              <Icon v-if="!biometricLoading" icon="mdi:fingerprint-remove" class="mr-2 h-4 w-4" />
              <Icon v-else icon="mdi:loading" class="mr-2 h-4 w-4 animate-spin" />
              {{ $t('securitySetting.deleteBiometricCredential') }}
            </Button>
          </div>
        </div>
      </div>

      <div class="flex flex-col space-y-2 border-t border-zinc-900/30 pt-4">
        <Button as-child class="h-10 w-full">
          <RouterLink to="/wallet/setting/phrase" class="w-full">
            <Icon icon="lucide:eye-off" class="mr-2 h-4 w-4" /> {{ $t('securitySetting.showPhrase') }}
          </RouterLink>
        </Button>
        <Button as-child class="h-10 w-full">
          <RouterLink to="/wallet/setting/publickey" class="w-full">
            {{ t('settingsUi.showPublicKey') }}
          </RouterLink>
        </Button>
        <Button as-child class="h-10 w-full">
          <RouterLink to="/wallet/setting/password" class="w-full">
            {{ t('settingsUi.passwordTitle') }}
          </RouterLink>
        </Button>
      </div>

      <!-- 提示对话框 -->
      <Alert
        :open="alertDialog.open"
        :message="alertDialog.message"
        :type="alertDialog.type"
        @update:open="alertDialog.open = $event"
      >
      </Alert>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, onMounted, onActivated, watch } from 'vue'
import { useI18n } from 'vue-i18n'

import { Label } from '@/components/ui/label'
import { Button } from '@/components/ui/button'
import { Alert } from '@/components/ui/alert-dialog'
import { Icon } from '@iconify/vue'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { useGlobalStore } from '@/store/global'
import { useWalletStore } from '@/store/wallet'
import { withWalletPassword } from '@/lib/walletPasswordPrompt'
import { getWalletIdentityState } from '@/lib/identity-boundary'
import { Network } from '@/types'
import { storeToRefs } from 'pinia'
import { biometricService } from '@/utils/biometric'
import { biometricCredentialManager } from '@/utils/biometricCredentials'

const { t } = useI18n()
const BIOMETRIC_UI_TIMEOUT_MS = 60000

const isExpanded = ref(false)
const globalStore = useGlobalStore()
const walletStore = useWalletStore()
const { autoLockTime, hideBalance } = storeToRefs(globalStore)
const networkLabel = computed(() => t(walletStore.network === Network.REGTEST ? 'networkSelect.Regtest'
  : walletStore.network === Network.TESTNET ? 'networkSelect.Testnet' : 'networkSelect.Mainnet'))

const captureIdentity = () => {
  const generation = getWalletIdentityState().generation
  return () => getWalletIdentityState().generation === generation
}

// 生物识别相关状态
const biometricEnabled = ref(false)
const biometricLoading = ref(false)
const hasCredentials = ref(false)

// 提示对话框状态
const alertDialog = ref({
  open: false,
  message: '',
  type: 'info' as 'info' | 'warning' | 'error' | 'success',
})

const biometricStatus = ref<{
  supported: boolean
  available: boolean
  availability: 'available' | 'unavailable' | 'inconclusive'
  biometryType?: string
  capabilities?: Record<string, boolean | undefined>
  error?: string
}>({
  supported: false,
  available: false,
  availability: 'inconclusive',
  biometryType: '',
  error: ''
})

const biometricExplicitlyUnavailable = computed(() =>
  biometricStatus.value.availability === 'unavailable'
)

// 显示提示对话框
const showAlert = (message: string, type: 'info' | 'warning' | 'error' | 'success' = 'info') => {
  alertDialog.value = {
    open: true,
    message,
    type
  }
  if (type === 'success' || type === 'info') {
    const isCurrent = captureIdentity()
    setTimeout(() => {
      if (isCurrent()) alertDialog.value.open = false
    }, 3000)
  }
}

const markBiometricUnavailable = (message: string) => {
  biometricStatus.value = {
    supported: true,
    available: false,
    availability: 'unavailable',
    error: message,
  }
  hasCredentials.value = false
  biometricEnabled.value = false
}

const isBiometricUnavailableError = (message: string) => {
  return /WebAuthn PRF|Credential Manager|不支持|无法安全保存|超时|timed out|not supported/i.test(message)
}

// 显示确认对话框 - 使用浏览器原生confirm
const showConfirm = (message: string, type: 'info' | 'warning' | 'danger' = 'warning'): Promise<boolean> => {
  // 使用浏览器原生confirm，简单直接
  const result = confirm(message)
  return Promise.resolve(result)
}

const getLocalWebAuthnOriginError = (): string | null => {
  const hostname = location.hostname
  const isLocalhost = hostname === 'localhost' || hostname === '127.0.0.1' || hostname === '[::1]' || hostname === '::1'
  const isIpAddress = /^\d{1,3}(\.\d{1,3}){3}$/.test(hostname) || hostname.includes(':')
  const isAndroid = /Android/i.test(navigator.userAgent)

  if (!window.isSecureContext) {
    return t('settingsUi.secureBiometrics')
  }

  if (isAndroid && location.protocol !== 'https:') {
    return t('settingsUi.unsupportedOrigin')
  }

  if (isLocalhost) {
    return null
  }

  if (isIpAddress) {
    return t('settingsUi.unsupportedOrigin')
  }

  if (location.protocol === 'https:') {
    return null
  }

  return null
}

const withBiometricTimeout = async <T,>(promise: Promise<T>): Promise<T> => {
  return Promise.race([
    promise,
    new Promise<T>((_, reject) => {
      setTimeout(() => reject(new Error(t('settingsUi.biometricTimeout'))), BIOMETRIC_UI_TIMEOUT_MS)
    }),
  ])
}

watch(autoLockTime, (value) => {
  globalStore.setAutoLockTime(value)
})

const toggleHideBalance = async () => {
  await globalStore.setHideBalance(!hideBalance.value)
}

const checkCredentialStatus = async () => {
  const isCurrent = captureIdentity()
  try {
    const active = await biometricCredentialManager.hasActiveCredentials()
    if (!isCurrent()) return
    hasCredentials.value = active
    biometricEnabled.value = active
  } catch (error) {
    if (isCurrent()) showAlert(error instanceof Error ? error.message : t('settingsUi.unknownError'), 'error')
  }
}

const createBiometricCredential = async () => {
  if (biometricLoading.value) return
  if (walletStore.locked) {
    showAlert(t('securitySetting.walletLockedError'), 'error')
    return
  }

  const isCurrent = captureIdentity()
  biometricLoading.value = true
  try {
    const result = await withWalletPassword(password => withBiometricTimeout(
      biometricCredentialManager.createCredential(password, t('settingsUi.credentialName')),
    ))
    if (!isCurrent() || result === undefined) return
    if (result.success) {
      hasCredentials.value = true
      biometricEnabled.value = true
      showAlert(t('securitySetting.createCredentialSuccess'), 'success')
      return
    }
    const message = result.error || t('securitySetting.unknownError')
    if (isBiometricUnavailableError(message)) markBiometricUnavailable(message)
    showAlert(t('securitySetting.createCredentialFailed', { error: message }), 'error')
  } catch (error) {
    if (!isCurrent()) return
    const message = error instanceof Error ? error.message : t('securitySetting.unknownError')
    if (isBiometricUnavailableError(message)) markBiometricUnavailable(message)
    showAlert(t('securitySetting.createCredentialFailed', { error: message }), 'error')
  } finally {
    if (isCurrent()) biometricLoading.value = false
  }
}

const handleBiometricToggle = async (enabled: boolean) => {
  if (biometricLoading.value) return
  if (enabled) {
    const originError = getLocalWebAuthnOriginError()
    if (originError || biometricExplicitlyUnavailable.value) {
      showAlert(originError || biometricStatus.value.error || t('securitySetting.biometricUnavailable'), 'warning')
      return
    }
    await createBiometricCredential()
    return
  }

  const isCurrent = captureIdentity()
  biometricLoading.value = true
  try {
    const confirmed = await showConfirm(t('securitySetting.disableBiometricConfirm'), 'warning')
    if (!confirmed || !isCurrent()) return
    const result = await biometricCredentialManager.clearAllCredentials()
    if (!isCurrent()) return
    if (result.success) {
      hasCredentials.value = false
      biometricEnabled.value = false
      showAlert(t('securitySetting.biometricDisabled'), 'success')
    } else {
      showAlert(t('securitySetting.clearBiometricFailed', { error: result.error || t('settingsUi.unknownError') }), 'error')
    }
  } finally {
    if (isCurrent()) biometricLoading.value = false
  }
}

const deleteBiometricCredential = async () => {
  const isCurrent = captureIdentity()
  biometricLoading.value = true
  try {
    const confirmed = await showConfirm(t('securitySetting.deleteCredentialConfirm'), 'danger')
    if (!confirmed || !isCurrent()) return
    const [credential] = await biometricCredentialManager.getActiveCredentials()
    if (!credential || !isCurrent()) return

    const result = await biometricCredentialManager.deleteCredential(credential.id)
    if (!isCurrent()) return
    if (!result.success) throw new Error(result.error || t('settingsUi.unknownError'))
    await checkCredentialStatus()
    if (isCurrent()) showAlert(t('securitySetting.deleteCredentialSuccess'), 'success')
  } catch (error) {
    if (isCurrent()) showAlert(t('securitySetting.deleteCredentialFailed', {
      error: error instanceof Error ? error.message : t('securitySetting.unknownError'),
    }), 'error')
  } finally {
    if (isCurrent()) biometricLoading.value = false
  }
}

onMounted(async () => {
  const isCurrent = captureIdentity()
  try {
    const result = await biometricService.checkBiometricSupport()
    if (isCurrent()) biometricStatus.value = result
  } catch (error) {
    if (isCurrent()) biometricStatus.value = {
      supported: false,
      available: false,
      availability: 'inconclusive',
      error: error instanceof Error ? error.message : t('settingsUi.unknownError'),
    }
  }
  if (isCurrent()) await checkCredentialStatus()
})

onActivated(checkCredentialStatus)
</script>
