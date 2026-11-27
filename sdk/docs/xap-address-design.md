# XAP 地址：已批准编码、实施边界与 Go E2E 计划

更新：2026-11-15。用户已批准 `xap1q/txap1q/rxap1q`、O+V、长 Bech32m、不使用 F4Jumble，并批准本页列出的三个精确 Universe 值。同环境三链共用，Universe 不进地址。第一轮 codec/真实三链已由 Luna 执行通过，见第 6 节；随后固定映射、SDK/Indexer 配置边界与相应 E2E 已写入，但这一新增版本尚未编译或执行，不能沿用前轮 PASS。regtest 值和既有数据库未改。

## 1. 已确认的设计边界

- 主网、测试网、regtest 各固定一个不同的非零 Universe。同一环境内 Bitcoin、SatoshiNet、Ethereum 共用该 Universe。
- Universe 由协议/受信环境配置提供，不放入用户地址。链、Indexer Instance、宿主 genesis、个人 BTC/ETH 地址也不放入地址。
- 收款有效载荷使用现有 `OwnerRoot` 32 bytes 与 `ViewPublicKey` 32 bytes，采用下述 v0 长 Bech32m，无 F4Jumble。两个字段保持既有密码学含义和原始规范编码。
- 第三方不能从 XAP 地址直接推导用户的个人 BTC/ETH 地址。用户自己通过本地 XAP 私有派生重新计算两个字段，验证地址属于当前环境及已知子账户；不上传秘密，不以原生地址签名充当 XAP 密钥。
- Bitcoin 和聪网发送 XAP 沿用各自现有发送接口，不扩充旧签名来容纳 Ethereum/跨链；Ethereum 发送、跨链发送各新增独立接口。此前 `SendAssetsWithOptions` 方向不再适用。
- 不新增地址注册中心、动态地址查询服务、多地址发现或原生地址映射。用户没有批准把地址字符串当作经过认证的联系人身份。

这里的“不放 Universe”只针对用户地址。现有内部 recipient、KDF、交易、证明、资产身份和 Indexer 校验中的 Universe 均保留。固定同一环境的 Universe 不意味着把不同 Indexer 实例或宿主链状态合并。

## 2. 当前代码事实与落地缺口

| 范围 | 当前事实 | 地址落地需要的衔接 |
| --- | --- | --- |
| 个人密钥 | `wallet/xap/personal_keys.go` 使用独立 HD XAP seed，按 Universe 和用途派生；同一 Universe 三链同身份 | 保留现有 KDF 和角色编号；从环境取固定 Universe |
| 收款 DTO | `wallet/xap_assets.go` 的 `XAPRecipient` 是 `universe/owner_root/view_public_key` 三字段；`XAPReceive` 当前仍返回该能力，不是字符串 | 本轮未改共享 WASM 或 Manager 返回形状；对外地址衔接待下一步，不冒称已经接通 |
| 收款语义校验 | `xaplib/txcore/types.go` 的 `Recipient.Validate` 与 `encryption/suite.go` 已验证 field/point | 复用，不因编码简化而删除非零、规范性、曲线及子群检查 |
| 预览与证明 | `XAPPlanTransfer`、下层 `PrepareTransfer` 已有；后者从缓存恢复真实 witness，不签名/广播/预占用 | 地址在预览之前解析，之后仍逐项核对原计划、recipient、费用和视图 |
| 管理层发送 | Bitcoin/聪网旧签名未变；完整 Manager XAP 签名提交仍未实现 | 地址 codec 通过不等于四类发送入口已交付 |
| 聪网识别 | `btcutil.DecodeAddress` 没有 XAP 分支；`PayToAddrScript` 只处理原生类型及合约 | XAP 可识别、可验证与原生输出脚本生成分开，不能伪装 P2TR 或自动透明化 |
| SilentPay | SDK 有独立 BIP352 编解码及发送路径，不是聪网通用地址插件 | 参考其长 Bech32m 外层，不复用其 secp256k1 字段或支付推导 |

`envelope.NetworkUniverse` 已集中定义主/测/reg 三项固定值。`common.XAPConfig` 仍显式携带 `Endpoint/Instance/Universe`，SDK 的 `xapConfig` 与 `xapScope` 必须核对其 Universe 等于当前环境固定值，不接受另一个规范但错误的值；继续原有 Indexer identity/Instance 检查，不允许任意端点返回值改写配置。现有 `testnet/testnet3/testnet4/signet` 主机标签归入同一 XAP testnet 环境，实际 genesis 仍由 Instance 固定；未知标签明确拒绝，仅影响 XAP，不修改原生网络行为。

现有真实 regtest 夹具的 `SHA256("XAP-NoteID-basket-three-real-devchains-20261109")` 已经用户明确批准保留为固定 regtest 值。SDK KDF、资产身份、既有 manifest/数据库不用迁移。Indexer 当前仍只开放 `trusted-regtest`，在解析 CLI 时、打开数据库前拒绝不匹配该值的 `-universe`，随后仍检查 manifest 的 Universe；不是新增主网运行能力。

旧 `xap-indexer/scripts/xap-source-diagnose.sh` 使用另一个历史 Universe `ccf58a…`，它不能直接用于当前固定规则；本轮未替换它的旧 manifest、U 或数据库，不能只改字符串就冒称兼容。原服务选项测试夹具的 `01…01` 已按新规则改为拒绝案例，正常参数使用保留的 regtest 常量。

## 3. 已批准的具体编码

前缀：主网 `xap`、测试网 `txap`、regtest `rxap`。它们只区分环境，不区分三条链。

```text
P = OwnerRoot[32] || ViewPublicKey[32]
D = [0] || ConvertBits(P, 8, 5, pad=true)
address = Bech32m(HRP, D)
```

`[0]` 是一个 5-bit 的 XAP 地址版本符号，显示为 `q`，不是 Bitcoin witness version。64-byte payload 编为 103 个符号，连同版本、分隔符和 6 个 checksum 符号，长度是主网 114、测试网 115、regtest 115 字符。输出统一小写；输入可全大写或全小写，不接受混合大小写。

这个版本不使用 F4Jumble。它是 XAP 自己的固定字段格式，参考 BIP352 外层，不是 Bitcoin SegWit 地址或 Zcash Unified Address。不实现更短的备用前缀或另一套兼容 codec。

此前比较的 ZIP316 式 F4Jumble + 16-byte HRP padding 方案需要 140/141/141 字符，本次已明确不采用，也不新增其依赖。短版校验不是收款人认证；地址超过 BIP173 的 90 字符，不能照搬其短地址“四个字符错误必检”的保证。未测量运行速度或统计性错误检出率。

## 4. 必须保留的验证与环境边界

1. 从当前钱包/调用上下文取得受信环境，核对允许 HRP；不同环境直接拒绝，不自动切网、修改前缀或退回原生发送。
2. 在调用无长度上限解码器前执行该版本精确长度限制，拒绝未知版本、错误字符、混合大小写、错误 checksum、Bech32 而非 Bech32m。
3. 要求 104 个数据符号，版本值为 0；其余符号按 `ConvertBits(..., 5, 8, false)` 解码为精确 64 bytes，末尾 3-bit padding 必须为零。不接受 F4 或其它备用布局。
4. `OwnerRoot` 必须是非零规范 BN254 scalar field 编码；`ViewPublicKey` 必须规范、非零、在指定曲线上且属于正确素数子群。继续复用现有 `Recipient.Validate`。
5. 本地环境对应的固定 Universe 补入内部 recipient，并与钱包 scope、Gas policy、Indexer identity 及现有交易上下文一致。HRP 不是任意 Universe 的可信注册证明。
6. 自己验证时，用该环境 Universe 与已知子账户的既有 HD 派生同时比对 O 和 V；只检查 OwnerRoot 不足以确认可按本钱包正常收款。现有设计不承诺扫描未知账户或新增多地址。

HRP 已受 checksum 覆盖，直接手改前缀会失败；但攻击者能够重新编码整条地址。O/V 的数学有效性不能证明其源自某个 Universe 的 HD 派生，错误本地 Universe 配置也不能只靠 HRP 发现。因此固定环境映射和受信配置校验仍不可省略。校验器不自动纠错，不宣称只检查首尾几个字符就安全。

## 5. 现有库与变更范围

- `xaplib/go.mod` 已依赖 `github.com/btcsuite/btcd/btcutil v1.1.6`，当前本机模块源码有 `DecodeNoLimitWithVersion`、`EncodeM`、`ConvertBits`。聪网自己的 `btcutil/bech32` 也有同名能力，无需重新实现 checksum。
- XAP 专用解码必须检查返回的 `VersionM`；不能用忽略版本的 `DecodeNoLimit`。原生 `DecodeGeneric` 的 90 字符规则保持不变。
- 共用 codec 已写入 `xaplib/txcore/address.go`：`EncodeAddress(network, recipient)` 与 `DecodeAddress(text, network)`。直接复用同包 `Recipient.Validate`，没有新模块或依赖。
- SDK `wallet/xap/address.go` 的 `PersonalKeys.Address(network)` 与 `OwnsAddress(text, network)` 现在先核对 `keys.Universe` 等于该环境固定值，再生成公开地址或比对两个完整字段；不允许拿 regtest 私有能力换成主网 HRP。公开 codec 不知道对方 HD 派生，仍只校验格式与数学有效性。
- 若聪网节点直接依赖 xaplib，需要单独复核依赖变化：当前聪网的 `gnark-crypto` 为 0.18.1，xaplib 为 0.19.0。不得把节点接入说成无依赖影响，也不在本轮升级版本字段。
- 本轮是落实新获批的固定环境规则，不是其它既有生产 bug 的修复；未改现有 regtest 值、KDF、manifest、数据库、发送签名、电路、证明参数或模块版本，未改共享 `wasm/main.go`、聪网节点或 PWA。Manager 对外地址结果与完整发送闭环仍未完成。新发现的生产 bug 仍先复现、定位、提出修复方案并获得批准。

## 6. Go 接口真实 regtest E2E 与分轮状态

设计/夹具由 Astra 完成，冻结后由 Luna 执行。复用 `scripts/xap-compact-threechain.sh`、`TestCompactPrepareRegtest`、`TestCompactThreeChainRegtest` 及 `compactLive`，不新建运行器。原 `scripts/psxt-e2e.sh` 强制开启可选 PSXT 组，不能把它误当作关闭可选组的命令。

第一轮地址 codec 已执行一次，Luna 报告构建、prepare、真实三链均通过，runner exit 0；`XAP_ADDRESS_BOUNDARIES_PASS`、`REAL_NOTEID_THREECHAIN_PASS` 到达，GoWallet 8 叶通过，34 笔交易，`XAP_PSXT=0`。报告 `/tmp/xap-sdk-btc-sn.lZoqOk/compact-threechain-report.json` 与 `wallet-go-report.json` 保留原文；四个冻结源文件测前后匹配、后检完成释放锁。这一轮不含随后新增的固定 Universe 配置，不含 Manager 字符串地址/签名提交；原报告“常量未冻结”是当时范围标记，不能据此否定后来用户批准。

第二轮待执行增量：`wallet/xap/address_flow_test.go` 的 `runAddressChecks` 继续由原真实三链入口调用，不新增独立 unit-test 入口。三个环境分别按批准的精确值派生本地能力，要求 O/V 分离、错误 keys/环境组合拒绝；regtest 值与原 fixture 独立比对。原格式、padding、field、identity/子群拒绝断言保留。额外以实际 Indexer 二进制尝试错误环境 U，要求启动失败且未创建拒绝用例的数据库；GoWallet 原收款叶验证 Manager 拒绝错误 U。主/测试网只做本地派生，不接触对应真实网络。原 `compactLive.cap` 仍经地址编解码后用于全部真实三链发行/转账/恢复，原断言保留；以下其余管理层场景仍是后续设计。

### A. 地址与现有收款/恢复路径

- 在已有 GoWallet 收款场景中，经真实已解锁 Manager 获取地址，规范解码并与现有能力核对；同一环境切换 BTC/聪网/ETH 的发送上下文不改变地址。关闭重开、同助记词新数据库恢复后，已知账户地址一致。
- 同助记词不同已知账户不误判为本人；主/测/reg 地址分别对应各自固定 Universe。跨环境用例只做本地派生与拒绝，不向主网/测试网发送资金。
- 利用既有三链真实发行/转账给解码所得 recipient 付款，检查真实宿主入块、XAP accepted、本地私有扫描、正确执行链余额和再次消费；不能仅凭编解码往返或 HTTP submitted 判定完成。
- 在既有 Go 流程内增加必要失败案例：错误环境、篡改 checksum/版本/padding、零/非规范 OwnerRoot、非法/非子群 ViewPublicKey；拒绝发生在签名/广播前，保持原广播和锁计数。生产拒绝不吞错，不以假余额或测试 ApplyBlock/Finalize 注入成功。

### B. 完整发送入口，不以 A 代替

- Bitcoin 调用原 `SendAssets` 路径；聪网调用原 `SendAssets_SatsNet` 路径，签名与返回类型保持原约定。ETH 和跨链使用审核后的各自新入口，不能拿低层 `PrepareCompact`/carrier 成功冒充 Manager 入口成功。
- 同链至少逐链完成一笔地址付款；跨链复用既有六方向业务和真实成熟门禁，重点确认统一地址解析、显式执行/目标链、完整混合篮子找零、每资产守恒、XAP Gas 与宿主费分别正确。
- 复用已有 scope 切换、过时预览和锁冲突拒绝。发送状态区分 host submitted 与 XAP accepted；回包丢失保留原 TxID/unknown，不自动再发。不要把地址任务扩展为未经批准的已签原文持久化、重启续发或后台补偿。
- 原生地址路径及非 XAP 发送保持原有行为；原生币误给 XAP 地址明确拒绝，不制造 P2TR 或静默更改协议。不能删除旧读取/恢复/预览断言来让新发送通过。

### 执行闸门与证据

当前固定 U 增量完成后另交 Luna 冻结执行，不在第一轮运行期间改输入。完整 A/B 验收需其对应代码与必要夹具完成、依赖范围审定后另行冻结。按既有方式冻结实际构建输入，使用原共享测试锁和独立端口/目录；不得控制 PWA/DKVS 服务、覆盖共享 WASM，或清理其他会话数据。生产失败即保留证据、暂停并走修复审批；测试组织问题由设计者修正后另交一轮，不让执行者自行改语义。

锁的精确依据为 `sdk/e2e/runtime_lock_unix_test.go:26–37` 的 `os.TempDir()/sat20wallet-satoshinet-rpctest.lock` 与 Unix `flock`；办公 Mac 当前规范路径为 `/private/var/folders/gv/dpyml84n7sg9zyhm3b0x1jc00000gn/T/sat20wallet-satoshinet-rpctest.lock`。XAP shell runner 本身不加锁，历史由外层内联 Python wrapper 持同一文件的排他锁覆盖 runner 和 postcheck，没有确认存在独立 wrapper 脚本。不能另用 `/tmp` 创建不同锁，不能因文件存在就断言空闲。SDK e2e 的节点继承 fd 与 XAP wrapper 正常期间持锁是不同保证，不冒称后者已具备相同的意外退出继承机制。

报告分开记录：编译、prepare、地址/GoWallet 叶、三链同链发送、跨链、回归、完整性、退出码及未执行范围。第一轮 codec/低层真实三链为限定范围 PASS；第二轮固定映射及其配置边界为 `IMPLEMENTED/NOT_RUN`；Manager 字符串地址及完整发送衔接仍为 `NOT_IMPLEMENTED/NOT_RUN`。

## 7. 已批准 Universe 与剩余衔接

1. 三值已由用户明确批准并写入 `xaplib/envelope/universe.go`：regtest 保留 `45a8fbaa48fb99a361150ef50636c095da76d71d07b9cdc639fc0f19a8180eb6`；mainnet 为 `SHA256("XAP/universe/mainnet/v1") = 46b9afecc86e7ebb200fc88e93860eef87370f86987bfa5db1125258bf87e590`；testnet 为 `SHA256("XAP/universe/testnet/v1") = cb5470b223d592eefd9f4bc9e0fc8dc9230f370090ba24f750f5ccf8bbe8345f`。函数返回值副本，不暴露可变全局表；保留通用密码学 KDF 的既有算法/向量，不把任意试验域当正式环境。
2. 四类发送入口的具体请求/返回衔接和正式证明参数供应，仍按各自已确认边界单独收敛，不由地址 codec 默默决定。共享 WASM 与节点文件的写入范围先协调，不改 PWA。

参考一手规范：[BIP352](https://bips.dev/352/)、[BIP350](https://bips.dev/350/)、[BIP173](https://bips.dev/173/)、[ZIP316](https://zips.z.cash/zip-0316)。ZIP316 页面同时包含 Active Revision 0 与 Draft Revision 2；本文不将草案变化当作已部署规范。
