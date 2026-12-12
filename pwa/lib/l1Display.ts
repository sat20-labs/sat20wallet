// A cached-only SDK read provides local wallet amounts, not a newer public
// observation. Keep the SDK's independent availability states separate.
export interface L1DisplayReply {
  data: any[]
  public_status: 'fresh' | 'cached' | 'unavailable'
  local_status: 'known' | 'unavailable'
  total_sats: string | null
  white_pending?: boolean
}

const isLocalAmount = (row: any) => row?.available_amount != null || row?.locked_amount != null
const isPlainAmount = (row: any) => row?.Name?.Protocol === '' && row?.Name?.Type === ''

export function mergeL1LocalDisplay(online: L1DisplayReply | undefined, local: L1DisplayReply): L1DisplayReply {
  if (!online) return local
  return {
    ...online,
    local_status: local.local_status,
    data: [
      ...online.data.filter(row => !isLocalAmount(row) && !isPlainAmount(row)),
      ...local.data.filter(row => isLocalAmount(row) ||
        (local.local_status === 'known' && !local.white_pending && isPlainAmount(row))),
    ],
  }
}

export function knownRGBDisplayAmount(value: string | undefined, known: boolean): string | undefined {
  return value ?? (known ? '0' : undefined)
}
