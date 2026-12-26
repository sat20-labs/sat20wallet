<template>
  <div class="w-full px-2  bg-zinc-700/40 rounded-lg">
    <button @click="isExpanded = !isExpanded"
      class="flex items-center justify-between w-full p-2 text-left text-primary font-medium rounded-lg">
      <div>
        <h2 class="text-lg font-bold text-zinc-200">{{ $t('networkSetting.title') }}</h2>
        <p class="text-muted-foreground">{{ $t(isXapTestnet ? 'networkSetting.xapSubtitle' : isRegtestBuild ? 'networkSetting.regtestSubtitle' : 'networkSetting.subtitle') }}</p>
      </div>
      <div class="mr-2">
        <Icon v-if="isExpanded" icon="lucide:chevrons-up" class="mr-2 h-4 w-4" />
        <Icon v-else icon="lucide:chevrons-down" class="mr-2 h-4 w-4" />
      </div>
    </button>
    <div v-if="isExpanded" class="space-y-6 px-2 mt-4">
      <div class="flex items-center justify-between border-t border-zinc-900/30 pt-4">
        <div class="text-sm text-muted-foreground mb-4">
          {{ $t('networkSetting.networkSwitch') }}
        </div>
        <Select :model-value="network" :disabled="isSwitchingNetwork || isXapBuild" @update:model-value="handleNetworkChange">
          <SelectTrigger class="max-w-[160px] bg-gray-900/30 mb-4">
            <SelectValue :placeholder="$t('networkSetting.selectNetwork')" />
          </SelectTrigger>
          <SelectContent>
            <template v-if="isRegtestBuild">
              <SelectItem :value="Network.REGTEST">{{ $t('networkSetting.regtest') }}</SelectItem>
            </template>
            <template v-else>
              <SelectItem v-if="!isXapTestnet" :value="Network.MAINNET">{{ $t('networkSetting.mainnet') }}</SelectItem>
              <SelectItem :value="Network.TESTNET">{{ $t('networkSetting.testnet') }}</SelectItem>
            </template>
          </SelectContent>
        </Select>
      </div>
      <div class="flex items-center justify-between">
        <div class="text-sm text-muted-foreground mb-4">
          {{ $t('networkSetting.languageSwitch') }}
        </div>
        <Select :model-value="currentLanguage" :disabled="isSavingLanguage"
          @update:model-value="(value) => changeLanguage(value as Language | null)">
          <SelectTrigger class="max-w-[160px] bg-gray-900/30 mb-4">
            <SelectValue :placeholder="$t('networkSetting.selectLanguage')" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="en">English</SelectItem>
            <SelectItem value="zh">中文</SelectItem>
          </SelectContent>
        </Select>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { setLanguage } from '@/main'
import { useToast } from '@/components/ui/toast-new'
import type { Language } from '@/types'
import { Network } from '@/types'
import { Label } from '@/components/ui/label'
import { Icon } from '@iconify/vue'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { useWalletStore } from '@/store/wallet'
import { storeToRefs } from 'pinia'
import { isRegtestBuild, isXapBuild, isXapTestnet } from '@/utils/networkMode'
import { confirmPendingBackupRisk } from '@/utils/pendingBackupRisk'

const isExpanded = ref(false)
const walletStore = useWalletStore()
const { network, isSwitchingNetwork } = storeToRefs(walletStore)

const handleNetworkChange = async (value: any) => {
  if (!value || value === network.value || isSwitchingNetwork.value) return
  if (!await confirmPendingBackupRisk(key => t(key))) return
  try {
    await walletStore.prepareNetworkReload(value as Network)
  } catch (error) {
    console.error('Network switch failed:', error)
    toast({
      title: t('common.error'),
      description: error instanceof Error ? error.message : t('pwaUi.network.switchFailed'),
      variant: 'destructive',
    })
  }
}

const { locale, t } = useI18n()
const currentLanguage = ref(locale.value)
const isSavingLanguage = ref(false)
const { toast } = useToast()

const changeLanguage = async (lang: Language | null) => {
  if (!lang || isSavingLanguage.value || lang === locale.value) return
  isSavingLanguage.value = true
  try {
    await setLanguage(lang)
    currentLanguage.value = lang
  } catch (error) {
    console.error('Language preference save failed:', error)
    currentLanguage.value = locale.value
    toast({
      title: t('common.error'),
      description: t('networkSetting.languageSaveFailed'),
      variant: 'destructive',
    })
  } finally {
    isSavingLanguage.value = false
  }
}
</script>
