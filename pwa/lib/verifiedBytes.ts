export const sha256Hex = async (bytes: ArrayBuffer) => {
  if (!globalThis.crypto?.subtle) {
    throw new Error('Web Crypto is unavailable; wallet runtime integrity cannot be verified')
  }
  const digest = await crypto.subtle.digest('SHA-256', bytes)
  return Array.from(new Uint8Array(digest))
    .map((byte) => byte.toString(16).padStart(2, '0'))
    .join('')
}
