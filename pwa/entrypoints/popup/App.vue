<template>
  <div>
    <main class="w-full h-screen overflow-hidden flex flex-col" v-if="!loading">
      <div v-if="isForceUpdate || isUpdating" role="alert" class="fixed inset-x-0 top-0 z-[2000] border-b border-border bg-popover p-2 text-sm text-popover-foreground">
        {{ isUpdating
          ? $t(isWaitingForOperations ? 'setting.updateWaitingOperations' : 'setting.updateActivating')
          : $t('setting.versionWriteBlocked') }}
        <button v-if="!isUpdating" class="underline ml-2" @click="checkAndUpdate">{{ $t('setting.checkAndUpdate') }}</button>
      </div>
      <div class="min-h-0 flex-1 overflow-hidden">
        <WalletStorageGate v-if="needsPersistentStorage" :can-install="!isStandaloneApp()" @install="promptInstall">
          <RouterView />
        </WalletStorageGate>
        <RouterView v-else />
      </div>
      <!-- 全局 Approve 弹窗 -->
      <Approve />
      <WalletPasswordDialog />
    </main>
    <main v-else-if="startupSlow || startupError" class="min-h-screen flex flex-col items-center justify-center gap-4 bg-background text-foreground p-6 text-center">
      <h1 class="text-lg font-semibold">{{ $t('startup.title') }}</h1>
      <p :role="startupError ? 'alert' : 'status'">{{ $t(startupError ? 'startup.error' : 'startup.slow') }}</p>
      <Button v-if="walletStorage.preferencesReady()" variant="outline" @click="retryStartup">
        {{ $t('startup.retry') }}
      </Button>
      <NetworkSelect v-if="startupError && walletStorage.preferencesReady()" />
    </main>
    <div
      v-if="showInstallPanel && !isStandaloneApp()"
      class="fixed inset-0 z-[1000] flex items-end bg-black/60 p-3 sm:items-center sm:justify-center"
      role="dialog"
      aria-modal="true"
      aria-labelledby="install-title"
    >
      <div class="w-full rounded-lg border border-border bg-background p-4 text-foreground shadow-xl sm:max-w-sm">
        <div class="mb-4 flex items-start gap-3">
          <div class="flex h-11 w-11 shrink-0 items-center justify-center rounded-md bg-primary/10">
            <Icon icon="lucide:download" class="text-2xl text-primary" />
          </div>
          <div class="min-w-0 flex-1">
            <h2 id="install-title" class="text-base font-semibold leading-6">{{ $t('pwaUi.install.title') }}</h2>
            <p class="mt-1 text-sm leading-5 text-muted-foreground">{{ installMessage }}</p>
          </div>
        </div>

        <div v-if="installSteps.length" class="mb-4 rounded-md border border-border bg-muted/30 p-3">
          <div
            v-for="(step, index) in installSteps"
            :key="step"
            class="flex gap-3 text-sm leading-5"
            :class="index > 0 ? 'mt-2' : ''"
          >
            <span class="flex h-5 w-5 shrink-0 items-center justify-center rounded-full bg-primary text-xs font-medium text-primary-foreground">
              {{ index + 1 }}
            </span>
            <span class="text-muted-foreground">{{ step }}</span>
          </div>
        </div>

        <div class="grid gap-2">
          <Button v-if="installPromptEvent" class="w-full" @click="promptInstall">
            {{ $t('pwaUi.install.install') }}
          </Button>
          <Button variant="outline" class="w-full" @click="showInstallPanel = false">
            {{ $t('pwaUi.install.browser') }}
          </Button>
        </div>
      </div>
    </div>
    <!-- Toaster 始终渲染，不受 loading 状态影响 -->
    <Toaster
      :duration="6000"
      position="top-right"
      theme="dark"
      :rich-colors="true"
      :close-button="true"
      class="custom-toaster"
    />
  </div>
</template>

<script lang="ts" setup>
const { t } = useI18n()
import { useI18n } from 'vue-i18n'
import { computed, ref, onBeforeMount, onBeforeUnmount, onMounted, watch } from "vue";
import { useRouter } from "vue-router";
import { Icon } from "@iconify/vue";
import walletManager from "@/utils/sat20";
import Toaster from "@/components/ui/toast-new/Toaster.vue";
import Approve from "@/entrypoints/popup/pages/wallet/Approve.vue";
import WalletPasswordDialog from "@/components/common/WalletPasswordDialog.vue";
import WalletStorageGate from "@/components/wallet/WalletStorageGate.vue";
import { skipWalletPersistence } from "@/lib/walletPersistence";
import { useGlobalStore, useWalletStore } from "@/store";
import NetworkSelect from "@/components/common/NetworkSelect.vue";
import { walletStorage } from "@/lib/walletStorage";
import { useAccountManagementStore } from "@/store/accountManagement";
import { useAppVersion } from "@/composables/useAppVersion";
import { storeToRefs } from "pinia";
import { Button } from "@/components/ui/button";

type BeforeInstallPromptEvent = Event & {
  prompt: () => Promise<void>;
  userChoice: Promise<{ outcome: "accepted" | "dismissed"; platform: string }>;
};

const loading = ref(true);
const startupSlow = ref(false);
const startupError = ref(false);
const retryStartup = () => window.location.reload();
const walletStore = useWalletStore();
const accountManagementStore = useAccountManagementStore();
const globalStore = useGlobalStore();
const router = useRouter();
const { checkForUpdates, isForceUpdate, isUpdating, isWaitingForOperations, checkAndUpdate } = useAppVersion();
const { autoLockTime } = storeToRefs(globalStore);
let autoLockTimer: ReturnType<typeof setTimeout> | undefined;
const installPromptEvent = ref<BeforeInstallPromptEvent | undefined>();
const showInstallPanel = ref(false);
const walletSetupPaths = ["/", "/import", "/create", "/restore-account"];
const needsPersistentStorage = !skipWalletPersistence();

const shouldAutoLock = () => {
  const path = router.currentRoute.value.path;
  const maintenanceRehearsal = path === '/restore-account' && router.currentRoute.value.query.mode === 'rehearsal';
  return walletStore.hasWallet &&
    !walletStore.locked &&
    (maintenanceRehearsal || !["/unlock", ...walletSetupPaths].includes(path));
};

const clearAutoLockTimer = () => {
  if (autoLockTimer) {
    clearTimeout(autoLockTimer);
    autoLockTimer = undefined;
  }
};

const lockForInactivity = async () => {
  clearAutoLockTimer();
  if (!shouldAutoLock()) return;

  await walletStore.lockWallet();
  router.replace({
    path: "/unlock",
    query: { redirect: router.currentRoute.value.fullPath },
  });
};

const resetAutoLockTimer = () => {
  clearAutoLockTimer();
  if (!shouldAutoLock()) return;

  const minutes = Number(autoLockTime.value || "5");
  if (!Number.isFinite(minutes) || minutes <= 0) return;

  autoLockTimer = setTimeout(lockForInactivity, minutes * 60 * 1000);
};

const activityEvents = ["pointerdown", "keydown", "touchstart", "scroll"];

const isInstallRequest = () => {
  return new URLSearchParams(window.location.search).get("install") === "1";
};

const isStandaloneApp = () => {
  return window.matchMedia("(display-mode: standalone)").matches || (navigator as any).standalone === true;
};

const isIOS = () => {
  return /iphone|ipad|ipod/i.test(navigator.userAgent);
};

const isAndroid = () => {
  return /android/i.test(navigator.userAgent);
};

const isChrome = () => {
  const userAgent = navigator.userAgent;
  return /Chrome\//i.test(userAgent) && !/EdgA|Edg\//i.test(userAgent);
};

const isDesktop = () => {
  return !isIOS() && !isAndroid();
};

const installMessage = computed(() => {
  if (installPromptEvent.value) {
    if (isAndroid() && isChrome()) {
      return t('pwaUi.install.chromePlay');
    }
    return t('pwaUi.install.standalone');
  }
  if (isIOS()) {
    return t('pwaUi.install.ios');
  }
  if (isAndroid() && isChrome()) {
    return t('pwaUi.install.chromeNetwork');
  }
  if (isAndroid()) {
    return t('pwaUi.install.androidMenu');
  }
  return t('pwaUi.install.desktopMenu');
});

const installSteps = computed(() => {
  if (installPromptEvent.value) {
    return isAndroid() && isChrome()
      ? [t('pwaUi.install.playAvailable'), t('pwaUi.install.tapInstall'), t('pwaUi.install.checkAppList')]
      : [];
  }

  if (isIOS()) {
    return [t('pwaUi.install.openSafari'), t('pwaUi.install.share'), t('pwaUi.install.homeScreen')];
  }
  if (isAndroid() && isChrome()) {
    return [t('pwaUi.install.playConnect'), t('pwaUi.install.chromeMenu'), t('pwaUi.install.installOrHome')];
  }
  if (isAndroid()) {
    return [t('pwaUi.install.openMenu'), t('pwaUi.install.installOrPhone'), t('pwaUi.install.confirm')];
  }
  if (isDesktop()) {
    return [t('pwaUi.install.addressBar'), t('pwaUi.install.menuInstall')];
  }
  return [];
});

const showInstallFallback = () => {
  if (isStandaloneApp()) return;
  showInstallPanel.value = true;
};

const promptInstall = async () => {
  if (isStandaloneApp()) return;

  if (!installPromptEvent.value) {
    showInstallPanel.value = true;
    showInstallFallback();
    return;
  }

  const promptEvent = installPromptEvent.value;
  installPromptEvent.value = undefined;
  await promptEvent.prompt();
  await promptEvent.userChoice.catch(() => undefined);
  showInstallPanel.value = false;
};

const onBeforeInstallPrompt = (event: Event) => {
  event.preventDefault();
  installPromptEvent.value = event as BeforeInstallPromptEvent;

  if (isInstallRequest()) {
    showInstallPanel.value = true;
  }
};

const onAppInstalled = () => {
  installPromptEvent.value = undefined;
  showInstallPanel.value = false;
};

const catalogRefreshPending = ref(false);
let catalogRefreshRunning = false;
const canRefreshManagedWalletCatalog = () =>
  walletStore.hasWallet && !walletStore.locked && !walletStore.isSwitchingWallet &&
  !walletStore.isSwitchingAccount && !walletStore.isSwitchingNetwork;
const markManagedWalletCatalogChanged = () => { catalogRefreshPending.value = true; };
watch(() => catalogRefreshPending.value && canRefreshManagedWalletCatalog(), async (ready) => {
  if (!ready || catalogRefreshRunning) return;
  catalogRefreshRunning = true;
  try {
    // A committed catalog may arrive during a read or identity switch. Keep
    // one pending refresh and apply it once the session can accept it.
    while (catalogRefreshPending.value && canRefreshManagedWalletCatalog()) {
      catalogRefreshPending.value = false;
      try {
        if (!await walletStore.syncManagedWalletCatalog()) catalogRefreshPending.value = true;
      } catch (error) {
        console.warn("Failed to refresh managed wallet catalog:", error);
      }
    }
  } finally {
    catalogRefreshRunning = false;
  }
});

const getWalletStatus = async () => {
  const [err, res] = await walletManager.isWalletExist();
  if (err) throw err;
  if (typeof res?.exists !== "boolean") throw new Error("Wallet availability could not be verified");

  if (res.exists) {
    await walletStore.setHasWallet(true);
    const currentPath = router.currentRoute.value.path;
    // An interrupted module import has already installed the wallet catalog.
    // Keep recovery reachable; the SDK only resumes the matching snapshot and
    // rejects replacement of an existing, unrelated wallet database.
    if (walletSetupPaths.includes(currentPath) && !['/restore-account', '/import'].includes(currentPath)) {
      router.replace("/unlock");
    }
  } else {
    await walletStore.setHasWallet(false);
    const currentPath = router.currentRoute.value.path;
    if (!walletSetupPaths.includes(currentPath)) {
      router.replace("/");
    }
  }
};

onBeforeMount(async () => {
  const slowTimer = setTimeout(() => { startupSlow.value = true; }, 10000);
  try {
    await getWalletStatus();
    accountManagementStore.start();
    loading.value = false;
  } catch (error) {
    console.error("Wallet startup status could not be loaded:", error);
    startupError.value = true;
  } finally {
    clearTimeout(slowTimer);
  }
});

onMounted(() => {
  window.addEventListener("beforeinstallprompt", onBeforeInstallPrompt);

  activityEvents.forEach((eventName) => {
    window.addEventListener(eventName, resetAutoLockTimer, { passive: true });
  });
  resetAutoLockTimer();

  if (isInstallRequest()) {
    showInstallPanel.value = true;
  }
  window.addEventListener("appinstalled", onAppInstalled);
  window.addEventListener("sat20:wallet-catalog-updated", markManagedWalletCatalogChanged);

  // 静默检查版本更新（有新版本才提醒）
  setTimeout(() => checkForUpdates(true), 2000);
});

watch(
  () => [autoLockTime.value, walletStore.locked, walletStore.hasWallet, router.currentRoute.value.fullPath],
  resetAutoLockTimer
);

onBeforeUnmount(() => {
  accountManagementStore.stop();
  clearAutoLockTimer();
  window.removeEventListener("beforeinstallprompt", onBeforeInstallPrompt);
  window.removeEventListener("appinstalled", onAppInstalled);
  window.removeEventListener("sat20:wallet-catalog-updated", markManagedWalletCatalogChanged);
  activityEvents.forEach((eventName) => {
    window.removeEventListener(eventName, resetAutoLockTimer);
  });
});
</script>
