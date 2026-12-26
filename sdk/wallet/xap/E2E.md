# XAP SDK 验收入口

## 独立三链和桌面 PWA

从 `sat20wallet_dev/sdk` 运行，使用本机 Bitcoin Core、Geth、桌面 Chrome、PWA 的现有 Node 依赖以及支持 Go 插件的工具链。L1 Indexer、聪网主程序和矿工钱包插件、XAP Indexer 由脚本构建。两种索引器各用独立 Badger 数据目录。聪网及其插件构建不带 badger 标签。首次构建插件需要单独编译其依赖。

| 命令 | 用途 |
|---|---|
| `bash scripts/wasmprover/check.sh stack` | 独立进程。两只浏览器钱包在 BTC 恢复、支付 M/F，发行管理 T，并在本地 Geth 完成原生 ETH 支付、回执、余额和重开核对 |
| `bash scripts/wasmprover/check.sh stack serve` | 在前台启动独立开发会话，访问 `http://127.0.0.1:4179/`。终端输入 `status` 查询三链高度和就绪状态，`btc` 生成一个 BTC 区块，`eth` 在没有待处理交易时用零值标记生成一个 Geth 开发块，`native` 请求聪网节点生成一个区块，`quit` 正常退出并清理 |
| `bash scripts/wasmprover/check.sh pwa` | 本地 Core 的费用前序由 L1 列表夹具提供，XAP 服务与聪网 PoS 运行在测试进程。检查 M/F 付款、聪网 T→M、M 挂单撤单、AMM 注资和 C 买卖及 M 撤资、BTC 跨出后重开钱包找回待登记项并登记一次 |
| `bash scripts/wasmprover/check.sh testnet` | 编译测试网专用 PWA，Chrome 仅访问本机静态站。检查新钱包与重开、三链页面、断网拒付及 Sepolia 收款地址。无公共节点、广播或真实测试网结算 |
| `bash scripts/xap-plan-chain-e2e.sh PlanTestnet` | 单独选择测试网构建，用临时 HD 钱包签一笔聪网 T，将两个不同输出分别转为 BTC Testnet4 和 ETH Sepolia 的 F。验证原件、证明、费用和网络隔离，不发到节点 |
| `bash scripts/xap-plan-chain-e2e.sh PlanMarket` | SDK、交易池、PoS 出块、合约执行器和 XAP 账本联合验收。测试使用一套通用参数，固定布局列表为空 |

`PlanTestnet` 使用钱包自己的依赖图。整包 regtest 夹具同时导入聪网 EVM 和以太坊索引器，它们需要不同的 Geth 版本。因此测试网只编译钱包的具名集成用例，索引器在独立工作区核对。固定起点和第一个前序仅为内存夹具。正式高度、已接纳区块和跨链到账均需目标网络另行验证。

完整 SDK 业务验收运行 `bash scripts/xap-plan-chain-e2e.sh`。其中 `PlanExport`、`PlanRoundTrip` 和 `PlanNativeF` 还会从节点原始区块及花费记录重新建立公开 UTXO 索引，比较实际链尖与未花资产前序。市场组以节点内部索引为模板提供托管前序，逐次与已收录交易的输出交叉核对。

完整环境独占本机回环端口 30143、18545、18088 和 4179。不要与 `PlanProcesses` 或其他同端口开发实例同时运行。仅使用临时测试钱包。每次启动独立的链、参数和钱包实例，退出后不保留资产。手动会话不向浏览器导出节点的 RPC 凭据，也不会自动向新建钱包发放资产。长期保留同一开发账本时使用 [独立服务的启动顺序](../../../../xap-indexer/README.md)。

regtest 的 L1 Vintage 截止于第 1 块。自动流程使用第 3 块的成熟补贴，保留首尾稀有聪，在第 121 块从真实 L1 的 `::` 列表核对两个各 100,000 聪的费用输出。此前使用第 1,001 块的资金样本仅作历史对照。新旧样本都保留 100 块成熟要求、L1 分类和 XAP 物理前序排除检查。

自动流程和手动会话均等待节点启动矿工插件后暂停定时出块。单节点可用 regtest RPC 生成第 1 至 31 块。第 32 块起进入 PoS v2，需多矿工环境，本脚本不模拟多矿工。

自动流程验证 M、F 各两笔收入、支付和找零，跨钱包验证单笔 M 收入，再由付款钱包部署 BTC T、铸造 100、销毁 20。检查每次只有一份原件、费用只扣一次。推进 ETH 和聪网，核对聪网区块承诺的两条外链高度。保持三链运行，重启 XAP 服务，再从同一磁盘恢复，比较三链高度和哈希、余额、前序和收付记录。独立空库重放和换支由 SDK 对应用例覆盖。

### 2026-12-26 三链钱包和公开市场复验

| 范围 | 结果和边界 |
|---|---|
| 测试网构建 | Chrome 159 在离线环境核对 Testnet4、聪网测试网、Sepolia 三链页面、收款、断网拒付和重开。独立索引器通过测试网启动与 Sepolia 同步就绪检查 |
| 测试网签名 | `PlanTestnet` 在内存中提供首笔 T 前序。一入两出签名原件 271 字节，网络费 20 GAS。钱包分别使用这两个输出签署转往 Testnet4 和 Sepolia 的 F 付款，聪网签名原件各 525 字节，已含 128 字节证明。错用 regtest 身份或互换目标链槽位均拒绝。没有公共网络收录 |
| 独立进程 | `stack` 浏览器用例耗时 133.59 秒，验证两只钱包。BTC 的 M、F 签名原件分别为 1,246、914 字节，其中 XAP 新增 784、752 字节，均含证明 128 字节。另完成 T 部署、铸造和销毁，原生 ETH 转出 0.125 ETH，实际用气 21,000。重启 XAP 服务后恢复到 BTC 137、ETH 4、聪网 1 |
| 桌面 PWA 与进程内聪网 | `pwa` 浏览器用例耗时 180.01 秒。从 T 转入 M 2,000，挂卖 800 后撤单，投入 300 和 30,000 聪，买入 C 18 再卖 1。撤资收到 M 282。最终 M 1,982、C 17 和合约托管的 1 个最小单位合计 2,000。重开钱包找回 BTC 第 147 块原件的第 0 项，提交一次登记，聪网第 44 块确认 25 T GAS |
| 市场结算与重放 | `PlanMarket` 将 C 卖单 1,000 与 M 买单 400 成交，余下 600 按原授权撤回。另验报价失效、滑点退款、T/C/M 共池及退出。关池前的 144 个最小单位中，LP 按 M 收到 143，剩余 1 按模板规则支付给 bootstrap 地址。托管归零，合计仍为 400。关闭限价簿时另有 1,200 挂单，按 C 退回。第二个节点和索引器从原件重放 |

独立进程组中，两笔 BTC 支付各有 5 次业务查询、1 次参数下载和 1 次广播。桌面 Chrome 生成 M、F 证明分别用时 1.483、1.459 秒，点击确认到页面出现交易 ID 分别为 2.814、2.752 秒。后者含证明生成，尚未等待出块。这是一轮本机测量，不能据此推断其他设备或公网耗时。

12 月 26 日 13:40 至 15:12 UTC，在同一份工作树从头运行 `bash scripts/xap-plan-chain-e2e.sh`。五组依次通过 11/11、10/10、6/6、7/7、10/10。44 个顶层用例各通过一次，按末级用例计 49/49。没有失败、跳过或缺失，退出码为 0。SDK 与聪网构建均未启用 Badger 标签，独立索引器使用 Badger。单列的 `BTCRegtestBoundaries`、`UniversalDefault` 不在默认组内，本轮未跑。

按本文模块和接口清单独立复验，xaplib 协议组 23/23，聪网 XAP 登记编解码 3/3，Indexer 的 ETH 原始证据和重放接口 7/7。三组均未跳过用例。

通用参数组在不列举输入输出组合的情况下，仅用验证材料重开，覆盖宽 C、原生 F、多输入和混合付款。另在聪网高度 46、41、86 重建公开索引，分别核对 17、5、25 个资产输出，剩余可花前序为 3、2、5 个。测试网钱包、索引器和聪网构建分别核对，未启动公共测试网交易或多矿工投票。

#### 交易原件与 XAP 增量

以下为本轮 SDK 样本，单位为字节。每行的宿主与 XAP 两项相加等于完整原件。证明已计入 XAP 增量。ETH 的 XAP 增量还包括宿主编码长度变化。各行的收付数量和业务不同，仅说明开销来源。

| 交易 | 宿主 | XAP 增量 | 其中证明 | 完整原件 |
|---|---:|---:|---:|---:|
| BTC T 单资产转账，两笔收入合并后再付大小相同 | 205 | 32 | 0 | 237 |
| BTC T 单项跨到 ETH | 162 | 54 | 0 | 216 |
| BTC 混合 T、F 付款，M 收款和 F 找零 | 205 | 798 | 128 | 1,003 |
| ETH F 输入，分别付给 F、F、M、T | 113 | 947 | 128 | 1,060 |
| ETH 两个 C 资产分别本链自付、跨出到 BTC F | 113 | 611 | 256 | 724 |

最后一笔用两个不同 ticker。改成从同一笔的 C 自付补足后续扣款时，钱包已拒绝。数据取自 [T 账单](account_plan_statement_test.go)、[跨出](account_plan_export_test.go)和[组合付款](account_basket_full_test.go)。

### 2026-12-26 桌面实测（较早一轮）

`stack` 使用独立进程和真实 L1 普通聪接口。两只 Chrome 钱包分别完成两笔收入恢复、支付、找零和收方恢复。第 121 块两笔费用输出由 L1 确认，备款含收录用时约 0.85 秒。每笔付款各有 5 次业务查询、1 次证明参数下载和 1 次广播。下表是一次本机实测，签名原件包括宿主交易。证明包含在 XAP 增量内。此轮链上发送使用 BTC，ETH 与聪网参与独立服务的状态核对。

| 付款 | 收录高度 | 完整签名原件 | XAP 增量 | 其中证明 | T GAS 费用 | 浏览器生成证明 |
|---|---:|---:|---:|---:|---:|---:|
| M | 122 | 1,246 B | 784 B | 128 B | 150 | 1.319 秒 |
| F | 123 | 914 B | 752 B | 128 B | 300 | 1.649 秒 |

第二只钱包核验了第一只钱包选中的 40 GAS 收入。T 的部署、铸造和销毁分别扣 10,000、105、10 GAS。独立 XAP 服务重启后，在第 137 块核实已发行 100、累计销毁 20、可花 80，浏览器重载后再次核对 T、M、F。测试驱动用时 175.14 秒，不含前置编译和参数准备。终态通过，退出码 0。

增加三链同时推进的检查后，手动会话从 BTC 115、ETH 1、聪网 0 推进到 117、3、3，三次聪网出块均核对了父块、收录哈希和 coinbase 中的外链高度。自动流程用另一套新账本复验，独立服务重开前三链高度分别为 137、2、1，重开后高度及区块哈希逐一相同。M、F 的交易大小和费用与上表相同，本轮浏览器生成证明分别用时 1.312 秒和 1.445 秒。自动用例耗时 163.71 秒，手动和自动流程退出码均为 0。不同轮次耗时有波动。

同日运行 `bash scripts/xap-plan-chain-e2e.sh`，默认五组依次通过 11/11、10/10、6/6、7/7、9/9。43 个顶层用例各通过一次，未失败、跳过或缺失，退出码 0。模块和接口另通过 xaplib 23 项、聪网 wire 3 项、Indexer ETH 7 项。单独指定的 `BTCRegtestBoundaries` 和 `UniversalDefault` 未列入本次回归。SDK 套件在 L1 修改 Vintage 截止高度前启动。新高度由独立 L1 查询和上面的完整三链流程验证。

## 本地功能验收记录

本轮冻结功能，仅在一次性开发实例验收。钱包沿用 B 组发送范围，同一私密模式与 T 可以组合。Indexer 独立验算协议允许的收付。工作量预算、宿主容量、费用、逐资产守恒、授权和跨链单资产规则仍生效。下列记录覆盖实际样本，不声称穷举所有合法排列。

| 项目 | 本轮证据 |
| --- | --- |
| 混合付款与跨链找零 | `BasketFull CrossC PlanNativeC PlanNativeF` 定向复验 4/4。每个测试进程使用 350,000 工作量预算、短 C 宽度 2 和一套通用转账参数，未登记任何布局。BTC、ETH、聪网均核对前序、找零、授权、费用及重放 |
| 聪网交错顺序 | [PlanNativeOrder](account_plan_native_order_test.go) 独立复验通过。输入 T、F、C、F，输出 F、M、T、F、T。普通签名位于输入 0 和 2，共享见证位于输入 1。收款组 0、1、2 对应输出 0、1、3。交换签名、移动证明、调换收款、改动找零均被拒绝。有效原件 1,357 字节，1,600 GAS 中收款 1,235、费用 365。重开后逆序合并两个 F 到 T 得 505 GAS，M 转 T 得 56 GAS，再次重开后旧私密收款均已花 |
| 默认参数 | [UniversalDefault](account_universal_test.go) 定向执行 4/4，耗时 3,801.60 秒，含参数生成。单独执行 `bash scripts/xap-plan-chain-e2e.sh UniversalDefault`。普通回归的 `Universal` 使用较小预算 |
| 独立进程 | [PlanProcesses](account_plan_processes_test.go) 定向执行通过。使用真实 Bitcoin Core regtest、Geth dev、独立聪网 ffldb 归档子进程及 `xap-indexer/cmd/plan`。两次停机重启覆盖 Geth 不可用时暂停发布、BTC 116 撤销、117 重收，收方 7 GAS，费用仅计 15 GAS。聪网子进程运行真实区块链、交易池与本地归档接口，未启动含 STP 和 L1 服务的完整节点程序 |

### 参数与恢复

[通用参数](account_universal_test.go)固定 `Bytes=64000`、`CWidth=3`、`Widths=0`、`Universal=true`，`Semi`、`Account`、`Native`、`Exits`、`Moves` 均为空。钱包加载后，删除临时目录中的六份证明包。节点和 Indexer 从清单及验证钥恢复。移除一份验证钥后重新加载按预期失败。默认预算指字节和工作量预算。测试主动关闭所有可选固定布局。

| 工作量 | 六份离线证明包合计 | 验证钥合计 | 通用转账单包 |
| ---: | ---: | ---: | ---: |
| 250,000 | 289,583,950 | 118,280 | 234,965,701 |
| 4,000,000 | 1,365,657,236 | 543,080 | 1,198,680,887 |

表内单位为字节，未含清单。默认预算下，四个短 C 包依次为 C→C 3,424,925、T→C 2,253,465、C→T 1,014,575、通用 C 10,063,457，宽前序 C 为 150,219,927。通用转账和宽前序 C 均超过 [PWA](../../../pwa/components/wallet/XAPPrivateSend.vue) 和 [WASM](../../wasm/xap_private_dev.go) 的单包 64 MiB 上限。以上为本地 Go 验收，未对浏览器可用性、内存峰值或用户等待时间作通过判断。

| 子组 | 验收记录 |
| --- | --- |
| WideC | 真实 F 前序包含 GAS、xapbirch、xapcedar、xapelm。把 12 枚 xapcedar 转入 C，另外三项随 F 找零恢复。两档预算的完整签名原件分别为 767 和 768 字节。重开并从空库重放后逐项核对 |
| NativeF | 双资产 T 有 1,000 GAS 和 25 枚 xapbirch。转成 F，拆成一项单资产和一项双资产，按原始输出序号 1、0 合并到 T。三笔费用分别为 60、200、205 GAS，签名原件分别为 553、753、371 字节。第 36 块重开后两项合计 740 GAS，合并后 535 GAS，25 枚 xapbirch 全额保留 |
| MultiInput | 复用 [BasketBTC](account_basket_regtest_test.go)。拆分、合付、换支、重导、空库重放。BTC 第 146 和 147 块的收入在聪网第 34 块登记，ETH 第 258 块末到账，第 259 块合并花费，扣费 105 T GAS。BTC 第 129 块样本的宿主部分 248 字节，XAP 新增输出 794 字节，含证明 128 字节，完整签名原件 1,042 字节 |
| Mixed | 复用 [BasketDebit](account_basket_debit_test.go)。BTC C→F、ETH C→M、ETH M→T、BTC F 分付 T、跨出 C、本地 M 和 F 找零。换支后撤回 70 GAS 费用再按原件收录。聪网登记 27 GAS，成熟后转回 T，扣 25 GAS 余 2 GAS。重开并核对两条外链和聪网余额 |

### 执行与范围

首次运行四个组合流程时，旧测试要求 B 组钱包直接发起跨私密模式付款，四项均在签名前返回 `ErrUnsupported`。复验分两步。[外链](basket_protocol_test.go)和[聪网](native_protocol_test.go)测试先断言普通 SDK 拒签，再以包内构造器生成实际协议原件。[交错原件](native_order_test.go)直接用协议构造接口，从真实前序取得各项。接收、签名、扣费、验证、提交和恢复沿用现有实现。未改变 SDK 公开发送范围。

2026-12-21 02:32 至 05:49（北京时间），在 `sat20wallet_dev/sdk` 无参数执行 `bash scripts/xap-plan-chain-e2e.sh`。本地运行标识 `7VvzIaaQ`。五组分别通过 11/11、10/10、6/6、7/7、9/9。共 43 个顶层用例各通过一次，失败、跳过和缺失均为 0，退出码 0。用例耗时相加 11,772.54 秒。此前的 42 项整轮与单独的默认预算验收分开记录，均不累加到本轮。

运行前后四仓工作树中 Go 源码及模块文件（钱包仓只计 SDK）的摘要均为 `1599c66be3d5c791`，脚本摘要 `36256286f6283077`，临时模块生成器摘要 `f9fb4e4d06f00ab4`。基线为 xaplib `40500b7`、xap-indexer `a090f44`、satoshinet_dev `babd77a`、sat20wallet_dev `6e195ab1`。临时服务已退出，运行目录已清理。

独立的[模块及接口检查](#模块和接口检查)命中 33/33，xaplib 23 项、聪网编码 3 项、Indexer ETH 证据 7 项。四仓开发构建和 xaplib、聪网、钱包 SDK 普通构建的相关包已通过。本轮使用本地未提交工作树，未部署或接入公网。

### 其他覆盖边界

以下列为后续专项检查。当前结果不包含 PWA 实机签名、全套常驻节点运维、预算极限、每种错包和全部 D3 多项找零排列。

- 在协议和 Indexer 接口核对多付款人 T、C 合付与 M、F 混合原件，包含仅账户收款、同一实际输入授权两种余额、非首输入授权 C、最后输入付费和 ETH 单一 from。对照错误前序、付款项顺序、整笔拒绝及费用。
- 交错顺序已有上述实测。独立 GAS 恰好付清、余额退回、普通前序转 F 时用聪补费等分支仍须按具体场景核对。
- 冷启动后重新查询同一笔原件，按物理序号恢复并再花。覆盖 C 或 M 与 F 合付且仅产生 T 收款的情况，重导后已花项必须从余额消失，历史仍保留一笔交易，手续费只计一次。
- 聪网接口核对四种 D3 收款、不同来源和多项本地找零。确认公开净本金、同一资产的私密补足、输出序号、原始授权和登记位置。核对每项公开或私密找零可独立恢复再花，跨出项不可本地花费。
- 复用同一清单覆盖单输入拆分找零。例如一个 M 篮子有 100 A 和 20 B，第 0 项跨出 30 A，第 1、2 项在本链分别找回 70 A 和 20 B。将第 2 项改为第二个外链目标时应拒绝整笔。另核对多个同脚本、同 ticker、同查看密钥的 C 前序在只有一项找零时仍走原有路径。
- E2E 仅挑完整业务流程。用新清单做本地签名、收录、跨链、冷启动、换支和重导再花。协议层构造钱包发送范围外的原件，接收端走原有钱包入口。按通过、失败、未跑分别记录。

2026-12-18 的 40/40 属于[历史执行记录](#集中验收记录)。本轮覆盖以本文开头的实际用例为准。

### 本轮白皮书对照与验收分工

以下为本地开发构建的代码入口和待验结果。沿用[白皮书功能审核](#白皮书功能审核)中的发行、守恒、重放和收费样本，完整业务流程从真实钱包入口发起。每次登记只处理一个原始收款项中的一种资产。

| 范围 | 实现入口 | 集中验收时核对 |
|---|---|---|
| §1、§2、§7，A01–A06、H04、G05 | [实例清单](../../../../xaplib/indexapi/account_hosts_dev.go)、[实例启动](../../../../xap-indexer/indexer/plan_recovery.go)、[钱包读取](plan_source.go) | 模块与接口核对三链各自激活前一块及起点、纯 T 与带证明实例的创世块绑定。只换 ETH 创世块时实例标识须变化，错配的重开和钱包首份响应须被拒绝。无独立费率或 C 激活高度 |
| §3、§4，U01、M01–M07、C01、F01、P01–P03、W01 | [钱包恢复](../xap_plan_restore.go)、[路由](../xap_plan_routes.go)、[聪网费用](../xap_private_native.go) | 用接口覆盖模式组合、缺少布局、找零、锁定和视图失效。选一条完整流程核对重新导入、混合付费、组合篮子及收款再花。分别记录 SDK、WASM 和浏览器结果 |
| §5.1–5.2，X01–X05、H05 | [源端进度](bitcoin_plan_progress.go)、[登记](native_plan_anchor.go)、[钱包回执](../xap_plan_eth_send.go)、[PWA](../../../pwa/components/wallet/XAPAssets.vue) | BTC、ETH 来源各做一次确认后提前提交。聪网下一块未启用时不可登记。入池后刷新不重复提交，深度不足不得入块，达到 6 或 128 个后续块时按实际承诺选块。用原付款 TxID 查询掉池重提、丢回包和目标再花，源端只扣一次 |
| §5.3–5.4，R01–R10、D01、W02 | [独立进程视图](../../../../xap-indexer/indexer/plan_link.go)、[节点读取](../../../../satoshinet_dev/xaplocal/facts.go)、[发布](../../../../xap-indexer/indexer/plan_publish.go) | 真实分进程核对外链停滞、断开、恢复和换支。不能用缓存续期出块。较晚的 ETH 铸造待核时仍可导入已核实来源的历史块。重开后比较原分支、替换分支和空库结果 |
| §6，G01–G04、H06 | [费率](../../../../xaplib/amount/)、[聪网付款](../../../../satoshinet_dev/blockchain/plan_payment.go)、[历史费用](../../../../xap-indexer/indexer/plan_service.go) | 费率、成熟区间和单项拒绝用模块或接口验。业务流程核对成功与失败的实际费用、矿工实收、费用池余额、提现和重放 |

以下列出原验收设计中的细分边界。完整流程已验证的部分见本页开头，未逐项记录的变体不计入通过数。

- 接口核对 BTC 已选 M 前序的聪刚好付清、需要补足和找零三种情况，区分独立 C 与篮子 C 的真实输出。聪网用仅登记带 GAS 输入布局的清单核对本金和费用各计一次。
- 复用 BasketDebit 的双资产 C 扣款、M 再花和 F 分付，另取 BasketFull 的 T、F 合付与 T、M、F 合入 F，使用独立实例清单加载。核对本链 T 在前、唯一跨出 C 在第 1 项时从原件恢复正确序号，掉池后只重提该登记。多跨出项仅按显式序号操作。
- 相同目录重开时分别让 BTC、ETH 晚于索引器就绪，核对等待、身份复核和恢复发布。换支覆盖激活父块相同、父块替换、旧块头缺失、实际深度 D 和 D+1。比较中途重开与空库重放的扣款、到账、已花状态及费用。

## 2026-12-16 版指令、计费、外链 C 账户及三链 M、F 篮子

先看[功能审核](#白皮书功能审核)，分别执行[模块和接口检查](#模块和接口检查)与[完整业务流程](#新版集中验收范围)。以下命令在 `sat20wallet_dev/sdk` 运行。无参数执行五组业务流程，定向复验传去掉 `TestAccount` 的精确名称。

```sh
bash scripts/xap-plan-chain-e2e.sh
bash scripts/xap-plan-chain-e2e.sh PlanRune BasketMint
```

在 `sat20wallet_dev/sdk` 运行下列定向组。使用一次性 Bitcoin Core regtest、Geth dev 和聪网开发节点。本地三链夹具从 BTC 102、ETH 1、聪网 1 启用 XAP。构建标签 `xap_rules_20261216` 选用四档费表。费率、C 模式部署和证明参数没有独立切换高度。其他网络须另行指定各链起点。

```sh
bash scripts/xap-plan-chain-e2e.sh Cross CrossC PlanExport PlanFeeDraft \
  PlanNativeBasket PlanNativeSplit PlanNativeC PlanNativeF PlanNativeM PlanNativeJoin \
  PlanNativeMFees BasketMint BasketBTC BasketETH BasketNative BasketFull
```

- `TestAccountCross` 核对费率绑定以及 BTC 同一份签名原件从第 115 块换支至第 116 块后最低费仍为 1,015 GAS、只扣一次，以及 ETH 混合收款。第 0 项本地入账，只有 1、2 可登记。核对来源、收费、供应和空库重放。
- `TestAccountCrossC` 在同一开发实例启用外链 C 和原生 M、F 参数。BTC、ETH 的 C 各向对方的 T 和聪网 T 付款。BTC 第 117 块从 C 支付本链自身 1 GAS 和 ETH T 6,100 GAS，最低费 1,035 GAS。第 118 块从 C 支付本链自身 1 GAS 和同一 ETH C 的两笔 250、350 GAS，最低费 2,050 GAS。核对各项扣款先于自身收款。合计本金超出可用额 1 GAS 或费用少付 1 GAS 均拒签。第 119 块再从 C 向聪网 T 付款。第 120 块另发 300 GAS 的 T→C。按每页一项查询，先登记末笔，再按第 2、1 项的顺序登记前笔。本链第 0 项不能登记。恢复 ETH C 应得到 900 GAS。

  ETH C 余额为 600 GAS 时，同笔向本链自身付 101、向 BTC C 付 500 应拒绝构造。改为本链自身 1、BTC C 500 后可以付款。下一笔用余下的 100 向聪网 T 支付。随后从 T 分别向 BTC C、聪网 C 支付 350、80 GAS，最低费 2,030 GAS。核对两笔登记共用原件，单独生效。BTC C 另向同一聪网 C 收款人转入 65 GAS。以上十一项跨出分别登记。核对未成熟拒签和两笔原生 C 的恢复。先检查直接从登记的 C 扣费转 F。65 GAS 不足 70 GAS 应拒签。80 GAS 应签出一入一出、扣费 70 GAS 的原件。只做签名预检，释放本地占用。实际收录时，65 GAS 从登记直接转 T，80 GAS 从 ETH 登记原额转 F。此后再提交旧原件应在 SDK 内被拒绝。独立 T GAS 分别支付转换费用 85、拆分费用 215。原额拆成同一钱包的 30 和 50 两笔 F，按页恢复。无独立费用时这 80 GAS 不足合并手续费。加入 T GAS 后向另一钱包支付 20，自己找回 60。再由两人分别出资 20 和 10，合付 30，第二人找回 50。两次都只扣 T GAS 各 315，检查三个前序一起消费、双标记与 T 签名、原脚本退回余量、约定不一致拒签。先消费新 F 输出 1，再消费输出 0。两笔均转 C 再转 T，分别核对 125 和 25 GAS 费用。重放后预期 4 个 C 和 7 个 F 均已花，T 收款及找零合计 1,795 GAS，矿工累计 1,280 GAS，隐私净流量 −65 GAS。重开后，用 1,725 GAS 的 T 找零创建一个 F，再拆成 125 和 1,340 两个 F。重复引用和超额支付 1,166 都应被拒绝。按输出 1、0 的顺序合并，向本人和另一钱包分别明确支付 955、210 GAS，费用 300 GAS，恰好用完。第二项多填 1 GAS 时须拒签。核对双方只能恢复各自的收款和对应序号。两个本地钱包分别用 210、955 支付 100、150，最后一个输入另付 350 GAS，两人分别找回 110、455。仅用两笔找零联合支付 140，收 300 GAS，保留 125 找零。核对不同约定、错误钱包、个别出资不足和费用付款人不足均拒签。同为两入两出时，完整原件预期比同一持有人的原件多 32 字节，核对真实签名长度。原有 250 不受影响，再连续两次合并，每笔收费 250。预期全部旧项已花，仅余 15 GAS 的 F，T 收款合计 70 GAS，矿工累计 2,990 GAS，隐私净流量 −50 GAS。再从 BTC C 登记 55 GAS，消费这一项和先前的 T、C、M、F 输出，分十笔转入外链 C、两笔转入 ETH F。每笔只转一种资产。5 GAS 的 T 和 M 前序请求转 6 均应拒签。登记 C 先签一笔部分转 ETH F 的原件，核对 C 找零和单份证明后释放占用。实际付款时，BTC C 按顺序接收本地 C 的 2 和 3、T 的 2 和 3、F 的 4 和 11。登记 C 依次转 ETH C 2、ETH F 1、ETH C 52。M 依次转 ETH F 1、ETH C 2、ETH C 2。每次从钱包恢复同模式找零后再花。检查原持有人重导找回 11 GAS 的 F 并再次支付，另一持有人不能认领这笔找零。按原件核对每笔零费用、未花状态、重复提交和收款授权。两链分别前进到 E，预期 BTC C 从 680 到 705，ETH C 从 0 到 58。另一钱包在 E 前查不到两笔 ETH F，在 E 逐项核对来源和合计 2 GAS，在 E+1 核对可花余额。只有 T 的 2 和 3 进入公开在途，重放后找零应保持已花。核对分页、跟随节点与冷重放，再于各自的 E+1 把两笔余额全部转回 T，各付 25 GAS。按收款地址查找待登记项，并验证 T 和 C 不能互用续页游标。核对源端承诺、费用、在途、目标 E 块末入账、E+1 消费、分页重导、跟随节点和空库重建。只运行 C 账户相关组时用 `bash scripts/xap-plan-chain-e2e.sh BasketMint CrossC`。
- `TestAccountCrossC` 继续使用一笔成熟的聪网 C 登记。500 GAS 中先尝试支付 421 GAS 加 80 GAS 费用，应在签名前拒绝。再依次从 C、T、M 向另一钱包的 F 支付 10、20、30 GAS。每次找零继续支付或转换，收方分页重导三项 F。主节点与跟随节点均应得到 60 F GAS、55 T GAS 和 385 GAS 的本链矿工奖励增量。供应应保持不变。
- `TestAccountCrossC` 还覆盖 BTC 和 ETH 分别从 C 转入聪网 F、M。BTC 同笔按顺序给本链 C、聪网 F、本链 F、两项本链 M、ETH T、ETH M 和聪网 M 付款，预期最低费 4,235 T GAS。先登记第 5 项再登记第 1 项。重导后本链 F 仍持有 `P:2` 的 17 GAS。第 3 和第 4 项共用一份收款授权，分别按 `H:1`、`H:2` 恢复 13、16 GAS。ETH 从 C 转入聪网 F，同笔另付两项本链 M、BTC M 和聪网 M，最低费 3,170 T GAS。本链分别按 `P:1`、`P:2` 恢复 5、10 GAS。检查各自一次扣费、登记未重复写入承诺与密文、主节点和跟随节点各恢复两笔、其他钱包不认领、成熟后分别付款与已花费状态。分别按 BTC 第 7 项、ETH 第 4 项登记聪网 M，检查登记输出未重复写入查看公钥、承诺、临时公钥和密文。两节点从各自的 `R:0` 恢复 79、83 GAS，按 M→T 各实收 55 GAS，复核两项都已花费。按地址查找 BTC 第 6 项和 ETH 第 3 项的异链 M，分别登记。核对 E 块末收到的 19 和 23 GAS 尚未成熟，在各自 E+1 块转回 C。
- 同一场景继续验证多篮子合付。ETH 重复选取同一 M 时须拒绝草稿，随后从跨链 M 付 19、本链 M 付 1、T 付 2，扣一次 165 T GAS。C 余额为 22，M 找零 4 的序号为 3，再花后 C 余额为 26。BTC C 保留上笔自己收到的 1 GAS，随后从实际 M 输出付 20，另从 T 付 2，扣一次 105 T GAS，C 余额为 23。M 找回 3，逻辑序号为 2，实际输出为 `H:1`。
- BTC 同笔从 F 付 10、两个 M 各付 1 和 4 给 C，再从 C 付 7 给 T，扣一次 355 T GAS。F 找回 7，按 `P:4` 恢复。M 找回 2 和 9，逻辑序号为 5、6，实际引用为 `H:1`、`H:2`。再次按 M、F、M 的顺序转回 C，两笔 M 的实际输入顺序与上次相反，扣一次 230 T GAS。两个节点重导后 BTC 的 C 均为 49，未选中的 BTC M 和 ETH M 保持可用。两条链的宿主大小、XAP 增量分别记录。
- 待补的接口验收项是 BTC 多项转 C 的付款人不一致。使用签名均有效的本地输入，核对费用成立后仅扣一次，不发布任何 C 增量、找零或登记，宿主已消费的 BTC 输出按实际链上状态处理。费用授权不成立时不扣费。
- 接着从这 49 GAS 中向聪网 C 转 19。登记成熟后向另一持有人转出 7 到 ETH M，原生输出 1 应找回 12 C。再用该输出转 5 到 ETH M。两笔独立转出免收费用。再从 24 GAS 的原生 T 前序给同一收方付 4，找回 20 T。只有 4 计入公开在途，目标入账时转为 ETH 的 `NetToM`。跟随节点和出块节点均应恢复 7 C，收方在同一 E 块末得到 7、5 和 4 三项 M，E+1 起可花。
- 继续用原生 C 找零 7 GAS，先向 ETH 的 T 账户转 2，再整额转出剩余的 5。按地址只在 T 收款记录中核对这两笔，原生私密净流量应减少 7。E 之前查在途，E 块末查到账，跟随节点重放验证收款和已花找零。
- `TestAccountPlanExport` 覆盖 BTC 本地与跨链分项、相同目标的两项跨出、手续费少一个最小单位、业务失败只扣费用、真实换支、登记和到账。每次登记只接受一个资产条目。同一原始序号包含两种资产时，整笔业务不生效，已满足条件的费用保留。
  - [混合篮子部分跨出](account_plan_basket_test.go)接在该场景末尾。从第 36 块的 50 枚代币和 10 GAS 中先向 ETH 转 30 枚，再从第 1 项找零转出余下的 20 枚，两笔独立转出都免费。检查拒签改给第三方的找零，保留 10 GAS 和另一份未选中的 5 GAS、20 枚代币。跟随节点和冷重放均须在 ETH 第 516 块末恢复两份合计 50 枚的收入。
- `TestAccountPlanFeeDraft` 核对 BTC 来源费用按区间两次提现、已提截止点防重和换支后停止发布。ETH 来源提现由 `TestAccountPlanExport` 覆盖。
- `TestAccountPlanNativeC` 从两笔单资产登记开始。核对 T→C、C 付款与 C 找零、C→M、M 付款到 C 并保留 M 找零、C→T。再将 4 T 拆成 1 C、1 M 和 2 M 找零，倒序选择后两个 M 转成 3 T，用 3 T、1 C 和原有 11 M 一次付出 15 M。新增三笔预期分别用 85、120、120 GAS。全程预期矿工实收 615 GAS、付款人保留 35 T GAS，收方持有 10 C 和 15 M。覆盖同一锁定脚本同时收到 C 和 M、查看恢复、已花重提、矿工实收和独立节点重放。只验原生收付时使用 `bash scripts/xap-plan-chain-e2e.sh PlanNativeC PlanNativeF PlanNativeBasket PlanNativeSplit BasketNative`。
- `TestAccountPlanNativeF` 在一条流程中先合并两笔单资产登记，经过 T→F、一个 F 输入分付两人、第二人整篮再付、第一人收款转 T、独立 T GAS 付费的 F 原额再付、F→M→F→T。分付时从 2,195 GAS 和 25 个 `xapbirch` 中支付 200 GAS 和 10 个给第一人、1,795 GAS 和 15 个给第二人，扣费 200 GAS。第二项少列 1 个时应拒签。第二人用独立查看能力识别输出 1，按指定金额再付 1,645 GAS 和 15 个，费用 150 GAS，无找零。检查查看恢复、无关收款人、先花第 1 项再花第 0 项、重复提交、实际矿工费与独立节点重放。M 和 F 双资产篮子都须拒绝省略资产选择的跨出。M 先预签转出全部 1,520 GAS，仅剩 `xapbirch` 一项找零，释放占用。实际从 M 向 BTC C 付 1 个 `xapbirch`，找回 1,520 GAS 和 14 个 `xapbirch`。再向 BTC F 付 2 个 `xapbirch`，凭查看能力按未花输出找回 1,520 GAS 和 12 个 `xapbirch`。找零转本地 F 扣 100 GAS，再依次向 BTC C、BTC F 各付 1 个 `xapbirch`。本人在输出 1 应余 1,420 GAS 和 10 个 `xapbirch`。按原件检查两次转 C 的授权、证明、费用和找零状态。BTC 在 E 前无收入，E 块末 C 应到账 2 个，F 两个独立引用分别到账 2 个和 1 个，最早 E+1 可花。再从该找零中支付 150 GAS 和 10 个 birch，矿工收 200 GAS，找回 1,070 GAS。收方整篮转 F 时 150 GAS 恰好付清费用，另一钱包重导时应只收到 10 个 birch。用独立 T GAS 输入支付 140 GAS，再把 10 个 birch 原额转入 M。按当前费表，预期首段登记的 3,490 GAS 中矿工取得 1,545，两个 T 收款和一笔 T 找零合计 1,945（965 + 95 + 885）。
  - 随后同笔 BTC 跨出给 ETH 和聪网，核对聪网 F 取原件第 1 项，另从 ETH 登记一项。检查两项的成熟差异、分页重导、首次消费、本地再付以及独立转回 ETH。BTC 登记的 600 GAS 在聪网经过 F→F→M→F→T→F，预期余 60。ETH 登记的 300 GAS 独立转回 ETH。此时预期矿工累计实收 2,085 GAS，原生隐私净流量为 −540 GAS。从 885 GAS 的 T 找零支付 120 GAS，把低于费用的 60 GAS 从 F 原额转入 T。核对 765 GAS 找零、矿工累计 2,205 GAS、可花 T 合计 1,885 GAS，原生隐私净流量为 −600 GAS。
  - 再用 765 GAS 支付 115 GAS，把前面收到的 10 birch 从 M 转回 F。用剩下的 650 GAS 支付 75 GAS，把 965 GAS 从 T 原额转入 F，预期找零 575。两台节点重放后逐项核对两个 F 的归属和原额、已花的 M、矿工累计 2,395 GAS、可花 T 合计 730 GAS 和净流量 +365 GAS。再把 10 birch 从 F 转到 C 并转回 F，预期两笔费用分别为 125 和 85 GAS。核对 C 收款仅公开一次 ticker、C 前序已花、收方重导后 F 原额、365 GAS 找零、矿工累计 2,605 GAS 和可花 T 合计 520 GAS。再付给另一地址 T 4 birch，核对原持有人的 F 找零 6 和 T GAS 找零 195。重导后将这 6 再付给收方，两笔费用分别为 170 和 120 GAS。两节点重放后应无这笔 F 找零，矿工累计 2,895 GAS，可花 T 合计 230 GAS，最后的费用找零 75 GAS。用这笔找零付 20 GAS 将余下 55 GAS 转为聪网 C，独立跨到 ETH M。检查 E 前无余额，第 514 块末用原生交易 ID 和序号 0 恢复，第 515 块用提前到账的 T GAS 付费并转 T。
  - 另一钱包从 965 F GAS 直接转往 ETH 200 GAS，费用为零。用第 1 项找零的 765 F GAS，依次支付 60 M、30 C、3 T，每次只引用上一笔 F 找零，费额依次为 175、160、155 GAS。收方按两笔交易各自的第 1 项恢复 M 和 C，将 90 GAS 合并转为 T，核对 75 GAS 费用与可花的 15 T GAS。两节点重放后原持有人应只剩第 0 项的 182 F GAS。再由发送方单独披露已花的第 1 项 M 收款，核对误用收款人的查看公钥会失败，正确材料可由跟随节点独立验算。
  - 最后用 182 F GAS 整篮转 C，扣费 110，收方重导得到 72 C GAS。再整额转回原持有人的 F，扣费 70。核对两节点重放后 C 已花、原持有人恢复 2 F GAS。此流程覆盖本地 C 的本金扣费与收录。外链登记 C 的本金扣费预检、独立付费收录见 `TestAccountCrossC`。记录整笔 BTC 签名大小、XAP 增量与单独登记大小。
  - 在上述 2 F GAS 上接三笔独立转出。先付 0.50 到 ETH M，按第 1 项的恢复组 1 找回 1.50 F GAS。再付 0.50 到新的 BTC T 地址，按第 1 项的恢复组 0 找回 1 F GAS，最后整额转往同一地址。检查三笔零费原件、ETH M 的成熟位置、BTC T 合计 1.50 GAS 及跟随节点重放。
  - 接着从原生 T 的 3 GAS 付给 BTC F。请求 4 GAS 须拒签。先付 1，检查只有 1 进入在途、原脚本找回 2。再用找零向相同目标付 2。核对两笔签名前序和独立跨出零费，E 块末收款人分别恢复尚未成熟的 1 和 2 GAS，跟随节点重放后找零仍已花。
- [TestAccountPlanNativeJoin](account_plan_native_join_test.go) 对应 G03。登记 535 GAS，拆出两笔 115 与一笔 280，拆分费 25。两次 T 转 M 各得 80，费用各 35。合并时付 90、30，找回 40 M 与 90 T。两项 M 输入、一项 T 输入、三项 M 输出和一项 T 输出共收 190 GAS。第一位收方再转为 T，扣 55。重放后应有 70 M、125 T、340 矿工 GAS。
- [TestAccountPlanNativeM](account_plan_native_m_test.go) 通过两次各 160 GAS 的登记，核对 T 转 M、M 付款、收方转 T 依次收 50、90、55 GAS。T 余额分别为 20、105。两端重导后核对收付款的单项开封和已花引用。
- [TestAccountPlanNativeMFees](account_plan_native_m_fees_test.go) 从 325 GAS 和 999,000 聪开始。拆分花 20 GAS。随后四次实付依次为 50 聪、20 聪加 110 GAS、15 聪加 55 GAS、10 聪加 50 GAS。末笔不得多产生 GAS 找零。重开后核对 998,905 聪、90 M GAS 和矿工的 235 GAS。以上三项沿用已有用例，按新费表重算。
- `TestAccountPlanNativeBasket` 和 `TestAccountPlanNativeSplit` 先让出块器从真实池中同块选出两笔独立单资产登记，再合并成本链多资产篮子。后续分别从双资产篮子和独立 GAS 前序支付聪网矿工费，核对整篮找零、收方重导、原生花费与跟随节点重放。
- `TestAccountBasketNative` 同时启用外链和聪网篮子。在同一笔 BTC 原件上独立登记 ETH T 和聪网 M，再让 ETH 转入同一聪网 M 收款人。覆盖原序号不同于原生输出序号、未成熟拒签、重复登记、收款披露、两笔实际消费和冷重放。再将两笔 T 余额分别转为 M，从 10 M GAS 直接跨出 6 到 BTC，先冻结全部 10，收录后从实际第 1 项找回 4，再将 4 转到本人 ETH。另一笔 35 M GAS 独立转到 ETH 收方，核对只读分页、签名占用、待确认拒绝释放、E 块末恢复和 E+1 首花。
- [TestAccountBasketDebit](account_basket_debit_test.go) 把 BTC、ETH 各自的 100 GAS 和 50 个 xapbirch 存入 C，每条链从两项余额扣除 30 和 10。BTC 用 70 T GAS 付费，生成一项 F。将第 137 块替换成空块，核对两项 C 余额、F 输出、费用一起撤回。重收同一份签名原件，核对费用和完整执行结果。ETH 用 45 T GAS 付费，生成一项 M。两条链均按每页一项重导出 C 的 70 和 40，以及包含 30 和 10 的私密篮子。
  - ETH 花掉整项 M 转回 T。BTC 第 138 块花掉该 F，给 T 支付 1 GAS，向聪网 C 跨出 27 GAS，本链 M 收到 2 GAS，原 F 的 10 个代币找回 F。最低费 1,190 T GAS。核对跨出项原序号 1、登记输出序号 0、重复登记拒绝、成熟前拒签。首次消费扣除 25 GAS。重开后查聪网 T 余 2 GAS、ETH T 余 300 GAS 和 10 个 xapbirch、两链 C 余量及 BTC M、F 的各自引用。
- `TestAccountBasketFull` 冷重放后通过只读入口核对 BTC 的 xapcedar 与 ETH 的 xapelm。只收到 10 的账户可用接收查看能力核对余额。收到 25 后整额转到 M 的账户不能凭接收查看能力得到部分余额。补足发送恢复能力且不持有花费密钥时，两链 C 余额均应为零。
- `TestAccountBasketFull` 末段新增双资产转 C。BTC M 持有 1 GAS 和 10 xapcedar，ETH F 持有 5 xapbirch 和 10 xapelm。分别从第二种资产先付 4、再付 6，逐次重建账本、重新导入钱包，核对找零引用和余额、64 和 32 字节的找零密文、每项一份 128 字节证明。再用余下的一种资产付给 C，核对各自入账。该段 ETH 费用为 490 T GAS，已计入本轮预算。
- `TestAccountBasketFull` 在 ETH C 有 6 个 xapcedar 时，拒绝同笔自转 1、转入 BTC F 6 的请求。改用已有的 xapelm 自转 1，仍将 6 个 xapcedar 转入 BTC F，共付 1,080 T GAS。目标在 E+1 消费 `P:1`。
- ETH 的 F、F、M、T 收款使用按 M、F、F、T 准备的混合参数，按实际顺序重建原件和恢复组。BTC 与 ETH 的公开 T 部分分别覆盖两个和三个收款项映射到两个资产小计，核对实际费用和登记序号。
- `TestAccountBasketFull` 用同一套临时参数核对 BTC、ETH 的 T→F、F→F、F↔M 和 F→T。BTC 包括两个虚拟输入合并时同一持有人只给一份授权、回撤再收录，以及同笔产生物理 M 收款和虚拟 F 找零。ETH 用一个包含 100 GAS 和 5 xapbirch 的 F 输入，首项给自己 70 GAS 和 5 xapbirch 的 F。第 1、2、3 项给另一钱包的 F、M、T 各 10 GAS。最低费 230 T GAS，最后一项超额应拒签。冷重放后 T 账单只应记入 10，另按原序号恢复 M 和 F。先拒绝缺少费用的合并，再补 145 T GAS，用 155 T GAS 支付合并费用，把 M 和 F 两项合计 20 GAS 付回 T。BTC SelfMint、ETH PublicMint 各直接发行一批 25 到 F，按本轮费表各收 150 T GAS，在 h+6 和 h+128 检查成熟再花。随后 ETH 的 F 从 25 elm 中分别向本链 F 支付 2 和 3，并跨出 20。只登记 `P:2`，该笔最低费 1,250 T GAS。BTC 按原序号接收并转回 ETH，最后将三份 F 合并为 25 elm，收取 305 T GAS。核对两次登记的 D3 没有重复收款资料、E 块末入账、E+1 再花、冷重放、费用和已花状态。随后两链各用一笔 F 支付生成 M 20 和 F 找零 5，分别整项转入 C。核对一次扣费和逐项消费，重建账本并重导 C 的 25，整笔转为 M。向另一钱包的 C 支付 10，核对它的 C 收入和付款人的 M 找零 15。重建后按新引用将 15 转入 C，再分别转给对方 F 5 和自己 F 10。重建后两个钱包各自只识别自己的 F 输出，付款人 C 余额为零。将本人 F 的 10 部分转入 C 6。重建后核对本人 F 找零 4 的 `P:1`、另一钱包仍只识别原有 5。按新引用将 4 转入 C，再将 10 转回 T。检查两类公开净流量分别为 +25 和 −10，T 可花 10，累计发行仍为 25。BTC M 和 ETH F 各从 10 中跨出 6 到另一条外链的 C。重建后按 BTC `H:0` 和 ETH `P:1` 将各自的 4 找零在源链转入 C，再按地址查询并登记原件。核对找零再花不影响登记，跨出费用只在源端扣一次，E 前目标余额为零，E 块末冷重放后两端分别为本地 4 和跨入 6。核对公开在途和 T 本金均为零。再从两链的 C 各跨出 6 到原链 F，核对两个 D3 均未重复收款资料，E 块末冷重放恢复原引用，E+1 各转回 T 6，随后把本地 C 4 转回 T。随后两条链各从这 10 个单位中取 8 转 F。用 1 T 和 8 F 合付 6 M，余下 3 找回 F。BTC 同一钱包在两个独立客户端使用不同 BTC 输入签署两笔原件，争用这一个 F。先按提交顺序收录，再换支对调顺序。每个分支只让第一笔成功，第二笔只收 185 GAS，核对撤回后两笔费用和 T 本金均恢复。重开后核对两个原引用，再用最后 1 T、6 M 和 3 F 合付 10 F，全部转回 T。分别核对两次合付费用 185 和 210 GAS。ETH 本轮预置 7,050 T GAS，验收时核对与全部协议费相等。分别记录完整签名长度、宿主长度和 XAP 增量。当前为待验收项。
- `TestAccountBasketMint` 在同一实例核对 BTC SelfMint 和 ETH PublicMint 的独立授权、待成熟余额、到期转 T、公开发行历史和冷重放。M 直接发行每批收取 125 GAS，C 直接发行每批收取 110 GAS。C 的 BTC 收款提前一块消费应拒签。两条链分别在 h+6、h+128 的首个可花位置将整批 25 转出。另用从 M 转回的 25 个资产，在 BTC 将 16 从 T 转入 C，向离线收款人支付 9。余下 7 先尝试同笔支付 3 和 5，要求累计超额拒签。改为同笔转回 T 3、向离线 C 付款 4，预期收 35 GAS，累计 85 GAS。按每页一条重导，核对 T 12、离线 C 13、付款人 C 0。撤块时两项和费用同时撤回，再重收录和空库重放。

  ETH 从同一笔登记收到 425 GAS。将 5 GAS 从 T 转入 C 后，同一条指令从 C 向同一离线地址分付 1 和 2 GAS，并从 T 向另一地址的 C 支付 4 个 xapfir，预期只带两份收款授权、三份证明，收 60 T GAS。再将 2 GAS 从 C 转回 T，用转账前剩余的 25 T GAS 付费。核对累计收费 420 GAS、离线 C 收到 3 GAS，第二个地址重导得到 4 xapfir，T 留 21 xapfir。核对 BTC 账本不受影响。旧耗时仅对应此前的单项版本。
- W01 复用 `TestAccountBasketBTC` 的两次付款。第 129 块两名收方各有一笔 M 收入和一个未花输出。第 132 块两人各有两笔 M 收入，未花数分别为一和二。按重导分别记录块高、钱包、页数、成功开封的未花数和耗时。第二页请求中断时必须返回错误。再从首页读取，在第二页送达前实际替换同高度 BTC 块，旧视图必须返回 `ErrChanged`。两种失败均不得返回部分结果或报告零余额。
- `TestAccountBasketBTC` 给同一地址两项 M 收款，每页一项。仅有发送恢复能力时拒绝查询。仅有接收查看能力时，同完整钱包核对两页共 31 GAS。换支后应剩 1 GAS，重新收录后恢复为两项 31 GAS。`TestAccountBasketFull` 在 ETH 冷重放后只用查看权限，核对非首项 M 和 F 与完整钱包返回的未花引用及资产一致，合并支付后再次核对。
- `TestAccountBasketETH` 与 `TestAccountBasketFull` 在 `xap_rules_20261216` 下从已签名的 ETH 原件恢复篮子正文，核对授权、证明、输入引用、直接发行、混合收付及跨出。相对还原后的正文，固定字段应少 41 字节。第 0 项为本链 M 或 T 时分别再少 32 或 22 字节。跨出后若有 M 找零再少 20 字节。这里比较的是同笔交易的两种正文长度，实际 XAP 增量及完整签名大小另记。
- `TestAccountBasketBTC` 和 `TestAccountBasketETH` 使用本轮生成的证明参数，核对 T 与 M 双向转换、整篮找零、已花引用、钱包重导与费用归集。日志分别列出宿主字节、XAP 增量和完整签名原件长度。ETH 用一个持有 70 GAS 和 5 xapbirch 的 M 输出向本链另一账户付 5 T GAS，向聪网转 30 GAS，向 BTC 转 2 xapbirch。本链 M 找零保留 35 GAS 和 3 xapbirch。核对最低费 2,090 T GAS。先登记第 2 项，再登记第 1 项。第 0 项本链收款和第 3 项找零均不可登记。核对各项到账、找零再花和冷重放。后续另从 ETH M 跨入 BTC M，按实际 BTC 输出再花并验证换支。BTC 从双资产 M 篮子消耗 20 GAS 和 2 个 xapbirch，分别给 ETH、聪网的 T 收款人。经过源链换支再收录后核对 BTC 实际找零位置、两项同块登记、ETH 再花和重放。后续再让同一 ETH 地址分两笔接收 M，核对三项独立登记、E 块末分页重导和 E+1 合并支付。

### 模块和接口检查

能用同一份输入直接判定的规则优先在模块内验证。需要宿主签名和真实收录、索引读写、跨链生效、钱包重导或换支的结果，再放进完整业务流程。两层分别报告，不用用例总数代替功能覆盖。

| 检查对象 | 模块或接口 | E2E 保留的业务结果 |
|---|---|---|
| H04 指令与帧 | [指令编号与默认转账](../../../../xaplib/envelope/envelope_test.go#L10)、[全部 256 个操作字节](../../../../xaplib/envelope/chainindex_contract_test.go#L58)和畸形帧。区分外链指令与聪网专用提现 | 正常收付、销毁和提现都用已签原件，核对各自授权与账本效果。真实 BTC 两条指令的例外可单独复核 |
| U01 原始引用 | [输入和宿主身份](../../../../xaplib/wire/wire_test.go#L197)、重复输入、同一交易不同序号、截断输入及[交易 ID](../../../../xaplib/envelope/envelope_test.go#L90)，核对见证不能改变原始引用，提现和销毁编号不可替代 | 核对已花引用、换支、重复登记和跨链再花 |
| A01–A04 发行 | [部署条款](../../../../xaplib/txcore/plan_deploy_test.go) `PublicDeployTerms`、`EncodeDeployTerms`、`DecodeDeployTermsAt` 的精度、上限、模式位、窗口、旧版字节和激活位置 | 部署占名、铸造、成熟、转账，换支后重新解析同名资产 |
| G01–G05 费用 | [精确换算与合付](../../../../xaplib/amount/decimal_test.go)、费表完整性和按链激活，核对少一个单位、足额和自愿多付 | 真正扣费、矿工与费用池实收、提现、换支后重算 |
| H05 单项跨出 | [ETH 指令构造及账本执行](../../../../xaplib/accounteth/intent_test.go)比较本地多资产、两项各一资产、同项两资产。检查失败只收有效费用 | ETH 混合付款、BTC 无效原件和两链独立登记，核对重放、再花及同笔不同目标互不影响 |
| M、F、C 和恢复 | [选中引用与费率](../../../../xaplib/account/plan_basket_test.go)用同一个输入对比增加 100 个无关引用前后的证明前序，核对缺失、错序号、未成熟与已花。分别在 BTC 和 ETH 核对 T、C、M、F 间 16 种组合的本链报价及单项跨出附加费 | 同一篮子内各项的去向、找零、冲突、冻结、接收方重导再花、换支撤回和冷重放。报价通过仅表明费用正确，不能证明每种转换都能实际付款 |

在 `xaplib` 运行模块组，无需启动 Bitcoin Core、Geth 或聪网节点。只有启用对应开发标签才加载新版部署与跨出样本。按实际命中记录结果。

```sh
go test -mod=readonly -count=1 -v -tags=xapnative,xap_plan_chain,xap_account_regtest,xap_rules_20261216 \
  -run '^Test(InstructionCodes|AllExternalOperationBytes|RawIndexFramingContract|Framing|RejectMalformed|ExactDecimalConversion|CompactCanonicalEncoding|NetworkFeeMixedPayment|TieredFeeInputOutputAndSurcharges|CanonicalU128BodyAmount|FeeRatesRequireCompleteTariff|FeeRatesByNetwork|AccountDeployProfile|ExportSettlement|Identities|NativeWithdrawOpcode|SharedOrdinaryInput|SharedTxInputs|SharedHostedTxIdentity|SharedInputVectorDuplicate|SharedChainSlotAndFullRecovery|SelectedBasketInputs|BasketModeFees)$' \
  ./envelope ./amount ./txcore ./account ./accounteth ./wire
```

在 `satoshinet_dev` 运行[登记原件编解码](../../../../satoshinet_dev/wire/plan_f_anchor_test.go)。对比 BTC 和 ETH 来源的单项 F 引用、完整 F 锁及 T 登记，核对交易和混合区块往返。此处只验证原件格式，来源是否扣款、登记及再花仍由三链流程验收。

```sh
go test -mod=readonly -count=1 -v -tags=xapnative,xap_plan_chain,xap_account_regtest,xap_rules_20261216 \
  -run '^Test(PlanFAnchorTransport|NativeXAPCommonFullAnchor|NativeXAPCommonTransparentAnchor)$' ./wire
```

在 `sat20wallet_dev/sdk` 用同一份临时依赖配置运行 [ETH 原始证据接口检查](../../../../xap-indexer/indexer/ethereum/account_replay_test.go)。这里使用本机 RPC 夹具与临时 Badger，真实 Geth 的收录、换支、补证和重放由跨链组验证。

```sh
(
set -e
tmp=$(mktemp -d /tmp/xap-plan-chain.XXXXXXXX)
trap 'rm -f "$tmp/compact-et.sdk.mod" "$tmp/compact-et.sdk.sum" && rmdir "$tmp"' EXIT
mod="$tmp/compact-et.sdk.mod"
python3 scripts/xap-compact-et-modfile.py . "$mod"
tags=badger,xapnative,xap_plan_chain,xap_account_regtest,xap_rules_20261216
pkg=github.com/sat20-labs/xap-indexer/indexer/ethereum
go list -modfile="$mod" -mod=mod -tags="$tags" -deps -test "$pkg" >/dev/null
go test -modfile="$mod" -mod=readonly -tags="$tags" -v -count=1 -run '^Test(AccountReplayEvidence|XAPRawEthereumExtraction|EthereumUnfinalizedCache|EthereumCheckpointAdvanceBetweenReads|EthereumFinalizedUnavailableNeverFallsBack|XAPRawEthereumCorruptionIsNotEmpty|XAPRawEthereumNetworkDoesNotHoldIndexLock)$' "$pkg"
)
```

### 白皮书功能审核

2026-12-17 对照[白皮书](../../../../xaplib/docs/xap-whitepaper-latest.md)和[技术实现 §8.4](../../../../xaplib/docs/xap-implementation-latest.md#84-本次架构的验收条件)。按业务要求找证据。同一用例可核对多项要求，一项要求也可能需要多个用例。下表记录断言范围，不代表运行通过。表中用例名省略 `TestAccount` 前缀。

**证据口径。** 钱包拒签只证明构造阶段的处理。正常付款要从 SDK 签名，经本实例 Indexer 提交，核对真实原件和收录位置、付款及收款、矿工或费用池实收、重导与再花。复用 [BTC 提交与查账](account_lifecycle_regtest_test.go#L580)、[ETH 原件与回执](account_eth_pay_test.go#L61)、[聪网交易池及出块](account_plan_native_funds_test.go#L252)。用宿主节点安排原件顺序、替换分支和观测独立结果。构造无效原件时单列该步骤，不能据此认定钱包已正确拒签。重放要对比原始交易和结果，不能只比较汇总余额。

| 白皮书及验收编号 | 现有用例核对了什么 | 判定依据与覆盖边界 |
|---|---|---|
| §1.1–1.3、§3.3，P02、D01 | [PlanSupply](account_plan_supply_test.go)、PlanETHOutputs、PlanShared 核对公开收支、失败扣费、发行和销毁。BasketFull 同一 F 引用配两组 BTC 经费，换序后核对只消费一次，两份合法费用都收取 | 失败时逐项核对未新增承诺、收款、在途、销毁和私密消费。BTC 真实前序已经花费的事实需另核对。BasketFull 已核对同块重复花费的混合付款仅扣费用，BasketDebit 核对两项 C 扣款和整篮 F 收款同步回退 |
| §2.1–2.2、附录 A，A01–A03 | [PlanDeployment](account_plan_deploy_test.go)、PlanIssuance、PlanMintLimits、PlanMints、PlanShared 核对第一笔有效部署、窗口、整批额度、Nonce、命名及授权。PlanChain 核对 ETH 开放位置 | 同名部署换支已选入，普通 T 按 ticker 和显式绑定旧部署的授权分别核对。验证聪网禁铸和固定 GAS 不得选择私密发行 |
| §2.2、§7.2，A04 | [BasketMint](account_basket_mint_test.go) 和 BasketFull 实际构造多种 MintMode。Cross 核对 BTC 115 和 116 的费率一致 | 按同一原件在 115、116、115 解析。逐字节核对 T、M、F、默认 T、标志位和长度。真实占名和扣费由发行流程验证 |
| §2.2，A05–A06 | BasketMint 直接发行 C、M，BasketFull 直接发行 F，涵盖 BTC 和 ETH 的成熟、重导及再花。PlanMints、PlanIssuance 核对换支后累计发行量 | 按部署模式核对不匹配的铸造、替换身份或凭据和原额不变。BTC F 发行已核对空块撤回、同一签名重收、成熟和冷重放 |
| §2.3，H05 | [PlanRune](account_plan_rune_test.go#L79) 预期两次同笔销毁映射 35、15，另 50 单独销毁不发行。核对再转 20、持有人和历史 | 首轮止于第一笔正常签名。定向复验已核对显式销毁和受益人、禁止补铸、原协议余量、换支与一次收费。只覆盖启用的 BTC Runes |
| §3.1，H01–H03、H04 | PlanShared 核对实际输入与费用付款人。PlanChain 核对 ETH 执行前状态及成功回执。[Cross](account_cross_regtest_test.go#L99) 检查错误操作的预检及默认 TRANSFER | 模块检查五个编号、默认和显式 TRANSFER 字节相同、分帧和未分配码。业务层检查签名被改动后不能沿用授权，重复指令不收费。单独核对聪网 WITHDRAW 与 BURN 不互认 |
| §3.2、§4.1，U01、M01–M02 | [BasketBTC](account_basket_regtest_test.go#L155)、BasketETH 明确核对 100 GAS 和 5 birch 付出 30 后还剩 70 和 5，按实际输出再花。BasketFull 有 BTC F 拆分和归并 | [BTC F 拆分](account_basket_full_test.go#L237) 已增加按引用逐项核对 30 及 70 加 5，换序后再核对 2 和 100 加 3。用旧引用往返查已花，拒绝短定位值、错链、错序号、漏项及错误证明 |
| §4.1–4.2，M03–M04、M05–M07 | [BasketFull](account_basket_full_test.go#L1164) 用相互独立的 BTC 输入竞争同一 F 引用并反向收录。BasketNative 核对冻结、掉池释放与再花 | [同篮分别付 A、付 B](account_basket_full_test.go#L260) 已加入同块竞争及换序断言。模块组核对未选引用不改变证明前序，不推断钱包的查询量。物理 M 前序由宿主互斥，不能照搬两份 F 均可入块的断言 |
| §4.3–4.4，C01、F01 | BasketMint、CrossC 核对 C 余额、超额与转换。BasketFull 核对只查看时不能返回部分余额、F 归属和消费，PlanNativeF 核对收款身份与找零 | 账户承诺变更后，绑定旧承诺的授权不得支出。补单项错误增量、错误密文、超范围值和无消费权的授权。查看者未泄露秘密须核对实际请求内容 |
| §4.3，P01、P03 | BasketDebit、BasketBTC、BasketETH、BasketFull、CrossC、PlanNativeC、PlanNativeF 各自覆盖若干模式互转，包含本链与跨链。PlanNativeJoin 核对合并，PlanMixedFee 核对合付 | 按下面的模式表核对每个已启用方向的收款再花和拒绝路径。用相同的付款分配在不同宿主上比较每项资产、金额、受益人和找零，分列宿主费与生效位置 |
| §4.4，W01 | [BasketBTC](account_basket_regtest_test.go#L197) 对照仅查看与完整重导，分页中断或视图变化时不返回部分余额。BasketNative 和 PlanNativeF 覆盖原生未花项 | 在最多 100 笔收入内分别固定历史数和未花数，核对请求页、实际打开的输出、已花过滤及再花。功能验收不设耗时门槛，性能比较另做 |
| §5.1，H05、X01–X04 | [PlanExport](account_plan_export_test.go#L462) 已让含一项双资产跨出的 BTC 原件入块，核对保留费用、拒绝本金和登记。Cross、PlanRoundTrip、BasketNative、CrossC 分别覆盖各方向、独立序号、重提和再花 | [ETH 反例](account_cross_regtest_test.go#L113) 只断言编码拒绝。模块层对比 ETH 原件解码和结算，核对失败只扣有效费用，本链和跨出均无本金变化。宿主换支由 BTC 原件覆盖 |
| §5.1–5.2，R07 | [BasketETH](account_eth_basket_test.go#L481) 将已签 BTC 花费从 E 之后移到 E 内，核对旧目标、旧披露失效，源端找零和登记仍有效 | [ETH 同笔两个登记](account_eth_basket_test.go#L367) 已加入一项物理目标失效、另一项按原序号消费的断言。[聪网独立转入 BTC](account_basket_native_test.go#L372) 同步核对早花后原生扣款仍在，ETH 项不受影响 |
| §5.2，X05、R01–R03 | PlanExport 核对入池时未成熟、选块、重复登记和延迟登记。PlanTargetReplay、PlanRecovery 核对 E 块末、E+1、空块、T 回落而 E 不回退 | 按相对高度覆盖 h+5、h+6，核对同一候选未重签，空库没有交易池记录时仍取得同一 E。对同一 E 多笔收入核对顺序和余额 |
| §5.3，R04–R06、R08、R09、R10、D01 | [PlanRecovery](account_plan_recovery_test.go#L125)、PlanETHFork、PlanChain、PlanFeeDraft、PlanNativeFunds、PlanHistoricalCut 覆盖 BTC 6/7、ETH 128/129、重新确认、仅回池、提现截止哈希、重开和分段中断 | [私密销毁及找零后继](account_basket_full_test.go#L1400) 已加入连续撤回、原引用恢复和同块重收断言。正常关闭重开不能代替突然断电试验 |
| §5.4，W02 | PlanRecovery、PlanHistoricalCut 核对暂停发布、另一节点出块、落后节点历史同步和追齐。PlanChain 核对 ETH 不可达时拒交 | 逐个核对配置链缺证时的状态、签名、提交和出块，区分历史验块、交易池与签新区块的前提 |
| §6.1–6.3，G01–G02、H06 | PlanMintLimits、PlanSupply、PlanFeeDraft、PlanHistoricalCut、PlanRoundTrip 核对 GAS、失败收费、池主实收、成熟区间和重放。BasketFull、PlanNativeC、PlanNativeF 有私密销毁和找零流程 | 补在真实分支撤回和重新收录私密销毁，核对本人累计、发行额度、其他资产、无收款和无重复收费。另测授权被改成付款时失效 |
| §6.2，G03、G04、G05 | BasketMint、BasketFull 核对 C、M、F 发行费用，PlanNativeJoin 针对 190 GAS，PlanMixedFee、PlanNativeMFees 核对聪与 GAS。Cross 核对 1015、2025 及 BTC 115/116 同原件重收，[PlanExport](account_plan_export_test.go#L570) 的同链双目标和 [PlanRoundTrip](account_plan_roundtrip_test.go#L38) 的异链双目标均为 2020 | PlanExport 已测少一个最小单位。扩到激活切换前后核对低费原件在新位置失效，费用池和提现按新分支重算 |
| §7.1–7.2、附录 B/C | 本地按分链激活参数测试现有编码及历史，核对未知指令不能被当作默认付款 | 未来抗量子方案、未启用外部协议和公网参数不计为当前 E2E 已通过。既有原件的历史解释仍按实际区块核验 |

**本链转换的审核入口。** 每格给出可复用的场景，斜线左侧为外链，右侧为聪网。所列用例中有些通过混合付款覆盖该方向。每个方向仍须核对具体链、部署、输入、找零、收款人重导后实际消费以及失败时保持的状态。不能由一条链的结果推断另一条链通过。

| 付款模式 | 收 T | 收 C | 收 M | 收 F |
|---|---|---|---|---|
| T | PlanShared、PlanETHOutputs ／ PlanNativePayment | BasketMint ／ PlanNativeC | BasketBTC、BasketETH ／ PlanNativeBasket | BasketFull ／ PlanNativeF |
| C | BasketMint ／ PlanNativeC | BasketMint ／ PlanNativeC | BasketDebit、BasketFull、CrossC ／ PlanNativeC | BasketDebit、BasketFull、CrossC ／ PlanNativeF |
| M | BasketBTC、BasketETH ／ PlanNativeC | BasketFull ／ PlanNativeC | BasketBTC、BasketETH ／ PlanNativeBasket | BasketFull ／ PlanNativeF |
| F | BasketFull ／ PlanNativeF | BasketFull ／ PlanNativeF | BasketFull ／ PlanNativeF | BasketFull ／ PlanNativeF |

**复用旧版公开 BTC 流程。** [Issuance](account_live_regtest_test.go#L175) 的真实发行流程覆盖保留名称，并调用[同名部署换支与旧签名再收录](account_fork_regtest_test.go#L25)。[Boundaries](account_boundary_regtest_test.go#L26) 保留为按需入口 `bash scripts/xap-plan-chain-e2e.sh BTCRegtestBoundaries`。其中精度和金额样本只到签名、中继预检，双付款人原件和重复指令另外核对实际入块与手续费。两者都使用单链夹具。

**执行顺序。** 先集中检查模块接口，对照白皮书修正实现。一次性开发链上优先复验失败的发行和跨链主流程。完整流程通过后再做性能对比。

### 集中验收记录

**最终整轮**　2026-12-18 03:18 至 04:54（北京时间），运行 `bash scripts/xap-plan-chain-e2e.sh`。40 个顶层用例各有一次明确的通过结果，0 失败、0 跳过、0 缺失，退出码 0。五组依次通过 11/11、9/9、6/6、6/6、8/8。第四组含新增的 [BasketDebit](account_basket_debit_test.go)，同时核对跨链目标、两条外链的 C 余额和实际再花，重开后查得 ETH T 300 GAS 与 10 个 xapbirch，聪网 T 2 GAS。独立执行模块及接口组，xaplib 23/23、聪网 wire 3/3、Indexer ETH 原始证据 7/7，退出码 0。未把定向运行、子用例或旧压力对照重复计数。

同一工作树包含未提交的改动。运行前后核对的相关 Go 源码清单摘要为 `93948369c5ae`，脚本摘要为 `09cd223fa5be`。仓库基线为 xaplib `7aa6927`、xap-indexer `eeccb37`、satoshinet_dev `5b7823d`、sat20wallet_dev `9ec18a54`。白皮书和技术实现文档的摘要分别为 `c5b4c172650a`、`2c4fc15c4e61`。程序及网络同下方 39 项记录。临时参数每轮独立生成，本轮钱包输出的摘要如下。

| 业务用例 | 参数摘要 |
|---|---|
| BasketDebit | `3ebb407bb11786f2040086e6488e06e54f6da4c4b77c5832ebc1953f8f2be9ab` |
| BasketBTC | `45073660d992fe807b555a5972f66cf7d8f00d94e3c50ba45f2e18e6aea2daa9` |
| BasketETH | `1556861a6c5300f86dc10e74b65a550b364f7e66146497f11079b7802c57edca` |

**适用范围**　仅验收本地账户和篮子开发实例启用的规则及布局。模式报价矩阵检查费用，实际签名和结算以各流程走过的路径为准。跨链按每个登记项一种资产核对。外部协议仅覆盖 BTC Runes 的有效显式销毁。未启用布局、跨设备联合证明、公网激活和性能优化均未验收。

#### 前序运行与修复记录

2026-12-17 首轮在一次性开发链运行五组 38 个顶层用例。Go 源文件清单摘要为 `7ac2aa6cd28a`。共 32 项通过，6 项失败，0 项跳过，退出码为 1。各组通过数依次为 9/10、9/9、6/6、3/5、5/8。本轮没有执行单链 BTCRegtestIssuance。下表按首次分歧记录，不将后续定向复验拼成全量通过。

| 用例 | 首次分歧 | 复验依据 |
|---|---|---|
| PlanRune | 正常销毁 35 单位并发行时未能签名 | 区分公开 Runes 指令和带证明的 C 发行，核对 35、15 和仅销毁的剩余 50 |
| BasketFull、BasketETH、CrossC | 分别在聪网 39、37、41，等待索引时仍为 `indexing_or_reorganizing` | 保留全部就绪条件，记录实际等待和进度。分别按 3、3、8 分钟设置测试重放预算，核对是否持续推进 |
| PlanNativeF | 第 0 项已登记，第 1 项 F 引用在 SDK 序列化时失败 | 普通编解码和构造都识别带序号的单项登记，继续走提交、成熟、再花和重放 |
| PlanNativeMFees | 用例未指定本金，49 聪加 1 GAS 可以合法支付 50 的费用 | 指定转入 145 GAS 后核对 49 聪拒签、50 聪成功、找零、矿工实收和重开 |

模块组扩入原始引用、交易身份、提现编号等 7 项旧用例后，复验命中 24 项且全部通过。xaplib 共 21 项，聪网 wire 共 3 项。首轮中 ETH 夹具误用了临时实例标识，已改为同一个 regtest 实例。完整 F 锁的旧用例检出 192 字节的正常恢复资料被误作短找零，现按恢复资料本身区分。最短完整 F 体为 229 字节。短找零要求恢复资料小于 192 字节，本地 C 参数支持 3 项，每项使用 32 字节。受原误编码影响的交易 ID 会变化，验收使用新建的临时链。

SDK 首批定向复验使用 `bash scripts/xap-plan-chain-e2e.sh PlanRune BTCRegtestIssuance BasketMint PlanNativeMFees`。原先单独构建 Indexer 时因依赖未解析而退出，未运行用例。改用同一 SDK 临时模块后，四个顶层用例全部通过，退出码为 0。旧签名在同名新部署上按 ticker 付款，旧发行授权被拒。Runes 两笔发行原件各 201 字节，宿主 162、Runes 输出 17、XAP 输出 22。BTC 和 ETH 直接发行 C 后首次成熟消费及冷重放一致。聪网锁定本金后分别核对费用和找零，末笔支付 10 聪及 50 GAS，剩余 998905 聪。

第二批定向复验使用 `bash scripts/xap-plan-chain-e2e.sh BasketNative BasketETH`。两项均通过，退出码为 0。聪网转入 BTC 的目标在 E 内被提前消费，只有合法费用和原链扣款保留，原 ETH 收款与再花不变。ETH 同笔两项跨入 BTC，M 目标失效，T 的 25 GAS 仍按原序号到账，付款 10、手续费 15，冷重放结果一致。聪网第 38 块重放在 40 秒时仍在索引，49.29 秒后就绪，证明原有测试等待预算可能过短。无法据此推断每一处未就绪都只是超时。

外链 F 的第一次定向复验在 BTC 219 之后中断，没有通过记录。中断前已观察到两种资产竞争同一 F 篮子，顺序互换后各有一笔成功，两笔都扣合法费用。聪网 39 的重放用时 47.32 秒，之后部分重放超过 100 秒。该次的 PlanNativeF 尚未启动。

ETH 证据接口组另有 7 项全部通过。仅在本地开发构建，[连续重放](../../../../xap-indexer/state/ethereum_plan.go)在开始和完成时固定同一链头。[空块读取](../../../../xap-indexer/indexer/ethereum/account_dev.go)仍逐块从 Geth 取得原件并检查交易根、回执根、块哈希、父块及本地原始记录。每块仍处理成熟和块末入账。有宿主交易时照常验证完整交易、回执及执行前状态。直接查询截止块仍使用独立核验。

2026-12-18 第三批运行 `bash scripts/xap-plan-chain-e2e.sh BasketFull CrossC PlanNativeF`。候选摘要 `4add8c67a10f`，1 项通过、2 项失败，退出码为 1。原生 F 登记经过第 52 块，完成第 86 块重开与恢复。外链 F 在第 223 块预备 T 转 F 时被 SDK 拒签。测试连续使用同一笔 20,000 聪的经费，九笔各付 2,000 聪并留出四项各 330 聪后仅余 680 聪。跨链 C 在聪网 85 块未通过 M 累计历史断言。此前同一钱包已收 3 花 3，旧断言却要求新增两笔后收 3 花 1。该次日志没有打印实际收支数，后续以双节点重导、引用和金额复验为准。

2026-12-18 候选 `963b33b4d057` 的模块组通过 33 项，退出码为 0。xaplib 23 项、聪网 wire 3 项、Indexer ETH 证据 7 项。首次编译时测试直接初始化了提升字段 `Basket`，改为构造交易后赋值。选中引用检查只把同一笔 M 或 F 的证明输入与多出 100 个未选引用的视图进行比较。报价检查按两条账户链、四种付款、四种收款、本链及跨出共 64 种组合执行。

同候选执行 `bash scripts/xap-plan-chain-e2e.sh BasketFull CrossC`，两项通过，退出码为 0。夹具独立拆出 40,000 聪作为后续交易经费，未改变任何单笔费用。BTC 第 139 块 F 发行换成空块时，累计发行、私密收款及费用一并撤回。原件重新收录时只发行 25，第 145 块起再花。三笔销毁撤回后恢复 3 M GAS 和 2 F GAS，同一块重新收录后合计收取 225 GAS。跨链 C 在聪网 85 块由两节点核对 M 历史，累计收 5 花 3、未花 79 和 83 GAS，各转 T 后两节点均收 5 花 5。后续外链收付、原生找零再花及历史重放通过。

2026-12-18 01:36 至 03:12，同候选在本地从头运行 `bash scripts/xap-plan-chain-e2e.sh`，当时的 39 项均通过。五组依次为 11/11、9/9、6/6、5/5、8/8，0 失败、0 跳过、退出码 0。原生历史检查使用正常关闭和重开。BTC 撤销 6 块时恢复、7 块时停止，ETH 分别为 128 和 129。未模拟突然断电。

本轮 Bitcoin Core 31.0.0 regtest、Geth 1.17.2-stable dev、聪网本地开发链，Go 1.24.13 darwin/amd64。BasketBTC 参数摘要 `7f39f4112aac969585e06256b3aa79cdc56fc94d7d09cc34e43bdfe88c87f115`，BasketETH 摘要 `e1f72d7898499ca08d5d413f83ff4d1e3fc2977ea780fa569c1db2c6459fc07c`。每次使用临时参数。

两条链的 M 都从包含 100 GAS 和 5 xapbirch 的篮子支付 30 GAS，找回 70 GAS 和 5 xapbirch。以下是实际签名原件的样本。载荷和证明均已包含在增量中。BTC 在原件中扣除 XAP 数据输出，ETH 用无数据的同类宿主交易计算大小差。两条链不按字节互换估费。

| 场景 | 宿主字节 | XAP 增量字节 | 载荷字节 | 证明字节 | 签名原件字节 |
|---|---:|---:|---:|---:|---:|
| BTC 第 132 块 M | 355 | 776 | 761 | 128 | 1,131 |
| ETH 第 131 块 M | 113 | 677 | 674 | 128 | 790 |

在首次 BTC 132 块收录后，两名持有人都已有两笔收入，分别按 1 页开封 1 项和 2 页开封 2 项。同一付款人在 129 与 132 块未花数均为 1，每次各读 1 页。第二页中断、同高换支均未返回部分余额。以上不作为性能基准。

### 新版集中验收范围

[统一入口](../../scripts/xap-plan-chain-e2e.sh)默认执行 43 项。默认工作量的大参数初始化 `UniversalDefault` 和旧版 BTC 边界对照 `BTCRegtestBoundaries` 分别按需运行。表中省略 `TestAccount` 前缀。单资产收入验收最多 100 笔。旧累计凭据原型和宿主输入数压力用例另列，不改变协议或 SDK 限制。

脚本按本地开发标签一次编译 SDK 测试程序。选入任一单链场景时用同一份 SDK 临时模块配置构建本地 `xap-indexer` 的 `btc-account` 服务程序，通过 `-xap.liveindex` 传给夹具。运行 `PlanProcesses` 时还会编译 `cmd/plan`，通过 `-xap.plan-service` 传入，需本地 18088、18545 端口空闲。所有程序使用 SDK 的依赖版本，仓库模块文件保持不变。缺少用例、跳过、没有唯一通过记录或测试程序报错均以非零状态结束。每组 240 分钟是进程超时上限。长历史测试另为单轮重放预留 3 分钟（BasketFull、BasketETH、PlanNativeF）或 8 分钟（CrossC），其余场景默认 40 秒。业务确认高度和账本就绪要求不变。单独运行旧命令或分组复验的结果分开记录。

| 验收组 | 现有用例 |
|---|---|
| 发行与公开账本 | `PlanDeployment`、`PlanIssuance`、`PlanMintLimits`、`PlanMints`、`PlanRune`、`PlanFunding`、`PlanStatement`、`PlanSupply`、`PlanShared`、`PlanETHOutputs`、`BTCRegtestIssuance` |
| 跨链、提现与分支恢复 | `Cross`、`PlanChain`、`PlanExport`、`PlanRoundTrip`、`PlanTargetReplay`、`PlanHistoricalCut`、`PlanFeeDraft`、`PlanRecovery`、`PlanETHFork`、`PlanProcesses` |
| 聪网 T 与合付 | `PlanNativeBlock`、`PlanNativeFunds`、`PlanNativeHistory`、`PlanNativePayment`、`PlanNativeExit`、`PlanMixedFee` |
| 外链篮子、发行与跨入 | `BasketBTC`、`BasketETH`、`BasketMint`、`BasketNative`、`BasketFull`、`BasketDebit`、`Universal` |
| 聪网混合收付与跨链 C | `PlanNativeBasket`、`PlanNativeSplit`、`PlanNativeM`、`PlanNativeJoin`、`PlanNativeMFees`、`PlanNativeC`、`PlanNativeF`、`PlanNativeOrder`、`CrossC` |

定向执行某一组时，将表中的用例名依次传给脚本。脚本自动准备模块、编译测试和所需服务程序，退出时清理。

三链往返与历史验块可运行 `bash scripts/xap-plan-chain-e2e.sh Cross PlanRoundTrip PlanHistoricalCut PlanTargetReplay`。

- `TestAccountPlanRoundTrip` 验证 ETH 两条跨出收款分别登记，聪网和 BTC 收款、再花、跨链前后归集及历史补证。
- `TestAccountPlanHistoricalCut` 验证后续 ETH 铸造待核时，跟随节点可核验较早的 BTC 或 ETH 已提现区间。
- `TestAccountPlanTargetReplay` 保留 BTC 来源与聪网登记，替换 ETH 入账和付款块，按原位置恢复、核对再花。

仅验本链篮子和发行组时，使用 `bash scripts/xap-plan-chain-e2e.sh BasketBTC BasketETH BasketMint BasketFull`。按[白皮书 §7.1](../../../../xaplib/docs/xap-whitepaper-latest.md#operation-20261216)，跨出使用 `0x03 TRANSFER`，`0x04 WITHDRAW` 仅用于聪网原生提现，`0x05 BURN` 用于持有人主动销毁。`TestAccountCross` 名称中的 Cross 指跨链业务。这是定向验收入口。下文未带新规则标签的命令保留各自历史口径，不能据此判断新版已通过。

验收分支恢复时，运行 `bash scripts/xap-plan-chain-e2e.sh PlanChain PlanRecovery PlanFeeDraft PlanNativeFunds PlanETHFork Cross BasketBTC PlanTargetReplay PlanHistoricalCut PlanExport`。复用本地三链和 [Indexer 离线复核入口](../../../../xap-indexer/indexer/plan_publish.go)。

- BTC 撤销 6 块和 ETH 撤销 128 块且历史可核验时自动恢复。分别撤销 7 块和 129 块时，重新打开同库仍须停止发布。
- 复核结束但未确认时重开，或复核后再增加一个 BTC 块，原结果均不得发布。重新复核、确认并重开后，检查原发行、余额和费用。
- 登记时聪网观察到 BTC 122。来源只回交易池或改在 117 确认时不能恢复，当前 BTC 走到 123 也不能改变历史条件。在另一个 116 块重新确认后，检查原登记及两次聪网支付。已提区间的截止块只变哈希也须停发。

- 用跟随节点的真实批次边界中断重建，分别核对首次回退前、原始索引提交后、账本重建中、发布前和发布后。中断采用关闭写入器、重开同一数据库，直接读取持久化位置。此项不模拟断电。
- `TestAccountPlanHistoricalCut/ETH` 在第 387 块铸造待核时保留原库。完整执行到 386，索引到 387。若新旧分支共同祖先为 258，必须按 129 个旧块停发。

<a id="native-c-20261216"></a>

**M 单项披露。** `TestAccountBasketBTC`、`TestAccountBasketETH` 核对双方开封、跨链原序号、已花原件和换支。`TestAccountBasketMint` 覆盖直接发行，`TestAccountCrossC` 用另一节点复核同一收款码的不同收款项，`TestAccountBasketNative` 覆盖两笔原生跨出。篡改数量、部署、原序号或旧包含位置应拒绝，多资产篮子不得导出共用开封。还需核对实际查询内容。

**无效跨入。** `TestAccountBasketETH` 先让 BTC 的物理目标在 E 块末生效并实际再花。随后切换分支，让同一份已签原件在 E 块内花掉该物理目标。预期只保留合法费用，目标不生成 sUTXO，旧披露失效。原 ETH 扣款、登记和源链找零保持不变。核对重开和冷重放。

**公开流通。** `TestAccountBasketBTC` 核对 T 转入 M 不计入公开转账。`TestAccountPlanRune` 分页核对两笔映射的实际数量 35、15 和累计 35、50，原协议单独销毁的 50 不计发行。核对转账 20 后两户余额与冷重放。`TestAccountCrossC` 在一笔 BTC 付款中把第 0 项转入聪网 C，第 1、2 项转给两个 BTC T 账户。核对公开流水只列一个原件，保留第 1、2 项的序号、目标条件和整笔费用。

**私密销毁恢复。** `TestAccountBasketFull` 在两条外链逐笔核验并以每页一条恢复 BTC 的 1、2、2 和 ETH 的 2、3 GAS。核对旁观钱包空结果及冷重放。后续还需覆盖同块次序、换支、混入他人销毁。

**外链 M、F 销毁。** `TestAccountBasketFull` 沿用整篮付款参数，核对 BTC 的 M 部分销毁、M 找零再销毁、F 整额销毁和 ETH 的 F 部分及整额销毁。销毁记录不得变为收款，找零保留原序号 1。核对超额、夹带收款、手续费、公开累计及本地恢复。换支重收和改写指令仍待核对。

**外链 C 销毁。** `TestAccountBasketFull` 消费原例中的 BTC C 余额 1 GAS 和 ETH C 余额 5 个 `xapbirch`。ETH 先销毁 2 再销毁 3。核对每次 20 T GAS、无额外收款、本人余额和累计、公开承诺、费用及冷重放。换支和旧状态拒绝仍待核对。

**聪网 F 销毁。** `TestAccountPlanNativeF` 从 BTC 直接付给聪网 F 355 GAS。登记成熟后销毁 2，付费 200，按原序号 1 恢复 153。再销毁 3，付费 150。核对两笔第 0 项均不可花、本人分项及累计、其他钱包空结果、矿工实收、跟随节点与冷重放。独立 T GAS、聪付费和改写指令仍待核对。

**聪网 C、M 销毁。** `TestAccountPlanNativeC` 沿用混合付款后的余额，10 个 C 销毁 4 并找回 6，15 个 M 整额销毁，独立 T GAS 分别付 55 和 90。核对超额拒签、原序号、本人累计和收款计数，销毁项不可花、不可作为本地收款披露。核对跟随节点与冷重放。登记前序直接销毁、组合付费及换支仍待核对。

**聪网 T 销毁。** `TestAccountPlanNativeC` 接着使用 T 找零，依次销毁 30 和 20 GAS，另付 20 和 15 GAS。核对他人不能签名、一次提交、最后一笔无找零、销毁不可花、矿工实收、库存与公开累计、跟随节点和冷重放。多资产找零、聪与 GAS 合付、普通付款拒签销毁、换支重收仍待核对。

### 2026-12-16 聪网本链 C 与单资产跨链登记

在本页首组命令中使用 `-run '^TestAccount(PlanNativeC|PlanNativeBasket|PlanNativeSplit|BasketNative)$'`。本轮仅运行这四项，4 项通过，0 失败，0 跳过，退出码 0，包耗时 518.472 秒。四仓相关目录 1,310 个 Go 文件的合并指纹前缀 `de19c576aae47e5e` 在运行前后一致。普通构建和开发构建定向 `go vet` 通过。

| SDK 用例 | 秒 | 覆盖 |
|---|---:|---|
| TestAccountBasketNative | 295.11 | 两条外链分别登记、原生 M 再花，独立 DeAnchor 到 BTC 与 ETH，分别在 E+1 再花 |
| TestAccountPlanNativeBasket | 60.48 | 两笔单资产登记、本链多资产篮子、原生 M 拆分、重开及重放 |
| TestAccountPlanNativeC | 85.97 | 原生 T、C、M 五笔支付，查看恢复、拒绝重复提交、矿工实收和独立节点重放 |
| TestAccountPlanNativeSplit | 73.44 | 独立 GAS 前序、原生 M 收付、找零和转回 T |

[原生 C 付款](account_plan_native_c_test.go)由两笔独立 Anchor 开始。每一笔付款均使用实际资产前序和独立 GAS 前序，返回 T GAS 找零。下表是聪网完整签名原件，包含输入、输出、签名和证明。聪网本身承载 XAP，表内没有把完整交易长度计为 BTC 或 ETH 的 XAP 增量。

| 聪网高度 | 资产收付 | 签名原件字节 | 实收 GAS |
|---:|---|---:|---:|
| 34 | T 25 → C 25 | 689 | 35 |
| 35 | C 25 → 收方 C 10、自身 C 15 | 925 | 55 |
| 36 | C 15 → M 15 | 719 | 60 |
| 37 | M 15 → 同址 C 4、M 11 | 954 | 100 |
| 38 | C 4 → T 4 | 512 | 40 |

首笔的 `xapbirch` 原生 C 输出占 236 字节，ticker 在签名原件中出现一次。同一脚本同时收到 C 和 M 后，按模式恢复并花费 C，保留 M。五笔合计 290 GAS，另有 35 T GAS 未花。最终 25 个 `xapbirch` 对应 10 C、11 M 和 4 T。公开对账只能从净流量核实 21 个进入 C 与 M 的合计，细分数量由相应钱包开封核对。

<a id="cross-c-20261216"></a>

### 2026-12-16 外链间 T→C、C→C 和 C→T

使用当时的首组命令一次运行十项，未包含后来新增的 `TestAccountPlanNativeC`。通过 10，失败 0，跳过 0，退出码 0，包耗时 1,701.117 秒。四仓相关目录 1,306 个 Go 文件的合并指纹前缀 `a407dafd714eb7d3` 在运行前后一致。普通构建与开发标签定向 `go vet` 通过。该组只覆盖上面列明的路径，未运行其他分组。

| SDK 用例 | 秒 | SDK 用例 | 秒 |
|---|---:|---|---:|
| TestAccountBasketMint | 156.24 | TestAccountBasketETH | 385.82 |
| TestAccountBasketNative | 253.03 | TestAccountPlanExport | 255.64 |
| TestAccountBasketBTC | 139.22 | TestAccountPlanFeeDraft | 39.21 |
| TestAccountCrossC | 321.13 | TestAccountPlanNativeBasket | 47.36 |
| TestAccountCross | 32.67 | TestAccountPlanNativeSplit | 67.40 |

[单项收付](account_cross_c_test.go)从两条外链的收款地址查询已扣款的原项，按来源顺序翻页。先将 BTC 两笔付往 ETH C 的项目按相反顺序登记。ETH 第 129 块末合计收到 900 C GAS，第 130 块转出 800，第 131 块转出 100。BTC 第 131 块末这组待收 C 余额仍为零，第 132 块先执行本链转入 20，再在块末累计 500 和 350，第 133 块一次转出 870。聪网把两份独立 T 登记合并消费，付出 1,075 GAS，矿工实收 25 GAS。

| 单项跨出 | 转入 GAS | 聪网登记高度 | 宿主 B | XAP 载荷 B | XAP 增量 B | 完整签名 B |
|---|---:|---:|---:|---:|---:|---:|
| BTC C → ETH T | 5,000 | 32 | 162 | 168 | 180 | 342 |
| BTC C → 聪网 T | 1,000 | 33 | 162 | 180 | 192 | 354 |
| BTC T → ETH C | 300 | 34 | 162 | 362 | 377 | 539 |
| BTC C → ETH C | 600 | 35 | 162 | 359 | 374 | 536 |
| ETH C → BTC T | 800 | 36 | 113 | 180 | 182 | 295 |
| ETH C → 聪网 T | 100 | 37 | 113 | 179 | 181 | 294 |
| ETH C → BTC C | 500 | 38 | 113 | 410 | 413 | 526 |
| ETH T → BTC C | 350 | 39 | 113 | 413 | 416 | 529 |

转入数量来自测试钱包输入，C→C 的链上原件不公开数量。各行是来源交易的实际样本。BTC 增量包括承载输出，ETH 增量按同一签名字段宽度的空 calldata 载体计算，包含 RLP 长度差。每行的增量都已包含一份 128 B 证明。聪网登记是另一笔交易，不计入本表。BTC 收款码的签名长度可能使字节数略有变化。

最后分别重导 BTC 和 ETH 账户。BTC 的实际 C 余额为 800，ETH 为 0。两条链的公开 `NetToC` 分别为 900 和 −100。数量隐藏的转移不逐笔改写两链公开净额，合计 800 与本次钱包余额合计一致。另核对原件再次查询、跟随节点和空库重放。

### 2026-12-16 早期单项 C 跨出到 T

在首组命令使用 `-run '^TestAccount(BasketMint|CrossC)$'`。两项通过，失败 0，跳过 0，包耗时 298.213 秒，退出码 0。四仓相关目录 1,306 个 Go 文件的合并指纹前缀 `b778f2572deea18a` 在运行前后一致。普通构建和开发构建的定向静态检查通过。此版本没有从头重跑首组十项。

[本链收付和发行](account_basket_mint_test.go)用时 138.95 秒。同轮 C 转 T 样本中，BTC 宿主 205 B、XAP 增加 163 B、完整签名 368 B。ETH 宿主 113 B、XAP 增加 148 B、完整签名 261 B。两笔证明各 128 B，已包含在增量中。

[跨链收付](account_cross_c_test.go)用时 156.08 秒。四笔均从 C 直接扣款，只有目标端产生 T 收款，每笔另收本链 1,025 T GAS。BTC 低于最低费时签名前拒绝。

| 来源和目标 | 转入 GAS | 聪网登记高度 | XAP 载荷 | 对宿主原件的增量 |
|---|---:|---:|---:|---:|
| BTC C → ETH T | 3,000 | 32 | 168 B | 180 B |
| BTC C → 聪网 T | 1,000 | 33 | 180 B | 192 B |
| ETH C → BTC T | 800 | 34 | 180 B calldata | 未单独测量 |
| ETH C → 聪网 T | 100 | 35 | 179 B calldata | 未单独测量 |

ETH 第 129 块末收到 3,000 GAS，第 130 块转 900 GAS 到 C，随后两笔跨出共 900 GAS，三笔费用共 2,070 GAS，剩余 30 T GAS。BTC 第 130 块末收到 800 GAS，下一块转入 C。聪网把两笔独立登记的 1,000 和 100 GAS 合并支付，输出 1,075 GAS，矿工取得 25 GAS。收付、在途、余额重导、跟随节点及空库重建核对通过。ETH 跨出行仅计 calldata，不含宿主字段或 RLP 长度变化。

<a id="basket-native-20261216"></a>

### 2026-12-16 BTC、ETH 与聪网 M 双向转移

加入未花分页和本地占用后，按当时首组九项筛选（不含 `TestAccountCrossC`）从头执行，9 项通过，失败 0，跳过 0，包耗时 1,319.348 秒，退出码 0。四仓相关目录 1,304 个 Go 文件的合并指纹前缀 `1093f81eceb3a35a` 在执行前后一致。本地 HTTP 代理两次记录 `context canceled`，用例均正常完成。该组早于 C 跨出扩展。

其中 `TestAccountBasketNative` 用时 249.94 秒。两页未花查询、独立查看与钱包重导在第 34 块后均识别下一块可用的 100 GAS 和待成熟的 125 GAS。独立转出签好后，已占用的 10 GAS 不能重复签名，另一个输出的 35 GAS 仍可用。池中拒绝释放，收录后可清理占用。双向路径、费用、实际输出引用及重放结果与下文一致。

按首组命令将筛选改为 `-run '^TestAccountBasketNative$'`。[用例](account_basket_native_test.go)仅覆盖转入时，首次在出块后读取收款码时收到 `xap_index_not_ready`。夹具改为先等现有索引视图发布。复验通过，用例 103.15 秒，包耗时 106.106 秒，退出码 0。四仓本组 119 个 Go 文件的合并指纹前缀为 `ee3a89342f5fdd04`，运行前后一致。首组命令已加此项，历史 8 项结果保持原范围。

| 来源与用途 | 完整签名原件 | XAP 载荷 | XAP 增量 | GAS 手续费 |
|---|---:|---:|---:|---:|
| BTC T 分别跨出到 ETH T 和聪网 M | 719 B | 542 B | 557 B，包含载体开销 | 2,040 |
| ETH T 单项跨出到聪网 M | 575 B | 459 B | 459 B calldata | 1,035 |
| 聪网第 35、36 块各一笔 M 转 T | 各 343 B | 原生交易 | 未拆分 | 各 55 |

BTC 第 0 项和第 1 项分别在聪网第 32、33 块登记。第 1 项转入 100 GAS，实际位置为该次登记的 `R:0`。ETH 的第 0 项转入 125 GAS，在第 34 块登记。两份收入共用一个收款地址，仍能逐项核对。第一笔消费后重开节点并用空库重建，再消费第二笔。收方分别得到 45 和 70 GAS，跟随节点重放后两份收入均已花费。以上是跨链与原生转换场景，不能用作普通同链转账大小。

在同一用例接通反向 DeAnchor 后，定向复验通过，用例 296.80 秒，包耗时 300.293 秒，退出码 0。四仓相关目录 1,303 个 Go 文件运行前后合并指纹前缀为 `539796e4a7e51193`。该轮早于未花分页和本地占用的新增断言。

| 聪网块 | 用途 | 完整签名原件 | 其中证明 | GAS 手续费 |
|---|---|---:|---:|---:|
| 37、38 | 分别从 T 转回 M | 各 553 B | 未拆分 | 各 35 |
| 39 | 10 GAS 转入 BTC M | 563 B | 128 B | 0 |
| 40 | 35 GAS 转入 ETH M | 548 B | 128 B | 0 |

以上为聪网原生交易，证明已包含在完整大小中。BTC 在 129 块末以指定的真实输出入账，在 130 块花费。ETH 在 386 块末以聪网交易 ID 和序号 0 入账，在 387 块花费。两次首花各另付 55 T GAS。跟随节点和空库重放均未再出现这些已花输出。

<a id="eth-btc-m-20261216"></a>

### 2026-12-16 ETH 转入 BTC M 与物理输出再花

按首组命令把筛选改为 `-run '^TestAccountBasketETH$'`。在扩展后的用例上通过，未跳过。用例 294.04 秒，包耗时 296.906 秒，退出码 0。四仓选取的 107 个 Go 文件在编译和运行前后的合并指纹前缀为 `9b18bf36c228be1a`，证明参数摘要前缀 `94a86f6982463e44`。这次未重跑其余 7 项。下文首组 8 项的结果属于此前版本。

- BTC 实际收款输出是普通 P2TR 前序的 `vout 1`。错误地址的收款码被拒绝。ETH 第 264 块从含 100 GAS、5 个 xapbirch 的 M 篮子转出 2 个 xapbirch，原序号为 0，本链第 1 项找回 100 GAS 和 3 个 xapbirch。费用另付 1,100 T GAS。私密金额由本地钱包核对。
- BTC 收款人通过地址发现来源，聪网第 37 块收录组合登记。BTC 第 147 块未到账，148 块末重开后找到一项未成熟篮子。用同一输出再准备一笔跨入时被拒。第 149 块，付款实际花费指定前序，把 2 个 xapbirch 转回 BTC T，另付 55 T GAS。
- 撤回第 149 块并换成空块后，钱包恢复同一引用的 2 个 xapbirch。第 150 块重收原件，空库重放后仍可按 BTC 地址追踪为已花。25 个 xapbirch 在 BTC T、ETH T、ETH M 中分别为 4、18、3，公开净转入 M 量为 BTC −2、ETH 5。
- ETH 跨出签名原件 880 字节，宿主基准 113，XAP 增量 767，其中调用数据 764，含证明 128。后续 BTC 本链 M 转 T 签名原件 610 字节，宿主基准 312，XAP 增量 298。两行各算一笔，均不含聪网登记。
- 此项没有在登记后、到账前提前花费目标。该异常场景仍待决定处理规则，不能用正常路径通过代替。

<a id="btc-eth-m-20261216"></a>

### 2026-12-16 BTC 转入 ETH M 与单资产组合登记

用首组命令的 `-run '^TestAccountBasketBTC$'` 做定向复验。首次在 BTC 第 146 块签名前重建虚拟交易时，直接使用 ETH 地址作为 BTC 锁脚本，触发 `invalid native XAP transaction frame`。改为核对 ETH 地址后使用原付款承诺锁，保留通用帧校验。重跑通过，用例 127.82 秒，包耗时 130.582 秒，退出码 0。四仓本组 100 个 Go 文件的合并指纹前缀 `d68de7e41d63bf7a`，本轮 BTC 篮子参数摘要前缀 `40c25b2a766591e5`。

- BTC 第 145 块把 130 GAS 和 3 个 xapbirch 放到一个 M 输出。第 146 块用它向同一 ETH 地址转入 105 T GAS 和 2 个 M xapbirch，各占一项。本链 `vout 0` 找回 25 GAS 和 1 个 xapbirch。第 147 块花掉该找零，把最后 1 个 xapbirch 转入 ETH M，25 GAS 保留在 BTC M。上述私密金额来自本地钱包核对。
- 聪网第 34 块按第 147 块第 0 项、第 146 块第 0 项、第 146 块第 1 项分别登记。ETH 第 257 块没有可查的目标篮子。第 258 块末重开后，每页一项找回两个不同的未成熟输出。第 259 块用两份完整引用转出 3 个 xapbirch 至 T，另付 105 T GAS。空库重放后，两项仍可追踪为已花，未花查询为空。该资产在 BTC、ETH 的公开净转入 M 量分别是 3 和 −3，聪网另有 2。
- 下表均为签名原件的序列化字节。XAP 增量含 BTC 载体开销，载荷含证明，不重复相加。表中不含聪网登记或 ETH 后续消费的字节。

| BTC 高度与操作 | T GAS 费用 | 宿主基准 | XAP 增量 | 其中载荷 | 其中证明 | 完整签名交易 |
|---|---:|---:|---:|---:|---:|---:|
| 145 本链 T 转 M | 35 | 205 | 559 | 544 | 128 | 764 |
| 146 跨出至 ETH T 和 M，BTC M 找零 | 2,105 | 312 | 804 | 789 | 128 | 1,116 |
| 147 跨出至 ETH M，BTC M 找零 | 1,100 | 312 | 732 | 717 | 128 | 1,044 |

对同一版代码再从头运行首组命令，8 项通过，失败 0，跳过 0，包耗时 802.400 秒，退出码 0。上述 100 个文件在两次运行前后指纹一致。集中运行的 BTC 和 ETH 篮子参数摘要前缀分别为 `971e2ad5ff0a81ce` 和 `5bf195e4daae0e84`。本地 HTTP 代理记录一次 `context canceled`，用例未报失败。该组只覆盖本节列出的接口和场景。

两组聪网用例各自收录两笔独立单资产登记，再合成一个本链双资产篮子。`TestAccountPlanNativeBasket` 中 325 GAS 分为 80 T、30 M 和矿工收入 215。`TestAccountPlanNativeSplit` 中 325 GAS 分为 45 T 和矿工收入 280，25 个 xapbirch 分为 10 M 和 15 T。两组均核对重开和跟随节点重放。

### 2026-12-16 较早的单资产登记和直接发行到 C

以上首组命令在本机 Bitcoin Core regtest、Geth dev 和聪网开发链上运行。修正后从头运行 8 项，全部通过，失败和跳过均为 0。包耗时 764.145 秒，退出码 0。本轮涉及的四仓 94 个 Go 文件在定向复验与整组验收前后的合并指纹为 `befbb2d8507438c5`。本轮 BTC、ETH 篮子参数摘要前缀分别为 `498af99e284686d8` 和 `667c3bbb363861d4`。

| 用例 | 耗时（秒） |
|---|---:|
| `TestAccountBasketMint` | 129.56 |
| `TestAccountBasketBTC` | 42.50 |
| `TestAccountCross` | 32.91 |
| `TestAccountBasketETH` | 144.50 |
| `TestAccountPlanExport` | 261.81 |
| `TestAccountPlanFeeDraft` | 39.44 |
| `TestAccountPlanNativeBasket` | 47.97 |
| `TestAccountPlanNativeSplit` | 62.57 |

- 首轮用时 540.096 秒，4 项通过，4 项失败。`BasketETH`、`PlanNativeBasket` 和 `PlanNativeSplit` 在聪网第 32 块都只选入了两笔登记中的第一笔。开发链出块器现按来源链及 `P:n` 去重，逐笔核验后可同块选入。`PlanExport` 在第 39 块的测试预期沿用了旧费用。两笔原生付款的矿工实收是 35 加 25，共 60 GAS。按实际前序及输出修正了提现前后的供应断言。4 项定向复验全部通过，包耗时 518.123 秒。上表只计随后的整组结果。
- BTC 第 130 块的一个跨出项同时列了两种资产。已签原件只扣合法费用，没有本金变动或可登记来源。ETH 第 134 块的两项独立跨出分别是 30 GAS 和 2 个 xapbirch。第 1 项组合登记到 BTC，第 0 项登记到聪网。第 2 项本链 M 找零在第 135 块转回 T。重开、空库重放后，两种资产的在途量均为零。
- 聪网 SDK 拒绝用一笔 DeAnchor 转出双资产输出。同组另有两次单资产 DeAnchor，在第 43、44 块分别转出 25、100 GAS 到 ETH。核验时聪网保留 120 GAS，在途 125 GAS，目标记账位置均为 ETH 第 516 块。
- 聪网第 32 块可同时收录两笔独立登记。本链用同篮 GAS 付费时，325 GAS 分为 80 T、30 M 和矿工所得 215。独立前序付费时，325 GAS 分为 45 T 和矿工所得 280。两条路径都保留总量 25 个 xapbirch。
- 两条链直接发行到 M 和 C 均在首个成熟位置转回 T。C 发行与转换共用本次生成并核对摘要的一套开发参数。下表只量普通收付和转换。证明参数未定版，耗时只记录本次执行。

单位为序列化字节。BTC 从签名原件扣除 XAP 载体输出。ETH 保留同一 EIP-1559 签名宽度，用空 calldata 重编码比较，增量含 RLP 长度变化。XAP 增量已包含载荷，载荷已包含证明。

| 收付 | 宿主基准 | XAP 增量 | 其中载荷 | 其中证明 | 已签整笔 |
|---|---:|---:|---:|---:|---:|
| BTC T→C | 205 | 398 | 383 | 128 | 603 |
| BTC C→C | 205 | 398 | 383 | 128 | 603 |
| BTC C→T | 205 | 163 | 151 | 128 | 368 |
| ETH T→C | 113 | 343 | 340 | 128 | 456 |
| ETH C→C | 113 | 341 | 338 | 128 | 454 |
| ETH C→T | 112 | 148 | 146 | 128 | 260 |
| BTC M→M，含找零 | 355 | 776 | 761 | 128 | 1,131 |
| ETH M→M，含找零 | 113 | 762 | 759 | 128 | 875 |
| ETH M→两项跨链 T 和本链 M 找零 | 113 | 633 | 630 | 128 | 746 |

两条链的 M→M 都消费一个含 100 GAS 和 5 个 xapbirch 的篮子，支付 30 GAS 并保留双资产找零。C→C 是本链一付一收。BTC 收款授权含变长 DER 签名，首轮与本轮 C→C 的 XAP 增量为 397 和 398 字节，证明均为 128 字节。ETH C→T 两轮宿主基准分别为 113、112 字节，XAP 增量同为 148 字节。这些样本不设协议长度上限。

#### 补验 BTC M 来源

整组结束后仅扩展已有的 `TestAccountBasketBTC`，按首组命令将筛选条件改为 `-run '^TestAccountBasketBTC$'`。用例通过，用时 69.28 秒，包耗时 71.906 秒，退出码 0。上述 94 个文件的合并指纹前缀为 `2127b34ece3724b9`，运行前后一致。BTC 篮子参数摘要前缀为 `834bc45093c5143a`。本地 HTTP 代理记录 1 次 `context canceled`。本次补验没有重跑另外 7 项。

- 第 136 块将 30 GAS 和 5 个 xapbirch 转成一个 M 输出。钱包拒绝把两种资产塞进同一跨出项。改用第 0 项转 20 GAS 到 ETH、第 1 项转 2 个 xapbirch 到聪网，另付 2,085 T GAS。第 2 项用同一个本链 M 找零输出保留 10 GAS 和 3 个 xapbirch。
- 将 BTC 第 137 块换成空块，旧输入恢复，付款地址查不到跨出。原件于第 138 块重新收录。两项跨出不占 BTC 输出，重导后从 `vout 0` 找回第 2 项，在第 139 块再花。签名整笔 947 字节，宿主基准 312，XAP 增量 635，其中载荷 620、证明 128。该长度不含后续聪网登记。
- 收款方各自按地址发现一项。在聪网第 32 块同时收录两笔登记。ETH 第 129 块末到账，第 130 块支付 5 GAS，另付 15 GAS。空库重放后核对两种资产均无在途余额，xapbirch 在 BTC 和聪网分别为 3 和 2。

### 2026-12-16 较早的本地定向结果

**历史记录。** 下列涉及第 116 块切换费率或启用 C 的结果仅对应当时的构建，当前验收条件见本页开头。

首组 8 项通过，无跳过，退出码 0，包耗时 791.391 秒。四仓源码指纹前缀分别为 xaplib `ccc0934a1e31950f`、Indexer `f4ddb82ae2298c1d`、SDK `158752e59eba17f3`、聪网 `5b8dfd2b3ebe004a`。运行前后一致。测试 HTTP 代理记录 4 次 `context canceled`。首组运行时 `TestAccountCross` 只核对了切换两侧费表和激活后实际收付。跨切换点的原件重收另列。

- ETH 第 260 块的 T 销毁成功，累计发行 100，转出 40，销毁 20，收付人各持 40。BTC 两次提现共 1,030 GAS，ETH 两次共 145 GAS。已结算区间不能再次提取。
- 聪网用同篮 GAS 付费时，300 GAS 中 80 回到 T，30 转入 M，190 归矿工。独立前序付费时，300 GAS 中 45 回到 T，255 归矿工。两者的 25 个 xapbirch 均保持守恒。

两条外链的 M 普通转账均消费一个含 100 GAS 和 5 个 xapbirch 的输出，支付 30 GAS，找回 70 GAS 和 5 个 xapbirch。另付 100 T GAS。BTC 为第 132 块，ETH 为第 131 块。单位为序列化字节。XAP 增量已包含载荷，载荷已包含证明。

| 链 | 宿主基准 | XAP 增量 | 其中载荷 | 其中证明 | 已签整笔 |
|---|---:|---:|---:|---:|---:|
| BTC | 355 | 776 | 761 | 128 | 1,131 |
| ETH | 113 | 762 | 759 | 128 | 875 |

BTC 扣除本笔 XAP 输出后保留所有实际输入、见证及其他输出。ETH 将该笔 calldata 清空，按原签名宽度重新编码计算基准。本组是双资产、两个 M 输出，旧版单项转账不直接计算降幅。证明参数摘要前缀为 BTC `701d04d668e5d5dc`、ETH `8dba8b321ef95ca8`。以上均为隔离开发链观测值。

第二组 4 项通过，含历史验块的 BTC、ETH 两个子项，无跳过，退出码 0，包耗时 721.622 秒。组间只调整 SDK 测试和说明，SDK 源码指纹为 `e61e8903af5fed53`，其余三仓与首组相同。运行前后四仓一致。两组共 11 个不同主用例，交集为 `TestAccountCross`。

- 同一份 BTC 签名原件在 115 高度按 215 GAS 最低费执行，自愿支付 1,015 GAS。撤回该块后归集归零，原件回到交易池，116 高度最低费变为 1,015 GAS。原件字节和 XAP 标识不变，最终只有一次收费和一条登记。
- ETH 第 129 块末入账 40 GAS。换支后恢复收入，旧费用撤回，同一原件重收只结算一次。ETH 的一笔两目标转账分别向聪网和 BTC 各付 25 GAS，费用 2,020 GAS。跟随节点分两次补齐 BTC 回款，已收的 15 GAS 付款费用不重复扣除。
- 后续 ETH 铸造待核时，两台节点可以导入更早的 BTC 或 ETH 提现。未就绪期间新提现和出块仍受限制。
- 本轮范围为已启用的 T 路径、外链本地 M 篮子与聪网原生 M。未覆盖新版 M 篮子跨链、C/F 收付及深度重组后的持久化停发与人工恢复。旧实验的跨链 M 结果不能替代新版验收。

第三组分支恢复 8 项通过，未跳过，退出码 0，包耗时 314.715 秒。源码指纹前缀为 xaplib `ccc0934a1e31950f`、Indexer `131ab01126292b32`、SDK `5c15d9af1b485b56`、聪网 `5b8dfd2b3ebe004a`。四仓运行前后一致。测试代理记录一次 `context canceled`。本组覆盖以下场景。

- BTC 6 块、ETH 128 块替换自动恢复。BTC 7 块、ETH 129 块替换后停发并跨重启保留。BTC 分支恢复后，中断复核、复核后链头改变和过期版本均不能发布。再次复核并显式确认后重开，部署只收费一次。
- 已提现的 BTC 123 块只改哈希，两台节点都停止发布。原分支恢复并人工确认后，累计提现仍为 1,030 GAS。
- BTC 来源重新确认在 117 时，当前链头达到 123 也未获准恢复。重新确认在另一个 116 块时，原有两次聪网付款、收款余额与矿工收入均能核对。
- 复验 BTC 双资产篮子、跨费表重收、ETH 换支、目标入账与再花。此组未在原始索引和账本重建的中间位置中断进程。

第四组恢复和重放 10 项通过，未跳过，退出码 0，包耗时 934.875 秒。运行前后源码指纹一致，xaplib `ccc0934a1e31950f`、Indexer `b62a73b1a0ac62ae`、SDK `81588d69b144bc19`、聪网 `5b8dfd2b3ebe004a`。本机 HTTP 代理记录一次 `context canceled`。先前历史验块的 BTC 子项在 ETH 换支后仍要求旧视图，改为核对新视图后单独通过，再纳入本组。覆盖跟随节点在恢复各阶段关闭并重开，以及 ETH 已索引 387、完整执行 386 时撤回 129 个旧块的停止条件。没有模拟断电。

### 单资产登记的适用范围和待验项

- `TRANSFER` 每个跨出项对应一次 Anchor、DeAnchor 或组合登记，一项只允许一种资产。不同资产可分列不同输出，原始收款序号不重排。本链多资产收款、找零和独立的 GAS 费用不计入这个限制。构造时拒绝违规收款，外链已签原件若费用合法而业务违规，保留一次费用并拒绝全部本金操作。
- BTC、ETH 的 M 篮子可选择外链或聪网 T 目标，跨出项不创建源链余额。首组与补验分别覆盖 ETH 和 BTC 双资产 M 来源的两项跨出。BTC 来源另核对源链换支与 ETH 收款再花。新版篮子跨链直接收为 M 已分别验证 BTC → ETH 与 ETH → BTC。与聪网之间的直接 M 收款见上方 `TestAccountBasketNative` 的分组记录。上述 T 的 BTC 目标用 P2TR，ETH 目标用 EOA。
- 本地新规则构建按 BTC 部署高度识别 `11`，仅从 116 开始解释为 C。本次首组已核对加载开发验证参数后的 C 实际铸造、转换与恢复。激活前后同一份 C 部署的切换未在此组验收。F 仍缺少新账户路径的收款与花费验证，不能凭条款下发可执行的铸造报价。

## Bitcoin 账户

在 `sat20wallet_dev/sdk` 运行 `sh scripts/xap-account-regtest.sh`。默认使用工作区缓存的 Bitcoin Core 31.0，可用 `--bitcoind` 指定本机可执行文件。测试在临时目录创建独立 regtest 节点，使用本轮生成的 HD 账户和真实 P2TR 资金。普通构建不启用 `xap_account_regtest` 测试标签。

脚本从相邻仓库构建临时 Indexer，默认选取以下 8 组用例，包括 7 组公开 T 和 1 组开发网 M。仅验证 M 可加 `--m-only`。脚本显式启用 `xap_m_account_research` 标签，M 实例使用本次生成的临时验证钥。宿主接收交易后还需核对账户账本与费用。完整范围见[技术实现文档第 9 节](../../../../xaplib/docs/xap-implementation-latest.md)。

| `TestAccountBTCRegtest` 后缀 | 核对内容 |
|---|---|
| `FundingAndReorg` | HD 地址取得真实 BTC 资金，撤块和恢复后核对未花状态 |
| `Boundaries` | 精度和供应边界、签名覆盖。两账户共同签署 PSBT，重复指令真实入块后不收费，消费找零时由最后输入的账户独立代付 |
| `Fees` | 两批 GAS，零最低费时自愿付费，扣费后余额不足，区间归集、逐块成熟、固定视图、空库重放与原库重启 |
| `Issuance` | 固定 GAS、保留名和同名部署换支、SelfMint 权限、按 ticker 付款、整批与窗口、最大余额、原子销毁、分页复算、同库重开、6 块和 7 块换支 |
| `Lifecycle` | 多资产、多收款、预检与失败收费、空库重放和再花，调换同块交易顺序，两个在线 Indexer 与中断后原库重启对账 |
| `Holdings` | T 持有第 9 种普通资产，重导 HD 钱包，跨页核对部署，旧视图拒绝，分别转出旧资产和新资产并空库重放 |
| [`TInputSize`](account_t_inputs_regtest_test.go) | 前序按项数和字节分批核验，跨批重复、已花费和链头变化均在签名前拒绝。核对 16 至 304 个输入的代表性样本、完整签名大小、回执丢失后的原 TxID 查询、重导后复算收款并再花、双 Indexer 和空库重放 |
| `Private` | T→M、M→M、M→T。比较收到一笔 30 和十笔 3 后支付 7 的证明及交易长度。核对新增收入、收款授权、错误证明与旧版本收费、精度 18 的第九种资产全额转回、空库重放、换支、同块扣款及整块提交前后中断恢复 |

提交前中断由测试子进程执行。它使用同一开发库和验证钥，通过正常的 Indexer 读取 Bitcoin Core。在同块第二笔扣款引用第一笔结果且实际证明通过后立即退出。测试先核对尚未追块的原库，再以常规 Indexer 启动并通过 SDK 对账。测试专用退出逻辑只编入测试程序。

**M 持仓容量需单独验收。** 常规 `Private` 在收到第 10 种资产后，用先前的真实余额快照付清一种旧资产，再重导钱包并支付 amber 和 GAS。`sh scripts/xap-account-regtest.sh --m-capacity` 将全额付款改为部分付款，要求新扣款版本仍持有 10 种资产时也能完成相同的两笔转账。当前 9 槽实验参数下，余额恢复成功，两笔付款都在生成证明时失败，脚本返回非零。此项独立于默认回归。

## 方案 A 本地三链联调

合并证明前的分组守恒版本在 2026-12-16 完成 38 项，退出码 0，包耗时 4627.048 秒。包括 BTC 与 ETH 各两项扣款的反向登记、恢复和再次付款。分项字节见[技术实现第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)。

在现有 MintM 流程中，同一已签批次还要在替换分支上按 ticker 重新解析。改变同名部署的先后、登记位置和总量上限，重新核验完整批额、费用、成熟及冷恢复。

紧凑版的核对项包含单笔收入和多笔收入的同一 M 付款证明、已绑定收款、空块引用、失效引用、整笔守恒、冷重放及换支。BTC 的 Statement 另验一次冷启动，要求 20 + 20 GAS 收入可用独立的早期宿主资金付 25 加费用 15，拒绝多付 1。

沿用模块的端到端流程，在 [BTC](account_plan_statement_test.go) 和 [ETH](account_plan_eth_m_test.go) 的 T 转账、首次 M 收款和已绑定 M 收款中分列 XAP 载荷、实际增量、宿主基准和签名整笔。BTC 增量含整个 OP_RETURN 输出。ETH 保留 EIP-1559 其他字段和签名宽度，以清空 calldata 重新编码后的长度作基准，计入 RLP 长度差。证明和授权已计入载荷。旧 sUTXO 对照数据及样本条件见[技术实现第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md#普通转账的链上字节对照)。

在 `sat20wallet_dev/sdk` 执行。测试自建 Bitcoin Core regtest、Geth dev 和进程内聪网回归节点。默认读取工作区 `xap-indexer/data/cache` 下已有的 Bitcoin Core 31.0 和 Geth。SDK 与 Indexer 使用同一条回环 HTTP 连接配置。仅测试控制端直接操作节点。使用现有 E-T 临时依赖文件加入节点 ffldb 所用的 LevelDB，仓库模块文件保持原样。

`Chain`、`NativeExit`、`RoundTrip`、`HistoricalCut`、`ETHM`、`ETHMintM`、`ETHOutputs`、`ETHJoint`、`MRows`、`MExport`、`MNative`、`MExit`、`Export` 和 `TargetReplay` 的长段 ETH 成熟等待用本机 Geth dev 的 `dev_addWithdrawal` 每次提交一个零额标记，逐块核对父哈希、唯一标记和零笔交易，到达指定高度再核对索引哈希。仅在一次性回环 Geth 启用该测试 RPC。标记不增加余额。临时 Geth 使用 `--txpool.nolocals`，防止本地交易跟踪器在换支后自行重发已撤下的拨款。`ETHFork` 的两笔普通自转保留真实签名和 nonce 断言。`HistoricalCut/BTC` 在取证后将 ETH 第 131 块从零额标记换成签名的普通自转，两条分支的该块都不含 XAP 指令。

2026-12-15 通过的 24 项之后新增 `HistoricalCut`、`ETHM`、`ETHMintM` 和 `NativeM`，首轮共 28 项。新增项目的预期与已验结果分开记录。修正前的定向验收中，晚到节点首次导入含 `WITHDRAW` 的历史区块失败。BTC 来源停在聪网第 34 块，ETH 来源停在第 35 块。历史取证与新业务分开后，两条路径均在首次 28 项运行中通过。该轮 26 项通过，`Issuance` 和 `NativeM` 失败。2026-12-16 修正后重新从头运行，28 项全部通过，包耗时 1799.556 秒，退出码 0。详见[技术实现文档第 6.4、9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)。随后加入 `MExport` 和 `NativeSplit`，共 30 项。首次合并运行 30 项全部通过，包耗时 1915.340 秒。该轮 `MExport` 仅含 BTC M 转 ETH M，新增反向、同一 E 逆序登记和换支检查另计。再加入 `MNative`、`MExit` 后的 32 项结果见同一文档第 9.4 节。在 34 项入口中加入的聪网原生 M 合付和双资产整笔转换仍保留。36 项入口另含 ETH T 多收款和聪网多笔 M 合并支付。2026-12-16 独立重跑该入口，36 项主用例均通过，含 4 个通过的子用例，无跳过，包耗时 2,431.456 秒，退出码 0。各笔指令及原件字节见技术实现文档第 9.4 节末。37 项入口另含 ETH 本链 M 多资产、多收款。旧逐条守恒版本命令退出码 0，耗时 2,748.591 秒，保留日志缺七项逐项终态。下方 38 项入口还包括分项跨链和合并守恒证明。单独复现时仅把下方的 `-run` 表达式改为 `^TestAccountPlanHistoricalCut$`，两项均须通过。

```sh
(
  set -eu
  tmp=$(mktemp -d /private/tmp/xap-plan-chain.XXXXXXXX)
  trap 'rm -f "$tmp/compact-et.sdk.mod" "$tmp/compact-et.sdk.sum" && rmdir "$tmp"' EXIT
  python3 scripts/xap-compact-et-modfile.py . "$tmp/compact-et.sdk.mod"
  tags=badger,xapnative,xap_m_account_research,xap_m_compact,xap_m_plan_a,xap_plan_chain,xap_account_regtest
  go list -modfile="$tmp/compact-et.sdk.mod" -mod=mod -tags="$tags" -deps -test ./wallet/xap > /dev/null
  go test -mod=readonly -modfile="$tmp/compact-et.sdk.mod" -tags="$tags" -count=1 -v -timeout=120m -run '^TestAccountPlan(Chain|Deployment|Shared|Rune|MixedFee|Issuance|MintLimits|MintM|Mints|MHistory|MViews|Recovery|ETHFork|ETHM|ETHMintM|ETHOutputs|ETHJoint|MRows|MExport|MNative|MExit|NativeM|NativeMFees|NativeBasket|NativeJoin|NativeSplit|NativeHistory|NativePayment|NativeFunds|NativeBlock|NativeExit|RoundTrip|HistoricalCut|TargetReplay|Supply|Funding|Export|Statement|FeeDraft)$' ./wallet/xap
)
```

- [TestAccountPlanChain](account_plan_chain_regtest_test.go) 核对 BTC 部署成熟处的两次聪网观察、ETH 开放位置、实际执行前状态、缺少本链 T GAS 时的拒签和收录后不扣费、零余额与未知资产、过期视图和空库重放。Geth 读取中断时拒绝提交，恢复后由 SDK 经同一 Indexer 提交宿主签名器产生的未备费原件，对照回执和空库重放后的原件。使用零额标记推进 Geth，分别在 128、129、130 块核对 SDK 的开放高度和费用成熟区间。部署的铸造窗口只含第 130 块，核对 `ETHMintBatch` 在窗口前、窗口内和窗口后分别返回等待、整批报价和窗口关闭。重放时确认未备费的交易没有产生 ETH 发行记录。使用已到账 T GAS 的铸造另见 `TestAccountPlanExport`。断开 Indexer 到 Geth 的读取，核对 BTC 费用、ETH 余额和聪网出块均暂停。恢复后用同一客户端核对 ETH 费用区间。之后在本用例独占的 Geth 上从 130 回到 2 并替换 128 块，核对共同祖先、重放结果及旧视图失效。再回到 1 并替换第 2 块，核对旧分支退掉 129 块时停止发布，`PlanProgress` 同步报告 `reorg_exceeds_limit` 且不返回旧分支位置。同步验证 `ExternalPosition` 只按所选聪网块判断 BTC 和 ETH 来源深度，按 `H < E` 区分边界，拒绝错误哈希和未确认的聪网高度。 [按页检查](account_plan_commitment_test.go)两份真实的聪网 coinbase，拆页续读并拒绝缺证、跨块混用和链序变化。按 BTC 与 ETH 交易 ID 核对当前确认数与历史后续块数，ETH 达到 128 个后续块时保留原有拒付判定。 另查 `FeePoolAt` 和 `MatureFeeRange`，核对 ETH 尚无成熟块与成熟截止块为 2 但归集为零两种情况。
- [TestAccountPlanShared](account_plan_shared_test.go) 两个钱包各自重建原件，三个实际 BTC 输入分担两份本金。检查首位账户超额、改动约定、缺签和整笔完成。另用独立 BTC 前序签署第二笔，按原件顺序收进同一块。两笔均为两付两收，各收 30 GAS。首笔分摊 40、10 并分别入账 45、5，第二笔首位账户不足，只保留费用。核对独立命名、条款变化和空库恢复。继续用钱包铭刻 Ordinals DID，在同块先转让、后收录旧授权，核对合法费用、新持有人部署和历史归属。
- [TestAccountPlanRune](account_plan_rune_test.go) 由钱包在本地 BTC 链刻蚀 100 单位 Runes。两笔分别显式销毁 35、15 并同笔发到 T，剩余 50 仅销毁。核对签前余额和费用、撤回及重收、分批成熟、无法事后补铸、T 转账及冷重放。记录 BTC 宿主、Runestone 输出、XAP 输出和签名整笔字节。
- [TestAccountPlanMixedFee](account_plan_sat_test.go) 用旧版 `satoshinet-regtest-tx.go` 在临时目录构建测试工具。本机 L1 夹具用 `gettxout` 核对本轮锁定的 BTC 前序，并通过 `/regtest/v3/bitcoin/rawtx/batch` 仅返回该笔交易在 Bitcoin Core 的已确认原件。核对聪网普通支付、原生资产登记、两个输入和两份输出、少付、矿工少收、原件追踪、真实找零和冷重放。旧锚定模块使用进程内链选择，按现有串行入口执行。
- [TestAccountPlanDeployment](account_plan_deploy_test.go) 由两个付款账户签署同名部署。BTC 第 118 块交换两笔原件的顺序，检查历史输入、签名、发行者、批额、重复部署的合法收费和换支后 ETH 铸造资格。 在同一链头分别查 T 为 122 和 124 的费用，两个 Indexer 均须核对第 116、118 块的截止哈希、按深度成熟的 15、20,022 GAS 以及相应待成熟金额。
- [TestAccountPlanIssuance](account_plan_issue_test.go) 由另一位付款人替部署者公开铸造两批，各付 105 GAS。核对窗口首尾和额度用尽。撤回第二批，在窗口关闭后重新收录同一原件，核对费用、有效批次、待成熟余额和空库重放。
- [TestAccountPlanMintLimits](account_plan_issue_test.go) 对固定 GAS 剩余一批核对重复 Nonce 拒签、新 Nonce 自愿付费和用尽额度。另以 8 位精度、默认上限部署普通资产，发行后只余一个最小单位。继续发一整批或仅发余数都须拒绝，成熟后按地址明细和批次历史核对余额。
- [TestAccountPlanMintM](account_plan_mint_m_test.go) 分别由部署者 SelfMint、其他地址 PublicMint，向同一离线收款人直接铸造两种 M 资产。核对真实原件、独立授权与收入证明、最低费 110 T GAS、自愿多付至 111 T GAS、业务失败只收费、撤回后逆序重收和第六块块首成熟。替换成熟块，比较有无同块 T→M 的余额和费用。分别验证 `H = E` 时尚不能花和聪网继续确认后可以花。同库重开、空库重放、HD 重导和 M→T 再花后对账。
- `MintM` 在同一账本继续核对[转换后以公开 T 跨出](account_plan_mint_m_test.go)。BTC 第 132 块把 25 amber 从 M 转到 T，第 133 块转至聪网，收款项还包含 25 GAS。核对待登记的唯一来源、聪网第 32 块登记、第 33 块确认和第 34 块实际付款。重开节点并让 Indexer 从空库重放，核对原部署、发行量、费用和另一种 M 资产。跨链段使用公开 T，无私密跨链证明。
  - 回程使用同一笔资产。聪网第 35 块用 D3 退回同篮 25 amber 和 10 GAS，在 BTC 第 145 块末入账，第 146 块转 25 amber 回 M。跟随节点先见到 BTC 原件，未见回程时只收 20 GAS。补齐后复算同一笔收入和原费用，认证范围推进前仍不能花这笔收入。随后核对两个节点与空库重放的认证根、公开供应和两份历史披露。
- [TestAccountPlanExport](account_plan_export_test.go) 用真实 BTC 部署、铸造和独立宿主前序，覆盖 ETH 单项、拒绝单个跨出项含两种资产、本链多资产、同址同额两项、BTC 自转与 ETH 和聪网混合收款，以及两个 BTC 输入向另一钱包的聪网地址付款。收款方只凭 TxID 和已签原件复核，逐项比较收款条件、费用、余额、序号和尺寸，使用聪网节点的原生 T 编解码核对输出。验证待成熟、低于最低费、费用超过余额、总付款超过扣费后余额、跨视图、原件不符和前序已花。第 129 块普通 T 转账使余额由 100 降到 99，换支至空块后恢复 100，空库复核同一份原件。选取两笔原件经本地 Indexer 提交。另在独立分支收录一份同一跨出项含两种资产的签名原件，验证本链与跨出本金均不生效、合法费用只收一次。核对余额不足时仅收费、换支后重新扣款、撤回及重收、在途总额、独立登记和第二节点重放。
- 同一用例在聪网交易池提前放入候选。第 32、34 块由出块器从池中选择一笔成熟登记。未成熟的登记留池等待。第 33 块在测试中指定三笔登记顺序，另验同块结算。三块均由临时矿工构造，经过 PoS 审批、落盘和独立节点跟随。在第 32、34 块分别重取已签与未签提案，核对返回原件相同，且不重新取来源或签名。改动 coinbase 见证中任一项时拒绝重取。核对 `H:n` 定位、`P:n` 登记、来源未成熟拒绝入块、同笔同额不同项分别入池及登记。检查 Anchor 和 DeAnchor 未携带观察高度。核对聪网原生 T 输出、ETH 同一 E 的收入次序、E 块内提前消费失败和 E + 1 付款。随后用 ETH 本链 T GAS 铸造、再付和销毁，在原实例、独立节点和空库对照五份 EIP-1559 原件。独立节点跟随至尚缺 BTC 部署成熟证据的父块时，拒绝钱包查询、候选准入和出块，但继续核验下一历史块。
- `Export` 由 SDK 经同一 Indexer 提交 BTC 到聪网和 BTC 到 ETH 的登记。两类登记都模拟一次丢失回包，核对钱包按 R 查回原件、未重发、池中和已登记状态不同。经同一 HTTP 入口拒绝附加观察高度或改动收款条件的登记。独立节点和空库核对原件及收录路径。测试仅以节点直接读池和构造区块核对实际结果，另保留节点的重复和无效登记检查。
- `Export` 的付款方从 BTC 地址逐页恢复来源，排除只收费的失败业务，核对四项混合收款和两项同额收款。将未登记的一项移出交易池，再从原来源重建，确认另一项登记不变、来源费用只收一次。独立节点固定 ETH 高度 130，补齐聪网第 32 至 34 块。检查第 129 块内的提前付款仍失败，第 130 块的付款从费用不足变为成功，随后同一 E 再增加一项收入，收款与费用保持不变。
- `Export` 的 ETH 收方用 `ETHTHoldings` 从地址发现资产。未登记时列表为空，登记后在第 128 块可见在途 1,004 GAS，第 129 块末入账。铸造 100 后核对待成熟量。用两页分别读取 GAS 与新资产，换地址、链头变化和同链头重放后拒绝旧游标。收方 HD 重导应找回 25 GAS 和 40 新资产，核验期间未就绪的节点不得返回空列表。
- `Export` 的[收款方恢复](account_plan_deposits_test.go)覆盖仅收费、撤链、原件重新收录、同脚本的本链和外链收款、同址同额分项跨页。先登记同一来源的第 1 项。第 0 项掉池后，仅凭收款地址找回并重建该项，与付款方重建的原件一致。核对更换地址、目标链、链头或重放标识后旧页失效。独立节点和空库均按来源顺序找回登记顺序相反的两项。
- `Export` 继续用[原生多资产付款](account_plan_basket_test.go)核对第 32 块单独登记的 75 GAS 和第 33 块单独登记的 70 xaproute。首次登记后，70 xaproute 仍在途。第 35 块付给同一地址两项，合计 35 GAS 和 50 xaproute，找回 5 GAS 和 20 xaproute。第 36 块收方从 HD 重导，合并两项付回 10 GAS 和 50 xaproute。两笔分别验矿工实收 35 和 25 GAS。核对少付一个最小单位 GAS、多转一个代币的拒绝，以及原持有人余 15 GAS 和 70 xaproute、收方付清后仍可按地址找回两条记录。对照独立节点和空库重放。
- [TestAccountPlanTargetReplay](account_plan_arrival_test.go) 由 BTC 转出 40 GAS，经聪网第 32 块组合登记。ETH 在第 129 块末入账，第 130 块付 25 GAS，收 15 GAS 费用。余额归零后仍能查到原始到账。对比按 ETH 收款地址和按 `H:n` 查询的交付记录。回到第 128 块时两个节点均暂停发布，替换第 129、130 块后拒绝旧哈希和旧游标，恢复 40 GAS。第 131 块明确重交原签名交易，核对两个节点和空库重放只入账、结算和计费各一次。
- [TestAccountPlanNativePayment](account_plan_payment_test.go) 通过同一 Indexer 提交 BTC 原件、提交和跟踪登记、取得原生付款前序、核对部署和提交聪网已签原件。第 32 块登记 25 GAS，第 33 块候选拒绝提前花费，第 34 块收录同一份签名原件。检查只有一次 HTTP 付款提交，按本地 TxID 跟踪 `unknown`、`pending`、`mined`。入池后尚无收录记录，签名原件和拟付费用应已可查，确认账本仍保留原输出。移除矿工费用时拒绝审批。用 `NativeMinerFees` 确认登记和待收录付款不产生矿工收入。收录后按矿工地址找回 coinbase 真实输出，对照节点 UTXO 和付款差额，普通收款地址的矿工收入仍为零。核对收款 10 GAS、矿工 15 GAS、原登记已花、重复消费被拒，以及独立节点和新库重放后的 SDK 查询、供应总额和 BTC 费用。
- [TestAccountPlanNativeBlock](account_plan_inventory_test.go) 从 65 GAS 登记开始。第 34 块付款后保留两项 20、25 GAS，矿工收到 20 GAS。用同一钱包分别签署两笔普通付款，费用 15、16 GAS。入池不改已确认的未花总额。出块器从池中同时选择两笔，第 35 块产生 5、9 GAS 两项收款和一个 31 GAS 矿工输出。要求过期链头和相差一个最小单位的汇总均被拒绝。独立节点与空库重放逐项核对。
- [TestAccountPlanNativeFunds](account_plan_native_funds_test.go) 在第 32、34、36 块后分别关闭并重开聪网节点数据库。从 BTC 转 65 GAS 给另一离线钱包。收方仅按地址查到已扣款来源并重建登记，付款地址查不到该收款项。收方重导后以成熟输出向同一收款地址付 20 和 25 GAS，矿工收 20 GAS。收方仅凭重导的 HD 地址分两页找回两个前序，合并付回 20 GAS，矿工收 25 GAS。交易池收到合并付款后模拟钱包丢失回包，按本地 TxID 找回原件，确认只提交一次。验收跨地址、同链头重开和空块推进后的续页失效，核对两个节点和空库重放的未花输出与供应。按矿工地址分页找回第 34、36 块的两笔收入，核对 45 GAS 加收方余款 20 GAS 与 65 GAS 的聪网总量一致。首笔收入已可读时，若末块缺少 coinbase 证明，整次查询不得返回部分结果。最后连续替换 6 个、2 个 BTC 旧块，先保留已登记来源再撤下原扣款。检查两台服务同时停止发布，地址账单与可花输出均返回未就绪，节点无法取得出块视图，恢复原分支后须重新复核并确认，再重开核对账目。
- [TestAccountPlanExportInputs](account_plan_export_inputs_test.go) 仅检查宿主前序分批读取与账户提交，按需单独运行。1、100、101 个 BTC 输入分别给同一付款账户的一笔 25 GAS 跨出提供资金。三笔的 XAP 指令均占 151 字节，封装为 BTC 输出共新增 163 字节。核对每笔只提交一次，只收一次 215 GAS，不把 BTC 输入数当作 XAP 业务容量。
- [TestAccountPlanHistoricalCut](account_plan_cut_history_test.go) 分 BTC 和 ETH 两种费用来源。每组用三台节点和一笔真实签名的提现。池主消费聪网第 32 块登记的 25 GAS，找回 5 GAS，矿工收 20 GAS。已导入提现的两台节点须核对实付和防重。落后一块的第三台节点须能核对原前序及两条外链的高度和哈希。后续 ETH 铸造缺证时，钱包、新提现和出块均应保持未就绪。要求 `ProcessBlock` 能导入已签、含 `WITHDRAW` 的历史区块，随后补齐后继块并换空库重放。跨库比创世标识及三链位置，同库费用和供应还须共享重放标识。用 [PlanProgress](plan_source.go) 区分待核与追平，逐次核对三链哈希，聪网哈希以节点按高度读取的结果为准。ETH 原件推进至第 131 块并在该高度换支时，第 130 块应仍为首个待核位置。另一组应报告第 387 块。追平后两组均须清除待核位置。
  - 在同一父块上分别核对实际截止区间、错误截止哈希、BTC 和 ETH 同高异哈希，以及 ETH 截止块等于第一笔待核交易所在块。新提现、入池、模板及 PoS 签名仍应拒绝。导入后，在补证前检查旧父块失效、实付进度和重复截止块拒绝。`RoundTrip` 另检查截止块晚于第一笔待核交易所在块。
  - `BTC` 在聪网第 34 块登记 105 GAS 给 ETH 账户，第 35 块结清 BTC 第 102 至 123 块的 430 GAS。第 36 块才确认部署成熟，允许 ETH 第 130 块铸造。第三台节点读到有效费用凭据后，在读取超时前替换 ETH 第 131 块。保持 BTC 分支、聪网父块和 ETH 第 130 块铸造原件不变，要求旧凭据失效，聪网仍在第 34 块，前序未花且费用未提。重新取证后导入同一份已签的第 35 块，只结算一次。追平后应有 430 GAS 已提、10,000 GAS 可提、聪网 455 GAS、ETH 待成熟费用 105 GAS 和待成熟发行 100。
  - `ETH` 在聪网第 34 块登记 345 GAS 给 ETH 账户。ETH 第 130 块跨出 25 GAS 并付费 215 GAS。聪网第 36 块结清 ETH 第 1 至 130 块的费用，第 37 块登记本金，BTC 第 135 块末到账。ETH 第 387 块铸造仍缺聪网第 38 块的观察时，已导入提现的节点还须能核实原扣款并接收第 37 块。追平后应有 ETH 已提 215 GAS、待成熟费用 105 GAS、待成熟发行 100、在途为零，聪网 240 GAS，BTC 可提 10,430 GAS。
- [TestAccountPlanRoundTrip](account_plan_roundtrip_test.go) 先从 BTC 登记 25 GAS 到聪网，结清截至 BTC 第 116 块的 215 GAS 费用，随后另转 1,045 GAS 至 ETH。ETH 先用一笔交易分别转出 25 GAS 至聪网与 BTC，扣一次 420 GAS。收方仅凭地址恢复来源并分别登记，聪网一项再经 D3 转至同一 BTC 地址。BTC 第 134 块核对在途，第 135 块末合计入账 50，第 136 块付出 35 并扣 15。跟随节点按顺序补入两笔到账，在同一 BTC 链头核对原付款从费用不足变为只收费、最后整笔生效，累计只收 15 GAS。跟随节点与空库重放都核对原始项序号和供应。随后替换 BTC 第 135 和 136 块，分别重收矿工费前序与付款原件。两台节点都须按原登记重建 50 GAS，撤回旧付款和费用，重收后恢复余额零和同一笔费用。
  - 用余下的 575 GAS 在 ETH 第 387 块支付铸造费用 105，第 388 块再跨出两项并付费 420。新的跟随节点在缺少第 387 块铸造所需的聪网记录时，应能核验第 130 块跨出的两项历史登记。铸造和后续跨出均不可用，钱包、新提现、入池和新区块检查仍不得通过。按 ETH 付款地址分页找回两笔相同指令，检查中间铸造页无跨出仍能续读、错用地址与旧视图均被拒绝，已登记项不重复显示为待登记。补齐后核对铸造未成熟额 100、GAS 在途 50、ETH 已成熟费用 420 与未成熟费用 525。确认 BTC 已提进度仍在原截止块，累计已提 215 GAS，聪网持有 240 GAS。
- [TestAccountPlanNativeExit](account_plan_exit_test.go) 在聪网第 34 块收录 25 GAS 的独立 DeAnchor。核对真前序、零费、禁止重花、ETH 待到账、E 块末到账与 E + 1 付款，随后用独立节点和空库重放。`ETHFromNative` 在途、到账和付清后均应仅凭地址找回原件，另一地址查无该项。若回执将 E 推后一块，SDK 须拒绝整页。
- [TestAccountPlanStatement](account_plan_statement_test.go) 用真实双签原件核对最后一项输入承担费用，偿付和收款分别入账。验证旧页续读、只推进聪网时丢弃未完成的 BTC 页、换空库重导、余额不足的自转被拒，以及足额自转后再付清。 重导时先按地址发现 GAS，再核对明细、找回前序并付清。仅聪网块头推进时，正在读取的空持仓页也必须失效。
- [TestAccountPlanFunding](account_plan_funds_test.go) 从两个 HD 钱包查询原生前序。核对超过一页的已确认输出、99 和 100 次 coinbase 确认、同链头重开、内存池变更、付款收录、换支回池及重收。冷重导时由 SDK 从同一端点找回付款原件，两个 Indexer 核对宿主状态及账户扣费。 `ExternalEvent` 对未知交易及普通宿主转账返回未找到，对内存池交易返回未就绪，重收后只采用新块位置。
- [TestAccountPlanMHistory](account_plan_history_chain_test.go) 用两笔 T→M 收入核对 E 两侧的显示和可花余额、旧引用、聪网空块推进、保持同一端点自动补算、原分页标识失效、M→T 签名、收录、单次手续费、公开转换净额、费用成熟和冷重放。随后同一账户收到尚未覆盖的 amber，钱包须能在本地列出两种持仓。用已认证的 GAS 实际支付另一地址，检查新扣款和新收入在聪网继续确认前后的可花状态，复核旧引用不能重用已扣款的版本。两次 M 扣款均从同一端点重查 BTC 费用前序，收录后比对原件和 XAP 事件。 另按 BTC 块高和哈希选回第 120 和 126 块，核对首次覆盖位置、同高换支、已发生的扣款以及同库重开后两种历史续页失效。 最后用单独的查看能力比对两种资产的五项收支，检查 M→T 后的支出金额和最新绑定。 从 T 地址历史分别核对两次转入 M、一次转回 T 和纯 M 付款的公开费用。 在同一付款地址核对公开 T 列表和本地恢复的 M 持仓。查看两次查询的请求，均不应带出该地址仅以 M 持有的 amber 名称或部署 ID。
- [TestAccountPlanMViews](account_plan_view_chain_test.go) 启动三个独立 M 钱包和一个仅用 T 的费用付款人。分别用查看能力恢复交错收付、同笔扣款和自收、已付清的历史。核对刚好落在 E 的扣款与收入、空块推进后重导签名再花、同一原件换支重收、空库重放和费用归属。
  - 单项披露由查看方分别选取 T→M、联付扣款、同地址同额的第二项收入和单笔 M 收款。第二次联付扣 45，付款人自收 15，另一地址分别收 15 和 15，协议费 50 GAS。按序号 1 披露的材料不能用于序号 0。在 `MintM` 中另验同额的直接发行与 M→T，不得替换成熟高度或交叉使用盲化量。核验方只用同一 Indexer 的公开原件。核对代付人不能导出其他人的项，替换账户、方向、序号、部署、金额或盲化量时拒绝。撤链及换块重收后拒绝旧材料，新材料在空库重放后仍可核验。
- [TestAccountPlanRecovery](account_plan_recovery_test.go) 启动两个独立的聪网节点与 Indexer。验证一侧暂停时另一侧继续出块、历史同步、BTC 六块换支撤销 ETH 部署和 BTC 费用、T 回落时 E 保持不降、原件再次收录。最后在一个 Indexer 上验证七块换支停止自动处理。同时核对第 111 块在两次观察中的成熟度、已撤回的第 116 块哈希和第 117 块重收的费用。 按部署交易 ID 查询，撤回回池时等待，重收后不能将先前的聪网观察当作已经看见第 117 块。 外链停读时不能返回部分费用。T 回落时费用截止高度从 115 降至 110，重收的 10,000 GAS 全部待成熟。
- [TestAccountPlanETHJoint](account_plan_eth_joint_test.go) 使用带有一把分组守恒验证钥的本地参数。一个 ETH 账户用一笔原件支付两个收款项，每项含 GAS 和 xapbirch。检查 39 GAS 拒签、最后一项授权和跨项合计、同资产合并扣款、旧引用签名、重复扣款只收费、按原件恢复第二个收款项、单项披露与再花。核对 300 GAS 中 40 留在 T、100 在 M、160 计费，25 xapbirch 中 10 在 M、15 转回 T。
- [TestAccountPlanETHOutputs](account_plan_eth_outputs_test.go) 从 BTC 转入 200 GAS 和 25 xapbirch，签署两笔各含三项收款的 ETH T 原件，后两项给同一地址。检查少付 1 GAS、末项收款人为预编译地址和末项超支时拒签。两笔依次收录，首笔付出 49 GAS 和全部 xapbirch，次笔只扣合法费用，每笔收费 25 GAS。按地址逐页核对原件、余额、重开及跟随节点，分列 XAP 指令与完整签名原件字节数。
- [TestAccountPlanETHMintM](account_plan_eth_m_test.go) 按公开窗口直接发行 25 到 ETH M，核对 109 GAS 拒签、110 GAS 正常收费、独立授权与 nonce、换支重收、128 块成熟、认证边界、重导和转回 T。
- [TestAccountPlanMExit](account_plan_m_exit_test.go) 把聪网 100 M GAS 拆为两笔真实输出，分别整额转至 BTC 40 和 ETH 60。核对收款授权、原件、零费、无本地可花输出、重复提交、按地址发现、E 块末到账、认证覆盖、冷恢复和单项披露。两边于 E + 1 转回 T。跟随节点先核对缺少 D3 时的合法扣费，补齐后核对两笔原件、余额和费用。
- [TestAccountPlanMNative](account_plan_m_native_test.go) 同时加载账户和聪网参数。BTC M 100 和 ETH M 60 分别转至两个没有聪网前序的离线收款人。错误收款授权或不同的原生承诺须在签名前拒绝，登记不得重复，未成熟时拒绝花费。核对按地址找原件、单项披露、两次原生花费、跟随节点及冷重放。最终两个公开输出分别为 75、35 GAS，两笔矿工实收共 50。区分 XAP 数据量和完整宿主交易大小。
- [TestAccountPlanMRows](account_plan_m_rows_test.go) 在相同实例中完成 BTC M 转 ETH M 再返回。BTC 用两个双资产收款项，ETH 返回两项双资产、一项单资产。两笔均使用同址收款，按原序号分别登记。检查逆序落地、同址分页、六条和七条的证明分组、少付附加费、冷重放、原序号披露和付清。
- [TestAccountPlanMExport](account_plan_m_export_test.go) 从 BTC 账户的 100 M GAS 跨出 30，另转 485 T GAS 支付 ETH 费用。核对 229 拒签、230 成功、按地址恢复、组合登记和提交回包丢失。ETH 在 129 块末到账，认证后转 20 回 T，再将 7 和 3 分别私密转回原 BTC 账户和另一离线账户。两笔逆序登记。BTC 第 130 块末两户分别显示 77 和 3，其中旧收入剩余的 70 可花。认证后替换 BTC 第 130 块，冷重放并重导两个账户，核对两次披露，在 131 块将 77 全部转为 T。三次私密跨出都只在各自源链扣款，聪网不产生可花中间项。独立跟随节点在 BTC 和 ETH 已分别到达第 131 和 260 块时，从头导入聪网历史。分别核对聪网第 32、34 和 37 块之后的业务、费用、供应和已披露项目。分开报告 BTC 载荷、BTC 增量、ETH 调用数据和各自完整签名大小。
- [TestAccountPlanNativeSplit](account_plan_native_split_test.go) 从两个独立登记的输出构造本链公开篮子。合并支付 25 GAS 后留下 25 个 `xapbirch` 和 300 GAS。检查 M 付款 10、M 找零 15、找零转回 T，凭查看能力核对两份开封、独立节点重放和实际矿工收入。两项金额之和、透明余额和矿工实收都从原件及未花状态核对。
- ETH 和聪网的本链 M 用例另核对单项披露。收付方分别恢复，第三方仅凭选定项开封和同一实例的规范原件核对。撤链后旧位置的材料应失效。
- [TestAccountPlanNativeBasket](account_plan_native_basket_test.go) 由一笔 BTC T 分两项跨出，分别登记 325 GAS 与 25 xapbirch。两个前序成熟后，本链合并支付 25 GAS，生成含 300 GAS 和 25 xapbirch 的输出。整笔转入 M 后，用另一钱包恢复同一承诺内的两个余额，重开后付出 30 GAS 到 M，找回剩余篮子并转回 T。新费表三笔最低费分别为 35、100、55 GAS。旧费表分别为 20、40、25 GAS。核对原件、部分金额拒签、共用盲化量不用于单项披露、矿工收入和独立节点重放。
- [TestAccountPlanNativeJoin](account_plan_native_join_test.go) 重开后选两笔 80 M GAS，支付 90 和 30，找回 40 M GAS。另用 175 T GAS 支付 85，找回 90。检查重复输入、超支、末项授权、三份独立开封、首位收款人再转 T 及跟随节点重放。核对最终 70 M、155 T 和矿工所得 175 GAS。
- [TestAccountPlanNativeMFees](account_plan_native_m_fees_test.go) 先将 220 T GAS 拆分为两笔 100，支付 20 GAS。T→M 支付 35 聪。M 付款 40 并找零 60，支付 20 聪和独立的 50 T GAS。剩余的 60 M GAS 转 T，支付 15 聪并从本金扣 25 GAS。再用 35 T GAS 和 10 聪付清第四笔的费用，核对 50 GAS 全额转入 M、无 GAS 找零。核对少付、重复前序和不可找零时拒签、四笔签名原件、交易池与矿工的两种实收、连续找零、重复提交拒绝、重开和私密余额恢复。
- [TestAccountPlanNativeM](account_plan_native_m_test.go) 用两份各 100 GAS 的 BTC 登记，依次执行聪网 T→M、M→M 和 M→T。核对实际前序、35、45、25 GAS 矿工实收、两人重导、未花与私密净额、同库重开、独立节点和空库重放。参数只在用例内生成，校验错误的实例配置不能重开原库。
- [TestAccountPlanETHM](account_plan_eth_m_test.go) 从 BTC 用同一笔登记转入 190 GAS 和 25 个 `xapcedar`，核对 ETH 本链 T→M、M→M、M→T，离线收款授权、HD 重导、空块引用、实际签名原件、EIP-1559 燃气与独立的 T GAS 费用。在准备和签名之间插入 ETH 空块，按新视图复核第 132 块引用和原证明。第 131 块尚未覆盖时按块选择须等待。第 134 块后按哈希重选第 132 空块，核对首次覆盖的聪网块、E = 260 以及已经生效的支出。用查看能力复核收支。追加无关 BTC 部署后从旧恢复结果准备 M→T，引用保持有效，签名时的费用和 nonce 取自新视图。临时分支重复扣款只收合法费用。替换最后两块后，第 135 块的原哈希、原认证引用和基于该分支的付款准备均须失效。重收仍引用共同祖先的 M→T，SDK 对账及空库重放均应得到甲 100 T GAS、乙 0 GAS、费用合计 90 GAS。清除临时累计凭据后，两种资产各转入一次 M。旧引用不能补计后到的收入。甲把 10 个 `xapcedar` 转入乙的 T，再用新导入的钱包按同一第 139 块认证引用恢复，付 5 M GAS。中间应拒绝重复使用 `xapcedar` 的旧扣款版本。最后应有甲 15 个 M `xapcedar`、乙 10 个 T `xapcedar` 和 5 M GAS、费用合计 185 GAS。以上为待验预期。
- [TestAccountPlanETHFork](account_plan_recovery_test.go) 在第 2 块保留一次自转，第 3 块仅资助临时地址的宿主 ETH，第 4 块收录另一笔转账。先用不匹配的创世块核对提交请求数为零。第 4 块的提交在 Indexer 返回后模拟 SDK 丢失回包，用本地交易 ID 查回同一签名原件，核对没有自动重发。两套服务各按收发地址重读历史，每页一笔，比较原件、费率估算、实际燃气和未备本链 T GAS 的结果。只在本用例独占的 Geth dev 撤回最后两块并替换，核对服务暂停、旧续页失效、自转保留、撤下的交易不计入历史。换支并重新资助后，显式再提交同一原件，第 6 块重收后重开空库核对。 最后在同一页的两次原件读取之间只推进聪网，验证钱包丢弃整页，并在新视图重新读到同一自转和第 6 块的收款尝试。
- [ETH 逐资产账单](ethereum_plan_t_history.go) 复用 Chain 和 ETHFork 的 EIP-1559 原件。前者同时核对申请铸造的资产与 GAS 账单，区分发行批额、协议费授权和实收。后者检验自转、异址转账、同高换支、重收、重开及跨页游标，在第 7 块另收录最低费少一个最小单位的销毁。用两套 Indexer 核对原件与未发生变动的余额。这两项未跨入 ETH 的 T GAS，只验证拒付。`TestAccountPlanExport` 覆盖跨链入账后成功收付、发行及再花。
- [TestAccountPlanNativeHistory](account_plan_chain_regtest_test.go) 通过节点真实的普通输入和花费记录，核对一入一出少付 15 聪时的处理。启用方案 A 的本地节点在入池、选交易、模板检查和接块时拒绝少付，原视图继续就绪。独立的普通 regtest 节点接受相同原件，分别用一笔和四笔普通花费生成含两笔和五笔交易的对照块，核对所有已花前序、首个同级交易 ID、一层和三层交易树路径，以及区块头中的交易根。冷读对照库时，账本须拒绝认证这两个少付区块。
- [按资产查询公开流通](account_plan_transfers_test.go) 复用 `Supply`、`Statement`、`Export`、`TargetReplay` 和 `MViews`。用真实签名原件核对转账与销毁、代付与自转、混合跨出序号、同额分项、两条外链换支和空库重放。检查费用、私密付款、转换和到账记录没有被另算成公开转账。映射到所有者账单和供应分项，核对视图变化后拒绝续页。
- [TestAccountPlanSupply](account_plan_supply_test.go) 按部署身份核对发行、铸造待成熟、两个 BTC T 地址的持有量、销毁和费用分段。销毁 20 后再次申请铸造整批，核对签名前拒绝和原件收录后只收合法费用。撤回并重收两笔原件，比较两套服务与空库重放的各项总额。核对第 131 块换支前后的单块实收和累计归集额，分别在聪网观察到 BTC 131 和 137 时判定同一来源的深度。公开持有人每页一条，核对待成熟、转账、销毁后的余额与两项合计，换支及同链头冷重放后旧游标均须失效。空库重放后核对销毁和失败的铸造都未改变成功批次清单。地址明细另验铸造待成熟、空块成熟、跨页重算、同块销毁与收费失败、换支和空库重放后的旧续页失效。按地址发现两种资产时每页取一条，分别核对资产精度、待成熟与可花数量、换地址、仅聪网推进、同高换支与空库重放。
- [TestAccountPlanFeeDraft](account_plan_fee_draft_test.go) 核对 BTC 102 至 116 块归集的 215 GAS。第 33 块观察到 BTC 122，第 34 块提取。池主消费成熟的 25 GAS，支付 20 GAS 网络费，取回 5 GAS 找零。核对签名前后无副作用、真实入池与收录、换池主和金额错误、换用新输入重复相同截止块、矿工收入及供应。 重开后用第一笔提现所得支付第二笔的网络费。第二笔仅结清 117 至 123 块新增的 15 GAS，累计已提 230 GAS。
  - 先替换 BTC 第 124 至 129 块，保留已提现的第 123 块。随后将同一笔付款原件重新收录到区块哈希不同的第 123 块，核对两台节点停止对外提供费用和可花输出、停止准备新区块。恢复原分支后须显式复核并确认，重开后核对原提现进度。旧费表合计 230 GAS，新费表合计 1,030 GAS。
- `Export` 还用[同一套签名与费用核验](account_plan_fee_draft_test.go)核对 ETH 首次提现。ETH 保持在第 260 块，按聪网第 34 块和第 36 块分别查到成熟归集 0 和 120 GAS。两段 1–130 和 131–132 分别归集 15 和 105 GAS，另有 25 GAS 待成熟。独立节点、聪网重开和空库重放核对同一截止块哈希。测试钱包从地址找回单独登记的 25 GAS，在第 40 块提取 120 GAS。按提现前后的观察点分别核对金额、未提区间和另一条链的进度。
  - 第二次 ETH 提现时只推进 Geth 至第 388 块，旧聪网观察仍有 25 GAS 待成熟。新观察后由同一钱包使用首笔所得支付 20 GAS，提取 133 至 260 块新增的 25 GAS，累计已提 145 GAS。核对提现前观察、跟随节点及冷重放。
  - [ETH 收款恢复](account_plan_exit_test.go)接续使用第二次提现的两个输出。在聪网第 43、44 块各将一份转至已有三项 BTC 组合登记的同一 ETH 地址。只应按原序查到 25 和 100 GAS 两笔独立转出，每页一笔，E 均为 516。核对聪网剩余 110 GAS、在途 125 GAS、ETH 已提 145 GAS，跟随节点结果相同。换收款地址或同链头重开后，旧页不得续查。
- 费用区间复用 [Supply](account_plan_supply_test.go) 的已收录原件。核对第 122、131、202 块的截止哈希与分段实收，撤链的起点和重复截止高度必须被拒绝。第 102 至 202 块分两次查询，第二批包含一笔新付款。批间只推进聪网块时应返回 `ErrChanged` 且无明细。
- [TestAccountPlanMints](account_plan_mints_test.go) 先核对 SelfMint 的付款人和部署成熟高度，再用真实 GAS 零费批次和 BTC 第 122 块两笔铸造核对授权、接收人、实际协议费和累计发行额。分别读取单条页和完整页，替换同高区块并交换两笔顺序，核对原游标失效、空库重放和第 128 块的成熟状态。
- 上方主命令中的 `MintM`、`Export`、`NativePayment`、`NativeFunds`、`NativeBlock`、`NativeExit`、`TargetReplay` 和 `FeeDraft` 使用聪网 PoS。这八项的本地矿工仅在 `xap_plan_chain` 与 `xap_account_regtest` 同时启用时接入[临时签名器](../../../../satoshinet_dev/mining/plan_template_regtest.go)。单独验证 PoS 时，在 `satoshinet_dev` 运行 `go test -mod=readonly -tags=xap_plan_chain -count=1 -run '^TestPlanChainPOSAcceptance$' -v -timeout=4m ./blockchain`。该用例控制外链位置，核对真实节点审批、落盘及重取。费用分支在临时库中预置两项各 100 聪的测试前序，核对 14 聪拒绝、15 聪足额、17 聪自愿多付、矿工实收 32 聪及花费记录。

复验公开流通查询和共用的铸造查询时，保留上方三链主命令的全部标签，使用 `-run '^TestAccountPlan(Export|TargetReplay|Supply|Statement|Mints|MintM|MViews)$'`。可用 `-run '^TestAccountPlanTargetReplay$'` 单独核对 ETH 换支。2026-12-15 首轮 6 项通过，`TargetReplay` 在第 130 块比较交易 ID 时失败。改为与已核对的事件 ID 比较后，定向复验通过。详见[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md#94-逐资产独立的实现选择)。

复验登记、提现、独立转出和 BTC 载体时，上方命令使用 `tags=badger,xapnative,xap_plan_chain,xap_account_regtest` 和 `-run '^TestAccountPlan(NativeExit|FeeDraft|Export|ExportInputs|NativeBlock|NativeFunds|TargetReplay)$'`。该组不含 M。 仅复验待到账核对和提现时使用 `-run '^TestAccountPlan(NativeExit|FeeDraft|Export)$'`。

复验聪网矿工收入时，用同一组不含 M 的标签和 `-run '^TestAccountPlan(Chain|NativePayment|NativeFunds|Export)$'`。多资产收付由 `Export` 核对两次各 25 GAS 的实收。只核对已确认的报酬记录和供应，未执行报酬再花。

复验聪网真实未花输出对账时，保留不含 M 的标签，使用 `-run '^TestAccountPlan(Chain|NativeFunds|NativeBlock|Export)$'`。这组覆盖查询视图、来源换支、同块多笔付款、两种资产在同一输出、三类未花输出并存及重开恢复。

## 方案 A 的 BTC 收入、换支与签名

[TestAccountMPlanABTCPreflight](account_m_plan_a_preflight_test.go) 单独比较 1、9、10、257、1,000 种持仓的签名交易。按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)的同名命令运行。固定 SDK 钱包、收款授权、付款金额和成熟的 BTC 前序。只为首种资产累计一次收入，再对五个块末分别证明和签名。核对完整原件、虚拟大小、扣款标记、一次性承诺及 Core 的中继预检，清空凭据后逐笔验证并由收款方重导解密。M 登记和收入来自夹具，五笔均不广播，也不进入 Indexer 结算。

在工作区根目录按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)末尾的命令运行 [TestAccountMPlanABTCSignedIncome](account_m_plan_a_preflight_test.go)。使用本地 Bitcoin Core、临时 Indexer 及 gnark 递归证明，无需 Nova。该用例独立于上面的默认脚本。

1. [收入与换支流程](account_m_plan_a_regtest_test.go)先收录两笔 T→M 转换。第二笔撤回后核对余额和费用，再将原件重新收录，比较在线、空库重放和同库重开的历史引用。
2. 从恢复的 100 M GAS 生成付款证明，随后补足 30 T GAS 和原生前序。重导钱包，沿用原历史引用，通过包级 `SignBTCAccount` 签名。检查完整原件、收款授权、证明和 Bitcoin Core 的 `testmempoolaccept` 结果。
3. 签名的 `SendM` 不广播。预检后确认前序未花费、交易未入池、各 Indexer 的费用与余额不变。仅在本地研究账本重放签名原件解出的付款，核对双方恢复、重复扣款拒绝和旧分支引用失效。聪网覆盖由夹具提供。

## 方案 A 的 BTC 单项结算

**待统一验收的 SDK 路径。** 在 SDK 启用 `xap_account_regtest` 和下述方案 A 标签。给长前缀用例的 SDK 和 Indexer 同时加 `xap_m_long_prefix`。按[接入顺序](README.md#bitcoin-开发网-m-账户)走 `RestoreBTCM`、`PrepareIncome`、`PrepareBTCM`、在线签名和原件提交。对照组单独保留原离线签名、地址扫描和独立重放。不要将对照组的结果计为新入口通过。

- [完整历史](bitcoin_plan_history.go)只读同一个端点，逐页核对实例、链头、重开标识、父块、事件顺序和认证引用。两次固定视图的查询之间不得混入其他分支。重开后即使链头不变，旧分页请求也须失效。冷恢复要求每个成功 M 事件都有原件和完整前序。用双资产同块两笔成功付款强制每页一项，逐笔比对重组前后的签名原件，失败业务不得占用 M 位置。对同一块以 `markers_only` 再查，两次成功扣款对应两个按规范顺序排列的标记。换支后标记跟随交易顺序变化。该查询不得携带事件、密文、证明、交易原件或前序。原件暂缺时已确认的标记仍可读，冷恢复必须等前序补齐。
- [签名前预检](bitcoin_plan_payment.go)使用 `markers_only` 从所引块核对当前分支，查看后续扣款是否已经使用本次标记。用新的可花 BTC 前序隔离判定原因。首次提交时若有新块，复核原引用、签名块、账本重开标识、当前标记使用情况、查看绑定、资金和整笔业务，提交字节保持不变。检查请求中不出现待用标记或私密 ticker。
- 本批重点核对空块、三地址交错、同账户双资产、单资产补入遗漏收入和 M→T。只有经过 SDK 签名、Core 收录和 Indexer 入账的付款才计入完整链路。检查合法费用、旧引用、撤回重放及收款方再花。

[TestAccountMPlanABTCSettlement](account_m_plan_a_settlement_test.go) 的独立命令见[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)。只在本轮临时 regtest 运行，同时为 Indexer 和 SDK 启用 `xap_m_account_research`、`xap_m_compact` 和 `xap_m_plan_a`。该用例在 Core 预检之后，通过现有 SDK 广播入口向本地节点提交签名原件，核对真实收录与 Indexer 结算。

1. T→M 转入 100 GAS。用 HD 钱包重导的查看能力恢复收入。从链上真实前序支付矿工费，T 余额另付协议费。
2. 首次支付 60 GAS 时，用同一引用、授权、金额和 BTC 前序做两次有效签名。按需生成的离线对照只做 Core 预检。另一笔先经 `RestoreBTCMAt` 重导并用 `PrepareIncome` 在内存准备一份收入终态证明，再通过 SDK 确认收付内容、在线签名、预检并提交。两份原件的扣款标记相同，一次性承诺不同。取用过的证明再次生成付款必须失败。
3. 撤回第一笔付款，检查扣费和事件一起撤回。在替代分支重新收录同一原件，再经 SDK 选定新引用，在线签名并支付剩余 40。新准备的证明不能用于已撤回的旧引用。用离线对照核对证明错误、失效分支、`H = E` 和已用标记均只收合法费用。
4. 比较两个在线实例、同库重开和空库重放的分页历史。清空本地累计凭据，按成功事件核对付款方累计扣款、版本及收款方解密结果。短前缀下在第 124 块重开账本。收款方已收录 100 GAS，应只有 60 可用。付款方最新扣款未获覆盖，查询可付金额和准备下一笔都应返回未就绪。聪网历史为固定夹具，未覆盖真实跨链登记和生产 SDK 在线预检。

单独记录累计、提前准备、确认后至签名完成、确认后至 Core 预检和确认后至索引结果可查的耗时。确认时从重导付款方 HD 密钥前开始计时。各终点是累计耗时，不能相加。本机主动出块时间只用于核对实验流程。

## 方案 A 的 BTC 认证范围推进

[TestAccountMPlanABTCAdvance](account_m_plan_a_advance_test.go) 验收白皮书第 4.2、4.3、5.3、5.4 节的 BTC 付款、恢复和重放。使用[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)的单项结算命令。保持外部 Indexer 的构建命令不变，仅在 SDK 的 `go test` 把标签改为 `-tags="$tags,xap_account_regtest,xap_m_long_prefix,xap_m_advance_regtest"`，选择 `-run '^TestAccountMPlanABTCAdvance$'`。单独运行该组。

外部 Indexer 使用前六块聪网确认夹具，E=122。SDK 测试进程链接的 Indexer 使用同一前缀加后三块，E=142，沿用原区块读取器、账本和 HTTP 服务。各临时库分别从空库同步，使用同一个 Bitcoin Core、同一套参数和同一索引实例。只有最后两个子用例执行真实换支和原分支恢复。全程没有跨链登记。 短前缀通过测试专用入口选择，恢复和付款共用 SDK 实现。长前缀钱包在第 122 块向仍缺认证记录的短前缀实例恢复时，应返回未就绪，不能把两种资料拼接。

1. 第 121 块 B 把 100 T GAS 转为 A 的 M 收入，第 122 块 A 把 7 T GAS 转为 B 的 M 收入。核对短前缀临时库已认证第 121 块末，未认证第 122 块末。
2. 第 122 块到账后，双方从短前缀实例重新扫描。按 `tail_income` 核对 B 看得见 7，但不能把它累计到第 121 块末。A 用重导后的旧引用经 SDK 在线签名支付 60，`old_reference` 核对第 123 块在原实例和推进覆盖后重开的实例均接受。按 `tail_debit` 核对 A 在短前缀下已扣 60、版本 1，余下 40 要等这次扣款获覆盖才能再付。
3. `new_reference` 在第 123 块重开另一份临时库并推进覆盖。B 在认证推进后用 SDK 核对 7 已可付，引用第 122 块末，在第 124 块付 A 7。短前缀仍不能接受该引用，推进后的实例应与从开始就有长前缀的实例一致。
4. A 在第 125 块付清 47。等 BTC 到第 130 块，`cold` 用长前缀从空库重放，`same_head` 用长前缀重开短前缀已同步至第 130 块的原库。第 122 至 130 块共九块，补齐资料不受六块真实换支窗口限制。
5. 在 `same_head` 中，先在第 124 块重算完、第 125 块开始时取消提交。同库重开应保留原链头、费用、三笔原结果和原认证边界。首次核实确认范围前，SDK 的状态查询须未就绪，费用不得公布，资产查询须返回未就绪。
6. 完成补算后逐笔核对结算，重导双方查看能力。A、B 的 M 余额应为 0、107，累计扣款应为 107、7，版本应为 2、1。费用合计 145 GAS，已成熟 115，待成熟 30。仅链头、费用和发行量一致不足以判定通过。
7. `history_reopen` 在 A 读完第一页历史后重开，`binding_reopen` 在读完全部历史、查询账户绑定之前重开。两次都在原地址和端口用长前缀重开短前缀库。第 130 块的账户状态响应应完全相同。核对旧扫描收到 `view_changed`，不返回余额、扣款或引用。从头扫描后重做第 6 项对账。
8. `fork_limits` 再次打开补算完成的原库并重复对账。撤回第 125 至 130 块，换入空块，A、B 应恢复 47、60，费用应回到 115。第 126 块重新收录原件，核对只扣一次款和费用。随后替换七块，服务必须停止发布，保留原账本。
9. `restored_branch` 在 Core 恢复已核实分支后重开该库，核对第 133 块双方余额、扣款版本和费用。

[地址扫描](account_m_plan_a_scan_test.go)在读登记表之前查询一次当前 BTC 链头所在单块的费用，读取历史和账户绑定后再带首份 `ExpectedView` 查询同一块。两次查询使用同一 SDK 端点，仅凭费用数值相同不能判定通过。第二次查询须核对包括 `ReplayEpoch` 在内的视图。此项检查只识别扫描期间的视图变化，不能证明端点的聪网资料完整。

## 方案 A 的 BTC 第三方代付

[TestAccountMPlanABTCFees](account_m_plan_a_fee_test.go) 沿用单项结算命令，给 Indexer 和 SDK 同时追加 `xap_m_long_prefix` 标签。与共用双签代码的 T 边界和费用用例一起运行时，选择 `^TestAccount(BTCRegtest(Boundaries|Fees)|MPlanABTCFees)$`。与三地址交错恢复一起运行时，选择 `^TestAccountMPlanABTC(Fees|Interleaved)$`。这两组都用 `-timeout=90m`。

1. 三个独立钱包分别付款、收款和代付。付款人只有 100 M GAS 时无法自行支付协议费。在线 SDK 必须拒绝签名，另用原有离线对照验证 Indexer 也不扣费。代付人授权 29.99 GAS 时仍不收费，均不推进 M 扣款版本。
2. [两个 SDK 钱包依次签署同一份 PSBT](account_boundary_regtest_test.go)。首个实际输入支付 60 M GAS，最后一个输入代付 30.01 T GAS。双签原件通过 Core 预检后，用已有的 `indexapi.Client` 向同一临时 Indexer 广播。单钱包的成功付款经 `RestoreBTCMAt` 重导、一次性准备、在线签名及原件提交。
3. 将第 122 块换成空块，核对 M 扣款和代付费用同时撤回、旧费用视图失效。原件改在第 123 块收录，逐字节比对。使用同一扣款版本另付 40 时只收合法的 30 T GAS。另补付款人的 T GAS 后，用新版本付清 40。
4. 核对实际收录位置后的六块成熟边界。到第 132 块，两个在线实例、空库重放及同库重开均须确认累计扣款 100、版本 2、收款 60 和 40、原代付人没有 M 绑定、总费用 140.01 GAS。 代付人重导后应没有 M 持仓，查询 `Spendable` 返回 `indexapi.ErrNotFound`。
5. 原收款人 B 给原付款人 A 转入 60 T GAS 和 35 M GAS。B 将余下的 65 M GAS 全额自转，由 A 代付 30 T GAS。分别[检查两方恢复时的 HTTP 请求](account_m_plan_a_http_test.go)，在两次链头费用查询之间读取同一视图下的登记表、本地址历史和账户余额，每页一条。
6. 清空累计凭据，从空库重放后的 Indexer 重导。A 须核对真实扣费，把 B 的自转计入全局历史。A 的最后一次 M 收付仍在第 134 块，累计扣款 100、版本 2、余额 35。B 自转后余额仍为 65，累计扣款升至 100、版本 2。两方独立重建的第 135 块末引用须一致。
7. A 按恢复出的收入重建凭据。支付 35.01 须在本地拒绝，再用第 135 块末引用实际付清 35。第 136 块核对四个实例的最终余额、版本、发行量和费用，总费用为 245.01 GAS。聪网覆盖来自夹具，未执行提现。

## 方案 A 的 BTC 双资产独立付款

[TestAccountMPlanABTCIndependent](account_m_plan_a_assets_test.go) 使用更长的聪网确认前缀。按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)最后一组命令，同时为临时 Indexer 和 SDK 追加 `xap_m_long_prefix` 标签并替换测试名。其余步骤与单项结算相同。

1. 在第二种资产部署前准备第一笔 GAS 付款证明。按普通规则部署和铸造 amber，成熟后转入同一 M 账户。准备 amber 付款及另一笔使用相同扣款版本的 GAS 付款，各用独立的 BTC 前序。
2. 两个分支交换 GAS 和 amber 的收录顺序，检查两笔原件始终有效。同版本的第二笔 GAS 付款应只产生合法费用。
3. 在空库重放的 Indexer 上，从重导的 HD 钱包按地址[扫描收支](account_m_plan_a_scan_test.go)。登记表和地址历史固定同一链头，每页一条，跨页的同块交易全部处理后才计算块末引用。恢复过程不接收预先记录的 TxID、交易顺序或付款证明。第 135 块另把全局历史的每页限制为一项，核对两个成功事件拼回一个完整块，第三笔只收费。用 SDK 从第 135 块末恢复，再用新的 BTC 原生前序分别在线签名，付清两种资产。
4. 收款方先只累计后一笔 40 GAS，拒绝支付 41，实际付回 40。保留这份已用完的收入凭据，从另一个空库重放的实例重导。此时原凭据应连 1 GAS 也无法支付。用 SDK 补入先前的 60，重建收入并保留已扣的 40，拒绝支付 61，实际付回 60。核对双方最终余额和扣款版本。

同时核对一次性准备与资产、凭据的绑定。两种资产都足额时，用 amber 的准备结果生成 70 GAS 付款应失败，随后仍能支付 25 amber。重导后在同一认证引用下用相同收入重建 GAS 凭据，旧准备结果应拒绝付款。重新准备后须实际付完 40 GAS。

[HTTP 请求核对](account_m_plan_a_http_test.go)与代付恢复用例共用。恢复时要求同一视图、两次链头费用查询、公开登记分页和本地址历史与余额，不得指定私密 ticker 或 TxID。双资产用例另在广播时逐笔比较请求中的签名原件。同一收款授权和宿主形状下，付款方支付 GAS 和 amber 的签名长度应相同。核对成功事件的 M 金额、登记位置和账户绑定，以及成功或同版拒绝时唯一的公开费用变化。测试只记录请求计数，不输出请求体。

第 141 块核对完成后，正常关闭最后一台冷重放实例，[只读检查本轮临时 Badger 库](account_m_plan_a_store_test.go)。用另一台在线实例同一链头的历史重算四个付款块的认证引用，核对交易结果、地址历史、账户绑定、扣款标记、树和撤回清单中的键。公开转换仅用于重建收入树。此项不检查已删除的旧记录。

双资产和扣款顺序用例各选最后一台冷重放实例，从启动到退出逐行核对标准输出和错误输出。按当前 gnark 的输出格式，预计每次成功验证产生一条计时记录，每笔 T→M 验证一次，每笔成功的 `SendM` 验证两次。这两组用例中的同版重复扣款在调用证明验算前被拒绝。此项不保存或回显原文，不涵盖 Bitcoin Core、其余进程或应用日志。

这条临时链的所有 M 事件都涉及同一对地址。收款方也是发起 T→M 的账户，因此双方都能从各自历史中看到完整的收付顺序。只按地址重放的结果作为本用例对照。第三方活动由下一组用例覆盖。

## 方案 A 的 BTC 多方收付

[TestAccountMPlanABTCJoint](account_m_plan_a_joint_test.go) 使用上面双资产用例的构建方式，选择 `^TestAccountMPlanABTCJoint$`。两台在线 Indexer 和空库重放实例只持有本轮公开验证参数。认证覆盖仍用逐块夹具。 同时选择 `-run '^TestAccountMPlanABTC(Convert|Joint)$'` 时，两项串行复用进程内固定的收入和扣款电路参数。每项使用独立的临时链、转换参数、账本、钱包和累计凭据。

1. Alice 先后收入 35 GAS 和 6 amber，Bob 收入 20 GAS。Alice 的 10 和 20 GAS 合为一个扣款项，再支付 5 amber。Bob 另付 20 GAS。Carol 收 40 GAS，Dan 收 10 GAS 和 5 amber。第三个出资钱包负责宿主费用和 60 GAS 协议费。
2. 改动约定费用、少报本人扣款、漏掉自收或缺代付签名时不能完成签名。另备 Bob 全额付出并自收 10 GAS、Dan 收 10 GAS 的一笔交易，协议费 40 GAS。两笔交易的 BTC 前序各自独立。 Dan 在该交易中提供首个 BTC 输入并全额找零。用未持有过 M 资产的 HD 钱包核对首次收款，拒绝错误资产，接受约定的 10 GAS。Bob 仍须自己签署第二个输入。
3. 同块先收录 Bob 的付款，再收录联合付款。后者只能扣一次合法费用，Alice 的两项余额均保持原值。换支后按相反顺序收录，联合付款生效。两条分支分别核对 100 GAS 的费用增量。
4. 冷重建 Indexer，四个临时钱包分别从 HD 子账户重导。Carol 用恢复的收入付出 40 GAS，其中自收 10 GAS，Bob 收 30 GAS。完整签名大小、准备与签名耗时分别记录。

2026-12-14 与 M→T 集中验收均通过。两轮多方用例的签名原件分别为 3,684 B 和 3,685 B，包含 BTC 输入、输出和见证。三项付款证明连同准备耗时分别为 86.625 秒和 155.039 秒，组装后签名及最终复核分别为 240 和 225 毫秒。范围与逐段计时见[实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)。

## 方案 A 的 BTC 三地址交错收付

[TestAccountMPlanABTCInterleaved](account_m_plan_a_interleaved_test.go) 使用与双资产用例相同的标签和临时链启动流程。按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)选择 `^TestAccountMPlanABTC(Interleaved|Refs)$` 和 `-timeout=120m` 可与两方空块用例集中验收。

1. A、C 为同一钱包的两个已知 HD 子账户。B 属于另一钱包。B 向 A 转入 100 M GAS，A 付 B 60，B 付 C 25。比较 A 单地址历史与两份自有地址历史，检查余额和版本相同但最新引用不同。
2. B 再付 A 10。分别从两个空库重放、重导 A 和 C。先合并两个自有地址的历史，按高度和块内位置去重。再只读一个地址，用[独立重放](account_m_plan_a_history_btc_test.go)核对本人的全部记录并补入无关地址的公开事件。两种恢复结果逐笔一致后，使用后者实际支付 A→C 50、C→A 75。
3. 保留最新事件，分别从本次读取的 A 历史中漏掉早期收入和扣款，均须拒绝。另在独立重放资料中去掉 B→C 25，虽然 A 的余额和版本仍正确，块末引用核对也须失败。
4. B 的地址历史没有 A 和 C 之间的两次付款。只靠本人记录重算第 123 块末引用，独立核实后用 SDK 重导，在本地选定该引用并付清 25。第 126 块末四个实例核对余额、版本、费用和供应量。
5. B 将自己的 11 T GAS 转为 M，随后生成空块。第 128 块末，单地址和补齐历史两种方式都算出余额 11、已扣 60、版本 3。用完整引用和单地址推得的旧扣款位置应无法证明。用更正的位置实际支付 11。即使有完整收付顺序，缺少被引用空块的位置也不得报告恢复成功。
6. 替换第 128 块空块，在第 129 块重收同一原件。核对仅收合法费用，旧分支资料失效。按新分支重建引用，第 130 块再付 11。另从空库重放，逐一对照三方地址恢复结果和四个实例的费用、交易及供应量。

独立重放由本地验收进程读取 Bitcoin Core 原件，并只读检查另一份已关闭的临时 Indexer 库。SDK 重导只使用一个 HTTP 端点，从连续历史取得其余账户的公开事件和空块，独立重算引用。每次只解密本人收支。验收时对比两者的结果。未接入按缺口提供紧凑子树摘要的服务。

## 方案 A 的 BTC 十种持仓

[TestAccountMPlanABTCHoldings](account_m_plan_a_holdings_test.go) 与双资产用例使用相同构建标签，各自启动独立的临时 BTC regtest。按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)末尾命令启用 `xap_m_long_prefix` 并选择该测试名。旧快照的 `--m-capacity` 继续单独核验 M→T，本用例验收方案 A 的 `SendM`。

1. 先用 SDK 恢复第 116 块末的首笔收入，取得真实 BTC 前序，在其他资产部署前生成付款草稿。待 T 费用到账后才在线签名。在同一账户持有 1、9、10 种实际到账资产时，复用首笔 GAS 的累计凭据，分别证明支付一个最小单位。对照完整签名长度和三笔业务的扣款标记。
2. 第十种资产 azure 精度为 18，发行至合法上限。先付至只剩一个最小单位，再用三个独立的 BTC 前序提交 GAS 付款。旧引用仍应有效，同版本只能扣款一次。两笔失败业务照收合法费用。
3. 清空凭据、空库重放、重导 HD 钱包。十种持仓均非零时，分别只累计 amber、GAS 或 azure 的收入，支付各自的一个最小单位。核对其余七种资产不变。
4. 收款方收到全部 azure 后，连续两次全额自转。检查累计扣款超过发行量时的余额、版本和重放结果。核对 T、M 和费用池之和与每种资产的发行量。

## 方案 A 的 BTC 单项 M→T

[TestAccountMPlanABTCConvert](account_m_plan_a_convert_test.go) 沿用同一套研究构建标签和两个独立的本地 Indexer。单独选择 `^TestAccountMPlanABTCConvert$` 或按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)与同额收入及空块引用集中运行。正确转换和付款使用 SDK 恢复、一次性准备及在线签名。三笔不匹配的对照原件单独离线签名。T 收款人无需 M 收款授权。

1. 登记位置 0 为 GAS，位置 1 为 amber。把 100 amber 从 T 转给另一钱包的 M 地址。引用紧随其后的空块，生成转回 40 T 和转给 M 账户 50 的两个候选。同版本防重标记应相同，一次性收入承诺须不同。
2. 分别以不同的真实 BTC 前序签署公开数量、登记位置和收款脚本不匹配的三笔转换。它们先收录，均应只收 25 GAS。将两笔正确原件排在后面，换支前后互换顺序。在线签名和首次提交均须拒绝已用的扣款标记。Core 暂时只有共同前缀时，两台 Indexer 都须暂停发布。替代块出现后，仅当块第一笔正确业务生效，费用按 M→T 25、M→M 30 分别核对。M→T 不给 T 收款人产生 M 收入或查看绑定。
3. 当费用视图的成熟位置恰好是被引用的空块时，从空库重放的单一端点重导，核对累计扣款和余额。超过剩余余额一个最小单位的付款应失败。使用已覆盖的旧引用实际付清 60 M，T 收款人用普通转账花出 40。
4. 成熟位置移过被引用块后，仅靠地址历史的对照应停止。SDK 用连续历史恢复并核对原引用。用独立重放对照四个实例的逐资产供应、费用、余额和扣款版本。

## 方案 A 的 BTC 同资产单笔与十笔收入

本轮单资产收入的端到端验收最多取 100 笔。选单笔和十笔同额付款对照，十笔覆盖跨根增量与冷恢复。沿用本节十一笔实际到账的夹具，记录恢复、准备、签名、收录和结算耗时。无需凑满 100 笔或复跑历史千笔收入实验。样本规模不改变钱包、交易输入或协议限制。下节的持仓种数是独立维度。

[TestAccountMPlanABTCReceipts](account_m_plan_a_receipts_test.go) 使用双资产用例相同的标签、临时 Indexer 和 Bitcoin Core。选择该用例名，设置 `-timeout=90m`。只使用原单步紧凑证明参数。测试只有一个 GAS 部署和两个收付地址。

1. 向同一 M 账户先转入十笔各 100 GAS，再转入一笔 1,000 GAS。选前九笔建立凭据时，证明支付 1,000 GAS 必须失败。跨根只补第十笔后可以支付 1,000 GAS。
2. 三份分组对照直接调用研究证明器及 SDK 离线签名，在同一认证引用下分别使用九加一增量、最后一笔和清空后从新 Indexer 重建的前十笔。每份凭据只能支持 1,000 GAS。核对同版本扣款标记、不同的一次性承诺、两份证明和完整 BTC 签名原件大小。
3. 给三份付款分配不同的 BTC 前序。先提交全部原件，再两次换支，轮流让每份原件排第一。各分支只允许首笔业务生效，三笔均应扣除合法费用。
4. 保留前十笔的累计凭据，恢复已成功的扣款。补入第十一笔之前不能继续支付。由 SDK 通过一个端点恢复，沿用前十笔的凭据，补入第十一笔后在线签名并付清剩余的 1,000 GAS，清空凭据并重导双方，核对累计扣款、版本、全部收入及费用。

如需 CPU 分析，可按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)指定临时输出路径。三个固定的阶段标签分别记录收入累计、一次性准备及付款生成。计数仅用于本地分析。

## 方案 A 的 BTC 千种持仓

[TestAccountMPlanABTCThousand](account_m_plan_a_holdings_test.go) 沿用十种持仓的构建标签和临时链启动方式。命令见[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)末尾。选择该用例名并使用 `-timeout=120m`。单块处理和追块等待时限分别为 2 分钟、10 分钟。

1. SDK 为 999 种普通资产分别签名、部署、铸造和转换。加上 GAS，按 1、9、10、257、1,000 种真实非零持仓核对同一笔 GAS 付款。第十种先部分支付，后续转换分块收录。铸造在第 125 块收录。分别核对第 130 块尚未成熟和第 131 块已可花，再请求在线签名。
2. 保持登记条数和本笔转换不变，在本地分别调换其他部署的顺序、改变其他部署的供应上限。确认转换证明只接受原登记表。
3. 第 116 块的 GAS 收入先生成付款草稿。第 132 块持有九种资产时只做一次性准备。等第十种资产部分付出、持仓增至 1,000 种并为各档分别准备了 GAS 付款后，再直接用第 132 块的准备结果生成该笔草稿。若其间替换了原 GAS 累计凭据，原准备结果应无法使用。五笔引用各自的块末，使用五个不同 BTC 前序，按最早引用优先收录。核对一次扣款、五次合法收费以及完整签名大小。
4. 用 SDK 从空库重放的 Indexer 每页最多读取 100 项，重导钱包并核对全部持仓的余额和可付金额，分别支付 amber、GAS、azure 和最后部署的资产。验证其他 996 种余额不变。收款方通过 SDK 在线签名再全额自转两次，付款方和收款方均从最终空库重放结果重导，由四个 Indexer 核对供应量和费用。每次重导都对照独立重放结果核对 `Holdings()` 的非零持仓、部署身份、名称、精度、排序和可付金额，已付清的资产不再列出。此处仍为封闭的两方历史，聪网提供固定确认前缀夹具。

## 方案 A 的空块历史引用

[TestAccountMPlanABTCRefs](account_m_plan_a_refs_test.go) 按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)的单项结算命令给 SDK 和 Indexer 同时追加 `xap_m_long_prefix`。单独选择 `^TestAccountMPlanABTCRefs$`，与共用地址扫描和临时库核对的双资产用例一起运行时选择 `^TestAccountMPlanABTC(Independent|Refs)$` 并使用 `-timeout=120m`。

1. 先转入 100 M GAS 和 90 T GAS。付款方引用没有 XAP 事件的第 119 块末，在第 120 块支付 60。只从地址历史重导时，未找到引用必须停止，不能返回部分余额。
2. 替换第 119 块，核对相同高度、不同哈希、相同个人收支对应不同引用，旧视图查询须失效。原交易逐字节不变，经 Core 重新收录在第 120 块后只能扣费，SDK 首次提交入口应拒绝已撤回的旧引用。钱包从第 120 块链头重导，不能选中已撤回的旧引用。用 `RestoreBTCMAt` 选定新分支的第 119 块末重新证明，第 121 块须成功付出 60，扣款标记与被撤回的付款相同。
3. 对照组从已关闭的临时 Indexer 库，按成功事件中的 `Ref` 找到认证记录，核对规范块位置。只向[测试扫描](account_m_plan_a_scan_test.go)补充块高及哈希。钱包自行按块重算引用和收支，跨分支哈希、旧视图、缺失第二个引用均不得返回恢复结果。
4. 付款方重导后，引用另一个空块第 122 块末，付清 40。收款方从空库重放的实例恢复 60 和 40，再实际付回 100。四个实例核对第 124 块的交易、扣款、供应量和费用，已成熟 35 GAS，待成熟 120 GAS。

SDK 应从连续历史取得两个空块并逐个重算引用。独立临时库只为对照组提供位置。该用例的两方地址都能看到所有成功 M 业务，不覆盖无关账户交易造成的全局历史缺失。

## 方案 A 的扣款顺序

[TestAccountMPlanABTCOrder](account_m_plan_a_btc_order_test.go) 复现白皮书第 4.2 节。使用[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)的单项结算命令，给 Indexer 与 SDK 同时追加 `xap_m_long_prefix`，将测试名替换为 `^TestAccountMPlanABTCOrder$`。与双资产用例集中验收时用 `^TestAccountMPlanABTC(Independent|Order)$` 和 `-timeout=120m`。

1. 在 100 M GAS 到账后，用同一端点在线分别签好 30 和 40。再收到 7 后，按第 121 块末引用重导，已收录余额应为 107、可付 100。在同一个第 122 块末按 `receipt_coverage` 比较钱包已核实的三种聪网前缀。E=116 时地址历史中尚无可用块末，返回未就绪。E=122 时两笔到账 107，只有 100 可用于证明。E=142 时两笔均可累计。换成同高度但不同重开标识的实例时，应拒绝首次提交。回到原实例，在线提交两笔原件，核对字节未变，再按原顺序在同一个 BTC 块收录两笔原件。两笔各付 30 T GAS 费用，只有第一笔扣减 M 余额。
2. 另取一份停在父块的临时库。用 Core 的完整第 123 块在提交前取消。取消后和同库重开时分别核对双方历史、余额、费用和链头未变，两笔结果均查不到。
3. [本机资料夹具](account_m_plan_a_evidence_test.go)暂时不给出第二笔所花的前序。通过现有账户 HTTP 服务核对 SDK 对双方余额、双方历史、两笔结果和费用区间的查询均返回未就绪，库内仍为父块。
4. 只恢复缺失的前序，保持同一个 Indexer 持续运行。追齐后旧视图必须失效，新视图下六项账户查询和状态须与未中断实例一致。整块与 Core 原件核对，两笔共收 60 GAS。追齐后，在同一视图暂时缺少成功交易的前序。只读事件仍应可用，请求原件应返回未就绪且不交付部分结果。恢复该前序后，应能验签并得到唯一成功付款，费用总额保持不变。用实际 Core 重开原库，中断本用例启动的 Indexer 再重开，确认只扣 30，剩余 77。
5. 先选回第 121 块末，核对余额 77 和最新扣款仍在，该旧引用不能继续付款。用独立证明对照只沿用最初的 100 收入凭据重新证明并支付 40。清空累计凭据，用 SDK 从空库重放的端点恢复，余额和可付金额都应为 37。补齐两笔收入后在线签名并付清 37。核对四个实例的有效交易、拒绝结果和费用，收款方独立恢复三笔共 107。

### 研究账本对照

按[技术实现文档第 9.4 节](../../../../xaplib/docs/xap-implementation-latest.md)在 xaplib 构建本地 Nova 研究程序，再在 SDK 根目录运行以下用例。它们使用临时 HD 钱包、研究账本和逐块覆盖夹具，独立于 Bitcoin regtest 脚本。

```sh
go test -mod=readonly -tags=badger,xapnative,xap_m_account_research,xap_m_nova -count=1 -timeout=30m -v -run '^TestAccountMPlanA(Prefix|Order)$' ./wallet/xap
```

`Prefix` 核对连续历史、缺证和严格的 `H < E`。`Order` 按白皮书第 4.2 节验证同一资产追加收入后，已准备的付款仍可用，同一版本只能成功扣款一次。核对重新证明、付完余额和双方解密结果。真实宿主签名、协议费与 Indexer 结算单独验收。

## M 账户恢复实验

在 SDK 根目录执行以下命令，使用研究电路、本轮临时生成的两套助记词及已知子账户。验证重导后的收付恢复、旧登记密文、追加零余额及同时持有九种资产后的再花。实验用两套固定参数和公开发行夹具，不验证动态参数复用、链上 M 格式、宿主授权或自动发现。

```sh
go test -mod=readonly -tags=badger,xapnative,xap_m_account_research -count=1 -v -run '^TestAccountMResearchMnemonicRecovery$' ./wallet/xap
```

## 历史 sUTXO / PSXT 验收

以下记录保留旧模型的执行环境与调试入口，其通过记录不计入当前账户验收。

> 2026-11-12：TxID/OutPoint已沿原库、Indexer及SDK实现，跨仓专项通过；新增集成覆盖坏Witness不占TxID、同宿主一次TRANSFER、未决来源隔离及重放。真实三链任务、日志和最终结果集中见[当前迁移记录](https://github.com/sat20-labs/xaplib/blob/1cbd7ef0fbf7139593fe009664544ac318236a47/docs/xap-txid-migration-20261112.md)。原生聪网共同字节/共识接入仍后置，不以旧测试PASS代替当前迁移。

更新：2026-11-12。当前模型为显式sUTXOID、多资产整篮消费和单一Inputs/Outputs的PSXT；旧NF、隐藏输入、成员根和双正文格式已经退役。历史阶段成绩不作为当前源码的通过证明。

### 历史基线与复验

上一轮sUTXO提交前问题已经修复并验收，真实三链主用例627.70秒、runner退出0，详见[xap-sutxo-review-20261110.md](https://github.com/sat20-labs/xaplib/blob/1cbd7ef0fbf7139593fe009664544ac318236a47/docs/xap-sutxo-review-20261110.md)。此前605.17秒是首次迁移验收，见[初次记录](https://github.com/sat20-labs/xaplib/blob/1cbd7ef0fbf7139593fe009664544ac318236a47/docs/xap-sutxo-acceptance-20261110.md)。

本次开发钱包已拉取主线`96ee569a11aae325d578d80692c8670cb30c3d99`，保留本地XAP文件，补齐SDK主模块的XAP/chainindex替换及必要依赖；在本次TxID迁移前，该主线上的常规包、go vet和真实三链复验通过（主用例726.07秒、runner退出0）；这是旧身份格式的历史结果。执行和最终结果统一记录在[本轮工作记录](https://github.com/sat20-labs/xaplib/blob/1cbd7ef0fbf7139593fe009664544ac318236a47/docs/xap-upstream-stage1-20261112.md)，以具体任务退出码、原始日志和新报告为准。

### 旧版执行入口

```sh
cd /Users/yingfeng/github/sat20wallet_dev/sdk
# 常规XAP测试，不执行SDK全仓。
go test -mod=readonly -tags=badger -count=1 ./wallet/xap
go vet -mod=readonly -tags=badger ./wallet/xap
# 实际三链与PSXT；复用同一节点组串行执行全部场景。
sh scripts/psxt-e2e.sh
```

跨仓专项另用`xaplib/scripts/sutxo-final-check.sh`，包括Indexer根包`.`，chainindex作为独立Go模块执行。不要运行过时的G19/NF运行器作为当前协议验收，不通过增加兼容代码使旧测试重新运行。

长任务通过已有MCP后台任务机制启动一次，记录jobId，后续用短请求读取状态/日志。当前会话若未刷新新工具目录，可在审核过的项目脚本中调用同一已部署CommandRunner；只能转交原先允许的命令、目录和脚本哈希，不改服务或扩大权限。启动返回丢失时先找回原任务，禁止直接再起一套网络。

### 被测链路

真实Bitcoin regtest、SatoshiNet本地节点与Geth --dev；独立xap-indexer进程采集原始块、认证来源、验证动作、提交有效账本。钱包SDK只使用固定XAP HTTP端点，构造/证明/宿主签名在本地，广播是正式接口。

运行器只控制自己的开发节点、测试费用资金、出块和分叉，不以直接调用Ledger.ApplyBlock/Finalize代替网络路径；不动生产钱包或数据库，不建立第二套余额服务，不覆盖旧固定参数。环境只监听loopback，缺少显式网络依赖时失败，不用Skip冒充E2E通过。

Geth开发网络是实际执行/回执，但不是生产Beacon认证；聪网测试节点也不等于原生sUTXO共识已实现。包测试、真实节点、浏览器/WASM和生产安全分别报告。

### 必须保留的场景

| 范围 | 断言 |
|---|---|
| Gas引导及发行 | Gas为首资产；合法初始DEPLOY/MINT豁免；提前MINT拒绝；其他发行足额收费；累计额度/序列正确 |
| 收付 | 六个跨链方向；2输入3输出；公开/私密混合篮子拆合；收款/找零都能再次消费 |
| 来源与成熟 | SDK禁止未成熟选币；自定义提前动作不丢继承成熟义务；未知来源只等待相关动作；未验证输入不得占用 |
| 费用 | 原收费块成熟后只归集一次；基金会恢复后真实再次消费；原始供应量不因归集增长 |
| PSXT | A离线、B补全付费；冻结授权投影不变；单一输入输出；未出售资产准确返还；Gas可以买入或卖出 |
| 竞争 | 过期/正常花费撤单后无效；两买家同块只有一笔生效；败方无部分消费且重启后可再花费 |
| 恢复 | HD已知子账户接收/发送隔离；服务关闭/重开；真实HTTP冷恢复后再次付款 |
| 深重组 | 运行中及停机期间分叉；真实跨链后继、消费、费用一致撤销；同库自动恢复；原报价满足条件时可重成交 |
| 发送安全 | 本链费用/签名/genesis校验；未知结果保留txid；显式重发原字节，不自动重签或重复付款 |

高位定位将在独立40位阶段用合成认证来源、真实账本与Badger测试，不生成海量真实区块；当前真实三链仅证明实际低位业务和网络路径。钱包持久挂单占用/自动选币、PWA和生产来源/参数审查仍单列。

### 执行证据

每轮保存准确命令、相关源码基线、任务ID、独占目录、日志、最终退出码和报告。后台任务返回queued/running时不得宣布通过；脚本退出0还须核对主用例PASS及报告范围。原始报告中的历史文字不回写篡改。

旧版发行、G19、NF、成员根及早期宿主签名的验收记录可从 xaplib 的历史提交中追溯。
