# Native STP RGB local migration, first pass

This offline maintenance binary is opt-in. It is not part of the wallet, Core,
WASM, or a regular Go test/build. It supports the SDK/Core native **Pebble**
store on macOS and Linux. Badger, WASM, and PWA/IndexedDB stores are not supported.

## Build and preview

From this checkout's SDK directory:

```sh
go test -mod=readonly -tags stp_local_migrate -c -o /tmp/stp-local-migrate ./wallet
/tmp/stp-local-migrate '-test.run=^TestRunSTPMigration$' -db /absolute/pebble/db -chain testnet4
```

Use the actual Bitcoin network: `mainnet`, `testnet4`, `testnet3`, `regtest`, or
`signet`. An absolute, canonical path to a stopped, existing database is mandatory.
The binary never searches for a default database or creates an empty database.
It opens the existing Pebble lock without writing to it and fails if another
process owns the stock lock. Preview uses Pebble's read-only mode. No wallet
manager is started, no network service is queried, and no transaction is signed
or broadcast.

`-apply` is the only write option. **Do not use it on a real database until
separately authorized and reviewed.** No production or user database was opened
in initial testing. The tool does not create a database backup. A suitable
operator backup, if required, must be arranged outside this tool.

## What changes

The tool considers stable private RGB channels only. Each existing active
`c-` row and eligible local `bc-` backup is converted from its own signed
snapshot to the existing RGB owner-reference envelope. It preserves the
backup's own generation/height and does not substitute the current snapshot
for a backup. A successfully converted row is rehydrated and checked against
the whole original snapshot before planning any writes. The tool verifies
local stored Bitcoin authorization offline and checks the stored RGB proof
identities and exact attachment; it is not a fresh consensus or chain-tip
validation service.

Preflight must succeed for every candidate before writing. The same exclusive
database lock spans preview and apply. Apply checks the captured original row
bytes again and writes one synchronous atomic batch **per channel ID** (its
`c-` row, any `bc-` row, and their exact proof records). There is no
whole-wallet transaction: if one channel's batch fails, earlier successful
batches are not rolled back, even within the same wallet.

After any I/O or sync error, stop and run a fresh read-only preview before
retrying. The reported number of channel batches committed counts only batches
for which commit returned success; it does not establish whether the batch that
returned an error reached disk. Preview verifies already-compact rows by
decoding them with the current reader, including their referenced proof
records. An unchanged already-compact database is a no-op.

Unfinished reservations, incomplete Locker or Watchtower dependencies, owner
or network mismatches, and invalid/missing proof material stop conversion
rather than silently discarding state. The tool does not synthesize receipts,
tips or settlement references. Existing Wallet/Core reservations, Watchtower
remedy rows, Locker data, unrelated assets, ActionSync, DKVS, external backups
and wire formats remain untouched.

This pass does **not** remove the runtime's legacy readers. In particular it
does not convert legacy obligations in reservations or Watchtower storage into
new records, and does not justify removing readers for those records.

## Focused fixture checks

`TestSTPMigrationReadOnlyLock` requires no fixture input. It starts a separate
stock Pebble writer, checks that both modes refuse its lock, and checks file
content/mtime and the existing LOCK bytes on preview and no-op apply.

`TestSTPMigrationPreparedFixtures` only accepts an explicit generated temporary
fixture directory via `STP_MIGRATION_GENERATED_FIXTURES`. The generated sample
contains wallet and Core READY snapshots after real RGB splicing and payment,
a wallet terminal force-close/sweep snapshot, and intentionally older local
backups. The checked test makes copies of these **test** databases to validate
apply plus reopen, idempotence, unrelated data, missing owner archives, and
in-flight refusal.
