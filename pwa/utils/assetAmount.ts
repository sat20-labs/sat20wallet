type AssetAmount = string | number | {
  Value?: string
  value?: string
  Precision?: number
  precision?: number
}

export const decimalText = (amount: AssetAmount | null | undefined, precisionHint = 0): string => {
  if (typeof amount === 'string' || typeof amount === 'number') {
    return String(amount)
  }
  const value = String(amount?.Value ?? amount?.value ?? '0')
  const precision = Number(amount?.Precision ?? amount?.precision ?? precisionHint)
  if (!precision) return value
  const negative = value.startsWith('-')
  const digits = negative ? value.slice(1) : value
  const padded = digits.padStart(precision + 1, '0')
  const split = padded.length - precision
  const text = `${padded.slice(0, split)}.${padded.slice(split)}`.replace(/\.?0+$/, '')
  return negative ? `-${text}` : text
}

export const formatExactAmount = (amount: number | string) => {
  const [integer, fraction] = String(amount).split('.', 2)
  const sign = integer.startsWith('-') ? '-' : ''
  const digits = sign ? integer.slice(1) : integer
  const grouped = digits.replace(/\B(?=(\d{3})+(?!\d))/g, ',')
  return fraction === undefined ? `${sign}${grouped}` : `${sign}${grouped}.${fraction}`
}
