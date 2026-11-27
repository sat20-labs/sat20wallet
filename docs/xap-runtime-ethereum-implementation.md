> 后续更新（2026-10-31）：主入口已迁至xap-indexer根目录，make输出可执行xap-indexer。ETH已改为m/44'/60'/0'/0/i独立HD分支；XAP个人能力采用m/1019'/0'/i'/0'/0'及Universe/用途分离，已知子账户的助记词恢复和再次花费通过真实proof/HTTP组件测试。新ETH地址及根入口又通过真实三链/重组/独立进程回归。下文保留当时的实现与日志；当前规则见xap-personal-hd-implementation.md，不把历史“未完成”描述当作现状。

# XAP 常驻开发服务与个人 Ethereum 钱包实施记录

日期：2026-10-31。承接中断任务，复核已存在的ETH签名及管理器内核，继续完成直接节点适配、真实自动同步/重组/恢复，以及独立命令进程。开发只在xap-indexer与sat20wallet_dev；没有修改原sat20wallet、MCP、execute_command或生产资产。

## 1. 当前已可运行的边界

```text
三个自有开发节点
  -> 各链 NodeSource / 原始XAP子索引
  -> 一个 IndexerMgr
  -> 统一 state.Ledger 的 live/stable 有效资产视图
  -> 有效HTTP
  -> sat20wallet_dev/sdk/wallet/xap
```

三链原始模块无需原Bitcoin/聪网索引器挂载XAP，也不需要独立eth-indexer HTTP。已有NewLocalIndex复用完整目录、原生区块/回执的内容检查，网络访问仍在状态锁外。有效账本维持跨链来源与稳定依赖；没有增加第二套余额数据库、任务队列或补偿服务。

本次交付的是明确的trusted-regtest开发配置：只接受链标签2/258/514、regtest网络和固定genesis；检查RPC网络身份、规范hash及完整区块/回执承诺。BTC采用既定tip−6，聪网开发源lag0，ETH使用节点实际finalized。来源缺失/暂不可用等待，缺参数不跳过；稳定hash冲突停止正常查询。

Geth --dev提供真实EVM执行但模拟共识；聪网仍为既有pre-POS-v2开发环境。不能据此宣称生产PoW/POS-v2/Beacon认证完成，也没有开放主网默认信任路径。

## 2. Ethereum 个人地址与签名

中断前已新增、此次读取确认并重新回归的文件：

- sdk/common/ethereum.go：可选EthereumWallet能力及EthereumSignRequest。
- sdk/wallet/ethereum.go：当前个人子账户地址、规范EIP-1559 type-2签名。
- sdk/wallet/xap/ethereum_carrier.go：完整PreparedAction的ETH宿主封装和签名前后检查。

地址使用当前个人子账户已有secp256k1公钥。签名使用该支付密钥的未做Taproot tweak的原始私钥；没有生成新助记词/另一份钱包，也没有擅自引入Ethereum BIP44/60 HD路径。相同原钱包/子账户恢复获得同一ETH地址；这不宣称与其他钱包默认Ethereum派生路径相同。

签名检查规范未签名type2编码、chainID、from、整数gas参数、费用上限、签名恢复地址和完整交易意图。XAP载体为零ETH自地址交易、data为完整XAP载荷，不把gas从XAP数量扣除。签名前后检查XAP视图/NF；未知签名能力、已签交易、错误网络、篡改字段和超预算拒绝。不支持的旧钱包实现不强制实现ETH能力，明确返回错误。

本地签名不包含自动选币/nonce管理/费用查询/广播。它也不是XAP花费/查看/NF长期派生。三链真实测试的全部宿主签名现在均调用正式钱包SDK，而非导入外部ETH测试scalar；运行器仍提供原生测试gas资金、广播签名字节和控制出块。

## 3. 本轮新增服务代码

`xap-indexer/indexer/nodesource.go`：

- UTXO源借用同进程raw实例，直接getblock读取原生字节并核对前后canonical hash；不借用原宿主XAP RPC或转换SN为BTC wire。
- ETH源直接管理Reader/RawIndex/Badger，读取latest/finalized和完整receipt。缺finalized不按块数推算。
- 每链单写者、显式采集batch；不跨网络持有raw/ledger锁。BTC/SN重组清掉raw未稳定后缀，通知manager撤下有效跨链后继后重放。
- RegtestNodePolicy检查固定来源身份和完整证据，再检查实际节点的canonical/finality边界，不是测试fixture允许列表。

`indexer/manager.go`此前已有的状态机继续复用：公平推进来源、保持同链顺序、缺来源先推进其他链、稳定提交按依赖关系进行。ResetPending遇到暂不可用后保留恢复意图，不需要重启进程才能继续。

`cmd/xap-indexer`：

- 独立命令、loopback有效HTTP、signal退出与资源生命周期。
- 必须显式选择-trusted-regtest，配置网络身份/起点、数据目录、universe和离线开发参数。
- 网络配置沿用config.Config TOML，RPC凭据只在环境变量中，不写入参数文件或日志。
- 未带-tags badger拒绝启动；既有KV工厂不会静默切换回Pebble。
- 从现有G12/G18和指定G19形状加载固定参数及指纹，不调用setup、不覆盖旧参数。当前G18启用两输出开发关系，G19列表可指定已支持1..4×1..4形状。
- 停止时取消并等待manager、关闭HTTP再关DB；不将live后缀强行保存。

尚无费用/广播HTTP、公开网络CORS/访问控制、生产来源策略或生产可信参数管理。命令在开发网可独立运行，但不作为主网发布版本。

## 4. 两个真实失败及最小修复

### 4.1 确认窗口回退误判稳定冲突

首次自动重组测试中，invalidateblock令BTC tip临时下降1块，tip−6暂时低于既有稳定高度，但稳定区块hash未变。新NodeSource误将这个深度变化当作稳定分支冲突，manager停止。

新增TestNodeSourceConfirmationWindowRetreatIsNotStableConflict先红例复现：失败信息为“unchanged durable hash became fatal when confirmation window retreated”。最小修改只去掉“深度小于durable即冲突”的条件，保留稳定hash冲突停服；深度暂不足时重新认证等待，不改写稳定数据。真实新区块替换及自动重放随后通过。

### 4.2 跨进程gob字节比较误报有效库损坏

独立命令第一次启动、查询和SIGTERM正常；第二个新进程重开报告XAP effective database is corrupt。此前同进程重开未触发。

根因在state/ledger_store.go恢复资产行时将重建资产重新pack成gob字节，再与原行逐字节比较。gob类型编号可能依赖进程内先前编码顺序，原字段完全相同也能产生不同合法字节。TestEffectiveLedgerAssetRestoreAcrossProcesses以两个真正新子进程复现，先确认解码字段相同、gob字节不同，再在真实Badger恢复检查中触发红例。

修复保留原gob格式和校验和：读取原字节，unpack验证长度/版本/摘要/完整消费，然后比较完整assetUpdate字段，而不是新进程重新编码的字节。没有清库、自动修复、格式迁移或放宽资产关系。新增9类逐字段篡改（模式、精度、发行策略、上限、授权、元数据、发行累计、序号、nil累计）全部仍拒绝。

修复后全新命令进程使用同一DB恢复成功；既有损坏检查/提交前后子进程退出/来源冲突测试保持通过。

## 5. 真实网络与真实进程验收

最终新运行目录：`/tmp/xap-sdk-btc-sn.I8gyAe`。

已有10个有效动作真实覆盖：三链六方向、BTC两输入三个输出混合目标/私密找零、全部初始输出再次消费、不同出生链合并、ETH一输入三个输出、真实失败receipt不占NF、相同动作重试成功、另nonce重放被XAP拒绝。全部宿主签名由正式钱包SDK完成，原生gas另付。

随后使用独立空raw/effective目录启动manager：直接从自有节点重建全部三链历史，不由测试调用Append/ApplyBlock/Finalize/ResetPending。新私密发送在BTC122入块，manager自动生成Note并登记NF；实际invalidateblock并挖不包含原交易的替代块后，自动撤下旧Note/NF和旧hash查询。补六块至BTC128/稳定122；重启manager/raw/effective后，四份原剩余私密Note及收发记录一致，总量10.00。

最后实际构建并启动`cmd/xap-indexer`子进程，从自己的另一个空库自动追赶。SDK只通过真实loopback HTTP核对三链live/stable hash、NF、私密Note和收发恢复；无服务端内部调用。SIGTERM正常exit0。第二个新进程复用同库，再次追赶/恢复通过并正常exit0。

测试报告：运行目录下`continuous-manager-report.json`、`standalone-service-report.json`及原`g19-three-chain-report.json`。报告不含RPC凭据或私密见证。

最终真实日志（相对开发钱包sdk/.cache/script-logs）：

`script-1793437565262-5dc7526b-3bdc-4dcf-9ba9-77e0847e78ab.log`

包含`REAL_XAP_SERVICE_PROCESS_PASS`、`REAL_CONTINUOUS_MANAGER_PASS`、`G19_REAL_ETHEREUM_EXIT=0`，工具返回exit0、未超时、未截断。失败日志保留，不用通过日志覆盖失败证据。

## 6. 收尾回归

`sh scripts/xap-manager-check.sh`最终exit0，日志：

`script-1793437902605-cf100343-9663-4d91-9a98-c4a162740983.log`

范围包括钱包Ethereum地址/签名和恢复隔离race，XAP Ethereum载体与13类错误预算/签名/视图子例race，6个管理器连续运行/断线/跨链依赖/重组边界测试，所有集中raw模块/节点适配/读端/命令race，以及有效账本核心、跨进程恢复、9类资产行篡改、真实提交前后退出和来源冲突race。xap-indexer全仓vet和钱包common/XAP子包vet通过。

这不是原钱包所有业务全仓测试或浏览器实际操作验收。macOS仍有既有LC_DYSYMTAB链接器警告，未报告数据竞争。旧钱包全仓vet的既有copylocks问题不在本轮修复，不将局部vet通过扩大为全仓结果。

## 7. 运行方法与剩余任务

```sh
cd /Users/yingfeng/github/sat20wallet_dev/sdk
sh scripts/xap-manager-check.sh
sh scripts/xap-g19-ethereum-regtest.sh

cd /Users/yingfeng/github/xap-indexer
go run -tags badger ./cmd/xap-indexer -h
```

独立运行时显式提供网络TOML、RPC环境变量、universe、Badger目录和所启用的固定参数列表。参考本工程README的完整命令；开发参数只能用于开发网络。

已关闭的主要缺口：正式个人ETH宿主地址/签名、统一管理器真实节点适配、常驻命令/HTTP、真实自动重组和独立进程恢复。

仍需完成：统一安全费用资料/签名字节广播/发送状态；XAP长期密钥派生、个人认证收款描述与无需本地缓存的完整助记词恢复；WASM导出/PWA UI和浏览器证明性能；生产来源策略、生产参数与上线安全验收。账户管理/DKVS仍不是XAP运行前提。合约在个人系统后，多签再后。

未修改原sat20wallet或MCP；未暂存、提交、推送、部署或启动常驻后台任务。测试进程由运行器清理，最终任务状态另行核对。
