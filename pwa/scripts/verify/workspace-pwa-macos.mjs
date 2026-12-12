#!/usr/bin/env node
// Office Mac uses the narrow direct-owner runner, never the generic process scan.
import { runDarwinOfflineOnly } from './workspace-e2e.mjs'

try {
  process.exitCode = await runDarwinOfflineOnly(process.argv.slice(2))
} catch {
  process.stderr.write('Mac PWA acceptance: selection, runtime or ownership check refused.\n')
  process.exitCode = 1
}
