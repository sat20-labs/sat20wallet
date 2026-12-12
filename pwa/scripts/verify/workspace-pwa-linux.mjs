// Linux entry point. The existing 103 owner still runs the suite.
import { lstatSync, realpathSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

class EntryError extends Error {}

const args = process.argv.slice(2)
const help = [
  'Usage: node pwa/scripts/verify/workspace-pwa-linux.mjs [options]',
  '  --plan                           Print the original suite plan without running tests',
  '  --rgb-cold-existing-checkpoint   Legacy option; this RGB case is always included',
  '  --official-in-config FILE        Absolute path to the private CLI → PWA config',
  '  --official-out-config FILE       Absolute path to the private PWA → CLI config',
  '  --help                           Show this help',
  'Run on 103 with the existing test launcher. macOS uses its own entry point.',
].join('\n')

function main() {
  if (args.length === 1 && args[0] === '--help') {
    process.stdout.write(`${help}\n`)
    return
  }
  if (Object.hasOwn(process.env, 'NODE_OPTIONS')) {
    throw new EntryError('unset NODE_OPTIONS before launching Node')
  }
  if (process.platform !== 'linux') {
    throw new EntryError('requires Linux; use the macOS entry point on the office Mac')
  }
  if (process.execArgv.length) {
    throw new EntryError('use the existing launcher without extra Node runtime flags')
  }
  if (typeof process.execve !== 'function') {
    throw new EntryError('requires a Node runtime with process.execve (103 uses Node 22.22.3)')
  }
  const here = realpathSync(dirname(fileURLToPath(import.meta.url)))
  const runner = join(here, 'workspace-pwa-all.mjs')
  if (!lstatSync(runner, { throwIfNoEntry: false })?.isFile()) {
    throw new EntryError('cannot find the original suite runner beside this entry point')
  }
  process.chdir(resolve(here, '../../..'))
  // Keep the same PID, stdio and environment. The original runner owns all
  // argument checking, selection, signals, cleanup, and the final exit code.
  const node = process.execPath
  process.execve(node, [node, runner, ...args], process.env)
}

try { main() } catch (error) {
  const msg = error instanceof EntryError ? error.message : 'cannot hand off to the original suite runner'
  process.stderr.write(`PWA Linux: ${msg}\n`)
  process.exitCode = 1
}
