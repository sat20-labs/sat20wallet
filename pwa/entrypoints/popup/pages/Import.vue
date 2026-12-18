<template>
  <LayoutScroll>
    <div class="p-1">
      <div class="flex flex-col items-center justify-center gap-2 mb-4">
        <img src="@/assets/sat20-logo.svg" alt="ORDX" class="w-12 h-12 mb-2" />
        <h1 class="text-xl font-semibold">{{ $t('import.title') }}</h1>
        <CurrentNetworkHint />
      </div>
      <p class="text-muted-foreground mb-4 text-center">
        {{ $t('import.subtitle') }}
      </p>

      <form @submit="onSubmit">
        <Tabs v-model="tab" class="space-y-4">
          <TabsList class="grid w-full grid-cols-1">
            <TabsTrigger value="mnemonic">{{ $t('import.recoveryPhraseTab') }}</TabsTrigger>
            <!-- <TabsTrigger value="private-key">{{ $t('import.privateKeyTab') }}</TabsTrigger> -->
          </TabsList>

          <TabsContent value="mnemonic">
            <Alert>
              <AlertDescription>
                {{ $t('import.recoveryPhraseAlert') }}
              </AlertDescription>
            </Alert>

            <FormField v-slot="{ componentField }" name="mnemonic">
              <FormItem>
                <FormLabel>{{ $t('import.recoveryPhraseLabel') }}</FormLabel>
                <FormControl>
                  <Textarea
                    v-bind="componentField"
                    :placeholder="$t('import.recoveryPhrasePlaceholder')"
                    rows="3"
                  />
                </FormControl>
                <FormMessage />
              </FormItem>
            </FormField>
          </TabsContent>

          <TabsContent value="private-key">
            <Alert>
              <KeyRound class="h-4 w-4" />
              <AlertDescription>
                {{ $t('import.privateKeyAlert') }}
              </AlertDescription>
            </Alert>

            <FormField v-slot="{ componentField }" name="privateKey">
              <FormItem>
                <FormLabel>{{ $t('import.privateKeyLabel') }}</FormLabel>
                <FormControl>
                  <Input
                    type="password"
                    v-bind="componentField"
                    :placeholder="$t('import.privateKeyPlaceholder')"
                  />
                </FormControl>
                <FormMessage />
              </FormItem>
            </FormField>
          </TabsContent>

          <div class="space-y-4 pt-4 border-t">
            <FormField v-slot="{ componentField }" name="password">
              <FormItem>
                <FormLabel>{{ $t('import.newPasswordLabel') }}</FormLabel>
                <FormControl>
                  <Input
                    type="password"
                    v-bind="componentField"
                    :placeholder="$t('import.newPasswordPlaceholder')"
                  />
                </FormControl>
                <FormMessage />
              </FormItem>
            </FormField>

            <FormField v-slot="{ componentField }" name="confirmPassword">
              <FormItem>
                <FormLabel>{{ $t('import.confirmPasswordLabel') }}</FormLabel>
                <FormControl>
                  <Input
                    type="password"
                    v-bind="componentField"
                    :placeholder="$t('import.confirmPasswordPlaceholder')"
                  />
                </FormControl>
                <FormMessage />
              </FormItem>
            </FormField>
          </div>
        </Tabs>

        <div class="flex justify-between mt-8 gap-2">
          <Button variant="outline" as-child class="w-full h-11">
            <RouterLink to="/">{{ $t('import.cancelButton') }}</RouterLink>
          </Button>
          <Button type="submit" :disabled="loading || importCommitted" class="w-full h-11">
            <Loader2Icon v-if="loading" class="mr-2 h-4 w-4 animate-spin" />
            {{ $t('import.importButton') }}
          </Button>
        </div>
      </form>
      <Alert v-if="importCommitted && committedReadError" class="mt-4" role="status">
        <AlertDescription>{{ $t('pwaUi.import.reloadHint') }}</AlertDescription>
        <Button type="button" variant="outline" class="mt-2" @click="reloadCommittedWallet">{{ $t('pwaUi.import.reload') }}</Button>
      </Alert>
    </div>
  </LayoutScroll>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { onBeforeUnmount, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { useToast } from '@/components/ui/toast-new'
import { useForm } from 'vee-validate'
import { toTypedSchema } from '@vee-validate/zod'
import * as z from 'zod'
import LayoutScroll from '@/components/layout/LayoutScroll.vue'
import CurrentNetworkHint from '@/components/common/CurrentNetworkHint.vue'
import { Tabs, TabsList, TabsTrigger, TabsContent } from '@/components/ui/tabs'
import { Button } from '@/components/ui/button'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import {
  Form,
  FormField,
  FormItem,
  FormLabel,
  FormControl,
  FormDescription,
  FormMessage,
} from '@/components/ui/form'
import { useWalletStore } from '@/store'
import { getWalletIdentityState, subscribeWalletIdentity } from '@/lib/identity-boundary'
import { localWalletError } from '@/lib/walletPersistence'
import { passwordSchema, mnemonicSchema, privateKeySchema } from '@/utils/validation'
import {KeyRound, Loader2Icon} from 'lucide-vue-next'

const { t } = useI18n()

const { toast } = useToast()
const router = useRouter()
const walletStore = useWalletStore()
const tab = ref<any>('mnemonic')
const importCommitted = ref(false)
const committedReadError = ref(false)
const reloadCommittedWallet = () => { window.location.hash = '#/unlock'; window.location.reload() }
const loading = ref(false)

const showToast = (variant: 'default' | 'destructive' | 'success' | 'info', title: string, description: string | Error) => {
  toast({
    variant,
    title,
    description: typeof description === 'string' ? description : description.message
  })
}

const formSchema = toTypedSchema(
  z
    .object({
      mnemonic: mnemonicSchema.optional(),
      privateKey: privateKeySchema.optional(),
      password: passwordSchema,
      confirmPassword: z.string().min(1, 'pwaUi.import.confirmPassword'),
    })
    .refine((data) => data.password === data.confirmPassword, {
      message: 'pwaUi.import.passwordMismatch',
      path: ['confirmPassword'],
    })
    .refine(
      (data) => {
        if (data.mnemonic && data.privateKey) return false
        return data.mnemonic || data.privateKey
      },
      {
        message: 'pwaUi.import.credentialsRequired',
        path: ['mnemonic'],
      }
    )
)

const form = useForm({
  validationSchema: formSchema,
})

let importRequest: AbortController | undefined
const cancelImport = () => importRequest?.abort()
watch(() => [tab.value, form.values.mnemonic, form.values.password], cancelImport, { flush: 'sync' })
window.addEventListener('pagehide', cancelImport)
onBeforeUnmount(() => {
  window.removeEventListener('pagehide', cancelImport)
  cancelImport()
})

const onSubmit = form.handleSubmit(async (values) => {
  if (loading.value || importCommitted.value) return
  loading.value = true
  const request = new AbortController()
  importRequest = request
  const generation = getWalletIdentityState().generation
  const unsubscribe = walletStore.hasWallet ? undefined : subscribeWalletIdentity(state => {
    if (state.generation !== generation) request.abort()
  })
  try {
    if (tab.value !== 'mnemonic' || !values.mnemonic) return
    const [err, result] = await walletStore.importWallet(
      values.mnemonic, values.password, undefined, request.signal
    )
    if (result) {
      importCommitted.value = true
      committedReadError.value = Boolean(err) || request.signal.aborted
    }
    if (request.signal.aborted) return
    if (err && result) {
      showToast('info', t('pwaUi.import.imported'), t('pwaUi.import.savedReload'))
      return
    }
    if (err) {
      showToast('destructive', t('common.error'), localWalletError(t, err) || t('pwaUi.import.failed'))
      return
    }
    const identity = result
      ? t('pwaUi.import.identity', { address: result.address, fingerprint: result.fingerprint })
      : ''
    showToast('success', t('common.success'), t('pwaUi.import.success', { identity }))
    router.push('/wallet')
  } catch (error: any) {
    if (!request.signal.aborted) {
      showToast('destructive', t('common.error'), localWalletError(t, error) || t('pwaUi.import.failed'))
    }
  } finally {
    unsubscribe?.()
    importRequest = undefined
    loading.value = false
  }
})
</script>
