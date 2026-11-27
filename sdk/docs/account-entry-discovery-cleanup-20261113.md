# 账户入口发现与 DKVS 启用边界

日期：2026-11-13；状态更新：2026-11-14。已批准的生产候选与既有业务夹具已写入。原账户组和一次失败叶复验均因夹具错误预期失败；Astra 分别核对动作写门禁与只读身份门禁，仅纠正测试。Luna 已按失败叶、完整组顺序复验，完整 native 入口组 8/8 PASS；这不是 PWA 浏览器验收或全部账户故障恢复验收。

原 compile-only 于 2026-11-13 18:08:21 UTC 启动，session 38904；首次轮询中断。2026-11-14 重新连接办公 Mac 后，原 session 返回 `Unknown process id`，日志仅保存 START/COMMAND，无退出码、无编译二进制，进程核查无本轮残留。该轮结果仍记为 UNKNOWN，不记录 PASS 或测试失败，不能由后续成功覆盖。

新 compile-only 于 2026-11-14 03:31:26–03:32:26 UTC 执行，session 24227，原调用与 `/tmp/xap-account-entry-e2e.LghKIW/compile.log` 均确认退出 0，生成私有 `account-entry-e2e.test`（77,455,560 字节）。命令为 `GOMAXPROCS=2 GOFLAGS=-p=1 go test -mod=readonly -tags=badger -c -o .../account-entry-e2e.test ./e2e`。这仅是编译成功。

原业务轮于 2026-11-14 04:52:28–04:54:38 UTC 实际执行，session 16114，shell PID 20426、test PID 20428，`e2e.log` 确认退出 1。`UnconfiguredDKVSStaysLocalAcrossColdOpen` PASS；`UnavailableDiscoveryCannotAuthorizeNewAccountSecret` 在 `PendingAccountStorageAuthorization` 的错误类型断言处 FAIL，后六叶未运行。新入口在远端发现 pending 时不安装根钱包，既有 `lockAccountStorageState` 会先经根身份门禁返回 `the first mnemonic wallet must be unlocked`，不会到“已有根但无授权”的 `ErrAccountStorageAuthorizationMissing` 分支。该授权方法和根身份 guard 未因此修改。

接手时已核实原测试终态。一次只读检查发现独立 `TestSDKAccountFlows` 正运行并占用原全局 E2E 锁，因此暂停启动；10:06:56 UTC 确认锁释放，10:07:10 UTC 无竞争 Go 构建/测试且 60 项输入一致后才继续。没有并行抢跑、联系或干预该会话。

本次 17 项开发 SDK 与 43 项共享输入已重新冻结核验。原 SDK `account_ui.go` 的旧指纹过时，Astra 已审阅其当前稳定输入并仅更新本次运行清单，不修改该生产文件或共享 DKVS runner；Luna 的一次核验解析错误也已保留并停用，改用 Astra 固定清单和标准 `shasum -a 256 -c`。

首个修正版于 10:07:53–10:08:21 UTC 编译成功，session 6939；失败叶于 10:09:51–10:11:38 UTC 运行，session 2038，退出 1。Astra 首修错误地把 Confirm 与 Pending 的拒绝顺序等同，新增的 Confirm 精确错误预期因此失败；这是测试设计错误，不是生产修复。完整调用链再次确认：Confirm → `beginAccountStoragePreparation` → `prepareAccountWrite` → `requireAccountLocalEntryLocked`，在分配授权 ID/session 前以 `ErrDKVSPathNotSynced` 拒绝 pending 写；Pending 只读观察则先检查根身份。当前夹具分别精确检查这两个门禁、两次返回授权均为 nil、空目录和拒绝前后完整状态不变，所有 pending/写禁用断言保留。

修正后的夹具 SHA-256 为 `b0e189f490dc86cfaf8f971f88428e54715b721e4580dfc9fb3c8f34ac603786`。新固定清单为 `/tmp/xap-account-entry-e2e.cA7cBS/frozen-inputs-v2.sha256`，自身 SHA-256 `3b21846f70e2683dd38ddbb8bd2a25fe98f0ea5cac19b5e93fb8462a622e8764`，其余 59 项不变。旧失败日志与收尾核验保留；首修失败后 60/60 SHA 一致、owned 进程无残留、原锁可用。后续仍按低并行编译、失败叶、完整组顺序执行，任何失败即停；组通过后才安排新增预览三链，不改 TMPDIR 绕过锁。

最终 v2 编译 session 65107 于 10:16:42–10:17:08 UTC 退出 0，二进制 `account-entry-e2e-v2.test` 为 77,455,560 字节。失败叶 session 83012 于 10:17:41–10:18:53 UTC 退出 0。之后原全局锁被另一轮 `TestSDKAccountFlows` 占用，整组未抢跑；确认释放后，完整 `TestSDKAccountPWAEntryPoints` session 44574 于 10:22:52–10:24:20 UTC 退出 0（87.71 秒），8 个叶子全部 PASS。日志分别为同目录的 `compile-v2.log`、`leaf-v2.log`、`group-v2.log`。测后固定清单 60/60 一致、owned 编译/测试进程无残留、原全局锁可用。没有因断言错误修改生产代码。

## 本轮确认

- 首个根钱包导入或冷启动初始化时完成远端账户发现。普通钱包/子账户切换、改名、改密码及本地资产操作不重新发现远端账户。
- 未配置 DKVS 时跳过远端发现，允许纯本地钱包使用；不得把“未检查”表述为已证明没有远端备份。
- 已配置但入口检查不可达时，入口保持检查中/不可用，不以网络失败充当 `not_found`，不开放未确定的受管本地写。
- **普通 DKVS worker、定时检查、自动同步只在账户激活后启用。** 配置存在本身不启用账户服务。首次入口发现、显式激活及恢复是各自的入口动作，不通过启动未激活账户的普通后台服务代替。
- 保留已激活账户的在线写资格、已验证基线、模块冲突、实际远端写授权、恢复未完成和数据库故障保护。
- 不新增持久化资格字段、待导入队列或第二套定时器。入口结果只作本次 Manager 初始化的根身份绑定事实，不是永久的远端状态证明。
- 本轮实现仅在独立开发 SDK，不能覆盖原钱包 SDK、运行中的 PWA/WASM 或聪网原生代码。

此前“配置后即启动普通 DKVS 定时器”以及“新增持久化本地写资格标记”均不属于当前方案。

## 已确认根因与影响

当前 `ImportWallet` 在首钱包分支原子保存钱包和未激活 profile，但原生 SDK 不先完成远端发现。随后新建子账户等目录变更经 `prepareAccountMutationLocked`、`prepareAccountWriteLocked` 到达 `requireAccountManagedWriteLocked`；其未激活分支调用 `accountServiceStateLocked`，要求在线 DKVS 副本。因而“导入成功，普通本地操作才报 DKVS 未配置”可实际发生。

2026-11-13 XAP 三链首轮在新建子账户时实际失败：`select isolated XAP subaccount: DKVS endpoint is not configured`。没有调用账户管理激活，也没有启动 Manager。其他目录、密码和 RGB 本地业务的影响来自共同调用链静态核实，尚未逐项实测。

现有 PWA 另在首导入前显式调用根恢复接口；`pending` 仍可继续调用普通导入。SDK 清理不能把这个差异隐藏为 `not_found`，也不能宣称原生 SDK 测试通过就等于 PWA 入口已经验收。

本轮保持显式 `Recover...` API 及其现有 `found/not_found/pending` 返回契约，不新增 `skipped`。该显式服务 API 无配置时的原有错误不冒充发现结果。PWA 在无配置时跳过其显式预调用，以及目标网络入口的同类对齐，需要另行授权，目前列为未完成。本轮仅实现原生 SDK 普通导入/初始化自身的无配置跳过。

## 收敛位置

1. `ImportWallet` 与冷初始化入口统一处理一次发现。复用现有根 wrapper 校验、恢复及本地原子提交，不在持有钱包/身份锁时等待网络。
2. `requireAccountManagedWriteLocked` 未激活分支只使用入口结果和本地安全状态，不查询 DKVS 在线副本。已激活分支保持原来的权限和冲突门禁。
3. `GetAccountManagementStatus` 呈现入口结果和本地激活事实；普通状态查询不启动发现，网络断开不会把已经确定的纯本地本会话重新变成待发现状态。
4. `refreshAccountService`、账户任务调度与 `refreshDKVSRegistrations` 不因未激活的普通业务触发自动根恢复。已激活的同步、ACK 和备份任务保留。
5. `Manager.Start`、`StartDKVSSync`、重试入口均核对配置和账户启用状态。不得只在一个入口加判断而留下另一个自动启动路径。
6. 显式激活前仍读取并验证当前 wrapper/state/index、执行 CAS，防止另一设备已开通后被覆盖。重复的前置状态读取可与这次快照合并，但不可删掉冲突及完整性断言。
7. 持久化的 `Activation`、`ManagedEntered`、恢复中标记不清除、不降级为本地模式。继续走已有显式激活/恢复或初始化续办；不能因禁止未激活普通 worker 而遗失尚未完成的动作。

用户已进一步确认：激活前显式 `StartDKVSSync` / `RetryDKVSSync` 返回现有 `ErrDKVSPathNotSynced`，不启动后台，也不保存“稍后启动”的意图。正常 `Manager.Start` 已运行的实例，在激活或恢复真正提交之后启动原 worker；单独使用 native DKVS 启动接口的调用者应在激活后调用它。复用现有 Manager 生命周期，不新增启动标志。旧夹具在激活前启动 worker 的顺序需要对齐，不能反过来要求生产预启动。

入口事实只绑定本次 Manager 中的根指纹：真实在线三键（root/state/index）均不存在才能记作 `inactive`；新生成的本地根或未配置服务不伪报远端 `not_found`。冷初始化同时覆盖无 profile 但已有助记词目录的原备份恢复入口。激活状态、恢复标记和 DB 故障仍优先于纯本地写许可。

## 复用已有运行机制

现有 DKVS worker 已有：

- 失败后的 5 秒定时重试；
- 同一任务表中的到期时间和合并调度；
- 在线时的 active long-poll；
- 终止、取消及确定冲突的停等保护。

激活后复用这些能力，不增加重复心跳。未配置或未激活时不启动普通 worker。未激活入口 `pending` 的重试属于再次入口操作，不自动转为普通后台发现。

## 必须保留的恢复边界

- 新设备导入的根可能已有远端托管；本地 `RecoveryConfigured=false` 不是远端无备份的证据。
- 已有远端 wrapper 但备份尚未齐，仍为待恢复，不能初始化另一个账户秘密。
- 远端不可达、HTTP 路由缺失与真实记录不存在继续分开。
- 恢复仅能替换原本允许替换的完整空数据库或未改动原始根。已有本地编辑不能被静默覆盖或自动合并。
- 仅本地状态不授权真正的 DKVS 发布、Direct mailbox 或其他远端写。

## 回归范围与当前状态

Astra 负责环境/夹具设计和修改，Luna 仅执行冻结命令。使用现有业务夹具，失败即停，不启动无关全仓/PWA 验收。

验收范围（下方仅将实际执行的入口组标记为通过；其余场景不由该结果推定）：

- 首导入 found、真实 not_found、不可达、远端已开通但备份未齐；不同根不得复用入口结果。
- 无 DKVS 配置的本地导入、新子账户、改名、密码及冷开持久化，零后台发现和上传。
- 本会话已完成入口后，普通切换、状态读取和本地业务不重复发现。
- 激活后断网、重连、既有 ACK/备份续办及冲突保护保持原语义。
- 激活/恢复中断仍保留原意图和材料，不因启用边界变化而遗失。
- 首次激活备份包含此前的真实本地修改。

当前候选落在原工作区的 `wallet/account_entry.go` 及原账户/Manager 启动调用点。没有新增持久状态、预启动意图、后台队列或 timer，没有更改显式 Recover DTO。Astra 静态复核修正了 pending 空目录不能显示 LocalOnly 的候选问题；这不是实测通过。

第一组使用现有 native `TestSDKAccountPWAEntryPoints`，不运行浏览器：无配置的本地导入/新子账户/改名/改密码/同库冷开；真实在线 absence 与同根复用；未激活 Manager.Start 和热操作零 DKVS 请求；入口不可达不安装钱包；正常已 Start 的实例激活/原生首导入恢复后自动使用原 worker，以及原身份/恢复校验。后续中断续办、远端材料不完整及提交后故障仍需按真实结果追加相关既有业务验证，不将静态审阅当作通过。

该入口组已实际通过的叶子：`UnconfiguredDKVSStaysLocalAcrossColdOpen`、`UnavailableDiscoveryCannotAuthorizeNewAccountSecret`、`CreateFirstWalletAutomaticallyInitializesAccount`、`AuthoritativeNotFoundThenImportInitializesOnlyThatRoot`、`RootMnemonicRestoresLatestCatalogWithNewLocalPassword`、`CurrentWalletDiscoveryUsesRootDespiteChildSelection`、`PublicLocatorAuthenticatesStorageAndNetwork`、`ActiveAccountCannotBeReplacedByAnotherRoot`。上述测试名为既有名称，不表示本轮启动了 PWA。

本轮之前的 XAP 默认账户三链 E2E 已通过，但使用的是冻结的旧账户源码，不能作为这次账户清理改动的通过证据。原 SDK、PWA 和共享依赖不由本候选修改；运行前核对既有全局 E2E 锁和 PWA 实际资源，不以另设临时目录绕过锁。
