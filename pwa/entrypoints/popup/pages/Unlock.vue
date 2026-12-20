<template>
  <div class="layout-container min-h-screen flex items-center justify-center p-4 pb-36">
    <div class="max-w-md w-full space-y-8">
      <div class="text-center">
        <div class="flex flex-col items-center justify-center gap-2 mb-6">
          <button type="button" class="mb-2 rounded" :disabled="resetUnavailable"
            @click="tapResetLogo" @blur="resetTaps = 0">
            <img src="@/assets/sat20-logo.svg" alt="ORDX" class="w-14 h-14" />
          </button>
          <h1 class="text-2xl font-semibold mb-2 text-center">{{ $t('unlock.title') }}</h1>
          <NetworkSelect :disabled="loading || biometricLoading || resetOpen" />
        </div>
        <!-- <p class="text-gray-600 dark:text-gray-400 mb-4">
          {{ $t('unlock.subtitle') }}
        </p> -->
      </div>
      <form v-if="resetOpen && resetNetwork" class="space-y-4" @submit.prevent="confirmLocalReset">
        <h2 class="text-lg font-semibold">{{ t('pwaUi.localReset.title') }}</h2>
        <p>{{ t('pwaUi.localReset.network', { network: t(`networkSelect.${resetNetworkLabels[resetNetwork]}`) }) }}</p>
        <p>{{ t('pwaUi.localReset.warning') }}</p>
        <p v-if="resetState !== 'idle'" role="status">
          {{ t(resetState === 'working' ? 'pwaUi.localReset.working' : 'pwaUi.localReset.shutdownFailed') }}
        </p>
        <div v-if="resetState === 'idle'" class="space-y-2">
          <label for="wallet-reset-confirmation">{{ t('pwaUi.localReset.confirmation') }}</label>
          <Input id="wallet-reset-confirmation" v-model="resetText" autocomplete="off" :spellcheck="false" />
          <div class="flex flex-wrap gap-2">
            <Button type="button" variant="outline" @click="closeLocalReset">{{ t('common.cancel') }}</Button>
            <Button type="submit" variant="destructive" :disabled="resetText !== resetConfirmation">
              {{ t('pwaUi.localReset.confirm') }}
            </Button>
          </div>
        </div>
        <Button v-if="resetState === 'failed'" type="button" variant="outline" @click="reloadLockPage">
          {{ t('pwaUi.localReset.reviewAgain') }}
        </Button>
      </form>
      <div v-else>
        <!-- 优先显示生物识别解锁 -->
        <div v-if="showBiometricButton && !showPasswordInput" class="space-y-6 mb-2 p-2">
          <div class="text-center mb-6">
            <p class="text-gray-600 dark:text-gray-400 mb-4">
              {{ t('unlock.biometricPrompt') }}
            </p>
          </div>

          <Button
            type="button"
            @click="performBiometricUnlock"
            :disabled="biometricLoading"
            variant="default"
            size="lg"
            class="w-full"
          >
            <Icon
              v-if="!biometricLoading"
              :inline="true"
              class="mr-2 h-4 w-4"
              icon="mdi:fingerprint"
            />
            <Icon
              v-else
              :inline="true"
              class="mr-2 h-4 w-4 animate-spin"
              icon="mdi:loading"
            />
            {{ biometricButtonText }}
          </Button>

          <Button
            type="button"
            @click="showPasswordInput = true"
            variant="ghost"
            size="sm"
            class="w-full text-gray-500 hover:text-gray-700"
          >
            {{ t('unlock.usePasswordInstead') }}
          </Button>
        </div>

        <!-- 密码输入界面 -->
        <form v-else @submit="onSubmit" class="space-y-6 mb-2 p-2">
          <FormField v-slot="{ componentField }" name="password">
            <FormItem>
              <FormLabel class="text-gray-300 dark:text-gray-200">{{ $t('unlock.enterPassword') }}</FormLabel>
              <div class="relative">
                <FormControl>
                  <Input
                    :type="showPassword ? 'text' : 'password'"
                    class="h-12"
                    :placeholder="$t('unlock.passwordPlaceholder')"
                    v-bind="componentField"
                    autofocus
                  >
                  </Input>
                </FormControl>
                <button
                  type="button"
                  @click="showPassword = !showPassword"
                  :aria-label="$t(showPassword ? 'pwaUi.design.hidePassword' : 'pwaUi.design.showPassword')"
                  class="absolute right-1 top-1/2 grid size-10 -translate-y-1/2 place-items-center rounded text-muted-foreground hover:text-foreground"
                >
                  <Icon
                    v-if="showPassword"
                    :inline="true"
                    icon="mdi:eye"
                    class="h-4 w-4 opacity-50"
                  />
                  <Icon
                    v-else
                    :inline="true"
                    icon="mdi:eye-off"
                    class="h-4 w-4 opacity-50"
                  />
                </button>
              </div>
              <FormMessage class="text-red-500"/>
            </FormItem>
          </FormField>

          <div class="grid grid-cols-1 gap-2">
            <Button type="submit" :disabled="loading" size="lg">
              <Icon
                v-if="!loading"
                :inline="true"
                class="mr-2 h-4 w-4"
                icon="mdi:lock-open"
              />
              <Icon
                v-else
                :inline="true"
                class="mr-2 h-4 w-4 animate-spin"
                icon="mdi:loading"
              />
              {{ t('unlock.unlockButton') }}
            </Button>

            <!-- 如果支持生物识别，显示切换按钮 -->
            <Button
              v-if="showBiometricButton"
              type="button"
              @click="showPasswordInput = false"
              variant="outline"
              size="lg"
              class="mt-2"
            >
              <Icon
                :inline="true"
                class="mr-2 h-4 w-4"
                icon="mdi:fingerprint"
              />
              {{ biometricButtonText }}
            </Button>
          </div>
        </form>
        <Button type="button" variant="link" class="w-full" @click="router.push('/restore-account')">
          {{ $t('pwaUi.onboarding.continueAccount') }}
        </Button>
        <Button type="button" variant="link" class="w-full" @click="router.push('/import')">
          {{ $t('pwaUi.onboarding.continuePhrase') }}
        </Button>
        <Button v-if="showReset" type="button" variant="link" class="w-full" :disabled="resetUnavailable" @click="openLocalReset">
          {{ t('pwaUi.localReset.entry') }}
        </Button>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, onMounted } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import { useToast } from '@/components/ui/toast-new'
import { Button } from '@/components/ui/button'
import NetworkSelect from '@/components/common/NetworkSelect.vue'
import { Input } from '@/components/ui/input'
import { useForm } from 'vee-validate'
import { Icon } from '@iconify/vue'
import { toTypedSchema } from '@vee-validate/zod'
import * as z from 'zod'
import {
  FormField,
  FormItem,
  FormLabel,
  FormControl,
  FormMessage,
} from '@/components/ui/form'

import { useWalletStore } from '@/store'
import walletManager from '@/utils/sat20'
import { unlockPasswordSchema } from '@/utils/validation'
import { useI18n } from 'vue-i18n'
import { biometricService } from '@/utils/biometric'
import { biometricCredentialManager } from '@/utils/biometricCredentials'
import { localWalletError } from '@/lib/walletPersistence'
import { getWalletIdentityState } from '@/lib/identity-boundary'
import { boundWalletNetwork } from '@/lib/storage-adapter'
import { beginLocalWalletReset } from '@/lib/network-reload'
import { resetConfirmation, resetNetworkLabels } from '@/lib/wallet-reset'

const formSchema = toTypedSchema(unlockPasswordSchema)

const form = useForm({
  validationSchema: formSchema,
})

const walletStore = useWalletStore()
const router = useRouter()
const route = useRoute()
const { toast } = useToast()
const { t } = useI18n()
const loading = ref(false)
const biometricLoading = ref(false)
const showBiometricButton = ref(false)
const biometricButtonText = ref(t('unlock.useBiometricUnlock'))
const showPasswordInput = ref(false)

const showPassword = ref(false)

const resetTaps = ref(0)
let lastResetTap = 0
const showReset = ref(false)
const resetOpen = ref(false)
const resetText = ref('')
const resetState = ref<'idle' | 'working' | 'failed'>('idle')
const resetNetwork = ref(boundWalletNetwork())
const resetUnavailable = computed(() =>
  resetOpen.value || loading.value || biometricLoading.value || walletStore.isSwitchingNetwork || !resetNetwork.value,
)

const tapResetLogo = () => {
  if (resetUnavailable.value || showReset.value) return
  const now = performance.now()
  if (now - lastResetTap > 1500) resetTaps.value = 0
  lastResetTap = now
  if (++resetTaps.value === 7) showReset.value = true
}

const openLocalReset = () => {
  if (resetUnavailable.value || !showReset.value) return
  resetText.value = ''
  resetOpen.value = true
}

const closeLocalReset = () => {
  if (resetState.value !== 'idle') return
  resetText.value = ''
  resetOpen.value = false
}

const confirmLocalReset = async () => {
  const network = resetNetwork.value
  if (!resetOpen.value || resetState.value !== 'idle' || !network || resetText.value !== resetConfirmation) return
  resetState.value = 'working'
  try {
    await beginLocalWalletReset(network)
  } catch {
    resetState.value = 'failed'
  }
}

const reloadLockPage = () => window.location.reload()

const captureIdentity = () => {
  const generation = getWalletIdentityState().generation
  return () => getWalletIdentityState().generation === generation
}

const showToast = (
  variant: 'default' | 'destructive' | 'success',
  title: string,
  description: string | Error
) => {
  toast({
    variant,
    title,
    description:
      typeof description === 'string' ? description : description.message,
  })
}

// 测试函数
// 检查生物识别支持
const checkBiometricSupport = async (isCurrent: () => boolean) => {
  try {
    const supportResult = await biometricService.checkBiometricSupport()
    if (isCurrent() && supportResult.supported && supportResult.available) {
      // 检查是否有活跃的生物识别凭据
      const hasCredentials = await biometricCredentialManager.hasActiveCredentials()

      if (isCurrent() && hasCredentials) {
        showBiometricButton.value = true
        // 根据生物识别类型设置按钮文本
        const biometryType = supportResult.biometryType
        if (biometryType === 'faceID') {
          biometricButtonText.value = t('unlock.useFaceID')
        } else if (biometryType === 'touchID') {
          biometricButtonText.value = t('unlock.useTouchID')
        } else {
          biometricButtonText.value = t('unlock.useFingerprint')
        }
      }
    }
  } catch (error) {
    if (isCurrent()) console.warn('检查生物识别支持失败:', error)
  }
}

// 生物识别解锁
const performBiometricUnlock = async () => {
  if (resetOpen.value || biometricLoading.value || loading.value || walletStore.isSwitchingNetwork) return
  const isCurrent = captureIdentity()
  biometricLoading.value = true

  try {
    // 直接进行生物识别验证，不需要输入密码
    const credentialResult = await biometricCredentialManager.verifyCredential()
    if (!isCurrent() || walletStore.isSwitchingNetwork) return

    if (!credentialResult.valid) {
      showToast('destructive', t('common.error'), credentialResult.error || t('unlock.biometricAuthFailed'))
      // 生物识别失败，显示密码输入界面
      showPasswordInput.value = true
      biometricLoading.value = false
      return
    }

    const password = credentialResult.password
		if (!password) {
      showToast('destructive', t('common.error'), t('unlock.cannotGetStoredPassword'))
      showPasswordInput.value = true
      biometricLoading.value = false
      return
    }

    const [err, result] = await walletStore.unlockWallet(password)
    if (!isCurrent()) return

    if (!err && result) {
      showToast('success', t('unlock.biometricUnlockSuccess'), t('unlock.biometricVerifySuccess'))

      const redirectPath = route.query.redirect as string
      router.replace(redirectPath || '/wallet')
    } else {
      showToast('destructive', t('common.error'), localWalletError(t, err) || t('unlock.unlockFailed'))
      showPasswordInput.value = true
    }
  } catch (error) {
    if (!isCurrent()) return
    showToast('destructive', t('common.error'), error instanceof Error ? error.message : t('unlock.biometricUnlockFailed'))
    // 发生异常，显示密码输入界面
    showPasswordInput.value = true
  } finally {
    if (isCurrent()) biometricLoading.value = false
  }
}


const onSubmit = form.handleSubmit(async (values) => {
  if (resetOpen.value || loading.value || biometricLoading.value || walletStore.isSwitchingNetwork) return
  const isCurrent = captureIdentity()
  loading.value = true

  try {
    const [err, result] = await walletStore.unlockWallet(values.password)
    if (!isCurrent()) return
    if (!err && result) {
      const redirectPath = route.query.redirect as string
      await router.replace(redirectPath || '/wallet')
      return
    }
    showToast('destructive', t('common.error'), localWalletError(t, err) || t('unlock.unlockFailed'))
  } catch (error) {
    if (isCurrent()) showToast('destructive', t('common.error'), localWalletError(t, error) || t('unlock.unlockFailed'))
  } finally {
    if (isCurrent()) loading.value = false
  }
})

// 组件挂载时检查生物识别支持
onMounted(async () => {
  const isCurrent = captureIdentity()
  await checkBiometricSupport(isCurrent)
  if (isCurrent()) showPasswordInput.value = !showBiometricButton.value
})
</script>
