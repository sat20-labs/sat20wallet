const sha256 = '575d4ddf13c3e7c35c665e266acaf0985de96be12e78b485b0c9f2477a0a4125'

// The combined site supplies this file separately from the wallet release.
export const solcArtifact = (buildId: string) => ({
  virtualPath: `/assets/solc-0.8.36-${encodeURIComponent(buildId)}-${sha256}.mjs`,
  path: '/solc-0.8.36-bkLe_NDp.js',
  mime: 'text/javascript',
  size: 9_332_417,
  sha256,
})
