<template>
  <LayoutApprove :loading="isLoading" :confirm-disabled="!canSign" @confirm="confirm" @cancel="cancel">
    <div class="space-y-4">
      <h2 class="text-2xl font-semibold text-center">{{ $t('signPsbt.title') }}</h2>
      <p class="text-xs text-gray-400 text-center mb-4">
        {{ $t('signPsbt.warning') }}
      </p>

      <!-- Use the new component for Inputs -->
      <TxDetailSection
        v-if="parsedInputs.length > 0"
        :title="$t('signPsbt.inputs')"
        :items="parsedInputs"
        border-color-class="border-primary"
      />
      <div v-else-if="!isLoading && !parseError" class="text-center text-muted-foreground">
        {{ $t('signPsbt.noInputs') }}
      </div>

      <!-- Use the new component for Outputs -->
      <TxDetailSection
        v-if="parsedOutputs.length > 0"
        :title="$t('signPsbt.outputs')"
        :items="parsedOutputs"
        border-color-class="border-accent"
      />
      <div v-else-if="!isLoading && !parseError" class="text-center text-muted-foreground">
        {{ $t('signPsbt.noOutputs') }}
      </div>

      <!-- Raw PSBT Hex -->
      <Accordion type="single" collapsible class="w-full">
        <AccordionItem value="item-1">
          <AccordionTrigger class="text-sm">{{ $t('signPsbt.viewRawPsbt') }}</AccordionTrigger>
          <AccordionContent>
            <Alert class="mt-2">
              <AlertTitle class="text-xs font-normal break-all">{{
                props.data?.psbtHex || $t('signPsbt.noPsbtHex')
              }}</AlertTitle>
            </Alert>
          </AccordionContent>
        </AccordionItem>
      </Accordion>

      <div v-if="isLoading" class="text-center text-muted-foreground">
        <span class="animate-spin inline-block mr-2">⏳</span> {{ $t('signPsbt.loading') }}
      </div>
      <div v-if="parseError && !isLoading" class="text-center text-destructive">
        {{ $t('signPsbt.error') }}
      </div>
    </div>
  </LayoutApprove>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
const { t } = useI18n()
import { computed, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import LayoutApprove from '@/components/layout/LayoutApprove.vue'
import { Alert, AlertTitle } from '@/components/ui/alert'
import { Accordion, AccordionContent, AccordionItem, AccordionTrigger } from '@/components/ui/accordion'
import walletManager from '@/utils/sat20'
import { useToast } from '@/components/ui/toast-new'
import { useWalletStore } from '@/store'
import { assertWalletIdentityReady } from '@/lib/identity-boundary'
import TxDetailSection from './TxDetailSection.vue' // Import the new component
import { bitcoin } from '@/lib/bitcoinjs'
// Define stricter types if possible for Input/Output/Asset structures
interface AssetName {
  Protocol: string;
  Type: string;
  Ticker: string;
}

interface Asset {
  Name: AssetName;
  Amount: string; // Keep as string if API returns it this way
  Precision: number;
  BindingSat: number;
  Offsets: any; // Use a more specific type if known
}

interface TxDetailItem {
  UtxoId: number;
  Outpoint: string;
  Value: number;
  PkScript: string;
  Assets: Asset[] | null;
}


interface Props {
  data: {
    psbtHex: string;
    options?: {
      chain?: string;
    }
  }
  metadata?: { identityGeneration?: number }
}

const props = defineProps<Props>()
const emit = defineEmits(['confirm', 'cancel'])
const walletStore = useWalletStore()
const { network } = storeToRefs(walletStore)
const toast = useToast()

const isLoading = ref(false)
const parseError = ref(false) // Added state to track parsing errors
const parsedPsbt = ref<any>(null) // Store the raw response if needed later
const parsedInputs = ref<TxDetailItem[]>([]) // Use the defined interface
const parsedOutputs = ref<TxDetailItem[]>([]) // Use the defined interface
const canSign = computed(() => Boolean(
  !isLoading.value && !parseError.value && parsedInputs.value.length > 0 &&
  parsedOutputs.value.length > 0 && props.metadata?.identityGeneration,
))

const parseTxDetailItems = (items: unknown): TxDetailItem[] => {
  const parsed = typeof items === 'string' ? JSON.parse(items) : items
  if (!Array.isArray(parsed) || parsed.length === 0) {
    throw new Error(t('approvalUi.missingDetails'))
  }
  return parsed
}

const dedupeInputsByOutpoint = (items: TxDetailItem[]): TxDetailItem[] => {
  const seen = new Set<string>()
  return items.filter((item) => {
    if (!item.Outpoint) {
      return true
    }
    if (seen.has(item.Outpoint)) {
      return false
    }
    seen.add(item.Outpoint)
    return true
  })
}

watch(() => [props.data?.psbtHex, props.data.options?.chain, network.value, props.metadata?.identityGeneration], async (_value, _oldValue, onCleanup) => {
  // Ignore results from an approval that was replaced while loading.
  let cancelled = false
  onCleanup(() => { cancelled = true })
  const identityGeneration = props.metadata?.identityGeneration
  isLoading.value = true
  parseError.value = false // Reset error state
  parsedInputs.value = []
  parsedOutputs.value = []
  parsedPsbt.value = null

  if (!props.data?.psbtHex) {
      console.warn("No psbtHex provided");
      toast.toast({
          title: t('approvalUi.missingData'),
          description: t('approvalUi.noPsbt'),
          variant: 'destructive'
      })
      isLoading.value = false
      parseError.value = true // Mark as error
      return;
  }

  try {
    assertWalletIdentityReady(identityGeneration)
    let result
    const satsNet = ['sat20', 'satnet', 'satsnet'].includes(props.data.options?.chain ?? '')
    if (satsNet) {
      result = await walletManager.getTxAssetInfoFromPsbt_SatsNet(props.data.psbtHex, network.value)
    } else {
      console.log('getTxAssetInfoFromPsbt', props.data.psbtHex, network.value);

      result = await walletManager.getTxAssetInfoFromPsbt(props.data.psbtHex, network.value)
    }
    if (cancelled) return
    assertWalletIdentityReady(identityGeneration)
    const [err, res] = result
    console.log("Fetched PSBT Info:", res);

    if (err) {
      console.error("Error fetching PSBT info:", err);
      toast.toast({
        title: t('approvalUi.parsePsbtError'),
        description: err.message || t('approvalUi.retrieveDetailsFailed'),
        variant: 'destructive'
      })
       parseError.value = true // Mark as error
    } else if (res) {
      parsedPsbt.value = res // Store raw response
      if (res.l1StatusUnknown) {
        parseError.value = true
        toast.toast({
          title: t('approvalUi.parsePsbtError'),
          description: t('approvalUi.l1StatusUnknown'),
          variant: 'destructive',
        })
      }
      let inputParseFailed = false;
      let outputParseFailed = false;

      // Safely parse inputs
      try {
        if (res.inputs) {
          parsedInputs.value = dedupeInputsByOutpoint(parseTxDetailItems(res.inputs))
          console.log("Parsed Inputs:", parsedInputs.value);
        } else {
          console.warn("Inputs data is missing, not a string, or not an array:", res.inputs)
          inputParseFailed = true
        }
      } catch (parseErr) {
        console.error("Error parsing inputs JSON:", parseErr, "Raw:", res.inputs);
        inputParseFailed = true;
      }

      // Safely parse outputs
      try {
        if (res.outputs) {
           parsedOutputs.value = parseTxDetailItems(res.outputs);
           if (!satsNet) {
             const outputs = bitcoin.Transaction.fromHex(res.txHex).outs
             if (outputs.length !== parsedOutputs.value.length) throw new Error(t('approvalUi.outputCountMismatch'))
             parsedOutputs.value = parsedOutputs.value.map((item, index) => {
               if (item.Value !== outputs[index].value) throw new Error(t('approvalUi.outputValueMismatch'))
               return { ...item, PkScript: outputs[index].script.toString('base64') }
             })
           }
           console.log("Parsed Outputs:", parsedOutputs.value);
        } else {
           console.warn("Outputs data is missing, not a string, or not an array:", res.outputs)
           outputParseFailed = true
        }
      } catch (parseErr) {
         console.error("Error parsing outputs JSON:", parseErr, "Raw:", res.outputs);
         outputParseFailed = true;
      }

       if(inputParseFailed || outputParseFailed) {
            parseError.value = true; // Mark error if any part failed parsing
            toast.toast({
                title: t('approvalUi.parsingError'),
                description: t(inputParseFailed && outputParseFailed ? 'approvalUi.parseBoth' : inputParseFailed ? 'approvalUi.parseInputs' : 'approvalUi.parseOutputs'),
                variant: 'destructive'
            })
       }

    } else {
        console.warn("No response data received from getTxAssetInfoFromPsbt_SatsNet");
        toast.toast({
            title: t('approvalUi.info'),
            description: t('approvalUi.noPsbtDetails'),
        })
        parseError.value = true
    }
  } catch (fetchError: any) {
     if (cancelled) return
     console.error("Exception during PSBT info fetch:", fetchError);
       toast.toast({
          title: t('approvalUi.networkError'),
          description: fetchError?.message || t('approvalUi.serverFailed'),
          variant: 'destructive'
      });
       parseError.value = true // Mark as error
  } finally {
      if (!cancelled) isLoading.value = false
  }
}, { immediate: true, flush: 'sync' })

const confirm = async () => {
  if (!canSign.value) return
  const { options = {}, psbtHex } = props.data
  const identityGeneration = props.metadata?.identityGeneration

  if (!psbtHex) {
      toast.toast({
        title: t('approvalUi.error'),
        description: t('approvalUi.cannotSign'),
        variant: 'destructive'
      })
      return;
  }

  isLoading.value = true

  let result
  console.log('Signing PSBT Hex:', psbtHex)
  console.log('Options:', options)

  try {
      assertWalletIdentityReady(identityGeneration)
      if (['sat20', 'satnet', 'satsnet'].includes(options.chain ?? '')) {
          result = await walletManager.signPsbt_SatsNet(psbtHex, false)
      } else {
          // Assuming default is non-sat20 or needs clarification based on walletManager capabilities
          result = await walletManager.signPsbt(psbtHex, false)
      }
      assertWalletIdentityReady(identityGeneration)
      console.log('Chain used for signing:', options.chain || 'Default/BTC');
      console.log('Sign PSBT result:', result);

      const [err, res] = result;

      if (err) {
           console.error("Sign PSBT Error:", err);
           toast.toast({
              title: t('approvalUi.signFailed'),
              description: err?.message || t('approvalUi.signUnknown'),
              variant: 'destructive'
          });
      } else if (res?.psbt) {
          console.log("Signed PSBT successful:", res.psbt);
          emit('confirm', res.psbt);
      } else {
           // This case might indicate an issue in the walletManager logic if no error is thrown but no PSBT is returned
           console.warn("Signing process completed but no signed PSBT was returned.", res);
           toast.toast({
              title: t('approvalUi.signIssue'),
              description: t('approvalUi.noSignedData'),
              variant: 'destructive'
          });
      }
  } catch (signError: any) {
       parseError.value = true
       console.error("Exception during signing:", signError);
       toast.toast({
          title: t('approvalUi.signError'),
          description: signError?.message || t('approvalUi.signCritical'),
          variant: 'destructive'
      });
  } finally {
      isLoading.value = false
  }
}

const cancel = () => {
  emit('cancel')
}
</script>
