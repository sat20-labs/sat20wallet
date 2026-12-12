<template>
  <div class="layout-container h-screen flex flex-col">
    <!-- Header -->
    <header class="flex-none z-40 flex items-center justify-between p-4 border-b">
      <div class="flex items-center gap-2">
        <Button variant="ghost" size="icon" class="size-11" :aria-label="$t('common.back')" @click="router.back()">
          <Icon icon="lucide:arrow-left" class="w-5 h-5" />
        </Button>
        <h1 class="text-lg font-semibold">{{ $t('walletManager.title') }}</h1>
      </div>
    </header>

    <!-- Scrollable Content -->
    <main class="flex-1 overflow-y-auto">
      <div class="mx-auto max-w-3xl space-y-4 px-4 py-5 sm:px-6">
        <div class="space-y-4">

          <!-- Wallet List -->
          <div class="space-y-2">
            <div v-for="wallet in wallets" :key="wallet.id"
              class="flex min-w-0 flex-wrap items-center justify-between gap-2 rounded-xl border border-border bg-card p-3"
              :class="{ 'border-primary/50': wallet.id === currentWalletId }">
              <div class="flex min-w-0 items-center gap-3">
                <Button variant="ghost" size="icon" class="w-10 h-10 p-0 rounded-full overflow-hidden"
                  :aria-label="$t('walletManager.changeAvatar')" @click="isAvatarDialogOpen = true" v-if="wallet.id === currentWalletId">
                  <img v-if="wallet.avatar" :src="wallet.avatar" :alt="wallet.name"
                    class="w-full h-full object-cover" />
                  <div v-else class="w-full h-full flex items-center justify-center bg-muted/80">
                    <Icon icon="lucide:wallet" class="w-5 h-5 text-white/60" />
                  </div>
                </Button>
                <div v-else class="w-10 h-10 rounded-full overflow-hidden">
                  <img v-if="wallet.avatar" :src="wallet.avatar" :alt="wallet.name"
                    class="w-full h-full object-cover" />
                  <div v-else class="w-full h-full flex items-center justify-center bg-muted/80">
                    <Icon icon="lucide:wallet" class="w-5 h-5 text-white/60" />
                  </div>
                </div>
                <div>
                  <div class="flex min-w-0 items-center gap-1 font-medium">
                    <span class="break-words">{{ wallet.name }}</span>
                    <Button v-if="wallet.id === currentWalletId" variant="ghost" size="icon" class="size-10 shrink-0"
                      :aria-label="$t('walletManager.editWalletName')"
                      @click="showEditNameDialog(wallet)">
                      <Icon icon="lucide:pencil" class="size-4" />
                    </Button>
                  </div>
                  <p v-if="isRootWallet(wallet)" class="text-xs text-muted-foreground">{{ $t('pwaUi.design.rootWallet') }}</p>
                </div>
              </div>
              <div class="flex items-center gap-2">
                <Button v-if="wallet.id !== currentWalletId" variant="outline" size="sm"
                  @click="selectWallet(wallet)"
                  :disabled="isSwitchingWallet">
                  <Icon v-if="isSwitchingWallet" icon="lucide:loader-2" class="w-4 h-4 mr-2 animate-spin" />
                  {{ isSwitchingWallet ? $t('walletManager.switching') : $t('walletManager.switch') }}
                </Button>
                <Button v-else variant="outline" size="sm" disabled>
                  {{ $t('walletManager.current') }}
                </Button>
                <Button variant="ghost" size="icon" class="size-10" :aria-label="$t('walletManager.showRecoveryPhrase')" @click="showMnemonicDialog(wallet)">
                  <Icon icon="lucide:key" class="w-4 h-4" />
                </Button>
                <Button v-if="wallet.id !== currentWalletId && !isRootWallet(wallet)" variant="ghost" size="icon"
                  class="size-10 text-destructive hover:text-destructive" :aria-label="$t('walletManager.deleteWallet')" @click="confirmDeleteWallet(wallet)">
                  <Icon icon="lucide:trash-2" class="w-4 h-4" />
                </Button>
              </div>
            </div>
          </div>
        </div>
      </div>
    </main>

    <!-- Bottom Buttons -->
    <footer class="flex-none z-40 border-t">
      <div class="container max-w-2xl mx-auto p-4">
        <div class="flex gap-2">
          <Button class="flex-1 gap-2 h-11 flex items-center" variant="default" @click="createWallet">
            <Icon icon="lucide:plus-circle" class="w-6 h-6 flex-shrink-0" />
            {{ $t('walletManager.createWallet') }}
          </Button>
          <Button class="flex-1 gap-2 h-11" variant="secondary" @click="showImportWalletDialog">
            <Icon icon="lucide:import" class="w-6 h-6 flex-shrink-0" />
            {{ $t('walletManager.importWallet') }}
          </Button>
        </div>
      </div>
    </footer>

    <!-- Edit Name Dialog -->
    <Dialog :open="isEditNameDialogOpen" @update:open="isEditNameDialogOpen = $event">
      <DialogContent class="sm:max-w-[425px]">
        <DialogHeader>
          <DialogTitle>{{ $t('walletManager.editWalletName') }}</DialogTitle>
          <DialogDescription>
            <hr class="mb-6 mt-1 border-t-1 border-accent">
            {{ $t('walletManager.changeWalletName') }}
          </DialogDescription>
        </DialogHeader>
        <div class="space-y-4">
          <div class="space-y-2">
            <Label for="walletName">{{ $t('walletManager.walletName') }}</Label>
            <Input id="walletName" v-model="editingName" :placeholder="$t('walletManager.enterWalletName')" />
          </div>
        </div>
        <DialogFooter>
          <Button variant="secondary" @click="isEditNameDialogOpen = false" class="h-11 mt-2">
            {{ $t('walletManager.cancel') }}
          </Button>
          <Button :disabled="isEditingName" @click="saveWalletName" class="h-11 mt-2">
            <Icon v-if="isEditingName" icon="lucide:loader-2" class="w-4 h-4 mr-2 animate-spin" />
            {{ isEditingName ? $t('walletManager.saving') : $t('walletManager.save') }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- Avatar Dialog -->
    <Dialog :open="isAvatarDialogOpen" @update:open="isAvatarDialogOpen = $event">
      <DialogContent class="sm:max-w-[425px]">
        <DialogHeader>
          <DialogTitle>{{ $t('walletManager.changeAvatar') }}</DialogTitle>
          <DialogDescription>
            <hr class="mb-6 mt-1 border-t-1 border-accent">
            {{ $t('walletManager.chooseAvatar') }}
          </DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button variant="secondary" @click="isAvatarDialogOpen = false" class="h-11 mt-2">
            {{ $t('walletManager.cancel') }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- Import Wallet Dialog -->
    <Dialog :open="isImportWalletDialogOpen" @update:open="value => { if (!isImporting) isImportWalletDialogOpen = value }">
      <DialogContent class="sm:max-w-[425px]"
        @escape-key-down="event => { if (isImporting) event.preventDefault() }"
        @interact-outside="event => { if (isImporting) event.preventDefault() }">
        <DialogHeader>
          <DialogTitle>{{ $t('walletManager.importWallet') }}</DialogTitle>
          <DialogDescription>
            <hr class="mb-6 mt-1 border-t-1 border-accent">
            {{ $t('walletManager.importWalletDescription') }}
          </DialogDescription>
        </DialogHeader>
        <form @submit.prevent="importWallet" class="space-y-4">
          <div class="space-y-4">
            <div class="space-y-2">
              <Label for="mnemonic">{{ $t('walletManager.recoveryPhrase') }}</Label>
              <Textarea id="mnemonic" v-model="importMnemonic" :disabled="isImporting || importCommitted" :placeholder="$t('walletManager.enterRecoveryPhrase')"
                rows="3" />
              <p class="text-xs text-muted-foreground">
                {{ $t('walletManager.recoveryPhraseHint') }}
              </p>
            </div>
          </div>
          <p v-if="importStage" role="status" class="text-sm text-muted-foreground">
            {{ $t(`walletManager.importStages.${importStage}`) }}
          </p>
          <p v-if="isImporting" class="text-xs text-muted-foreground">{{ $t('walletManager.importPendingHint') }}</p>
          <p v-if="importError" role="alert" class="text-sm text-destructive">{{ importError }}</p>
          <Alert v-if="importCommitted && committedReadError" role="status">
            <AlertDescription>{{ $t('walletComponents.importedReload') }}</AlertDescription>
            <Button type="button" variant="outline" class="mt-2" @click="reloadCommittedWallet">{{ $t('walletComponents.reloadWallet') }}</Button>
          </Alert>
          <DialogFooter>
            <Button variant="secondary" type="button" :disabled="isImporting" @click="isImportWalletDialogOpen = false" class="h-11 mt-2">
              {{ $t('walletManager.cancel') }}
            </Button>
            <Button type="submit" :disabled="isImporting || importCommitted" class="h-11 mt-2">
              <Icon v-if="isImporting" icon="lucide:loader-2" class="w-4 h-4 mr-2 animate-spin" />
              {{ isImporting ? $t('walletManager.importing') : $t('walletManager.import') }}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>


    <!-- Delete Confirmation Dialog -->
    <Dialog :open="isDeleteDialogOpen" @update:open="isDeleteDialogOpen = $event">
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{{ $t('walletManager.deleteWallet') }}</DialogTitle>
          <DialogDescription>
            <hr class="mb-6 mt-1 border-t-1 border-accent">
            {{ $t('walletManager.confirmDeleteWallet') }}
          </DialogDescription>
        </DialogHeader>
        <div class="space-y-4">
          <Alert variant="destructive">
            <Icon icon="lucide:alert-triangle" class="w-4 h-4" />
            <AlertDescription>
              {{ $t('walletManager.backupRecoveryPhrase') }}
            </AlertDescription>
          </Alert>
        </div>
        <DialogFooter>
          <Button variant="secondary" @click="isDeleteDialogOpen = false" class="h-11 mt-2">
            {{ $t('walletManager.cancel') }}
          </Button>
          <Button variant="destructive" :disabled="isDeleting" @click="deleteWallet" class="h-11 mt-2">
            <Icon v-if="isDeleting" icon="lucide:loader-2" class="w-4 h-4 mr-2 animate-spin" />
            {{ isDeleting ? $t('walletManager.deleting') : $t('walletManager.delete') }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- Show Mnemonic Dialog -->
    <Dialog :open="isShowMnemonicDialogOpen" @update:open="handleMnemonicDialogOpen">
      <DialogContent class="sm:max-w-[425px]">
        <DialogHeader>
          <DialogTitle>{{ $t('walletManager.showRecoveryPhrase') }}</DialogTitle>
          <DialogDescription>
            <hr class="mb-6 mt-1 border-t-1 border-accent">
            {{ $t('walletManager.recoveryPhraseDescription') }}
          </DialogDescription>
        </DialogHeader>
        <div class="space-y-4">
          <Alert variant="destructive">
            <Icon icon="lucide:alert-triangle" class="w-4 h-4" />
            <AlertDescription>
              {{ $t('walletManager.recoveryPhraseWarning') }}
            </AlertDescription>
          </Alert>

          <div v-if="!mnemonicPhrase" class="space-y-4">
            <div class="space-y-2">
              <Label for="mnemonicPassword">{{ $t('walletManager.enterPassword') }}</Label>
              <Input
                id="mnemonicPassword"
                type="password"
                v-model="mnemonicPassword"
                :placeholder="$t('walletManager.passwordPlaceholder')"
                @keyup.enter="verifyMnemonicPassword"
              />
            </div>
            <Button
              :disabled="isVerifyingMnemonic"
              @click="verifyMnemonicPassword"
              class="w-full"
            >
              <Icon v-if="isVerifyingMnemonic" icon="lucide:loader-2" class="w-4 h-4 mr-2 animate-spin" />
              {{ isVerifyingMnemonic ? $t('walletManager.verifying') : $t('walletManager.verify') }}
            </Button>
          </div>

          <div v-else class="space-y-4">
            <div class="relative">
              <div class="grid grid-cols-3 gap-2 p-4 bg-muted rounded-lg">
                <div
                  v-for="(word, i) in mnemonicWords"
                  :key="i"
                  class="flex items-center space-x-2"
                >
                  <span class="text-muted-foreground text-sm">{{ i + 1 }}.</span>
                  <span :class="showMnemonic ? '' : 'blur-sm select-none'" class="text-sm font-medium">{{
                    word
                  }}</span>
                </div>
              </div>
              <Button
                variant="ghost"
                size="icon"
                class="absolute top-2 right-2"
                @click="toggleShowMnemonic"
              >
                <Icon v-if="showMnemonic" icon="lucide:eye-off" class="h-4 w-4" />
                <Icon v-else icon="lucide:eye" class="h-4 w-4" />
              </Button>
            </div>
            <div>
              <Button v-if="createdReadError" @click="reloadCreatedWallet" class="w-full">{{ $t('walletComponents.savedPhraseReload') }}</Button>
              <Button v-else variant="default" @click="confirmSavedMnemonic" class="w-full">
                {{ $t('walletManager.confirmSaved') }}
              </Button>
			  <p class="mt-2 text-xs text-muted-foreground">{{ $t('walletComponents.clipboardDisabled') }}</p>
            </div>
          </div>
        </div>
        <DialogFooter>
          <Button variant="secondary" @click="closeMnemonicDialog" class="h-11 mt-2">
            {{ $t('walletManager.close') }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onUnmounted, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Icon } from '@iconify/vue'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { Label } from '@/components/ui/label'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { useToast } from '@/components/ui/toast-new'
import { useApproveStore, useWalletStore } from '@/store'
import { withWalletPassword } from '@/lib/walletPasswordPrompt'
import { localWalletError } from '@/lib/walletPersistence'
import { storeToRefs } from 'pinia'
import { WalletData } from '@/types'
import { Message } from '@/types/message'
import { sendAccountsChangedEvent } from '@/lib/utils'
import walletManager from '@/utils/sat20'
import { assertWalletWriteAllowed } from '@/utils/pwaVersionPolicy'
import { hideAddress } from '@/utils'
import { useDebounceFn } from '@vueuse/core'
import { beginMnemonicView } from '@/lib/sensitive-session'
import { CredentialAttemptLimiter } from '@/lib/credential-rate-limit'
import { useI18n } from 'vue-i18n'
import { confirmPendingBackupRisk } from '@/utils/pendingBackupRisk'


const router = useRouter()
const { t } = useI18n()
const walletStore = useWalletStore()
const { wallets, isSwitchingWallet } = storeToRefs(walletStore)
const { toast } = useToast()
const approveStore = useApproveStore()
const mnemonicLimiter = new CredentialAttemptLimiter()
let endMnemonicView: (() => void) | null = null

// State
const isImportWalletDialogOpen = ref(false)
const isDeleteDialogOpen = ref(false)
const isEditNameDialogOpen = ref(false)
const isAvatarDialogOpen = ref(false)
const isShowMnemonicDialogOpen = ref(false)
const isCreating = ref(false)
const isImporting = ref(false)
const importStage = ref('')
const importError = ref('')
const importCommitted = ref(false)
const committedReadError = ref(false)
const reloadCommittedWallet = () => { window.location.hash = '#/unlock'; window.location.reload() }
const isDeleting = ref(false)
const isEditingName = ref(false)
const isVerifyingMnemonic = ref(false)

const importMnemonic = ref('')
const importPassword = ref('')
const importConfirmPassword = ref('')
const walletToDelete = ref<WalletData | null>(null)
const editingWallet = ref<WalletData | null>(null)
const editingName = ref('')
const mnemonicPassword = ref('')
const mnemonicPhrase = ref('')
const showMnemonic = ref(false)
const createdReadError = ref(false)
const reloadCreatedWallet = () => { window.location.hash = '#/unlock'; window.location.reload() }

// 计算属性
const currentWalletId = computed(() => walletStore.walletId)
const isRootWallet = (wallet: WalletData) => wallet.accounts.some(account =>
  account.index === 0 && account.accountId === walletStore.rootAccountId)

const walletsWithAddress = ref<any[]>([])
const isLoadingWallets = ref(false)

console.log('wallets', wallets.value);

watch(wallets, async (newWallets) => {
  if (!newWallets) {
    walletsWithAddress.value = []
    return
  }
  isLoadingWallets.value = true
  try {
    const results = await Promise.all(
      newWallets.map(async (wallet) => {
        let address = ''
        try {
          const [_, addressRes] = await walletManager.getWalletAddress(0)
          address = addressRes?.address || ''
        } catch { }
        return {
          ...wallet,
          address,
        }
      })
    )
    walletsWithAddress.value = results
  } finally {
    isLoadingWallets.value = false
  }
}, { immediate: true })

// 创建防抖的切换钱包函数
const debouncedSelectWallet = useDebounceFn(async (wallet: WalletData) => {
  try {
    await walletStore.switchWallet(wallet.id)
    toast({
      title: t('walletComponents.success'),
      description: t('walletComponents.walletSwitched'),
      variant: 'success'
    })
    safeSetTimeout(() => {
      router.go(-1)
    }, 100)
  } catch (error: any) {
    console.error('Failed to switch wallet:', error)
    toast({
      variant: 'destructive',
      title: t('walletComponents.error'),
      description: error.message || t('walletComponents.walletSwitchFailed')
    })
  }
}, 300)

const selectWallet = async (wallet: WalletData) => {
  // 如果正在切换，直接返回
  if (isSwitchingWallet.value) {
    toast({
      title: t('walletComponents.wait'),
      description: t('walletComponents.walletSwitching'),
      variant: 'default'
    })
    return
  }

  // 调用防抖函数
  debouncedSelectWallet(wallet)
}

const confirmDeleteWallet = (wallet: WalletData) => {
  walletToDelete.value = wallet
  isDeleteDialogOpen.value = true
}

const deleteWallet = async () => {
  if (!walletToDelete.value || isDeleting.value) return

  try {
    isDeleting.value = true
    if (!await confirmPendingBackupRisk(key => t(key), true)) return
    const [err] = await walletStore.deleteWallet(walletToDelete.value.id)

    if (err) {
      throw err
    }

    toast({
      title: t('walletComponents.success'),
      description: t('walletComponents.walletDeleted'),
      variant: 'success'
    })
    isDeleteDialogOpen.value = false
    walletToDelete.value = null
    safeSetTimeout(() => {
      sendAccountsChangedEvent(wallets.value)
    }, 200);
    // 发送 accountsChanged 事件（封装函数）
  } catch (error: any) {
    console.log(error);

    toast({
      variant: 'destructive',
      title: t('walletComponents.error'),
      description: error.message || t('walletComponents.walletDeleteFailed')
    })
  } finally {
    console.log('finished ');

    isDeleting.value = false
  }
}


const showImportWalletDialog = () => {
  if (isImporting.value) return
  if (importCommitted.value && committedReadError.value) {
    isImportWalletDialogOpen.value = true
    return
  }
  importCommitted.value = false
  committedReadError.value = false
  importStage.value = ''
  importError.value = ''
  importMnemonic.value = ''
  importPassword.value = ''
  importConfirmPassword.value = ''
  isImportWalletDialogOpen.value = true
}

const createWallet = async () => {
  if (isCreating.value) return

  try {
    isCreating.value = true
    const outcome = await withWalletPassword(password => walletStore.createWallet(password))
    if (outcome === undefined) return
    const [err, result] = outcome

    if (!result) {
      throw err || new Error(t('walletComponents.walletCreateFailed'))
    }

    // 创建成功后，显示助记词
	if (approveStore.isVisible.value) approveStore.hideApprove()
	endMnemonicView ??= beginMnemonicView()
    createdReadError.value = Boolean(err)
    mnemonicPhrase.value = result as string
    showMnemonic.value = false
    isShowMnemonicDialogOpen.value = true

    toast({
      title: t('walletComponents.walletCreated'),
      description: err ? t('walletComponents.walletSaveReload')
        : t('walletComponents.walletSavePhrase'),
      variant: err ? 'info' : 'success'
    })
  } catch (error: any) {
    toast({
      variant: 'destructive',
      title: t('walletComponents.error'),
      description: localWalletError(t, error) || t('walletComponents.walletCreateFailed')
    })
  } finally {
    isCreating.value = false
  }
}

const importWallet = async () => {
  if (isImporting.value || importCommitted.value) return

  let mnemonic = importMnemonic.value
  importError.value = ''
  try {

    if (!mnemonic) {
      throw new Error(t('walletComponents.enterPhrase'))
    }
    assertWalletWriteAllowed()
    isImporting.value = true
    importStage.value = 'authorizing'
    const outcome = await withWalletPassword(password => {
      assertWalletWriteAllowed()
      return walletStore.importWallet(mnemonic, password, stage => {
        importStage.value = stage
      })
    })
    if (outcome === undefined) {
      importStage.value = 'authorizationCancelled'
      return
    }
    const [err, identity] = outcome
    if (!identity) throw err || new Error(t('walletComponents.walletImportFailed'))
    importCommitted.value = true
    importMnemonic.value = ''
    if (err) throw err
    importStage.value = 'switching'
    await walletStore.switchWallet(walletStore.walletId)

    importMnemonic.value = ''
    importStage.value = ''
    isImportWalletDialogOpen.value = false
    toast({
      title: t('walletComponents.success'),
	  description: t('walletComponents.walletImported'),
      variant: 'success'
    })
    safeSetTimeout(() => {
      router.go(-1)
    }, 300)
    sendAccountsChangedEvent(wallets.value)
  } catch (error: any) {
    if (importCommitted.value) {
      committedReadError.value = true
      importStage.value = ''
      toast({ title: t('walletComponents.walletImportedTitle'), description: t('walletComponents.walletReload'), variant: 'default' })
      return
    }
    importError.value = localWalletError(t, error) || t('walletComponents.walletImportFailed')
    toast({
      variant: 'destructive',
      title: t('walletComponents.error'),
      description: importError.value
    })
  } finally {
    mnemonic = ''
    isImporting.value = false
  }
}


const showEditNameDialog = (wallet: WalletData) => {
  editingWallet.value = wallet
  editingName.value = wallet.name
  isEditNameDialogOpen.value = true
}

const saveWalletName = async () => {
  if (!editingWallet.value || !editingName.value || isEditingName.value) return

  try {
    isEditingName.value = true
    await walletStore.updateWalletName(editingWallet.value.id, editingName.value)

    toast({
      title: t('walletComponents.success'),
      description: t('walletComponents.walletNameUpdated'),
      variant: 'success'
    })
    isEditNameDialogOpen.value = false
  } catch (error: any) {
    toast({
      variant: 'destructive',
      title: t('walletComponents.error'),
      description: error.message || t('walletComponents.walletNameFailed')
    })
  } finally {
    isEditingName.value = false
  }
}

// 助记词相关的方法和计算属性
const mnemonicWords = computed(() =>
  mnemonicPhrase.value.split(' ').filter((word) => word.length > 0)
)

const showMnemonicDialog = (wallet: WalletData) => {
  createdReadError.value = false
  editingWallet.value = wallet
  mnemonicPhrase.value = ''
  mnemonicPassword.value = ''
  showMnemonic.value = false
  isShowMnemonicDialogOpen.value = true
}

const verifyMnemonicPassword = async () => {
  if (!mnemonicPassword.value || !editingWallet.value) {
    toast({
      variant: 'destructive',
      title: t('walletComponents.error'),
      description: t('walletComponents.enterPassword')
    })
    return
  }
	try {
	  mnemonicLimiter.assertAllowed()
	} catch (error) {
	  toast({ variant: 'destructive', title: t('walletComponents.error'), description: (error as Error).message })
	  return
	}

  try {
    isVerifyingMnemonic.value = true
		const [err, result] = await walletManager.getMnemonice(
			parseInt(editingWallet.value.id),
			mnemonicPassword.value
    )

    if (err || !result?.mnemonic) {
	  mnemonicLimiter.recordFailure()
      throw new Error(t('walletComponents.verificationFailed'))
    }

	mnemonicLimiter.reset()
	if (approveStore.isVisible.value) approveStore.hideApprove()
	endMnemonicView ??= beginMnemonicView()
    mnemonicPhrase.value = result.mnemonic
    toast({
      title: t('walletComponents.success'),
      description: t('walletComponents.passwordVerified'),
      variant: 'success'
    })
  } catch (error: any) {
    toast({
      variant: 'destructive',
      title: t('walletComponents.error'),
      description: error.message || t('walletComponents.verificationFailed')
    })
  } finally {
    isVerifyingMnemonic.value = false
  }
}
const toggleShowMnemonic = () => {
  showMnemonic.value = !showMnemonic.value
}

const confirmSavedMnemonic = async () => {
  isShowMnemonicDialogOpen.value = false

  // 如果是创建钱包后的助记词展示，需要切换到新钱包并跳转
  if (editingWallet.value === null) {
    // 这是创建钱包后的情况
    try {
      await walletStore.switchWallet(walletStore.walletId)
      sendAccountsChangedEvent(wallets.value)
      toast({
        title: t('walletComponents.success'),
        description: t('walletComponents.createdAndSwitched'),
        variant: 'success'
      })
      safeSetTimeout(() => {
        router.go(-1)
      }, 300)
    } catch (error: any) {
      toast({
        variant: 'destructive',
        title: t('walletComponents.error'),
        description: error.message || t('walletComponents.newWalletSwitchFailed')
      })
    }
  }

  // 清理状态
  mnemonicPhrase.value = ''
  mnemonicPassword.value = ''
  showMnemonic.value = false
  editingWallet.value = null
	endMnemonicView?.()
	endMnemonicView = null
}

const closeMnemonicDialog = () => {
  isShowMnemonicDialogOpen.value = false
  mnemonicPhrase.value = ''
  mnemonicPassword.value = ''
  showMnemonic.value = false
  editingWallet.value = null
	endMnemonicView?.()
	endMnemonicView = null
}

const handleMnemonicDialogOpen = (open: boolean) => {
	if (open) isShowMnemonicDialogOpen.value = true
	else closeMnemonicDialog()
}

// 定时器存储
const timers: NodeJS.Timeout[] = []

// 安全的定时器创建
const safeSetTimeout = (callback: () => void, delay: number) => {
  const timerId = setTimeout(callback, delay)
  timers.push(timerId)
  return timerId
}

// 清理所有定时器
const clearAllTimers = () => {
  timers.forEach(timerId => clearTimeout(timerId))
  timers.length = 0
}

// 组件卸载时清理资源
onUnmounted(() => {
  clearAllTimers()
	closeMnemonicDialog()
})

// 重构现有的 setTimeout 使用 safeSetTimeout
</script>

<style scoped>
.h-screen {
  height: 100vh;
  height: 100dvh;
}
</style>
<style scoped>
.h-screen {
  height: 100vh;
  height: 100dvh;
}

/* 自定义滚动条样式 */
.overflow-y-auto {
  scrollbar-width: thin;
  scrollbar-color: rgba(255, 255, 255, 0.1) transparent;
}

/* Webkit browsers */
.overflow-y-auto::-webkit-scrollbar {
  width: 6px;
}

.overflow-y-auto::-webkit-scrollbar-track {
  background: transparent;
}

.overflow-y-auto::-webkit-scrollbar-thumb {
  background-color: rgba(255, 255, 255, 0.1);
  border-radius: 3px;
}

.overflow-y-auto::-webkit-scrollbar-thumb:hover {
  background-color: rgba(255, 255, 255, 0.2);
}
</style>
