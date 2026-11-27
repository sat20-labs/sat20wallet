> 后续最终验收（2026-11-01）：本文所述HD派生已贯穿真实三链个人场景，两个独立SDK进程冷恢复及恢复后实际再消费通过；费用、广播和状态查询也已接通。见 `xap-sdk-regtest-final-20261101.md`。以下保留10月31日的原始实施与测试事实。

# XAP 根入口、Ethereum BIP44/60 与个人长期密钥

更新：2026-10-31。对应用户确认的三项调整：xap-indexer主入口移到根目录；Wallet从主密钥按BIP44/60派生Ethereum地址；XAP私密能力使用独立固定派生路径。仅在xap-indexer和sat20wallet_dev修改，不修改原sat20wallet，不新增账户管理或DKVS依赖。

## 1. 根目录主程序

原cmd/xap-indexer下的main.go、parameters.go、main_test.go和两个backend构建文件已逐字节迁至工程根目录。旧文件与空目录已删除，没有转发入口或双份实现。cmd保留诊断、预检和辅助命令。

```sh
cd /Users/yingfeng/github/xap-indexer
make
./xap-indexer -h
```

Makefile明确执行`go build -mod=readonly -tags badger -o xap-indexer .`。输出位于工程根目录，可直接使用`./xap-indexer`加已有配置参数启动；本轮实际构建并运行帮助入口。默认Go构建不带badger标签仍会拒绝启动，不隐式切换存储后端。生成二进制已加入.gitignore。

真实三链测试同步改成从根目录构建该程序，并已验证首次空库启动和同库第二次启动，均正常SIGTERM退出。主入口位置改变不改变来源信任、存储规则或现有API；服务仍显式要求trusted-regtest与固定网络/离线参数，不宣称生产最终性认证。

## 2. Ethereum 专用派生路径

HD钱包统一使用：

```text
m/44'/60'/0'/0/i
```

i为SAT20现有子账户编号，映射到最后的非硬化地址索引；BIP44 account字段固定0。i必须小于2^31，不能溢出后静默变为硬化索引。该选择采用常见的逐地址索引方式，不是Ledger Live逐account字段增加的方式。

此路径直接从同一私有HD主密钥生成，独立于Bitcoin的m/86'/0'/0'/0/i及通道m/1017'路径；不会经过原coinType固定0的缓存辅助函数。不因钱包显示的BTC主网/测试网选择而改变ETH密钥，Ethereum交易继续明确绑定chainID。不同BIP39 passphrase会改变主密钥；它与应用的本地解锁密码不是同一概念。

显式导入单个私钥的钱包保留其index0单钥签名语义，不将其伪装成HD钱包。其不存在可用的XAP主密钥派生源。未知/未实现Ethereum签名能力的钱包明确拒绝，不补默认密钥。

从旧开发实现切换后，同一助记词的ETH地址会改变：旧版从BTC付款密钥计算ETH地址，新版使用独立44/60分支。本功能尚未发布，不增加旧路径自动回退或旧余额合并。测试资金由运行器重新生成到新地址；没有操作旧生产资金。

### 宿主签名身份绑定

HostWallet仍保留BTC/SN的P2TR身份，但另行从已经clone并选定子账户的本地钱包固定Ethereum地址。签名前重新检查钱包ID、子账户及固定ETH地址；签名后验证恢复出的sender和完整交易意图，再次检查ETH身份与XAP视图。

不能继续使用BTC公钥推导ETH地址来核对新签名。该旧绑定在第一次回归中真实失败，修改后正常签名通过；签名前或签名后改变ETH地址的测试后端仍返回失败和空签名结果。

## 3. XAP 个人长期根及用途分离

固定HD路径：

```text
m/1019'/0'/i'/0'/0'
```

全部层级硬化。1019是本钱包私有purpose编号，不声称是已注册的BIP。现有1017用于通道，1018用于账户备份包装，均不复用。1019后的第一个0为本派生布局的版本0，不是Bitcoin coin type；i是明确指定的子账户。暂不增加多地址游标、轮换记录、设备随机长期密钥或发现服务。

`InternalWallet.DeriveXAPSeed(i)`返回这个叶子的32字节私钥材料，仅供本地XAP层短暂消费。需要真实私有HD主密钥，拒绝nil、watch-only xpub、单钥导入和索引溢出；不修改当前选中账户，也不读取账户管理或DKVS。

XAP层使用独立HMAC域，派生四种能力：

```text
HMAC-SHA256(
    key  = XAP_HD_seed,
    data = "XAP/wallet/personal-keys/v1\0"
           || Universe[32]
           || role[1]
           || counter_uint32_big_endian
)
```

| role | 用途 | 输出约束 |
|---|---|---|
| 0 | SpendSecret：Note持有人/花费证明 | 非零、规范BN254标量域元素 |
| 1 | NullifierSecret：NF绑定及消费状态核验 | 非零、规范BN254标量域元素 |
| 2 | ViewSecret：接收Note解密 | 非零、规范当前Edwards加密套件子群标量 |
| 3 | SenderRecovery：发送历史恢复 | 非零完整256位PRF输出 |

前三种按目标范围的位长屏蔽高位，再对零或超出范围的候选执行精确拒绝采样，counter从0到255；不用secp256k1私钥直接取模代替不同域的秘密。第四种保持256位，不误当作曲线标量。域、角色编号、路径和字节序均有固定测试向量，不能无版本地更改。

Universe是调用方已固定的XAP协议实例，不由索引器随意返回后就接受。相同Universe在Bitcoin、聪网和Ethereum之间迁移时使用同一套接收能力；不能把SpendChain加入长期密钥派生而导致跨链恢复断裂。不同Universe的四种秘密彼此分离。证明参数指纹/当前区块/节点地址/本地密码不进入KDF，参数升级或切换服务节点不会自动轮换旧Note的密钥。

这只新增钱包密钥来源，不改变OwnerV0、NF算法、Note编码、交易格式、证明关系或旧证明参数。Note随机性、加密随机数和AEAD nonce仍按现有规则生成，不因长期可恢复要求而复用。

### 本地能力与公开描述

`common.XAPKeySource`是可选本地能力，不扩张全部Wallet实现的强制接口，也不增加WASM秘密导出。`xap.DerivePersonalKeys`取得独立HD种子后立即派生并清理种子临时字节，返回仅用于解锁操作期间的PersonalKeys。

PersonalKeys提供Clear；普通fmt/GoString隐藏内容，JSON序列化明确拒绝。清理不保证Go运行时或已启动prover内部的所有副本均被物理擦除；调用者仍负责操作结束、锁定和切换账户时不继续持有秘密。未给网络请求或磁盘记录增加这些字段。

`Recipient()`只返回原有PersonalRecipient公开能力：Universe、Owner、NFBinding、查看公钥；`ReceiveCapability()`返回独立本地扫描能力。未在这一批引入新的地址字符串、BIP322认证或收款描述发现协议；描述须由已有可信渠道提供，不能宣称本轮解决了裸地址到XAP能力的认证问题。

## 4. HD 派生实现的隔离

`wallet/personal_derivation.go`从私有master复制独立扩展密钥后再逐级派生。不能在多个Clone共享的master对象上触发lazy公钥缓存，也不能Zero共享缓存。所有路径临时扩展密钥在结束时清理，返回独立叶子。不静默调整BIP32错误索引。

回归包含12个尚未预热master公钥缓存的Clone并发进行ETH与XAP派生，race通过；不同子账户/用途/Universe/passphrase隔离、恢复一致、清理不损坏master及原选择状态均已验证。

源码集中于：

- sdk/wallet/personal_derivation.go、ethereum.go、xap_derivation.go。
- sdk/common/ethereum.go、xap_keys.go。
- sdk/wallet/xap/personal_keys.go、wallet.go、ethereum_carrier.go。

原wallet.go仅补充派生登记说明，既有BTC/通道/账户管理派生算法没有修改。

## 5. 实际测试及明确边界

### 新密钥和资产恢复：真实证明/Badger/HTTP组件

TestXAPHDRecoveryPrivateMintSplitAndRespend全部使用从公开测试助记词新派生的真实能力：发行/私密铸造4.00+6.00，2入3出分别付到聪网3.00、Ethereum5.00和Bitcoin找零2.00。清除原密钥与钱包侧Note/输入/付款记录后，用全新助记词钱包和明确子账户重新派生，只通过有效HTTP重扫三链接受历史并本地查NF。

三个收款/找零都成功恢复并再次私密花费；发送人从重新派生的SenderRecovery找回原拆分与找零花费；错误BIP39 passphrase无法找到资产。有效账本稳定关闭重开后，最终三份Note恢复，总计10.00。

没有账户管理、DKVS、本地NoteID清单、扫描游标或源节点RPC。这证明已知子账户与已固定实例的冷恢复，不等于自动发现用户曾经使用的全部子账户或PWA恢复交互完成。

这组的证明、账本、HTTP真实，宿主历史是受控组件数据，不称为真实节点HD私密资产测试。

### 真实三链及独立根程序回归

运行目录`/tmp/xap-sdk-btc-sn.aEGcmG`，真实Bitcoin/聪网/Geth完成既有六方向、私密2入3出、全部输出再消费、合并/拆分、失败回执重试/重放拒绝和稳定重开。Ethereum宿主签名实际使用新BIP44/60子账户3的地址。根目录构建的独立xap-indexer两次进程启动/退出均通过，管理器实际BTC122分叉后自动撤销Note/NF，BTC128/稳定122恢复一致。

该现有真实网络套件的XAP Note见证仍使用其公开固定测试能力，不能把它误报为这10个真实网络动作都已改用新的HD私密角色。新HD角色的完整资产生命周期由上一组真实证明组件单独验收。两组分别覆盖协议能力与宿主/部署变更。

### 验收入口与日志

```sh
cd /Users/yingfeng/github/sat20wallet_dev/sdk
sh scripts/xap-keys-check.sh
sh scripts/xap-g19-ethereum-regtest.sh
sh scripts/xap-migration-check.sh
```

定向HD/载体race、原子失败边界、根命令测试/构建、相关vet与完整WASM构建日志：

`sdk/.cache/script-logs/script-1793451173167-d8634979-761b-4bb1-8cb3-ab3bc7a74456.log`，`XAP_KEYS_CHECK_EXIT=0`。

真实三链日志：

`sdk/.cache/script-logs/script-1793451437363-a22850e1-9f9e-44ea-b973-0f3c183511c9.log`，包含两个真实服务进程、REAL_CONTINUOUS_MANAGER_PASS和G19_REAL_ETHEREUM_EXIT=0。

完整迁移XAP子包race回归已完成（426.598秒），集中三链原始模块/读端race、相关vet和原BTC/SN宿主编译通过。日志`sdk/.cache/script-logs/script-1793451950251-e87b3add-fece-4b67-a1b0-0cd559a26188.log`最终为`XAP_MIGRATION_CHECK_EXIT=0`。工具等待曾超时，随后只读取同一轮完整日志确认结束，没有重复启动。该范围不是整个钱包所有业务测试；原宿主项只是编译。完整WASM生成至独占/tmp（52,383,946字节），没有覆盖原钱包或PWA产物；它不代表浏览器内ZK证明性能或XAP界面已验收。macOS仍有原有LC_DYSYMTAB链接器警告。

## 6. 标准依据与后续

Ethereum HD层次参考BIP32/BIP44，coin type60参考SLIP0044；默认逐地址索引选择与go-ethereum账户路径迭代器相符。XAP1019分支是本项目自己的固定路径，不声称是Lightning或Bitcoin标准的规定。

参考：

- https://bips.dev/32/
- https://bips.dev/44/
- https://github.com/satoshilabs/slips/blob/master/slip-0044.md
- https://github.com/ethereum/go-ethereum/blob/master/accounts/hd.go

尚需推进统一费用/广播/发送状态、认证个人收款描述、子账户发现/恢复交互、WASM导出/PWA操作及浏览器证明性能；生产来源认证和参数安全验收仍未完成。Geth --dev与聪网pre-POS-v2开发结果不等于主网最终性。

没有提交、推送、生产部署、MCP修改或改动旧证明参数；用户持有的密钥和生产数据未操作。个人系统完成后优先合约，再多签。
