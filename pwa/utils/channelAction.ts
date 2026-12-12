const channelActions = {
  deposit: { kind: 'public', direction: 'in', path: 'depositPath' },
  withdraw: { kind: 'public', direction: 'out', path: 'withdrawPath' },
  splicing_in: { kind: 'private', direction: 'in', path: 'spliceInPath' },
  splicing_out: { kind: 'private', direction: 'out', path: 'spliceOutPath' },
} as const

export const getChannelAction = (action?: string) =>
  action && Object.hasOwn(channelActions, action)
    ? channelActions[action as keyof typeof channelActions]
    : undefined
