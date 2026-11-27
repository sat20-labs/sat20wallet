# XAP SDK 钱包接口整合（开发中）

**2026-11-15 决定与状态**：用户已批准 `xap1q/txap1q/rxap1q`、OwnerRoot + ViewPublicKey、长 Bech32m、无 F4Jumble及三个精确 Universe；同环境三链共用，Universe 不放地址。第一轮 codec/低层真实三链已由 Luna 通过（exit 0、34 笔、GoWallet 8 叶），随后固定环境映射、SDK/Indexer 拒绝错误 U 的增量已写入、尚未执行。regtest 既有值和数据库未变。当前 Manager/WASM 仍返回下述三字段 recipient，完整字符串地址与发送入口衔接尚未交付。Bitcoin/聪网保留各自发送接口，Ethereum/跨链各新增独立入口，不再采用扩充旧接口的方案。详见 [地址边界与 Go E2E 计划](xap-address-design.md)。以下旧验证记录保持原范围，不能当作新固定 U 或 Manager 发送验收。

更新：2026-11-14。用户已确认：沿用现有钱包接口，XAP 作为内部协议分发；已解锁 runtime 不再次收密码；自动扫描不进入账户管理。以下为本轮实现。14:30:37 UTC 隔离 WASM build-only exit 0，858/858 输入匹配，70,789,520 字节，SHA256 `ec598328b4d16a600b336a51cc32bd102b8c929f20bd5cc89e6f53bc2675cb1f`，共享部署产物未变。首轮三链+WASM 批次于14:56:24 UTC exit 1：原生三链/PSXT执行后，新增浏览器准备阶段误用了服务重启前的固定端点，浏览器尚未启动。已仅调整 fixture 顺序，WASM 放在钱包收款/预览阶段之后、PSXT 服务重启之前。v2 定向轮于 15:12:01 UTC exit 1：关闭可选 PSXT/deep-reorg 批次时，准备阶段漏了基础篮子锁检查需要的 maker `[2]→[2,1]` relation，仍未到浏览器。已把该必需 relation 移到无条件准备清单，保留全部锁/预览断言，v3 于 15:28:13 UTC exit 1，基础路径已到真实混合篮子与 Manager 预览 PASS；Node 已启动，但 Chromium 的 MachPort bootstrap 被本机执行沙箱拒绝，浏览器未打开，8 个钱包场景均未执行。前两次为测试组织问题，第三次为浏览器启动权限阻塞，均未据此修改生产实现；独立 Chromium 启停在 15:40:38 UTC exit 0，但随后用户明确改为 Go-only E2E，未继续启动浏览器验收。10:57 旧构建和此前 native 三链 PASS 不能替代本轮验收。

## 初始化与数据来源

`sat20wallet_wasm.init(config, logLevel)` 增加可选 `config.XAP`，含 `endpoint`、`instance`、`universe` 和 `gas`。同一 Manager 固定端点和身份；不从网络发现另一端点，不访问宿主 RPC fallback。

`universe` 现在必须等于当前环境的协议固定值，SDK 配置读取与 scope 入口都会核对；具体值见地址设计文档。该字段不是任意用户域，也不从 Indexer 响应学习。`testnet/testnet3/testnet4/signet` 共用 XAP testnet 值，宿主实例仍核对各自完整 genesis/Instance。此规则未改变现有 regtest 值。

`gas` 固定 GAS 部署和费用池管理者：`registration` 为规范 base64，`pool_owner` 为 hex。费率由 XAP 协议统一规定，不由钱包或实例配置覆盖。SDK 检查包含费表的 fingerprint 与固定 Indexer identity 一致。

Indexer 提供原始已接受密文、完整资产定义/命名、sUTXO 状态和当前视图。钱包用本地 HD 私有能力判定归属。Indexer 不知道钱包的私有余额。仅可重建密文缓存和进度保存到本地 KVDB，不注册账户管理 provider，不进入 DKVS/账户备份。

## 现有 WASM 入口

原 `getXAPRecipient`、`syncXAPAssets`、`getXAPAssets`、`getXAPLocks`、`planXAPTransfer` 五个未发布导出已移除，无兼容别名。

| 入口 | XAP 参数/结果 |
| --- | --- |
| `getWalletAddress(account, {protocol:"xap"})` | 当前选中子账户的 `{protocol, recipient:{universe,owner_root,view_public_key}}`；不隐式创建/切换账户 |
| `getAssetSummary(address[, {protocol:"xap"}])` | 默认原生列表追加 XAP；可选择只读 XAP。返回 `assets` 与 `sync`，每个 XAP 条目附 `asset_key`、`spend_chain`、`availableAmt`、`lockedAmt`、`immatureAmt` |
| `getAssetAmount(address, assetName, {chain,asset_key?})` | `assetName` 以 `xap:` 开头时内部分发。执行链必须明确，不能把不同链可用额当成一笔可花余额 |
| `getTickerInfo(assetName[, {asset_key}])` | 保留原 `ticker` JSON 字符串结果，同时附完整 `asset_key` 和已验证的 `xap` 元数据 |
| `getUtxosWithAsset(address, amount, assetName, options)` | 返回 `utxos` 长 sUTXOID 数组、完整 `preview` 和同步状态；不是宿主 BTC UTXO，也不伪造 ETH UTXO |

2026-11-14 用户确认收紧原生资产规则：DEPLOY 只在 Bitcoin 主网（开发测试 regtest），规范高度及宿主交易序号中首个完整有效 ticker 生效，之后任何发行者重名均无效。名称为 `xap:f:<ticker>`，Gas 为 `xap:f:gas`，不再带地址后缀。名称查询及完整登记仍由原 Indexer 验证，SDK 核对完整 `asset_key`、定义、签名和认证状态，不能仅凭名字认定发行者已认证。执行链与发行链不是同一字段：MINT 沿部署原链，成熟资产仍可跨链 TRANSFER。

名称索引复用已接受动作的派生索引；无效候选不占名，重组撤销并按规范历史重放。AssetKey 是登记身份，AssetRef 是部署位置；部署重组移位时 Ref 可以变化，不能静默改写既有 sUTXO 的承诺。Gas 登记从旧测试 `xgas` 改成 `gas` 会改变 Key 和策略 fingerprint；只在新测试准备目录生成，不迁移、删除或覆盖旧实例数据。

`address=""` 表示当前已解锁账户；非空必须匹配当前钱包地址，不能把另一地址作为本地私有扫描身份。现有原生调用不要求新增 XAP 配置。

所有结果保留 `{data,code,msg}`。错误时 `data` 可以包含同步信息，但余额不可使用。`sync.state` 为 `ready`、`syncing` 或 `unavailable`。默认综合资产列表允许其他协议在 XAP 同步失败时继续展示，同时明确附上 XAP 不可用状态；只读 XAP 请求则返回错误，而非成功的零余额。

### 预览选项

```javascript
await sat20wallet_wasm.getUtxosWithAsset("", "0.01", fullAssetName, {
  chain: 514,
  asset_key: fullAssetKey,
  recipient: {universe, owner_root, view_public_key},
  spend_chain: 2,
  inputs: [],
  extra_fee: "0"
})
```

`amount` 与钱包现有接口一致，为有精度的人类金额字符串。`extra_fee` 是额外 XAP Gas 基本单位字符串，默认 `"0"`，不是宿主手续费。`spend_chain` 默认同执行链，明确指定时可以跨链输出。`inputs` 为空时选择完整可用篮子；非空时使用指定篮子，不悄悄补币。

`preview` 复用已验收下层 `TransferPlan`：整篮输入、每资产独立守恒、收款与完整找零、Gas、固定 relation/fingerprint。其内部数量仍是整数基本单位字符串。一个同篮内的其他资产不会丢弃，无法构成合法形状时拒绝，不拆单、不烧掉差额、不生成证明参数。

预览不产生交易草稿、输入占用、operationlog、签名或广播。当前 WASM 预览覆盖单个支付资产加完整混合篮子找零；多资产/多目标发送扩展与实际签名提交在下一阶段交付，不能将预览视为已完成发送。

## 解锁、扫描与恢复

- 使用现有钱包创建/导入/解锁 API 完成一次 runtime 解锁。XAP 不再接受逐次 `password`，冷 runtime 无密钥时明确拒绝。
- Manager Start 创建一个可取消、合并唤醒的扫描 worker，解锁/导入/切换账户后唤醒；正常每 10 秒检查，单批最多 64 个完整区块且最多 30 秒。不完整批次继续推进，失败等待下次检查，不持久化任务队列。
- Stop/Close 取消并等待扫描。仅已知当前子账户被扫描，不自动发现未知账户。
- partial scan、replay_epoch 变化或离线不能返回权威零余额。缓存可通过原助记词和唯一 Indexer 重建；私钥、Seed、Rho 和解密 sUTXO 不写入缓存或返回 JS。
- PSXT 的既有报价占用保留独立语义。普通广播不会复用 PSXT ReservationID。

## Go 公共接口与当前验收范围

用户最新明确要求 SDK E2E 直接测试 Go 接口，不测试 WASM，不使用 Chromium。已删除本轮新增的浏览器测试脚本和 Go 启动桥接，改为既有三链用例内的 `GoWallet/*` 8 个场景。历史 WASM build-only 仅证明可构建，浏览器场景从未通过。

首轮 Go-only 真实节点测试于 2026-11-14 16:02:59 UTC 停止：prepare PASS；`receive_unlocked_runtime`、`automatic_private_scan` PASS；`ticker_and_chain_amount` 因旧未认证 Gas 的空名称被当作名称查询输入而 FAIL (`xap_index_invalid_request`)，其余 5 叶未执行。另发现旧空名被钱包通用解析视作 BTC 的风险，没有擅自采用此前待审的别名/按 Key 绕过修复。用户之后确认上述统一名称协议，新有效原生登记不再返回空名称；新回归同时检查 `Protocol=xap`、类型与 Gas 精确名称，不仅检查数量。随后新规则批次已通过下述限定验收，首轮失败证据仍保留。

此轮 runner exit 1；外层收尾 code 3 来自原 `sat20wallet/sdk/wallet/manager.go` 的独立输入漂移，dev SDK 本轮对应文件未变。只读查明该原文件晚于二进制构建发生变动，测试中的 Manager/XAPTicker 符号来自 dev SDK，未将漂移当作 XAPTicker 失败原因；未联系或干预其他会话。

### Bitcoin 唯一 ticker 与 Go 钱包验收（2026-11-14）

唯一批次 session 10484，16:59:10–17:11:39 UTC，runner/外层均 exit 0。`TestCompactPrepareRegtest` PASS（146.37s），`TestCompactThreeChainRegtest` PASS（451.06s），其中 `GoWallet/*` 8/8 PASS：一次解锁收款、自动私密扫描、名称与执行链金额、无 DKVS 子账户、预览无副作用、冷重启正常解锁、离线不返回零余额、空数据库恢复。目标 Manager 的故障代理观察到广播调用数 0；本组仍是读/恢复/预览，不是管理层发送验收。

新命名实证同时通过：三个不同 ticker 在 BTC 部署/MINT 后流通于三执行链；同一真实 BTC 区块的无效 proof 前序不占名，不同发行根且不同认证地址的首个完整有效登记胜出；后续同/异发行者重复不消费输入、不产出、不收费；真实深重组撤销占用，重放后新赢家与新位置 Ref 正确，服务重启保持一致。非 BTC 部署负例验证 SDK 的明确拒绝，不冒称另造合法非 BTC 证明上链验证。

输入冻结测前后 1028/1028 匹配，共享产物未变；原全局锁收尾可用。日志：`/tmp/xap-btc-unique-go.o_fn1jk_/threechain-go.log`。结构化报告：`/tmp/xap-sdk-btc-sn.eONqju/wallet-go-report.json` 与 `compact-threechain-report.json`。`XAP_PSXT=0`，旧可选完整 PSXT/deep-reorg 组未执行；本次新增命名深重组已执行。未运行 WASM、Chromium、PWA、全仓测试或主网共识验收，未更新版本字段。

钱包生命周期直接使用 `Manager.Start`、`ImportWallet`、`UnlockWallet`、`SwitchAccount`、`Close`。XAP 公共 Go 接口为：

```go
XAPReceive(account uint32) (XAPRecipient, error)
XAPSummary(ctx context.Context, address string) (XAPSummary, error)
XAPTicker(ctx context.Context, name, key string) (indexapi.Asset, error)
XAPAmount(ctx context.Context, address, name string, query AssetQuery) (XAPAmount, error)
XAPSelect(ctx context.Context, address, amount, name string, options XAPSelectOptions) (XAPSelection, error)
```

复用真实 BTC/SatoshiNet/Geth + 独立 Indexer 三链夹具，直接测试这几个公共 Go 管理入口：冷 runtime 拒绝及一次解锁、自动扫描由不完整到真实余额、名称/执行链金额、无 DKVS 子账户切换、预览无锁/日志/广播、关闭重开要求正常解锁、离线不能当作零余额、全新数据库仅凭助记词与原 Indexer 自动恢复。目标 Manager 由 Start 自动扫描，不直接调用其 Sync，也不注入余额/复制缓存。故障代理只控制 HTTP 可用性，成功响应保持真实 Indexer 原数据。

当前通用 WASM 名称的协议分发调用上述 Go 方法；这里不声称原通用 Go `SendAssets` 等已完成 XAP 签名提交。测试不运行或修改 PWA，不覆盖共享 WASM，不新增浏览器依赖。

### 从已核对预览准备证明（2026-11-14）

下层 `wallet/xap.AssetManager` 新增：

```go
PrepareTransfer(ctx context.Context, keys *PersonalKeys,
    request TransferRequest, expected TransferPlan,
    prover *txcore.Prover, verifier *txcore.Verifier) (*PreparedAction, error)
```

先重新计算完整计划，并核对已审阅的 scope/view、整篮输入、每个收款与找零、Gas、relation 和 verifier fingerprint。不一致返回 `indexapi.ErrChanged`，不暗中更换选择或费用。随后仅从本地已认证密文缓存恢复真实 witness，复用原 `PrepareCompact` 证明/验证，返回前再次检查视图和本地锁。调用者不能通过预览提供自己的 witness；此步骤不签宿主交易、不广播、不持久化、不预留输入，也不提供跨调用的排他发送保证。上层最终签名/提交仍须串行化并重新检查。

该独立准备层已在既有真实 Go regtest 中验证两种混合篮子支付：业务资产支付与仅 Gas 支付，均保留全部找零；保留原独立守恒/费用证明断言，另检查修改预览费用或收款人会拒绝、恢复输出与原计划一致，且没有写库/锁/广播。session 79869 于 17:35:10–17:48:02 UTC 执行，prepare PASS（165.89s），三链业务 PASS（451.31s），`XAP_TRANSFER_PREPARATION_PASS` 与公共 Manager 8/8 叶均到达，runner exit 0。

**该批次的完整性收据不是总通过。** 启动前冻结 1053/1053 匹配，测后 1052/1053，外层 exit 3。唯一变化为原 `sat20wallet/sdk/wallet/account_ui.go`；它不在运行前记录的 SDK/Indexer/tx-helper 三份实际依赖图中，dev 仓没有该同名文件。全部 952 个实际本地构建输入测后未变，实际二进制的 XAP Manager 来源也是 dev SDK，共享产物未变。保留该外部保护项漂移及原失败收据，没有修改其他会话文件或因此重跑。功能结果与全清单完整性结果分开报告。

日志与复核收据在 `/tmp/xap-prepare-go.ez3e2ejr/`，结构化业务报告在 `/tmp/xap-sdk-btc-sn.bN70ua/`。本批仍未测试 Manager 签名/提交、WASM、Chromium、PWA 或可选完整 PSXT 组。

管理层签名/提交尚未交付。原 Go `SendAssets` / `BatchSendAssets` 与聪网现有发送签名未改。最新已确认方向是 Bitcoin/聪网沿用各自现有入口，Ethereum 发送与跨链发送各新增独立接口；此前新增一个协议中立入口来扩充旧发送能力的方案不再适用，具体新请求/返回结构尚未交付。开发过程中生成的证明参数文件只由测试框架准备和加载，不将其地址、哈希或字节放入 XAP 初始化配置。正式证明参数如何生成、固定和分发尚未确定，必要时另行讨论；不能在 runtime setup。已确认的后续方向为广播后 operationlog、独立 sUTXO 命名空间锁、无 resv/广播前持久化。HTTP 响应丢失保留原 TxID 与 unknown，不自动重发，也不当作直接成功的日志条件。

## PSXT locker 的 Go 接口

`wallet/xap` 提供 `NewSUTXOLocker(LocalStore, LockerScope)`、`Reconcile`、`Snapshot` 和 `SUTXOLocker.CreatePSXT`。`LocalStore` 由原 KVDB 的单键原子 Read/Write 适配，不新建数据库。一个 scope 只使用一个 SDK 写者；不宣称跨 WASM worker 互斥。

管理入口复用 `IndexClient.CreatePSXT` 的原完整验证。验证后的混合输入引用经同一认证视图解析为长 sUTXOID；packet SHA-256 为 ReservationID，reason 为 `psxt_offer`。整个篮子和一次报价的全部输入要么一起预留，要么不返回 packet。

packet 返回给调用方即保守视为已导出。当前没有额外持久草稿状态：验证/持久化失败不交出 packet；保存成功但调用方未收到响应不自动解锁。未保存原 packet 或已签载体，不提供隐式重新导出或自动重发。

原低层 `IndexClient.CreatePSXT` 保留无持久副作用，直接调用它不获得管理层占用保证。调用方需要报价预留时必须使用 locker 入口。

已导出报价不能靠删除本地锁撤单。`Expiry=0` 不过期，既有过期条件是执行链包含高度大于 Expiry，不是墙钟。重核后已过期/输入已消费的锁可不再阻塞，但保留最小记录以便深重组时重新核对。旧报价复活并与新报价共享输入时保存双方事实，阻塞取并集，不擅自选胜者。单个旧记录输入缺失只保守锁其整篮并返回 `unresolved`；新报价输入未知仍不能导出。

