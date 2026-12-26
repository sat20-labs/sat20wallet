# 钱包 XAP 子包

## 三链钱包与本地市场

| 构建 | 账户和宿主 | 公开实例目录 |
|---|---|---|
| `npm run build:regtest` | Bitcoin regtest、本地 Geth 1337、聪网 regtest | `xap-indexer/data` |
| `npm run build:xap-testnet` | Bitcoin Testnet4、Ethereum Sepolia 11155111、聪网测试网 | `xap-indexer/data/testnet` |

在 PWA 目录执行对应构建命令，再用 `npm run preview:regtest` 或 `npm run preview:xap-testnet` 访问 `http://127.0.0.1:4179`。两种专用构建各自锁定网络，普通钱包保留原网络选择。测试网使用现有 Testnet4 钱包和 L1 查询配置。构建时固定 Sepolia 创世哈希，验证实例目录的 `plan-dev.instance`、`plan/plan.json` 及可选验证材料。缺少实例配置时仅显示原生 ETH 入口，配置不一致时构建失败。测试网的公开参数缓存单独使用 `sat20-wallet-pwa-xap-public-testnet-v1`。钱包和证明下载都访问同一个本机 XAP 端口 18088。在远程运行索引器时，使用受控的本机端口转发，浏览器不接触节点 RPC 凭据。

Ethereum 页可离线显示当前 HD 地址。余额、费用上限、nonce 和回执由同一实例查询。网络未就绪时禁用付款。原生 ETH 只支付 ETH 网络费。XAP 转账直接选目标链，外链向聪网提交登记与原支付是两个独立动作。链上费用、到账状态和可花时间分别显示。

「XAP 交易记录」从当前分支读取已确认记录。重开后可在来源链打开「跨链待办」，选中原件的收款项并点「查看进度」。登记前先核对成熟度和已有登记。BTC、ETH 跨出按原始收款项序号分别查询，跨链待办可在重新导入钱包后恢复。聪网按本链 T、C、M 收支去重。F 没有公开的地址索引，需在 F 余额页恢复。未确认的原件应保留交易 ID，查询后再决定下一步。钱包不会因回包丢失自动重发。

聪网市场将同一 ticker 的 T、C、M 汇入同一个 AMM 和同一个限价簿。部署 AMM 时先定义初始价格，后续添加流动性才实际注资。卖出和注资选择资金模式，买入和移除流动性选择收款模式。合约市场公开参与资产、数量、价格、订单和地址，签名前须勾选确认。C、M 找零继续沿用原持有模式。撤单沿用订单约定，关闭池子按各提供者最近一次成功注资指定的模式退回其剩余份额。本地合约的网络费、执行费、结算预存款分别列出。LP 赎回沿用模板的最小单位取整。分配后的零头仍归合约托管，关池按既有规则结算。

### 在聪网操作市场

1. 在「XAP」选择聪网，先核对可花资产。买入或注资需有普通聪。C、M 卖出和注资要另外准备一笔可单独覆盖网络费、执行费与结算预存款的 T GAS 输出。C、M 余额中的 GAS 和未成熟的 T GAS 不能用于这笔市场费用。
2. 打开「交易市场」，选择 AMM 或「限价单」，再选择资产对。卖出和注资指定资金来源，买入和撤资指定收款模式。AMM 买卖填写最低实收额。限价单逐笔显示余量，撤单退回未成交部分。
3. 对照合约地址、授权地址、价格或最低实收以及各项费用，确认公开范围后签名。报价关联原钱包、当前分支和选中输入，有效期两分钟。视图变化或输入已占用时须重新预览。
4. 提交后查看「XAP 交易记录」和未完成订单。买入、撤资或退款按已签条件结算，可在相应模式恢复。回执不明时按交易 ID 查询，避免重复付款。

以上操作在本地 regtest 验收。测试网的交易市场暂时仅供查询，尚未启用合约写入。测试环境使用临时资产和测试钱包。

## 开发钱包的资产管理

在已配置实例的 XAP 透明资产区进入「管理资产」。BTC 支持普通 T 部署、铸造到当前地址及主动销毁。部署填写 ticker、精度、发行上限和批额，选择仅发行人或公开铸造。铸造取索引器当前可用的一整批。销毁从可花余额选择，发行额度不会恢复。预览显示本次数量、T GAS 和 BTC 费用，确认时核对钱包、账本和实际前序，只提交一次。收录与成熟分开，余额以最新查询为准。固定 GAS 发行及私密销毁不在此入口。

配置证明清单后可在 BTC、ETH 和聪网选择一项已确认的 M 收付记录，输入输出点和收付方向，生成单项披露。披露含该项的资产、金额和开封材料，复制后对方可以读取。核验方选择对应网络、粘贴材料，从自己的索引器复核同一分支和原件。材料只在钱包处理，不提交给索引器。核验成功只说明该次收付，不证明余额或当前可花性。

## 2026-12-21 浏览器开发构建

PWA 的 regtest 构建调用 [pwa-xap-wasm](../../wasm/Makefile)。从 SDK 目录单独构建时，将 `make -C wasm pwa-xap-wasm XAP_PROOFS=清单摘要 PWA_WASM_DIR=/本地输出目录` 中的清单摘要替换为本地实例的 64 位小写十六进制 `Proofs` 值，并指定实际输出目录。构建时用当前 Go 模块选定的 gnark-crypto 源文件生成临时编译提示，完成后移除。普通 `pwa-wallet-wasm` 和原生 SDK 构建不使用这项提示。

Go 1.24.13 的 WASM 目标默认将 `math/bits.Mul64` 编译为独立调用。证明钥解码时经常执行这一操作。[生成器](../../scripts/xap-wasm-pgo.go)给 BN254 的 fp 和 fr 两个包中 Mul 和 Square 调用它的位置赋相同权重，供 Go 的 `-pgo` 决定内联。这里的权重是编译提示，不含钱包或用户的性能采样。升级 Go 或 gnark-crypto 后，应重新核对调用位置和浏览器实测。当前版本各有 32 处，合计 128 处。

在 PWA 目录运行 `npm run build:regtest`。先用 Indexer 的 `plan-params -prepare` 为独立开发实例准备参数并完成 `plan -init`。构建脚本将本机 `xap-indexer/data/plan/plan.json` 中的 `Proofs` 固定到 WASM，Vite 校验同一份清单并打包验证钥。未配置清单摘要时禁止装入预处理证明钥。更换实例或参数后重新构建钱包。无需部署 XAP 解压 Worker。

付款和归集预览先由 SDK 选择关系。PWA 从单独的 IndexedDB 数据库 `sat20-wallet-pwa-xap-public-regtest-v1` 按 SHA-256 查找公开证明钥，未命中或内容不符时从同一台本地 Indexer 下载。每次核对长度和摘要，WASM 还会核对固定清单、电路及验证钥。浏览器不能写缓存时可用已核验的内存数据完成本次预览。下载、缓存中均不含开封、余额、付款见证或私钥。Indexer 能观察所请求的参数哈希，可能推断证明关系。预览后仍由用户明确确认。详见[技术实现 §7.4](../../../../xaplib/docs/xap-implementation-latest.md#74-参数与新增宿主)。

## 2026-12-20 本地开发实例

**钱包付款采用 B 组，待统一验收。** 每笔只选 C、M、F 中的一种 X。允许 X→X、T→X 和 X→T，可选本链或其他链。T→T 继续使用透明转账。附加收款、跨出、多人出资和找零都计入同一笔。直接跨私密模式或同笔混用两种私密模式时，SDK 返回 `indexapi.ErrUnsupported`。PWA 只显示可选目标，不自动经 T 拆单。已有其他模式收款仍可核验、重导和再花。

**按需选钥。** 新建本地实例启用 `Universal` 时，钱包依照实际前序和输出先匹配小参数，其余合规篮子使用同一套通用参数。独立 C 前序按实宽选择。普通用户仍按 B 组发起付款。Indexer 验算及钱包恢复不受该构造范围限制。PWA 按可信清单的 `WebBytes` 对展开文件执行 64 MiB 上限，超限时使用原生 Go SDK。新清单仅用于独立的新实例，旧实验目录不自动升级。

**C 参数。** BTC 和 ETH 的普通 C→C、T→C、C→T 分别使用独立证明包。[加载入口](plan_parameters.go)按实例固定清单和全部验证钥，恢复不需要证明包。PWA 自动获取本次需要的证明钥后，SDK 再核对视图和参数。多方向付款的 Go 调用方可向 `WithPlanKeys` 一次传入去重后的多个关系。聪网单个 C 前序跨出到 C 仍需整笔消费和找零约束。未启用 `xap_rules_20261216` 时，钱包不加载 C 恢复代码，篮子付款不能用 C 账户扣款。参数对应关系见[技术实现 §7.4](../../../../xaplib/docs/xap-implementation-latest.md#74-参数与新增宿主)。

- 在启用 C 的本地实例中，`SignBTCC` 和 `PrepareETHC` 支持将普通 T 收款与 C 收付放在同一笔 `TRANSFER`。在首项或 `More` 中选择 T 收款目标并保持 `FromC` 为假、`Input` 为空。至少有一项涉及 C。只有 T 收款的交易继续使用原 T 入口。
- BTC M 收款在 E 块末核对指定的 P2TR 输出。`TrackETHExport` 和 `BTCMFromETH` 的 `InvalidTarget` 为真时，`Delivered()` 为假，`FirstSpend` 为零。独立聪网转出查看 `TrackNativeT` 的 `Confirmed.InvalidTarget` 或 `BTCMFromNative` 对应行。此时源交易仍已确认，钱包不会生成可花的虚拟输出。E 之后正常花费仍可追踪原到账。

按[白皮书第 3 至 7 节](../../../../xaplib/docs/xap-whitepaper-latest.md)使用 T 账户和 M 未花篮子。固定 C 验证钥的开发实例还支持 BTC 和 ETH 本链单项 C 收付，以及从 C 直接跨到另一条链的 T。C 可单独启用，也可和新版 M 篮子在同一实例启用。当前开发实例的启动方式见 [SDK 集中验收](E2E.md)。以下旧实验章节按各自构建标签读取，累计凭据和历史根不参与新篮子付款。

- 本链转账和跨出共用 `0x03 TRANSFER`，逐项按目标链结算。构造时可省略操作，原件必须显式编码。BTC 使用 `BuildBTCAccountExport` 构造混合收款，签名前按同一视图和候选包含高度预检。ETH 公开 T 指令使用 `accounteth.Instruction.Exports` 混合收款时，宿主收款地址为本人，按原始顺序列出本链及外链收款项。每项使用实际目标链和收款条件。只有外链收款可以登记。重新收录按实际位置验证，不自动重签。
- BTC 用 `RestoreBTCBaskets` 分页读取未花篮子，在本地解密并核对整篮后用 `SignBTCBasket` 签名。ETH 对应 `RestoreETHBaskets`、`PrepareETHBasket` 和 `SignETHBasket`。两条链均需用已有本链 T GAS 支付一次费用。提交复用对应的账户广播入口。
- BTC 多人支付同一种 M 或 F 篮子用 [SignBTCBasketJoint](bitcoin_basket_joint.go)。钱包须在同一可信进程，各自核对同一份 `BTCBasketJoint` 和 `Heads`。`Parts` 按钱包各填一份 `AccountBasketPart`，列出本人 `Points`、`FPoints` 及实际出资 `Assets`。只选 M 的钱包找回 M，有 F 输入的钱包找回 F。最后一个钱包还可在 `Debit` 填本人 T 本金。所有出资和 T 本金须逐资产等于 `Outputs`，跨出项各限一种资产。最后一个钱包承担 `GasFee`、宿主矿工费和本地收款输出所需聪数。其他钱包的物理输入聪数按钱包原额退回。F 引用不增加 BTC 输入。
- 没有 T 本金时，若付费钱包实际花费的 M 前序足额覆盖宿主支出，可省略 `Funding`。有 T 本金时，首个输入必须由该钱包提供普通前序。若还要花费其他人的 M 且付费钱包没有 M 输入，则还须留一个普通前序作最后一入。签名后只用 `BroadcastBTCAccount` 提交一份原件。
- 只查看本链尚未花费的 M 时，BTC 调用 `ViewBTCBaskets(ctx, address, keys, limit)`，地址使用 regtest P2TR。ETH 调用 `ViewETHBaskets(ctx, owner, keys, limit)`，传 20 字节地址。与聪网 `ViewNativeBaskets` 一样，`keys` 只需同一实例的 `Universe` 和接收方的 `ViewSecret`。请在本机保管，使用后清理。SDK 按地址分页查询，在本地解密并逐项核对原件，返回与同一客户端完整钱包恢复相同的未花引用、可花量和待成熟量。缺少查看权限或无法核对任一页时不返回部分余额。F 请使用下文的本地扫描入口。
- ETH 多钱包合付用 [PrepareETHBasketJoint](ethereum_basket_sign.go)。每人批准同一份 `ETHBasketJoint`，包括 `Heads`、`Parts` 和 `Request`。只在 `Parts` 逐钱包填写 `AccountBasketPart`，不重复填 `Request.Points` 或 `Request.FPoints`。最后一个钱包是 `from`，提供 T 和费用。多人共同出资时仅使用 F 前序。每个持有人的余额独立核算，原出资以外的资产按钱包顺序找回。有 F 输入的钱包收 F 找零。账本不会收到钱包分组。

- 每个跨出收款项只允许一种资产，分别按原序号登记。可在同一笔 `TRANSFER` 中跨出不同资产，逐项加收跨出费用。这个限制也适用于独立 DeAnchor。本链收款和找零可以是多资产篮子。
- M 篮子向外链 T 付款时，BTC 的 `BTCBasketRecipient` 按项目填写 `ToETH` 或 `ToNative`，`Assets` 只给一个条目。ETH 的 `ETHBasketRequest.Exports` 每项填写目标链、P2TR 脚本和一种资产。同笔向本链付款时，首项在 `Assets` 填本链分配，并选 `ToT`、`ToM`、`ToF` 之一。其余本链收款按顺序加入 `ETHBasketRequest.Additional`，每个 `ETHBasketRecipient` 同样只选一种收款条件。默认先列本链收款，再列 `Exports`。可选 `ExportSlots` 为每个跨出项指定从 0 起算、严格递增的位置，其余位置按顺序放入本链收款。比如两笔跨出夹着一笔本链付款，填写 `[]uint32{0, 2}`，分别登记第 0、2 项。找零始终排在各收款之后。首项为跨出或 F 时宿主交易发给本人，首项为本链 T 或 M 时发给该项收款人。每笔 M 收款都要核对收款码。启用 `xap_rules_20261216` 时，签名前从载体中去掉可由宿主确定的固定字段、第 0 项本链 T 或 M 的收款条件及跨出后 M 找零的地址。独立的其他收款条件保留。报价使用实际提交的 calldata。F 不按地址列入公开账单。直接发行只允许一个收款项。两端均可保留本链 M 找零。转为 T 的收款项公开资产和数量。实际可用的输入和输出组合取决于该实例加载的证明参数。
- BTC 转入 ETH M 时，收方用 `ETHMInvoice` 生成本实例收款码，付款方把它放入 `BTCBasketRecipient.ToETHM`，`Assets` 填一种资产。可与其他独立收款项和本链多资产找零同笔签名。收方用 `ETHMDeposits` 按原始收款项分页查进度，按 `Index` 逐项调用 `Anchor` 构造登记。`RestoreETHBaskets` 在 E 块末返回未成熟输出，在 E+1 起可以用 `PrepareETHBasket` 选择其完整引用。已花后仍能按原序号追踪到账，不能再次选中。
- ETH 转入 BTC M 时，收方提供 `BTCMInvoice` 和本人控制的未花 P2TR 输出。付款方把 `BTCBasketDestination{Point, Invoice}` 交给 `ETHBasketExport.ToBTCM`，目标链填 BTC，`PkScript` 留空。每个收款项使用不同的实际输出。登记前及等待到账期间，请保留该 UTXO。SDK 会核对地址、可用性及已有 XAP 绑定，但不能阻止其他钱包提前花掉它。`BTCMFromETH` 按地址发现收款，`TrackETHExport` 按 ETH 原件和序号跟踪，`RestoreBTCBaskets` 恢复目标未花输出。`SignBTCBasket` 再花时使用目标的 BTC `TxID:vout` 和独立的普通手续费输入。
- BTC 或 ETH 转入聪网 M 时，收方用 `NativeMInvoice` 签署收款脚本与查看公钥。付款方填写 `BTCBasketRecipient.ToNativeM` 或 `ETHBasketExport.ToNativeM`。ETH 的 `Target` 指向聪网，`PkScript` 留空。两端共用一组启用聪网槽位的篮子参数。收方分别用 `NativeMDeposits`、`NativeMFromETH` 发现跨出原件，按 `Index` 调用 `Anchor`，再用 `BroadcastBTCAnchor` 或 `BroadcastETHAnchor` 提交一次。`RestoreNativeM` 恢复实际的 `R:0`。登记块有一个确认后继后，才能为再下一个块签名消费。收款项序号由 SDK 从登记恢复。
- 聪网向外链 M 付款时选择一个原生 T 或 M 输出，可在调用末尾传一个 `txcore.SemiEntry` 指明跨出的资产及最小单位数量。省略时整额转出单资产前序。剩余资产在聪网第 1 项按原模式找回本人。分别用 `NativeTOutputs` 或 `RestoreNativeM` 核对找零。BTC 收款人提供 `BTCBasketDestination`，调用 `SignNativeBasketToBTC`。ETH 使用 `ETHMInvoice` 和 `SignNativeMToETH`。两者都用 `BroadcastNativeM` 提交一次，调用 `TrackNativeT` 确认状态。收方用 `BTCMFromNative` 或 `ETHMFromNative` 按地址追踪。到 E 块末分别用 `RestoreBTCBaskets`、`RestoreETHBaskets` 重导，E+1 起可花。BTC 引用指定的真实未花输出，ETH 引用聪网交易 ID 的第 0 项。
- 聪网 C、M、F 向 BTC 或 ETH 的 T 账户付款时，用 [SignNativePrivateToT](native_plan_m_exit.go) 传入一个成熟前序和与 `PrepareNativeTExit` 相同的 D3 目标。可选一个 `txcore.SemiEntry` 指定跨出的资产和数量，省略时整额支付单资产前序。T 目的地公开本次支付的资产和数量。原生找零保留原模式及原收款人，按第 1 项恢复。F 付款人使用 `RestoreNativeF` 恢复找零。通过 `BroadcastNativeM` 提交，收方用 `BTCFromNative` 或 `ETHFromNative` 查询。
- 聪网 M 余额用 `RestoreNativeBaskets` 按未花输出分页恢复，`ViewNativeBaskets` 只需收款地址和查看能力。两者按下一候选块判断成熟度，`Immature` 单列暂不能用于该块的登记。核对已花历史及累计收付笔数时用 `RestoreNativeM`、`ViewNativeM`。聪网 M 的本链付款和独立跨出共用一份占用记录，调用 `ReleaseBasket` 时链填 `account.PlanNativeChain`。
- `BasketWallet.Spendable` 是链上已成熟余额。`Frozen` 是其中被当前 SDK 客户端占用的部分，`Available` 是本机可选余额。付款时冻结每个选中引用的整篮资产。未签的 ETH 草稿可调用 `Cancel()`。已签原件状态未知时保留冻结，请先查原件。确认放弃提交后可用 `ReleaseBasket(ctx, chain, hostTxID)` 解除本地占用，交易池仍可见时拒绝释放。解除占用无法撤销已有签名。冻结记录只在本客户端及其派生客户端共享，重启后不保留。
- 直接发行到 M 先查 `BTCMintBatch` 或 `ETHMintBatch`。在对应篮子请求设置 `Mint: true`，只填一份经过认证的 M 收款描述和一个完整公开批额，保留 `Points` 和 `Debit` 为空。发行者或铸造人独立授权。铸造收款在 BTC 的第 6 个后续块、ETH 的第 128 个后续块开始时成熟。此前钱包计入 `Immature`。
- 新费表中一项 M 付款加两个 M 收款为 100 GAS。一个 T 付款、一个 T 本地收款和两项 T 跨出共 2,025 GAS。上述金额不含宿主网络费。聪网 F 的接入范围见下文。

**只披露一笔 M 收款。** 在本地开发构建调用 `DiscloseBasketM(ctx, keys, chain, point, incoming, views...)`。按目标链传入 BTC 实际输出或 ETH 的 `P:n`。收款人用查看能力，传 `incoming=true`。付款人用发送恢复能力，传 `false`，若同时有 F 收款，按原输出顺序提供各 F 公开查看钥。C 证明产生的本人找零用接收方式打开。只允许单资产 M 输出。将返回的材料私下交给核验人，核验人用同一实例的 `VerifyBasketMDisclosure` 复查原件。核验只证明该项历史收款，不证明当前余额。目标在聪网上时用 `DiscloseNativeM` 和 `VerifyNativeMDisclosure`。聪网销毁项和转往外链的第 0 项不能作为本地收款披露。独立的本地找零按实际输出序号核对。

### BTC 和 ETH 的 F 篮子（本地开发构建）

`AccountFRecipient` 以本实例的 BTC 上下文派生隐私收款资料，两条外链共用。私下给付款人收款资料即可。BTC 用 `SignBTCBasket`，ETH 用 `PrepareETHBasket` 和 `SignETHBasket`。收款填 `ToF`。T 本金填 `Debit`，F 虚拟输出 `P:n` 填 `FPoints`。T、F 可以合付，同一前序只能列一次。BTC 仍需在 `Funding` 填写普通 BTC 出资输入，F 引用不占 BTC 输入。ETH 纯 F 收款的宿主交易发给本人。两条外链分别从付款人本链 T GAS 余额支付一次费用。

`ToF` 可接收来自 T 或 F 的本金。F 转 T 按公开脚本或 EOA 收款。含 F 输入时，未分配的本金以 F 找零退回付款人。只用 T 付给 F 时也找回 F。F 直接发行用 `Mint=true` 和一个完整的公开批额，省略 `Points`、`FPoints`、`Debit`。实例须预装匹配布局的参数。固定 GAS 只能发行到 T。F 收款人无需公开长期收款地址。

`RestoreAccountF` 从重导的钱包恢复。仅查看时用 `ViewAccountF`，提供本地查看能力与预期的持有人公钥根。两者都按链扫描同一视图的未花页，核对签名原件和输出序号，再在本地识别、开封和汇总。不会向 Indexer 发送查看密钥或长期收款标识。宿主出资、费用与显式的消费引用仍可见。本批开发代码待统一验收。

<details>
<summary>旧开发样例，仅供核对历史交易和 Indexer 验算，B 组钱包不构造以下组合</summary>

**C 账户参加整篮付款。** 在 `BTCBasketRequest`、`BTCBasketJoint` 或 `ETHBasketRequest` 的 `DebitC` 中填写 `BasketCFunds`。用 `Verifier` 指定当前实例的 C 验证参数，`Assets` 按 ticker 升序列出本次实际扣款的数量和精度。每种资产最多列一次。BTC 的第一个真实输入须属于该 C 账户，ETH 使用 `from`。同一账户的 C 付款计 20 T GAS，可与 T 的 `Debit` 和明确选中的 M、F 前序合付。链上的余额承诺由同一实例提供。钱包只在本地恢复这些资产的开封。

例如，C 持有 100 个 A 和 50 个 B，向一个 M 篮子付 30 个 A 和 10 个 B。填两项扣款、一项 M 收款，无须 M 或 F 前序。原 C 账户保留 70 个 A、40 个 B，不产生找零。按费表合计 45 T GAS，另付宿主费。只创建 F 篮子时为 70 T GAS。只在 T、C 之间付款仍走已有账户入口。重导后用 `RestoreBTCC` 或 `RestoreETHC` 逐资产核对，需要发送恢复能力才能恢复本人支出。限本地开发实例已加载的证明布局，未实测。

**BTC、ETH 的整篮付款到本链 C。** 在启用 `xap_rules_20261216` 和对应布局的本地实例，选择 M 或 F 前序，可同时填写 T 的 `Debit`。BTC 的 `Outputs` 中用 `ToC` 填 `BTCMInvoice`，ETH 的首项或 `Additional` 用 `ToC` 填 `ETHMInvoice`。每个 C 收款项只填一种资产，`Assets` 的数额按最小单位填写。可与 T、M、F 收款混排。相同账户多次收款按原序累加。首项为本链 C 时 ETH 的 `to` 使用该收款地址。BTC 的 C 收款不占 vout。

例如 M 输出有 100 个 A，给 C 收款人填 30 个 A。没有其他收付时，钱包创建 70 个 A 的 M 找零。C 余额用 `RestoreBTCC` 或 `RestoreETHC` 恢复，M 找零继续按原输出查询。最低协议费为 85 T GAS，另计宿主费。此为开发接口说明，待集中验收。

**BTC、ETH 之间的整篮转 C。** BTC 向 ETH 支付时，在 `BTCBasketRecipient.ToETHC` 填目标链的 `ETHMInvoice`。ETH 向 BTC 支付时，在 `ETHBasketExport.ToBTCC` 填 `BTCMInvoice`，`Target` 选 BTC，无需预留 BTC 前序。每个跨出项限一种资产，按原始序号独立登记，各加收 1,000 本链 T GAS。用 `TrackBTCExport` 或 `TrackETHExport` 核对该项登记和到账，目标链 E 块末入账，E+1 可花。重导后仍用目标链的 C 余额入口。待集中验收。

**BTC、ETH 的整篮转入聪网 C。** 在 `BTCBasketRecipient.ToNativeC` 或 `ETHBasketExport.ToNativeC` 填收款人的 `NativeMInvoice`。ETH 同时指定 `Target=account.PlanNativeChain`。每项一种资产，和其他收款、找零共用整篮证明。收方用 `NativeCDeposits` 或 `NativeCFromETH` 查询，按外链原始收款序号调用 `Anchor(n)`，经同一实例提交登记。重导后用 `RestoreNativeC` 恢复，登记高度加二起可消费聪网登记交易的第 0 号输出。发送人做单项披露时，若同笔有 F 收款或找零，须在本地按原件顺序提供这些 F 项的查看公钥。待集中验收。

</details>

跨到 ETH 的 F 收款填 `BTCBasketRecipient.ToETHF`，跨到 BTC 的 F 收款填 `ETHBasketExport.ToBTCF` 和 BTC 目标链，不填脚本或 BTC 前序。每个跨出项只放一项资产。每条记录另收 1,000 本链 T GAS，私密找零留在来源链。发送人可用 `TrackBTCExport` 或 `TrackETHExport` 按宿主交易和原始序号追踪，使用已有登记提交入口。收款钱包在目标链 E 块末能恢复对应的 `P:n`，最早 E+1 花费。

外链转入聪网填 `BTCBasketRecipient.ToNativeF` 或 `ETHBasketExport.ToNativeF`，ETH 同时指定 `Target=account.PlanNativeChain`。每项一种资产。由发送人按外链原件的收款序号 n 调用 `Anchor(n)`，再用 `BroadcastBTCAnchor` 或 `BroadcastETHAnchor` 提交登记。接收人从登记后开始用 `RestoreNativeF` 识别。登记在聪网第 S 块完成，待第 S+1 块确认后，最早第 S+2 块用登记交易的第 0 项付款。

### BTC 和 ETH 的 C 账户（本地开发构建）

**聪网 F 销毁。** 在 `NativeFRequest` 里设置 `Source` 和按 ticker 排序的 `Destroy`，沿用 `SignNativeF` 与原生 F 提交。销毁项只参与证明和费用，找零在第 1 项。可从本人余额支付 GAS，也可另用 T GAS 或聪。用 `OpenBasketBurn(ctx, w, account.PlanNativeChain, id)` 在钱包内复核明细。待统一验收。

**聪网 C、M 销毁。** 本地开发构建使用 `NativeMRequest.Destroy` 指定按 ticker 排序的销毁清单。选一个 C 或 M 的 `Source`，不要填写收款人、额外付款或跨链目标。沿用 `SignNativeM` 的费用、签名和提交，余量归原持有人。销毁记录占用一个真实输出，参与计价，不可再花。`RestoreNativeC` 和 `RestoreNativeM` 在本地按 ticker 汇总到 `Burned`，独立于收款统计。待统一验收。

**恢复本人的私密销毁。** BTC 和 ETH 的 M、F 以及聪网 F 使用 `RestoreBasketBurns(ctx, w, chain, limit)`。按链指定每页条数。钱包从同一 Indexer 逐页读公开引用，核对原始付款篮子，在本地返回本人的交易 ID 和按 ticker 累计的最小单位数量。聪网 C、M 继续使用各自脚本历史。累计金额不计入余额。恢复依赖 Indexer 返回完整历史，视图改变时应重新读取。

**外链 M、F 销毁。** 仅限本地开发构建。用 `BTCBasketRequest` 或 `ETHBasketRequest` 的 `Destroy` 指定资产、精度与正数最小单位数量，`Points` 或 `FPoints` 只选一个本人可花的篮子。另付本链 T GAS。不要填写收款、铸造、跨链项或额外本金。沿用篮子签名和一次提交。只为余量生成原模式找零，整额销毁没有可花输出。用 `OpenBasketBurn(ctx, w, chain, id)` 按宿主交易 ID 复核已确认的本次销毁。明细只在本地解密。尚未集中验收。

**外链 C 主动销毁。** 在 `BTCCRequest` 或 `ETHCRequest` 中同时设置 `FromC=true` 和 `Burn=true`，指定 `Ticker`、正数最小单位 `Amount` 和另付的 `GasFee`。最低费为 20 本链 T GAS。不要填写目标、铸造、`Input` 或 `More`。BTC 提供普通宿主前序和预算，沿用 `SignBTCC`。ETH 沿用 `PrepareETHC` 和 `SignETHBasket`，宿主发给自己。两链都须显式提交。交易公开 ticker，隐藏销毁量。恢复时需要发送恢复能力。`CAccountBalance.Burned` 是本账户、本链、本资产在当前分支的累计销毁量，与 `Spendable` 分开。公开供应查询的 `CBurned` 只给出累计承诺。该路径待统一验收。

只读查看 C 余额可用 `ViewBTCC(ctx, address, keys, verifier, ticker, limit)` 或 `ViewETHC(ctx, owner, keys, verifier, ticker, limit)`。BTC 传 regtest P2TR 地址，ETH 传 20 字节地址。历史只有收入时，本机只需同一实例的 `Universe` 和 `ViewSecret`。历史包含需从发送端开封的支出时，还要在本机提供 `SenderRecovery`，才能核对完整余额。这项能力也可恢复其他支出明细，应独立保管。无需提供花费密钥或签名钱包。无法开封任意一条相关收付时查询失败，不返回部分余额。两个入口均按同一视图逐页重放，核对最终承诺后只返回可花量和待成熟量。

从 C 跨出到 T 时填 `FromC=true`，留空本链 `ToT` 和 `ToC`。BTC 的 `BTCCRequest` 选 `ToETH`（20 字节地址）或 `ToNative`（P2TR 脚本）。ETH 的 `ETHCRequest` 填 `Target`（BTC 或聪网）和 `PkScript`（目标 P2TR 脚本），首项跨出时宿主交易发给本人。单项 C→T 公开本次 ticker 和数量，最低费 1,025 T GAS。源链只扣 C 本金及本链 T GAS。收方沿用公开 T 跨入查询，按本项原序号登记。

BTC 转入 ETH C 时给 `BTCCRequest.ToETHC` 传入目标实例的 `ETHMInvoice`。ETH 转入 BTC C 时给 `ETHCRequest.ToBTCC` 传入 `BTCMInvoice`，无需预备 BTC 输出。每项填写一个收款人。单项默认从 T 扣本金，最低费 1,020 T GAS。设置 `FromC=true` 时从 C 扣款，最低费 1,030 T GAS，数量隐藏。收款人从目标地址调用 `ETHCDeposits` 或 `BTCCFromETH`，可以找到尚未登记的收款项。已知来源交易 ID 时可用 `BTCExport` 或 `ETHExport`。对选中项调用 `Anchor(i)` 构造组合登记，单项时 `i=0`。用 `TrackBTCExport` 或 `TrackETHExport` 跟踪入账。E 块末重导可见，E+1 起可以消费。

本链收款时，`SignBTCC` 接受一个 `BTCCRequest`。`FromC` 选择付款余额，`ToC` 使用收款人事先签好的 `BTCMInvoice`，`ToT` 填实际地址，二者只选一项。T→C、C→C、C→T 的最低费用依次为 20、30、25 T GAS。签名后复用 `BroadcastBTCAccount`。C→C 隐藏数量，T 端的数量公开。钱包不把本地的开封、查看密钥或发送恢复密钥发给 Indexer。

BTC 多钱包向 C 付款用 [SignBTCCJoint](bitcoin_c_sign.go)。每人批准相同的 `Heads` 和 `Request`。按首项和 `More` 顺序在 `Accounts` 中指定各 T、C 项的钱包序号。`Owners` 和各项的 `Input` 留空。每个账户按实际 BTC 输入授权，最后一个钱包支付费用。

ETH 由同一 `from` 提供 T、C 本金和费用。`PrepareETHC` 返回草稿，签名用 `SignETHBasket`。放弃未签草稿时调用 `Cancel()`。

本链与跨链多项收付共用 `SignBTCC` 或 `PrepareETHC`。在首项之外，向 `BTCCRequest.More` 填入 `[]BTCCPayment`，或向 `ETHCRequest.More` 填入 `[]ETHCPayment`。每项填 `Ticker`、最小单位的 `Amount`、`FromC` 和一个收款目标。本链填 `ToC` 或 `ToT`。T→C、C→C、C→T 可以混排。C→C 隐藏数量。多项共用总额 `GasFee` 和一次宿主签名流程。钱包从前一笔交易生效后的可用余额出发，先扣本笔所有输入，再入账。即使同一地址付给自己，本笔收款也不能补足本笔输入。某项余额不足则整笔拒签。BTC 的 T、C 对同一脚本复用宿主收款输出。ETH 额外地址也须通过普通账户核对。

跨链时，BTC 用 `ToETH`、`ToETHC`、`ToNative` 或 `ToNativeC`。ETH 向 BTC、聪网的 C 付款用 `ToBTCC`、`ToNativeC`，向 T 付款用 `Target` 和 `PkScript`。这些字段在首项和 `More` 中含义相同。每个跨出项只含一种资产。

<details>
<summary>旧开发样例，仅供核对历史交易和 Indexer 验算，B 组钱包不构造以下组合</summary>

BTC、ETH 的 C 多项收付可以同时填写 `Input` 和 `More`。首项和每个 `More[i]` 均可选择一份 M 或 F 前序，用 `Ticker` 选择其中一种资产，在 `Amount` 填转给 C 的数量。F 还须设置 `Input.Full`。其余项可由 T 或 C 支付。BTC 联合签名可指定多个账户，ETH 账户扣款均由 `from` 授权。每个前序只可选一次，整份消费，余量在本链按原模式找回。所有找零排在收款项之后，从收款项总数开始按付款顺序连续编号。BTC M 按实际输出花费。SDK 整笔预留前序，不自动拆单。

开发构建按实际使用的 T、C 账户各计一次付款，M、F 逐个前序计费。每项收款和找零另计。例如从 C 分别付给一个 T 和一个 C，最低 35 T GAS。从 T 和 C 合付给三个 C，最低 60 T GAS。本链 M→C 与 T→C 合计最低 80 T GAS，F→C 与 C→T 合计最低 135 T GAS。有找零时，M 另计 25、F 另计 50 T GAS。多项原件的第一项结果在 `Result.Confidential`，后续在 `Result.CExtras`，可用 `Result.CAt(i)` 按原序号读取。每项证明为 128 字节，完整签名大小还包括收款资料和宿主交易。待统一验收。

本链 M→C、F→C 分别最低支付 60、110 T GAS。`BTCCRequest` 和 `ETHCRequest` 在 `Input` 填入 `account.CInput{Point: 原输出引用, Full: 是否为F}`，同时填写 `Ticker`、支付数量 `Amount` 和 `ToC`。每项引用一个由本实例证明参数覆盖的篮子，`Mint`、`FromC` 均为假。BTC 的 M 前序由 SDK 读取并放入第一个宿主输入，`Funding` 只填独立的普通前序。ETH 的 M 和两链的 F 使用显式引用。钱包核对已选原件、开封、部署与足额 T GAS。收款人重导会核对原输出确由该笔交易花费。M 部分转 C 时，钱包把余量退到付款人自己的 M 条件，最低费变为 85 T GAS。F 部分转 C 时找零仍归原持有人，最低费为 160 T GAS。钱包用 `RestoreAccountF` 在本地识别并恢复找零 `P:n`，单项转换时 n 为 1，无需另填找零收款资料。多资产前序中，未选中的资产全部找回。即使选中项已付清，仍计一份找零费用。全部余量合成同一个找零输出，每项用 32 字节恢复密文。钱包从同一视图核对公开部署表，在本地恢复。多资产路径待统一验收。

本链 C→M 在同一请求中设置 `FromC` 和 `ToM`，不填 `Input`、`ToC` 和 `ToT`。最低费 45 T GAS。BTC 使用 `BTCMInvoice`，ETH 使用 `ETHMInvoice`。普通 M 收款和 M 找零都可以通过 `RestoreBTCBaskets` 或 `RestoreETHBaskets` 重导，用恢复出的实际引用继续付款。

BTC 与 ETH 之间直接 C→M 的单项最低费为 1,045 T GAS。BTC 付款时，`ToETHM` 填收款人的 `ETHMInvoice`，登记后的 ETH M 按 `P:n` 花费。ETH 付款时，`ToBTCM` 填 `BTCBasketDestination`，其中 `Point` 是未被占用的 BTC 收款输出，`Invoice` 是对应的 `BTCMInvoice`。SDK 核对收款授权及实际输出，收款人花费该 BTC 输出。两端按 `ETHMDeposits`、`BTCMFromETH` 查询登记进度。已有的 C 收据提供恢复数据，不再追加 M 篮子密文。C 的付款资产仍然公开，金额隐藏。新增路径待统一验收。

BTC、ETH 从 C 直接转入聪网 M 时，使用 `FromC: true` 和 `ToNativeM`，收款人提供 `NativeMInvoice`。单项最低费为 1,045 本链 T GAS。收款人用 `NativeMDeposits`、`NativeMFromETH` 查找原序号并单独登记。登记输出只含类型、槽位和收款锁。钱包从已核验的来源 C 收据恢复 M 承诺和数量，`RestoreNativeM` 按实际的 `R:0` 返回可用输出。按原生成熟规则，在登记块之后的第一个块确认后可以付款。单笔 M 转单项 T 最低费为 55 GAS。待统一验收。

本链 C→F 最低支付 70 T GAS。设置 `FromC` 和 `ToF`，收款资料由对方的 `AccountFRecipient` 生成。BTC 使用独立的普通出资输入，ETH 宿主交易发给本人。收款方用 `RestoreAccountF` 在本地识别自己的输出，按原收款项 `P:n` 消费，单项为 `P:0`。C 端仍公开付款账户与 ticker。F 收款人和金额不作为明文字段提交。此路径使用新的开发版恢复算法，尚未通过端到端验收或独立密码学审查。

BTC 或 ETH 的 C 转入聪网 F 时，在相应请求中设置 `FromC` 和 `ToNativeF`，只填收方通过 `NativeFRecipient` 得到的收款资料。单项最低费 1,070 本链 T GAS。付款人从 `BTCExport` 或 `ETHExport` 按原序号逐项登记。收方用 `RestoreNativeF` 重扫，核对原件后从登记高度加二起可用登记交易的第 0 个输出支付。开发版待集中验收和独立审查。

BTC C 转入 ETH F 时设置 `FromC` 和 `BTCCRequest.ToETHF`。反向使用 `ETHCRequest.ToBTCF`，均不再填本链 `ToF`。最低费 1,070 本链 T GAS。付款人按交易 ID 和原序号跟踪并登记。收款方在目标链用 `RestoreAccountF` 扫描，E 块末可见，E+1 可用 `P:n` 支付。只在开发构建使用，沿用同一套待独立审查的恢复算法。

</details>

`RestoreBTCC` 用同一个 Indexer 分页读取该地址和 ticker 的历史，核对签名原件和证明，在本地用查看和发送恢复能力重算余额，最后核对当前承诺。未有 C 收款的已部署资产从零开始。缺页导致承诺不符、证明不符或视图变化时不返回部分余额。ETH 使用 `PrepareETHC` 和 `ETHCRequest`，`ToC` 使用已有的 `ETHMInvoice`。返回的草稿复用 `SignETHBasket` 和 `BroadcastETHAccount`，重导使用 `RestoreETHC`。每条链分别用本链 T GAS 付费，宿主费独立核算。

直接发行到 C 时先用 `BTCMintBatch` 或 `ETHMintBatch` 核对下一块的一批，再在对应的 C 请求中设置 `Mint: true`、`ToC` 和完整批额，保留 `FromC` 为假，最低支付 110 T GAS。钱包分别核对收款授权和铸造人的独立签名。原件从部署条款确定批额与精度。`RestoreBTCC` 和 `RestoreETHC` 返回 `CAccountBalance`，其中 `Spendable` 和 `Immature` 分列当前已成熟与待成熟金额。签名前另计下一块开始时到期的增量。

两条外链的 C 支持本链与跨链 T、C 多项收付及直接铸造。转入聪网 C 时，`BTCCRequest.ToNativeC` 或 `ETHCRequest.ToNativeC` 填收款人的 `NativeMInvoice`。默认从 T 转入，设置 `FromC` 则从 C 转入。两者分别至少支付 1,020、1,030 本链 T GAS。跨出项按原序号逐项登记。

聪网转入外链 C 用 `SignNativeToBTCC` 或 `SignNativeToETHC`。选择一个原生 T 或 C 输出，提供本实例的 C 证明参数和收款人签发的 `BTCMInvoice` 或 `ETHMInvoice`。多个同模式前序可用 `SignNativeCreditExit`。按实际前序及找零选择证明布局。

## Bitcoin 透明账户

本轮以[白皮书](../../../../xaplib/docs/xap-whitepaper-latest.md)和[实现文档](../../../../xaplib/docs/xap-implementation-latest.md)为准。账户路径以真实 Bitcoin 交易和支付脚本确定授权、收款和费用。花费普通 BTC 前序不会自动转走账户资产。

1. 用 `NewIndexClient` 固定服务地址和实例摘要，通过 `AccountStatus` 核对链、创世块、GAS 部署和同步进度。
2. 用 `AccountRead` 携带同一块头和实例信息，分别查询资产、持仓、交易和历史。余额分为可用和待成熟。续查时沿用原查询条件和游标，视图失效后重新读取。
3. 在钱包选择安全可花的原生前序，指定接收地址、按最小单位表示的资产与 GasFee、宿主费用上限。常规付款调用 `IndexClient.SignBTCAccount`，由钱包本地签名和预检。一条指令的任一业务分配失败，所有业务变化一起取消。
4. 显式调用 `BroadcastBTCAccount`，按 `HostTxID()` 核对真实包含位置、业务结果和费用。提交结果未知时先查询原交易。需要重发同一原件时用 `RebroadcastBTCAccount`。
5. 对账使用 `IndexClient.FeeRange`。每次查询同一来源链连续 1 至 100 个块，金额按 GAS 最小单位返回。跨区间查询传入上次的 `ExpectedView`，视图失效时从同一新视图重新汇总。已成熟归集额仍包含后来被提取的部分。

包级 `SignBTCAccount` 仅在本地构造和签名，便于在启动 Indexer 前取得固定 GAS 部署的 TxID。它不查询账户余额和当前未花状态。首轮常规构造由一个 P2TR 账户提供前序，回归网络入口见 [E2E](E2E.md)。

透明账户对单笔 BTC 交易不设固定输入个数。SDK 在签名前计入完整见证，签名原件须满足现有 32 KiB 提交预算。在线签名按原顺序分批核对前序，每批最多 16 项且原件合计不超过 32 KiB。单份前序原件超过此预算时，当前查询接口无法核对。所有批次须匹配同一实例和块头，整笔交易统一签名、预检和提交。

如果广播返回 `ErrBroadcastUnknown`，保留返回的 `HostTxID`，通过 `AccountRead` 在更新后的已确认视图查询。交易仍在内存池时，已确认历史中也可能查不到它。不要据此重新构造付款。

## 方案 A 本地三链联调

BTC 与 ETH 账户按原生 ticker 分账。同名部署以当前分支首笔合法原件为准，换支后重新核实铸造原件。BTCMRequest、ETHMRequest 和 BTCJointAmount 用 Ticker 选择资产。按 ticker 查询 AccountAsset 即可得到有效部署 TxID 和条款。历史原件定位字段 DeployID 不能与 Ticker 同填。T 的索引余额直接扣款。M 由钱包本地识别收入、证明本次资产足额，用户只需核对交易并签名。首次认证的收款资料可在同链复用，钱包仍核对原授权与当前绑定。普通付款不枚举历史收款或其他持仓。开发链 BTC T 跨出用 [BuildBTCAccountExport](bitcoin_plan_export.go)，继续复用原混合收款及宿主费用检查。聪网原生交易仍消费真实输出。

[PlanProgress(ctx)](plan_source.go) 用于查看同步进度，业务未就绪时也能查询。`Observed` 有值时可核对 BTC、ETH、聪网的高度和哈希。`Reason` 为 `eth_mint_evidence_pending` 时，`Observed.PendingMint` 标出 ETH 第一处铸造缺证的块高。例如 ETH 原件已读到第 131 块，第 130 块仍可待核。`Observed` 为空表示无法给出同一组位置。余额、预检与签名继续通过各自的就绪检查。该入口已编码，待统一验收。

以下三项已通过[本地三链联调](E2E.md#方案-a-本地三链联调)。

- **BTC T 多付款人**。用 [BTCSharedRequest](bitcoin_plan_shared.go) 按 BTC 实际输入顺序列出各钱包的资金组。每个付款账户只写一次 `Parts`，每种资产只写总额，顺序为 ticker 在收款篮子中首次出现的次序。纯宿主出资组的 `Parts` 留空。最后一组承担宿主费用和收款输出所需聪数，最后一个输入承担 T GAS。调用 `AssembleBTCShared` 后，各钱包用自己的完整约定调用 `SignBTCShared`。收齐签名后用 `FinishBTCShared` 和 `BroadcastBTCAccount` 一次提交。单付款人继续使用原有入口。查 `AccountTransfers` 时，联合付款的 `Payments` 只列付款人及扣款，`SplitCredits` 独立列出该资产的收款。
- 联合付款中可按收款序号填 `Targets`。聪网填 `accountbtc.TExportTarget` 的目标链和 P2TR 脚本，ETH 填目标链和 20 字节收款地址。该位置的 `Recipients` 留空，`Vout` 为零，资产只能列一种。本地 BTC 输出单独从零编号。含跨出的原件按全部收款项的顺序登记，每个跨出项单独办理。`ReviewBTCExport` 对已签联合原件返回费用账户和各付款账户的 `Contributions`。签名前用 `AssembleBTCShared` 核对全体付款条件。
- **独立命名地址**。命名钱包使用 [AuthorizeBTCName](bitcoin_plan_name.go) 签署实例、发行人地址和完整发行条款。部署钱包将结果填入 `Instruction.Naming`，正常签署普通 DEPLOY。用 `BTCName(ctx, ticker)` 从原件核对命名地址和部署 ID。有效部署没有地址背书时返回空地址。使用 Ordinals DID 时，持有人改用 [AuthorizeBTCDID](bitcoin_plan_name.go) 签名。将名字写入 `Instruction.DID`，授权填入 `Instruction.Naming`，经同一 Indexer 签署和提交。用 `BTCDID` 读部署时的名字，地址授权单独使用时返回空名字。
- **聪网合付**。用 [NativeSatOutputs](native_plan_funds.go) 和 `NativeTOutputs` 分开查找纯聪和资产前序，两组结果须有相同 `Heads`。实际选择的输入和找零一并交给 `PrepareNativeTransfer`。签名后用 `BroadcastNativeT` 提交。待收录时读 `ProposedSats` 和 `ProposedFee`，确认后读 `SatFee` 和 `GasFee`。聪按整数计，GAS 按最小单位计。矿工 GAS 记录中的 `Sats` 为同一块奖励输出的聪总额。

**BTC Runes 同笔发行。** 仅限本机 regtest。通过 [IndexClient.SignBTCAccount](bitcoin_account_client.go) 在本地签名，选含源资产且归本账户的真实 BTC 前序。普通 MINT 指令用规范 RuneId 加 `#runes` 作 ticker，唯一收款项选本人第 0 项，填写相同 ticker、源精度和正数最小单位数量。Recipients 留空，钱包同时构造本人找零、显式销毁和 XAP MINT。SDK 在本地签名前核对实际来源及 T GAS，离线入口拒绝该请求。调用 `BroadcastBTCAccount` 提交一次，用 `BTCTransaction` 确认。若原协议销毁成功而 XAP 失败，不能事后补发。

已映射的 Runes 可用 `123:1#runes` 这样的规范名称查询 `AccountMints`、`AccountHolders` 和 `AccountTransfers`。发行链为 BTC。按每笔实际销毁并成功映射的数量累计，单独销毁不产生发行记录。持有人和转账查询选 BTC，未开通 ETH 和聪网。

**ETH 本链 T 多收款。** [Instruction](../../../../xaplib/accounteth/intent.go) 的 `Assets` 给宿主交易的 `to`。其余各项按顺序填入 `Additional`，每项填普通账户地址和自己的资产篮子。`Exports` 留空。签名前逐一检查收方，使用原有 `ETHAccountFees`、`SignETHAccount` 和 `BroadcastETHAccount`。同一地址可以有多项，每项计费一次。用 [ETHTHistory](ethereum_plan_t_history.go) 分页时，一笔原件只列一次，`To` 是宿主目的地址，`Additional` 保留后续地址和顺序。收款人看到的请求量只合计发给本人的项目，业务失败时仍可核对请求和实际费用。

**ETH 跨出和 BTC 收款。** 用 [accounteth.Instruction](../../../../xaplib/accounteth/intent.go) 的 `Exports` 传入有序的聪网或 BTC 收款项，`Assets` 留空。一个收款项含目标链、收款人的 P2TR 脚本和资产篮子。使用 `ETHAccountFees`、`SignETHAccount` 和 `BroadcastETHAccount`，宿主接收地址填写付款人本人。ETH 本链 T GAS 支付协议费，宿主交易另付以太币。通过 [ETHExport 和 TrackETHExport](ethereum_plan_export.go) 查询已扣款原件和收款项进度。

付款人重导后只需自己的 20 字节 ETH 地址。调用 [ETHExportHistory](ethereum_plan_export.go) 的 `ETHExportHistory(ctx, owner, nil, limit)`，按地址事件分页。每行保留一笔成功跨出的全部原始收款项，`Unregistered()` 按原顺序列出尚无确认登记的序号。空页也要继续读取非空的 `Next`。更换地址需从首页开始，三链视图变化时丢弃此前各页并重读。查询不会发起登记。

收方用 [BTCFromETH 或 NativeFromETH](ethereum_plan_deposits.go) 传入 `ctx, address, nil, limit`。续页沿用同一收款地址和上一页的 `Next`。每行对应 ETH 原件中的一个收款项，登记之前也能查到。对成熟且未登记的项调用 `row.Anchor(row.Index)`，使用 `BroadcastETHAnchor` 提交一次。回包不明时按本地计算的聪网交易 ID 调用 `TrackETHAnchor` 查询。

聪网 T 跨出给 BTC 或 ETH 的 T 账户时，同一钱包的多个零聪 P2TR 前序可一起支付。用 [SignNativeTExit](native_plan_t_joint.go) 传入 `NativeTExitRequest`，填写 `NativeTOutputs` 返回的 `Heads`、按签名顺序选定的 `Inputs`、原 D3 目标 `Route`、`Ticker` 和最小单位的 `Amount`。SDK 在同一视图核对每个输入的归属、成熟和未花状态。只有第 0 项跨出，所有余量合并回到原脚本的第 1 项，恰好付清则省去。用 `BroadcastNativeT` 提交签好的原件。

本地开发构建中，从聪网 T 篮子转出一种资产可调用 [PrepareNativeTExit](native_plan_payment.go)`(ctx, id, prev, route, ticker, units, maxBytes)`。从 `NativeTOutputs` 选择一个可花的零聪 P2TR 输出，`prev` 传完整前序，`units` 用该资产最小单位。用原始前序签名并通过 `BroadcastNativeT` 提交。第 0 项给 BTC 或 ETH，若有余量，第 1 项找回同一脚本。独立转出免费。按 `Spendable(1)` 判断找零能否再花，收款链到账时间只适用于第 0 项。整额转出单资产前序仍可用 `PrepareNativeDeAnchor`。

聪网独立转 BTC 时，用 `PrepareNativeDeAnchor` 和实际 BTC 收款脚本构造 D3。收款无需预备 BTC 输出。可先用 [BTCFromNative](bitcoin_plan_credits.go) 按 BTC 收款地址找回独立 D3 原件。重导后用 `BTCTHistory` 核对独立转入和组合登记。`Deposits` 列出已到账项，末页的 `Incoming` 单列已登记但尚未到 E 块末的项。E 块中的交易不能动用这笔收入。E + 1 起发起付款才需提供支付 BTC 网络费的前序。

聪网独立转 ETH 时，收方调用 [ETHFromNative(ctx, owner, nil, limit)](bitcoin_plan_credits.go)，`owner` 为 20 字节 ETH 地址。无需预知资产名、交易 ID 或当前持仓。每行保留一笔独立转出的签名原件。T 收款只取 `Outputs[0]`，原件中的聪网找零不计入 ETH 余额。`row.ETHAt` 是由聪网高度承诺重算的 E。`page.Heads.Ethereum.Height < row.ETHAt` 表示仍在途。已经到账的项即使付清仍可查到。BTC 转入 ETH 的组合登记另用 `ETHTDeposits`。续页传入 `Next`，更换收款地址或遇到 `ErrChanged` 时从首页重新读取。此项已编码，待统一验收。

`xap_plan_chain` 开发构建复用同一个 `IndexClient`。BTC 钱包用 `RestoreBTCM` 从同一端点获取连续聪网块和 BTC 逐块历史，自己计算各次 E 并核对可引用块末。以 `H < E` 判断覆盖。位于 E 的收入可以计入已收余额，仍需后续覆盖才可用于证明。聪网空块推进后，原端点自动更新。若收到视图变化错误，应重新读取完整一组分页。三链任一项未就绪时，保留钱包的已知状态，暂停依赖该视图的付款，不把暂缺资料当成零余额。

重导后调用 [BTCFunding](bitcoin_plan_funds.go) 查询本地址已确认的 P2TR 前序。传入 `ctx, address, nil, limit`，续页传回上一页 `Next`。钱包核对前序原件、TxID、输出序号、聪值和支付脚本。`HostReady` 反映确认数、coinbase 成熟、内存池占用和现有前序请求的字节预算。`SpentBy` 给出正在消费它的内存池交易。BTC 交易占用前序不会扣除已确认的 XAP 余额。视图或内存池变化时重新分页。

调用方仍须核对其他协议资产，明确选择可用的 `Input` 放入 `BTCAccountRequest.Funding`。没有自动选币或预留。提交结果不明时，先用 `BTCTransaction(ctx, txid)` 读取 `unknown`、`pending` 或 `mined`、确认数、可用的签名原件和 `Host.Event`。普通 BTC 交易可以已确认且没有 XAP 事件。业务成败和扣费查事件，不能凭宿主接收回执推断。 对费用核验成立的已确认指令，`Host.Prevouts` 按输入顺序给出历史前序。SDK 用它们重验载体、签名和授权费用。仅适用于核对已收录原件。

重导钱包时，调用 [BTCTHoldings](bitcoin_plan_holdings.go) 并传入 `ctx, address, nil, limit`，无需预先列出 ticker。后续页沿用同一地址并传入上一页的 `Next`，每页 1 至 100 条，直至 `Next` 为空。结果按部署交易 ID 排序，列出公开 T 资产的 ticker、精度、可花与待成熟数量。两项均为零的资产不出现在持仓页。查询只涉及已确认的公开账本，不读取钱包的 M 持仓。遇到 `ErrChanged` 时丢弃旧页并重新开始。

[BTCTHistory](bitcoin_plan_t_history.go) 按一个 regtest P2TR 地址和一种公开 T 资产恢复收支。首次传 `ctx, address, ticker, nil, limit`，每页 1 到 100 条源事件。续读用上一页的 `Next`，保持端点、地址和 ticker 不变。某页可能只有他人付费的 M 收款，`Rows` 为空时仍按 `Next` 继续。视图失效时从头重读。只有末页的 `Balance` 提供与账本对过的可花和待成熟余额。已部署但未持有返回零，未部署返回 `ErrNotFound`。

`Sent` 和 `Received` 是本地址在该资产上的公开支出与收入，自转分别列出。每笔 `Fee` 是本地址实际支付的 GAS 最小单位，只有在恢复 GAS 余额时扣除。跨资产汇总费用须按交易 ID 去重。铸造收入按 `MatureAt` 转为可花，失败业务没有收入或支出，已成立的协议费仍保留。这项查询会向 Indexer 提供公开地址和 ticker，禁止用于枚举 M 持仓。

ETH 钱包重导后，调用 [ETHTHoldings](ethereum_plan_holdings.go) 并传入 `ctx, owner, nil, limit`。`owner` 是 20 字节 ETH 地址，页长为 1 至 100。按部署交易 ID 排序，后续页传回 `Next`，直到为空。`Total` 统计至少一栏非零的资产种数。换地址、换实例、链头变化或重放后收到 `ErrChanged` 时从首页重读。SDK 按同一视图核对部署原件、精度和供应分项。

`Spendable` 是当前可花余额，`Immature` 是已发行但待成熟的数量。`Incoming` 汇总聪网已确认、目标 E 块尚未结束的 BTC 转入和聪网独立转入。SDK 按同一部署核对两处在途总量。未登记的跨出仍由源端跟踪，已登记的在途数量在源链计算一次。E 块末收入计入 `Spendable`，E + 1 起可以付款。逐资产核对已入账交易和收款原件可用 `ETHTHistory`。该地址查询只列公开 T，不涉及 M 资产发现。

ETH 普通账户用 `ETHBalance` 查询已部署资产的可花与待成熟余额，用 `ETHEvent` 查询实际交易 ID 的处理结果。`ETHMintStart` 按 ticker 查询 BTC 部署首次满足成熟条件时确定的 ETH 开放高度，返回同一视图的三个块头。还没有符合条件的聪网确认块时返回 `ErrNotReady`。该高度不保证资金、供应和铸造窗口通过。

[BTCMintBatch](bitcoin_plan_mint.go) 在隔离开发构建中按 `ctx, payer, ticker` 查询 BTC 下一块可发行的一批。普通 T 单收款最低 105 GAS。开启方案 A 的三链构建还支持 BTC 直接发行到 M，单收款最低 110 GAS。固定 GAS 仍只发行到 T。钱包本地用拟付费的 regtest P2TR 地址核对 SelfMint，查询只发送公开的发行和视图信息。返回的 `Opening` 是部署成熟高度，`Height` 是拟包含高度。未部署返回 `ErrNotFound`，其他发行链返回 `ErrUnsupported`，未成熟或尚未进入窗口返回 `ErrNotReady`，发行人不符、窗口已过或不足一整批返回 `ErrBTCAccountPreflight`。批额和最低协议费均按各自的最小单位表示。查询不占用额度。实际最后输入、协议费余额与固定 GAS 批次 Nonce 仍由签名预检和收录时的规则核对。

[ETHMintBatch](ethereum_plan_read.go) 按 ticker 查询下一 ETH 块可发行的一批，返回三链位置、部署身份和条款、开放高度、拟包含高度、批额和最低协议费。尚未满足六块深度、开放高度或窗口起点时返回 `ErrNotReady`。超过窗口终点或剩余额度不足时返回对应的发行错误。发行条件通过后，仍须用 `PreviewETH` 核对本链 T GAS 和普通账户资格。查询与预检均在本地核对 BTC 部署原件、发行者、不可变条款和实际费用。Indexer 认证规范顺序、名称归属及历史可花余额。

[ExternalPosition](external_plan_position.go) 使用 `indexapi.ExternalCut` 传入来源链、外链块高和聪网确认块的高度与哈希。复查已有交易时带上 `Block.Hash`，分支变化后重新核对原件。`Collected` 与 `BlockFees` 分别是当前规范链累计至该块和仅该块实收的 GAS 最小单位。`Seen`、`Mature` 和 `Covered` 分别检查高度是否已观察、是否满足来源深度以及是否严格低于 E。`Bitcoin` 和 `Ethereum` 分别提供指定聪网块的 `Tip()`、`Boundary()` 与 `FirstSpend()`，用于核对目标链可能的块末入账和最早消费位置。实际入账还须有已接受的登记。

[ExternalEvent](external_plan_position.go) 接收来源链、交易 ID 和已确认聪网块的高度与哈希。SDK 从同一视图核对 BTC 或 ETH 签名原件、宿主收录位置、XAP 处理结果和上述范围。`Confirmations` 包含当前规范链上的交易所在块。`Successors` 只计所选聪网块记录的后续块数，须与 `Seen` 合看。达到来源深度时仍须检查 `HostState`、`Invalid` 和 `Result`。待收录返回 `ErrNotReady`，未找到或只有宿主转账而没有账户事件时返回 `ErrNotFound`。

[聪网承诺核验](native_plan_history.go) 只适用于本地三链联调。此处固定聪网 regtest 创世块、BTC 在先和 ETH 在后的链序，两链从聪网高度 1 起启用。每页逐块核对区块头、首笔交易去见证原件及其交易树路径，重新解析高度表，直到同一视图的聪网链头。节点和 Indexer 仍负责判定规范分支和共识有效性。

[FeePoolAt](external_plan_fees.go) 传入来源链和已确认的聪网块 S。`Collected` 为当前规范链的总归集，`PaidThrough` 和 `Withdrawn` 为截至 S 已确认的最后截止块和累计提现。`Through` 按 S 的外链高度给出最晚成熟块，尚未达到首个成熟高度时为空。`Mature` 和 `Pending` 仅包含尚未提取的金额。三项金额满足 `Collected = Pending + Mature + Withdrawn`，均以 GAS 最小单位计。`PoolOwner` 为本地实例预先固定的收款脚本 SHA256。

[MatureFeeRange](external_plan_fees.go) 用 `ctx, cut, after` 核对指定来源区间的成熟归集额。用 `cut` 指定来源链、包含高度和哈希的截止块与聪网观察块。首次从激活块开始，传 `after=nil`。续算时传上一截止块的高度和哈希，从它的下一块开始计费。结果的 `From` 和 `Cut.Block.Height` 都包含在区间内，`Total` 使用 GAS 最小单位。尚未成熟返回 `ErrNotReady`，已成熟且没有费用时返回零。换支造成截止块不符或跨批视图变化时返回 `ErrChanged`，须整段重查。此查询不认证上次提现进度，不签名或提交 WITHDRAW。

[PreviewBTCExport](bitcoin_plan_export.go) 仅在本地三链构建中可用。传入 `ctx, address, tx, inputs`，分别提供付款地址、现有混合 T 载体的未签或已签 BTC 原件，以及逐输入的前序材料。仅支持同一 regtest P2TR 账户转出并承担协议费，签名使用 DEFAULT。SDK 向同一 Indexer 核对宿主前序、三链视图、部署和可花余额，草稿留在本机。

收款方可用 [ReviewBTCExport](bitcoin_plan_export.go) 传入 `ctx, id, signed`，仅需预计的 BTC TxID 和未提交的签名原件。SDK 从同一 Indexer 取回各输入的已确认前序，核对付款人、逐输入签名和当前可用性，返回与付款方相同的预检结果。`Payer` 是十六进制的 BTC 付款脚本。收款方应按原指令序号核对目标链、收款条件、部署身份、精度和金额。已花前序返回 `ErrNotReady`，账户余额不足见结果中的失败原因。换支后须按当前视图重新检查。

先检查返回错误。成功读到结果后还要分别检查 `FeeFailure` 和 `PaymentFailure`。费用不足时停止业务判定。两项均为空只表示本次预检通过。`Debits` 按资产分列本链收款总额（含自转）和跨出总额，比较 GAS 余额时还需计入一次 `Body.Fee`。`Minimum` 和协议费使用 GAS 最小单位，`FeeSat` 为 BTC 矿工费，`SignedBytes` 为含见证的完整字节数。投影的序号取自原指令。ETH 收款条件仅核对编码，尚未核验目标实际入账位置的账户状态。这个入口不提交原件，不产生在途记录或目标入账。本地三链用例在 BTC 跨出时用 `BuildRegtestBitcoinMixedTransparentTransfer`、`PreviewBTCExport` 和 `SignBitcoinPSBT` 生成原件，经 `ReviewBTCExport` 复核。[BroadcastBTCExport](bitcoin_plan_export.go) 用 `ctx, id, signed` 提交。SDK 重新核对签名、各批 BTC 前序、三链视图与整笔余额，再沿用 `BroadcastBTCAccount` 向同一实例提交一次。回包不明时按本地 ID 查 `BTCTransaction`。独立登记使用 `BroadcastBTCAnchor`。

`PayloadBytes` 是 XAP 指令本身。`AddedBytes` 是给相同的 BTC 交易添加 XAP 输出所增加的序列化字节，含指令、脚本、输出封装及输出数编码增长。`SignedBytes - AddedBytes` 给出其余 BTC 数据。同一账户的多个 BTC 输入只提供宿主资金。每次查询的 16 项和字节预算约束分批读取，32 KiB 约束 SDK 接受的完整签名原件。

[BTCExport](bitcoin_plan_arrival.go) 传入 `ctx, host`，按已收录的 BTC 交易 H 取回原件、历史前序、部署身份和扣款结果。成功时返回 XAP 交易 ID P、原始收款顺序和已确认登记回执。对尚未登记的跨出项调用结果的 `Anchor(n)`，用原指令的零基序号构造聪网候选。脚本用 `H:n` 查原件，节点按 `P:n` 登记，Anchor 和 DeAnchor 均不携带外链观察高度。SDK 复算登记交易 ID、成熟条件和 ETH 到账位置，按登记交易 ID 还可用 `TrackBTCAnchor` 取得并核对收录路径。

只有付款地址时，用 [BTCExportHistory](bitcoin_plan_exports.go) 读取已成功扣款的公开跨出。首次调用 `BTCExportHistory(ctx, address, nil, limit)`，后续传回 `Next`。每页按地址事件计数，`Rows` 为空也要看 `Next`。每行保留整笔来源，`Event.TxID` 是 H，`Unregistered()` 按原顺序列出尚无聪网确认回执的跨出项 n。同笔的本链收款、仅支付费用的失败业务和已登记待 ETH 到账的项均不会列入。未登记项可能已在池内。查询不会重提。换地址不能沿用游标，收到 `ErrChanged` 后从首页重查。

只有收款地址时，调用 [NativeTDeposits 或 ETHTDeposits](bitcoin_plan_deposits.go)。聪网使用 `NativeTDeposits(ctx, address, nil, limit)`，ETH 使用 `ETHTDeposits(ctx, owner, nil, limit)`，其中 `owner` 为 20 字节地址。每页按 BTC 原件中的收款项计数。只列已成功扣款的公开跨出，按来源块、交易位置和收款序号排序。一个收款项中有多种资产时保留整篮。同笔同址同额的两项分别列出，即使登记顺序相反也保留原序号。将非空的 `Next` 传给下一次查询，收到 `ErrChanged` 应丢弃旧页，按新视图重查。

对每行 `row`，只取 `row.Body.Outputs[row.Index]` 作为本项收款，保留的整笔原件可能还有其他收款人。未登记时可以从 `row.Anchor(row.Index)` 构造候选并查询其状态。只有显式调用 `BroadcastBTCAnchor` 才提交登记。未到账时不能把这笔款加入可花余额。ETH 已登记待到账的金额也会显示在持仓的 `Incoming`，汇总时不要重复计算。

[TrackBTCExport](bitcoin_plan_progress.go) 传入 `ctx, host, n`，跟踪已成功扣款的单项 `H:n`。`Confirmations` 包含 BTC 来源块。`Observation` 在登记前取当前聪网确认头，登记后固定为实际登记块。`Seen`、`Successors` 和 `Mature` 反映该块承诺的 BTC 高度，不能用当前 BTC 确认数替代。`Registration` 为空表示尚无确认回执，`FirstSpend` 此时为零。

登记到聪网后查 `Native` 的 `R:0`，最早在登记高度加二的块中消费。登记到 ETH 后，`Registration.ETHAt` 为 E，`Ethereum` 在 E 块末入账后给出目标块和哈希。`FirstSpend` 是最早允许消费的块高。`Delivered()` 表示已到账，即使后来花完仍为真。当前可花性分别用 `Native.Spendable(0)` 和 ETH 账户余额核对。

[提交与跟踪登记](native_plan_anchor.go) 仅在本地三链构建启用。用 `tx, err := source.Anchor(n)` 构造登记，记下 `R = tx.TxHash().String()`，再调用 `BroadcastBTCAnchor(ctx, tx)`。SDK 对照 BTC 已扣款原件检查登记内容。已在池中或已登记时返回 `ErrChanged`，不再提交。来源尚未成熟时，合规候选可以在池中等待。`submitted` 只表示交易池已接收。

回包丢失时先调用 `TrackBTCAnchor(ctx, R)`。`unknown` 表示在当前确认历史及本地交易池均未找到。`pending` 返回核对过的池中原件。`mined` 返回原件、原始 `H:n`、登记回执及确认数，SDK 核对区块头与收录路径。完成组合登记后仍须按 `H:n` 查询实际 ETH 到账。候选掉池后可重新核对来源，明确提交一次。查询不会自动重发。

`AccountSupply(ctx, ticker)` 查询本地开发链的公开发行和分项总额。SDK 按同一 BTC 部署交易核对发行条款、各链 T 可花与待成熟总额、销毁、费用、待成熟的 `ImmatureC`、成熟发行及转换净额 `NetToC`、直接发行到 M 的待成熟量 `ImmatureM` 及成熟 M 总额 `NetToM`。后者为已成熟的直接 M 发行加 T→M 再减 M→T。该查询只用于公开对账，M 恢复与证明不调用它。`NetToC` 是各链的公开净流量，单链可能为负。两链合计包括隐藏数量的 C 在途权益。`Bitcoin.InTransit` 计入已扣未到账且数量公开的 BTC 跨出，`Native` 汇总聪网未花的原生 T。独立 DeAnchor 从该项扣除，到账前单列 `NativeInTransit`。`Withdrawn` 已转入原生输出，不再计入费用池余额或重复累加到发行量。

[NativeTSupply(ctx, ticker)](account_plan_supply.go) 在同一视图中把聪网总额与本地节点的未花输出对账。返回 `Heads`、既有的 `Supply` 和 `Inventory`。后者将已确认且未花的输出分成登记 `Registrations`、付款 `Payments`、提现及其找零 `Withdrawals`、矿工报酬 `Rewards`，每类包含输出数 `Count` 和当前资产最小单位总额 `Amount`。同一输出中的多种资产分别计数。未成熟登记已经是未花输出，此处金额不代表可付余额。四项之和须等于 `Supply.Native`，不能把矿工历史收入再次相加。查询使用 Indexer 对节点快照的核验结果，钱包不直连节点。

[聪网原生 T](native_plan_payment.go)在本地三链构建按交易 ID 查询。调用 `NativeTTransaction(ctx, txid)`，核对区块位置、原件及各项 `Outputs` 的实际脚本、数量和部署。登记按 `Registration` 回查 BTC 原件，普通付款按 `Inputs` 中的直接前序验签并计算 `GasFee`。同一交易的各输出分别检查 `Spent[i]` 和 `Spendable(i)`。只有登记后已有一个后续块，且输出在该视图中未花，才能用于下一块付款。普通付款的新输出按父块上可用的 UTXO 判断。`Spendable` 不保证该输出单独足以支付下一笔费用。

钱包重导后可用 [NativeTOutputs](native_plan_funds.go) 从地址找回聪网原生 T 输出。首次调用 `NativeTOutputs(ctx, address, nil, limit)`，只需本地回归链的 P2TR 地址。后续传回 `Next`，直至为空。`Total` 统计已确认的未花输出个数，包含待成熟的登记。同一输出的全部资产保存在 `Previous` 中。换地址、换实例、重放或任一链头变化使旧游标失效，收到 `ErrChanged` 时丢弃这次扫描并从首页重查。选用同一视图中 `Spendable` 为真的输出，用 `OutPoint`、`Previous` 和页内 `Context` 构造付款。该查询列出登记、普通付款、提现及找零输出，不包含矿工报酬，也不负责锁定交易池中的输入。

[聪网 T 主动销毁](native_plan_burn.go) 使用 `SignNativeTBurn(ctx, wallet, request)`。在同一视图下填写 `Heads`、本人 T 与普通聪前序 `Inputs`、按 ticker 递增的 `Destroy`、另付的 `GasFee` 和 `SatFee`。每项销毁量用最小单位，精度须匹配部署。剩余的 T 篮子和聪分别退回本人。签名本身不提交。沿用 `BroadcastNativeT` 显式提交一次，按 TxID 用 `TrackNativeT` 核对。确认后 `NativeTStatus.Burned` 给出本次销毁清单，序号 0 不可花。地址历史中 `NativeTFlow.Burned` 是输入金额中销毁的部分，不包含矿工费，也不要再从输入输出差额中重复扣减。供应分项 `NativeBurned` 按本分支累计。限本地开发实例，待统一验收。

[NativeTHistory](native_plan_statement.go) 可按同一地址找回已确认的登记、付款、主动销毁、独立转出和提现，包括付清后的全部收支。首次调用 `NativeTHistory(ctx, address, nil, limit)`，用返回的 `Next` 续读，失效时整次重查。`Total` 按交易计数，多项收款、多输入和找零均不会让一笔交易重复出现。每行 `Flows` 按部署交易 ID 排序，`Inputs` 是该地址花掉的前序总量，`Outputs` 是付给该地址的总量，包含找零。每种资产的净变化为 `Outputs − Inputs`。行内 `GasFee` 是全交易实付的 GAS，收款人也能看到，计算余额时不再扣除。

末页 `Next == nil` 时，SDK 已将收支复算剩余的每个输出与同视图未花集合核对，`Holdings` 按部署分列可花和待成熟数量。未用过的地址和已付清的地址都没有余额，可用 `Total` 区分。交易发现依赖所选 Indexer，若一组收款和最终花费同时被漏列，单靠当前未花集合无法检出。此处列出聪网原生 T 登记、付款、独立转出和提现，不含组合登记、矿工报酬和池内付款。

[NativeMinerFees](native_plan_miner.go) 单独查询矿工已收到的 GAS。用 `NativeMinerFees(ctx, address, nil, limit)` 开始，传回 `Next` 续读。SDK 用本地地址脚本匹配连续已确认区块的 coinbase 第 0 项，核对区块头、交易树路径、高度承诺及固定 GAS 部署。每条记录含区块、实际 `TxID:0` 和最小单位数量 `Gas`。每页 `Total` 是收款的区块数，只有末页返回本次查询的总收入 `Earned`，空记录合计为零。换地址、换实例、重放或链头变化后从首页重查。查询不计待收录交易、聪或区块补贴，不判断报酬是否已花或可再花，不把历史收入计入 `NativeTOutputs`。

使用同一视图的前序和费用部署调用 `PrepareNativeTransfer`、`SignNativeXAPTransparent`。对已签原件调用 `BroadcastNativeT(ctx, signed)`，SDK 会先从同一端点重验前序、授权和差额，随后只提交一次。`submitted` 表示交易池已接收。该入口限于一次性开发链。除零聪、用 GAS 支付手续费的普通 T 付款外，还接收以下两种签名原件。

- 用 `PrepareNativeDeAnchor` 将真实成熟输出中的整篮资产转给一个 ETH 收款地址。授权覆盖目标和金额，手续费为零。收录后可查 `NativeTStatus.ETHAt`。D3 不产生本地找零或可花输出，到账前只计在途。
- 用 `PrepareNativeWithdraw` 指定来源链、规范截止高度与哈希。先核对固定池主、`PaidThrough` 与 `MatureFeeRange`。首个输出付给池主，真实 GAS 输入承担原生手续费，余额找回池主。提现和找零可用 `NativeTOutputs` 找回。

提交后或回包丢失时，用签名原件自己的交易 ID 调用 `TrackNativeT(ctx, txid)`。`unknown` 表示已确认前缀和本地交易池都没有该笔付款。`pending` 时将 `Pending` 与签名原件逐字节比对，`ProposedFee` 是验证签名和前序后算出的拟付差额。`mined` 才返回 `Confirmed` 中的原件、收款、实付费用和当前已花状态，`Confirmations` 从收录块算起。若尚未收录且没有交易池可查，返回 `ErrNotReady`。`NativeTTransaction` 只查确认记录，返回 `ErrNotFound` 不能据此判断提交失败。两种查询都不重发交易。

[AccountHolders](account_plan_holders.go) 使用 `ctx, chain, ticker, after, limit` 查询某条链上该资产的公开 T 持有人。首查 `after` 传 `nil`，每页 1 至 100 条，续查使用上一页的 `Next`。BTC 按付款脚本、ETH 按地址排序。`Rows` 同时列出可花与待成熟余额。已部署但没有 T 持有人时 `Total` 为零，查不到部署时返回 `ErrNotFound`。末页分别与 `Supply` 中本链的两项总额核对。遇到 `ErrChanged` 时丢弃本轮分页，重新查询。游标只在本机内存中使用，不包含 M 持有信息。

[AccountTransfers](account_plan_transfers.go) 在本地三链构建中用 `ctx, chain, ticker, after, limit` 查询 BTC 或 ETH 账户上已生效的公开 T 转账与销毁。无需先知道地址。首次传 `nil`，后续传回上页 `Next`，每页 1 至 100 笔。总数按宿主交易计。未部署返回 `ErrNotFound`，已部署但无对应业务时返回空页。切换链或资产请从首页开始。收到 `ErrChanged` 时丢弃旧页，在新视图重新读取。

`Payments` 仅列所选资产，保留签名顺序。普通 BTC 转账的 `Output` 是 vout，BTC 混合转账的是原指令收款序号。`Destination` 为零表示本链，非零表示跨出目标链。跨出时 `To` 是原收款条件的十六进制，到账进度另查 `TrackBTCExport`。销毁的 `To` 为空。代付人与本金付款人可能不同，`Fee` 是整笔的 GAS 费用，多资产对账要按链和 TxID 去重。含 C 的混合清单只列有明确付款人和收款人的 T→T 项，`Output` 保留原序号。整篮出资无法从公开扣款推定哪一项由谁支付。未生效业务、单独付费、发行、模式转换和整篮付款不列入此表。末页按来源链核对累计销毁。

[AccountMints](account_plan_mints.go) 使用 `ctx, ticker, after, limit` 按部署指定的发行链查询已生效的公开铸造记录。首次传 `nil`，以后传上一页的 `Next`，每页 1 至 100 笔。SDK 按块高和块内顺序逐笔核对原件，返回收款人、费用付款人、实收协议费、批额、累计发行量和成熟高度。未找到部署时返回 `ErrNotFound`，已部署尚未成功铸造时返回空页。换支或重开后收到 `ErrChanged` 须从首页重新读取。失败的铸造仍可通过交易查询核对费用。直接发行到 M 也公开批额，记录自收录时可查。收款人的查看与可花状态另由 `ViewBTCM` 或 `RestoreBTCM` 恢复。

[按地址重导](ethereum_plan_history.go)时，调用 `ETHHistory(ctx, owner, nil, limit)`。按原顺序传回每页的 `Next`，直到它为空。续页须沿用原地址、实例和三链视图。每条记录按交易 ID 从同一视图复查宿主状态、位置和完整事件。已解析的账户指令还须核对签名原件，包含费用不足的尝试。遇到视图变化、必需原件缺失或事件不一致时不返回部分页，须从新视图重新读取。自转只返回一次。余额以核实后的账本为准，不能把收款地址出现在记录中当作到账。

[ETHTHistory](ethereum_plan_t_history.go) 传入 `ctx, owner, ticker, nil, limit`，按 ETH 地址和公开资产重算收支。每页检查 1 至 100 条地址事件，只有与所选资产有关的已解析指令和该地址承担的 GAS 费用列入对应账单。即使本页没有明细，只要有 `Next` 就继续读取。换地址或 ticker 须从首页开始，遇到 `ErrChanged` 时丢弃此前页面并重新读取。未知资产返回 `ErrNotFound`。末页对账通过后才给出可花与待成熟余额。篮子转账中，同一地址的多项 T 收款合计列一行。付款人有同种资产的 T 扣款时，`Requested` 取授权扣款量，`Sent` 和 `Received` 分列实付和实收。转入或转出 C 时也只统计公开的 T 端。

`Requested` 和 `Precision` 是原件对本资产声明的数量与精度。只涉及代扣协议费的 GAS 行没有 `Requested`。`GasFee` 表示本笔授权的协议费，`Minimum` 表示应付下限，`Fee` 为本地址实际付出的 GAS，各以 GAS 最小单位表示。只有 `Sent` 和 `Received` 表示生效的本金收支。核算 GAS 余额时另扣一次 `Fee`，同一笔费用不要跨资产重复相加。宿主 ETH 燃气另计。

`ETHTransaction` 按真实交易 ID 核对宿主状态、收录块、可用的 EIP-1559 原件和 XAP 结果。宿主状态为 `unknown` 或 `pending` 时没有收录结论。宿主已收录也可能没有 XAP 事件。普通账户事件中的 `GasUsed` 是实际消耗的宿主燃气，`Result.Fee` 是扣除的本链 T GAS。

**ETH 本链 M 多收款与多资产。** 交易双方和 Indexer 使用同一套本地方案 A 参数，包含 `PlanJoint` 的一把分组守恒验证钥。先用 `RestoreETHM` 重建付款账户。给 [PrepareETHM](ethereum_m.go) 传入 `Mode=account.JointM`、`Source`、`GasFee` 和有序的 [Receipts](ethereum_m_joint.go)。每个收款项给出该收方签署的 `ETHMInvoice` 和一组由 BTC 部署交易 ID、最小单位数量组成的 `BTCJointAmount`。顶层 `Recipient`、`Amount`、`DeployID` 留空。一个收款人只收一种资产时用原来的 `SendM`。

同种资产按付款账户合并为一次扣款。每个收款项内合并同种资产，保留不同项的顺序。按一项付款加实际收款项数计价，两项收款最低费 40 T GAS。首项给宿主 `to`，后续收款地址由同一 EIP-1559 原件签署。使用 `Quote` 报价、`SignETHM` 签名和 `BroadcastETHAccount` 单次提交。重导时用 `ViewETHM` 区分同笔各项，披露时保留原流水的方向和序号。本链收款项使用 `Recipient`，跨出时按下文指定目标。

**ETH 本链单项 M。** 仅用于本地三链开发构建，另启用 `xap_m_account_research,xap_m_compact,xap_m_plan_a`。收方以 ETH 上下文、账户实例 ID 和 ETH 创世块调用 [ETHMInvoice](ethereum_m.go) 认证查看公钥。M→T 只填 `ETHMInvoice.Address`。发送方用 [RestoreETHM](ethereum_m_replay.go) 从同一 Indexer 重建当前账户，`Balance` 含未覆盖收入，`Spendable` 只使用已认证收入并计入已发生的扣款。部署 ID 沿用 BTC。`Holdings` 在钱包本地列出非零余额。只读使用 [ViewETHM](ethereum_m_replay.go)，传入 20 字节地址、本地查看能力与本地验证所需的方案 A 参数，不要求钱包签名。

[RestoreETHMAt 和 RestoreETHMBlock](ethereum_m_replay.go) 分别按已知的认证引用、ETH 块高与哈希恢复。两者只在本机选择，不把选择条件发给 Indexer。`ProofPosition()` 返回所选块及首个覆盖它的聪网观察，`ProofRef()` 为空时两者均为零值。按引用查无结果返回 `indexapi.ErrNotFound`。按区块选择时，尚未到达、没有可用的块末认证或尚未覆盖返回 `indexapi.ErrNotReady`，同高哈希已经改变返回 `indexapi.ErrChanged`。选择旧引用仍会检查到当前链头，`Balance` 包含后续收支，`Spendable` 只使用该引用能证明的部分。

调用 [PrepareETHM](ethereum_m.go) 时，T→M 的 `Source` 留空，M 付款和 M→T 使用已恢复的账户。同一份恢复结果可按 `DeployID` 选择持仓。M 扣款只使用所选资产的记录。新收入尚未被所选引用覆盖，或同一资产已有后续扣款时，所选引用可能返回 `indexapi.ErrNotReady`。此时重新恢复并核对可用额度。请求数量超过当前实际余额时返回 `ErrETHMPreflight`。用 `draft.Quote()` 获取待用 nonce 和按实际数据计算的宿主燃气用量。按同一组本地证明参数和本次批准的宿主费用预算调用 `HostWallet.SignETHM`，再经 `BroadcastETHAccount` 提交一次并用 `ETHTransaction` 查回执。对已准备的 M 扣款，签名前视图推进时会用当前分支重验原证明和费用。签名中发生变化、原引用失效或 nonce 变化时须重新核对。仅有 ETH 不能支付 XAP 协议费。纯 M 付款的公开 T 账单只显示费用。直接发行使用 `ETHMintBatch` 返回的完整批额，`ETHMRequest.Mode` 取 `account.MintM`，`Source` 留空。收款人签署查看公钥，付款人另签独立铸造授权并支付至少 110 T GAS。按收录高度加 128 计成熟，再按认证范围判断可花。跨链时按下文的单项 M 收款流程核对来源和登记。

**BTC 与 ETH 之间的 M 多收款。** BTC 付款用 [ETHJointRecipient](bitcoin_plan_m_export.go) 校验每项 ETH 收款描述和条目数，传入 `BTCJointRequest.Recipients`。按同一份约定走 `OfferBTCJoint`、`AssembleBTCJoint`、`SignBTCJoint` 和 `FinishBTCJoint`，最后通过 `BroadcastBTCAccount` 提交。ETH 付款给 `PrepareETHM` 的每项 `ETHMReceipt.Bitcoin` 传 BTC 收款描述，`Recipient` 留空，宿主交易的 to 指向本人。一个指令内各项均跨往另一账户链，或均为本链收款。单资产单收款仍使用下文的单项入口。

按实际收款项分别加收 200 T GAS。一付两收最低 440，一付三收最低 650。相邻相同收款授权只编码一次，仍按原序号分别组合登记。收款按登记顺序写入目标历史，单项披露保留该地址在签名原件中的条目序号。守恒每六条共用一份证明，最后不足六条时使用同一套参数，条目总数不受组宽限制。

**BTC M 转 ETH M。** 仅在配置 ETH 创世块及 M 参数的一次性开发实例启用。收款方提供 `ETHMInvoice`。先 `RestoreBTCM` 并对本次部署调用 `PrepareIncome`，再用 [PrepareBTCMExport](bitcoin_plan_m_export.go) 指定 `SendM`、数量、费用、实际 BTC 资金和 ETH 收款描述，保留 `BTCMRequest.Recipient` 为空。单项最低 230 T GAS。仍用 `SignBTCAccount` 和原 BTC 账户提交入口。原件只需要实际资金输入和找零，不为目标账户创建 BTC 收款 UTXO。

付款人可用 `BTCExportHistory`，收款人可用 `ETHMDeposits` 找回原件，独立于公开的 `ETHTDeposits`。用 `Anchor` 构造组合登记，经 `BroadcastBTCAnchor` 提交，`TrackBTCExport` 核对登记及 E。收录后在 E 块末追加目标收入，`RestoreETHM` 用同一承诺和查看能力重导。`ETHAt` 是目标块末位置，`Block`、`TxID` 和 `Position` 标识 BTC 原件。`Spendable` 另要求引用已覆盖收入。`NetToM` 是本链公开转换和成熟发行净流量，可为负。两个账户链的合计包含私密在途，不单列每链各资产的隐藏余额。

**ETH M 转 BTC M。** 收款方提供 `BTCMInvoice`。付款方用 `RestoreETHM` 取得余额和认证引用，调用 [PrepareETHMExport](ethereum_m.go)，传入 `SendM`、部署、金额、费用、源账户和单独的 BTC 收款描述，`ETHMRequest.Recipient` 留空。沿用 `SignETHM`、`BroadcastETHAccount`。最低 230 T GAS 由 ETH 付款账户承担。EIP-1559 的 `to` 指向本人，私密证明和原件绑定 BTC 收款脚本及查看授权。

付款人用 `ETHExportHistory`，收款人用 [BTCMFromETH](ethereum_plan_deposits.go) 分页核对。`Anchor` 和 `BroadcastETHAnchor` 沿用公开跨出的登记入口。`TrackETHExport` 返回登记与到账进度。`RestoreBTCM` 和 `ViewBTCM` 按三链视图核对全局登记顺序和本人流水。`BTCAt` 是 BTC 到账块末，`Block`、`TxID`、`Position` 仍指向 ETH 原件。可见金额可能大于已认证可花金额。`DiscloseBTCM` 只打开选中项，`VerifyBTCMDisclosure` 同时检查源原件、登记和目标位置。

**单项披露。** `ViewETHM` 取得本人流水后，按选定项调用 [DiscloseETHM 和 VerifyETHMDisclosure](ethereum_m_disclosure.go)。聪网按实际交易输出及收付方向调用 [DiscloseNativeM 和 VerifyNativeMDisclosure](native_plan_disclosure.go)，本人收款只需查看能力。聪网本链发送使用发送恢复能力。若付款同时有 F 找零，用 `client.DiscloseNativeM(ctx, keys, op, false, self.ViewPublicKey)` 指定第 1 项的 M 或 C 收款，`self` 取付款时自己的 F 收款资料。该公钥只在本地复算加密上下文，披露材料不包含 F 查看公钥、找零开封或消费密钥。账户跨入的登记使用对应账户的查看能力打开源支出。核验依赖规范分支及所在位置。披露包含单项资产、数量和盲化量，只交给指定核验方，普通查询不传开封材料。

**BTC 或 ETH 的 M 转到聪网。** 仅限同时启用两类证明和聪网槽位的本地三链实例。收方先提供 `NativeMInvoice`。BTC 先对源持仓调用 `PrepareIncome`，ETH 传入 `RestoreETHM` 的结果。调用 [PrepareBTCMToNative 或 PrepareETHMToNative](native_plan_account.go) 后，沿用本链签名和提交。收方按聪网地址从 `NativeMDeposits` 或 `NativeMFromETH` 查询原件，调用 `Anchor(0)`，通过对应的 `BroadcastBTCAnchor` 或 `BroadcastETHAnchor` 提交一次。回包未知先按登记 ID 查询。`RestoreNativeM` 返回历史和未花输出，登记后须再确认一块才可签下一块的花费。`NativeTSupply` 的 `Inventory.NetToPrivate` 是带符号的公开净流量，不能据此推断某种资产的私密库存。

**从聪网原生 M 转至 BTC 或 ETH。** [SignNativeMToBTC、SignNativeMToETH](native_plan_account.go) 接收成熟的单项原生前序和收款人签署的目标链 M 收款描述。单项整额转出，只交给 `BroadcastNativeM` 一次，可用 `TrackNativeT` 确认原件及收录。有效独立 D3 零协议费，不留聪网可花输出。收方用 [BTCMFromNative、ETHMFromNative](native_plan_income.go) 按地址分页，`BTCAt` 或 `ETHAt` 标识目标块末。用 `RestoreBTCM` 或 `RestoreETHM` 重建账户，`H = E` 时收入可见，后续覆盖满足 `H < E` 才能计入可花余额。`FromNative` 流水的区块、位置和交易 ID 都指向聪网原件。单项披露复用原生承诺验算。

**聪网原生 M。** 在隔离三链构建中用 [WithNativeM](native_plan_m.go) 绑定本地验证参数。收方用 `NativeMInvoice` 签署聪网收款脚本和查看公钥。付款人从 `NativeTOutputs` 或 `RestoreNativeM` 选取真实前序，调用 [SignNativeM](native_plan_m_sign.go)。`ToM` 传收款描述，`Gas` 指向独立的 T GAS 输出，单资产 T、C 或 M 输入可用 `Amount` 指定正数最小单位，留空转整项。部分付款的 M 找零回原付款脚本，透明 GAS 找零独立。`ToT` 填透明收款地址，转出 M GAS 时可从本金支付费用，其他资产用独立 T GAS 支付聪未覆盖的部分。同一前序含多种资产时，T→M、M→T 可整笔转换，须使用实例已启用且与条目数匹配的证明参数。未指定独立付费前序时，从该输出内的 GAS 扣除矿工费。含两种资产的一入一出与单资产同价。多资产共用一次承诺开封，不能取一项单独披露，也不能用一个未指明资产的 `Amount` 或单项 D3 转出。

**聪网本链 M 合并支付。** 在 `Source` 后用 `MoreInputs` 指定同一钱包、同一种资产的其他单资产 M 前序。先填 `ToM` 和 `Amount`，再用 `Additional` 依次填入各自的收款描述和正数金额。合计不足时拒签，多余部分找回本人。仅有一个收款人时可省略 `Amount` 付清合计。各前序独立开封验证，每个收款项和找零独立加密。按实际输入输出选择已安装的证明参数，费用用独立的 T GAS、聪或两者支付。该例仅说明本链 M→M。新费表下的多资产混合收款见下文的聪网本链合并与拆分。

**聪网 T 或 M 转入外链 M。** 使用 `SignNativeMToETH` 或 `SignNativeBasketToBTC`。默认全额转出单资产前序。指定一个 `txcore.SemiEntry` 可部分支付，余量按来源模式退回本人。

**聪网转入外链 F。** 在 `NativeFRequest` 中选一个可花的原生 T 或 F 前序，`Target` 填目标 BTC 或 ETH 链号，`ToF` 填收款资料。整额转出一个单资产前序时省略 `Assets`，否则在 `Assets` 指定一种资产和数量。

**聪网本链 F。** 本地构建加载 F 参数后，收款人用 `NativeFRecipient` 生成收款资料，私下交给付款人。用 `RestoreNativeF` 重导，或向 `ViewNativeF` 提供本地查看能力与预期持有人公钥根。所有人读取同一组未花 F 页，识别、解密和按资产汇总均在本地完成。无需把长期身份和查看密钥交给 Indexer。

用 `NativeFRequest.Source` 指定实际前序。T 输入可选择 `ToF`。F 输入在 `ToT` 和 `ToF` 中选一个。通过 `SignNativeF` 签名。

本链 T 部分转 F 时，在 `Assets` 指定一种资产和数量。使用当前实例已有的参数布局。

本链 F 部分转 T 时填写 `ToT` 地址，余量找回 F。

| 有 F 找零的本链付款 | 篮子付费，一入两出 | 独立 T 付清，两入两出 | 独立 T 有找零，两入三出 |
|---|---:|---:|---:|
| F→T | 155 GAS | 165 GAS | 170 GAS |

整篮转 T 时省略 `Assets`，不创建 F 找零。由篮子付费时一入一出收 105 GAS，独立付费时两入一出收 115 GAS，有 T GAS 找零时两入两出收 120 GAS。

本链 F→F 只用一个 F 前序时也可以通过 `Additional` 依次指定更多收款人。每人填写 `ToF` 和按 ticker 排序的 `Assets`。扣除全部付款和应由本金承担的费用后，有余量时追加一个本人的 F 找零。两位收款人加找零共三个 F 输出。只给一个人时可指定恰好付清的金额，也可省略 `Assets` 付清整篮。跨出不接受 `Additional`。

用原 F 篮子付费时，一个 F 输出收 150 GAS，两个收 200 GAS。双资产 F 篮子内的 GAS 恰好付清费用时，只把另一种资产交给收款人，不保留零额 GAS 项。三个 F 输出收 250 GAS。另填 `Gas` 时只从该 T 输入扣费，恰好付清不产生 T 找零，有正数余量时最后一个输出退回原脚本。一个 F 输出加 T 找零收 165 GAS，两个 F 输出加 T 找零收 215 GAS。

<details>
<summary>旧开发样例，仅供核对历史交易和 Indexer 验算，B 组钱包不构造以下组合</summary>

C 与 F 的本链整额互转使用一个单资产前序。F→C 在 `ToC` 填收方的 `NativeMInvoice`，收款项公开 ticker。C→F 在 `ToF` 填 `NativeFRecipient` 返回的资料。使用独立 `Gas` 前序且有 T GAS 找零时分别收 125、85 GAS，无找零时分别收 120、80 GAS。仅持有 GAS 的 F 转 C 可从本金扣 110 GAS。本地 C 和已成熟的外链登记 C 转 F 均可从 GAS 本金扣 70 GAS。两种方式均省略 `Gas`，扣费后收款须为正。C 端用 `RestoreNativeC` 恢复，F 端用 `RestoreNativeF` 恢复。

</details>

在本链 F→F 付款中，用 `Source` 和 `MoreInputs` 依序列出本人选择的 F 前序。省略 `Assets` 时将合并扣费后的资产全部付给 `ToF`。指定数量时可用 `Additional` 依次添加收款人，每项填入 `ToF` 和按 ticker 排序的正额资产。余量回到本人的 F 输出，恰好付清时省略找零。实例通过 `PlanFull.Baskets.AddMerge` 预先指定每个 F 输入的资产项数，以及每项收款的模式与资产项数。开发配置可将单资产和双资产合并成三资产，再整篮支付、拆为两份或分别支付给三人。例如一份含 A、B、C 的 F 输出，可把全部 A 付给另一人，B 和 C 找回本人。独立 T GAS 有余量时，最后一项仍退回付费脚本。三种资产是本地参数的覆盖范围。各接收宽度都需配置同宽再花，签名前核对实际收款和找零。本链三资产篮子可在已登记布局下由 T 整篮转入 F，F 也可向 T 付款。M 整篮转入 F 须先具备对应的 M 前序和恢复参数。三资产 F 可选一项付给 C 或 M，余量保持 F，也可整篮付给 M。向外链转出时，每次只选一种资产。转入外链 T、M 使用 `PlanFull.Baskets.AddExit` 固定的参数，转入外链 C 使用 C 证明，转入外链 F 使用原有 F 转账证明。缺少参数时拒签，不自动拆单。使用 `BroadcastNativeF` 提交一次，回包不明时用 `TrackNativeT` 查询。

**聪网 T 多人付款。** 在同一本地 SDK 进程中，先用 `PrepareNativeTransfer` 按真实顺序排好前序、收款和找零。每个参与钱包核对整笔原件，在一份 `NativeTApproval` 中填写 `Wallet`、同一组 `Heads`、未签的 `Base`、实际 `GasFee` 和 `SatFee`。不付 GAS 时显式填零。调用 [SignNativeTJoint](native_plan_t_joint.go) 前，最后一个输入的持有人须有足够的本人输入支付两种费用。同一钱包的输入可以分散。核对所有签名后只返回一份完整原件，仍由调用方通过 `BroadcastNativeT` 提交一次。单钱包沿用 `SignNativeXAPTransparent`。

**聪网本链合并与拆分。** `SignNativeM` 通过 `Source` 和 `MoreInputs` 按实际顺序选取前序，在 `Additional` 中增加收款项。可使用 T 和 C，或 T 和 M。每个 C 输出只含一种资产。

**聪网多人合付。** 在同一可信 SDK 进程用 [SignNativeMJoint](native_plan_m_joint.go) 提交各钱包核对过的同一份 `NativeMJoint`。所有参与者共同选择一种私密模式。C 找零填 `ChangeC`，T 找零填 `ChangeT`，默认私密找零为 M。转入 F 只允许 T 本金和 T 找零。

**聪网 T 与 F。** T 转入 F 可以使用 `SignNativeF` 或 `SignNativeMJoint`。F 本金可在 `SignNativeF` 中通过 `Payments` 追加 T 收款，或用 `Additional` 指定更多 F 收款。联合付款时用 `SignNativeFJoint` 在 `Inputs` 声明 F 前序，`Signed` 只允许 T 前序。

<details>
<summary>旧开发样例，仅供核对历史交易和 Indexer 验算，B 组钱包不构造以下组合</summary>

实际输出按 T、C、M 收款、各钱包找零、独立 T GAS 找零、F 收款和普通聪找零排列。没有余额的项直接省略。例如 T、M 各一笔，另有独立 T GAS 输入，收款是一份双资产 F 和一笔 T GAS 找零，按费表需 125 GAS。两名付款人分别签署同一份原件，用 `BroadcastNativeM` 提交一次。开发实例用 `PlanFull.Baskets.AddCreation` 预先配置实际布局。首笔登记 C 使用外链增量证明，后续本地 C 使用普通承诺，费用都按 C 算。

**聪网 F 混合付款。** 在 [SignNativeF](native_plan_f_sign.go) 中用 `Source`、`MoreInputs` 选择 F 前序。主收款填 `ToT`、`ToC`、`ToM`、`ToF` 之一。其余 T、C、M 收款按顺序填入 `Payments`，沿用 `NativeMPayment`。T 填 `ToT`，C、M 填各自签名的 `Invoice`，C 另设 `PublicTicker` 且只能收一种资产。每项用 `Assets` 按 ticker 排序列出正额资产，只有单资产来源可简写为 `Amount`。主收款省略 `Assets` 时，先满足各项指定金额，余量扣费后给主收款人。向多名 F 收款人付款时，主收款填 `ToF` 并明确金额，其他 F 收款放入 `Additional`。

合并时，T、C、M 在前，其中主收款排在 `Payments` 之前。随后是 F 收款、本人 F 找零、费用找零。零额输出省略。例如一笔依次付给 T、C、M 和 F 的交易，输出序号为 0、1、2、3，后三项的恢复组依次为 0、1、2。使用原单前序部分付款证明时，仍是 F 找零在前。实际布局须在开发实例登记，签好后使用 `BroadcastNativeF` 提交一次。

**聪网 F 与其他前序合付。** [SignNativeFJoint](native_plan_f_merge.go) 按输入顺序接收钱包列表和等长的 `NativeFJoint` 约定列表。各钱包核对同一份完整约定和 `Heads`。按钱包顺序在 `Parts` 中各填一份 `NativeFPart`，`Inputs` 列出该钱包的 F 前序，`Signed` 列出须逐一签名的 T、C、M 前序。每个钱包至少提供一个前序，整笔至少有一个 F 前序。单人同时使用两类前序也走这个入口。先按钱包顺序排 `Inputs`，再按钱包顺序排 `Signed`。`Assets` 列出该钱包的总出资，不含费用。每个钱包只能用各自的余额支付。从总出资中依次分配 `Payments` 和 `Additional`，其余给 `ToF`。有 T、C 或 M 收款且出资恰好分完时，`ToF` 留空。每人的剩余持仓按钱包顺序找回本人的 F 篮子。最后一个钱包承担网络费，`Fee` 填本次实际 GAS 总额。有 `Signed` 且未另选付费前序时，最后一个钱包须提供最后一项 `Signed`。

</details>

**聪与 GAS 合付。** 本链 F 付给 T 或 F 时，`SignNativeF` 和 `SignNativeFJoint` 可在 `SatInputs` 选择普通 P2TR 前序，并在 `SatFee` 填实际支付的聪数。若还需要 GAS，可填入单项 T GAS 前序 `Gas`。未另选时，从最后一位付款人的可用 GAS 中扣除差额。支付足额聪时不选 `Gas`，联合付款的 `Fee` 填零。按真实输入和输出计价，正数 GAS 和聪找零各自退给付费钱包。此处的合付适用于已登记的本链 F 输入与相应收款组合。

联合付款时，所有钱包须同时在一个可信进程中可用，证明生成会接触本次选中的私密明细。节点和 Indexer 只接收签名原件。暂不支持跨设备联合证明。同一人合并多个 F 前序使用 `SignNativeF`。

**聪网本链 C。** 在启用新费表和对应证明参数的本地开发实例中，复用 `NativeMInvoice` 和 `SignNativeM`。在 `NativeMRequest` 中用 `ToC` 指定收款人，或用 `ToT` 指定公开收款人。C 每个输出只含一个资产，公开 ticker，隐藏数量。附加收款项可用 `PublicTicker` 选择 C。C 前序的私密找零留在 C。原生 C 输入、输出分别计 20、10 GAS。通过 `BroadcastNativeM` 提交原件。

`RestoreNativeC` 用重导钱包恢复，`ViewNativeC` 用地址和查看能力核对。两者都按真实原生前序跟踪已花状态，并与同一视图中的未花集合对账。底层查询选用 `private=true` 和 `publicTicker=true`。原有 M 查询只返回 M。聪网的 `NativeTSupply` 使用 `Inventory.NetToPrivate` 统计 C 和 M 的合计净流量，公开信息无法把两者的金额拆开。外链统计保持原口径。

`NativeMRequest` 可在本链用 `SatInputs` 指定本人未花的无资产 P2TR 前序，`SatFee` 指定实际支付的聪数。不用聪时两项均留空。SDK 按实际输入、输出和找零计价，剩余聪单独找回，GAS 支付差额。聪已付足时可省略 `Gas`。所选独立 GAS 刚好付清差额时不产生 GAS 找零。若剩余 GAS 不够再增加一个找零输出，SDK 拒签，保留原资金选择。签名与证明绑定所有实际前序和输出，纯聪找零不进入 M 持仓。独立跨出不接受这两个字段。`BroadcastNativeM` 仅提交一次，按本地交易 ID 用 `TrackNativeT` 核对池内原件或收录结果。`RestoreNativeM` 在本地读取本人收支和当前未花项，`NativeTSupply` 在启用原生隐私输出的实例中同时核对 `Inventory.NetToPrivate`。

`ETHAccountFees` 查询不同收付款地址的普通账户条件、待用 nonce、余额和当前费率。SDK 按 Geth dev 的零金额 EIP-1559 交易在本机计算数据燃气。该值是宿主 gas 用量，单独核对本链的 XAP T GAS。签名前由 `PreviewETH` 读取本链费用账户、相关公开条款、执行条件和下一块可用余额。拟付金额、拟付协议费和未签原文留在本地。`HostWallet.SignETHAccount` 复用现有 EIP-1559 签名，复核网络、收付款地址、三条链的视图与授权。成功收录仍需按实际执行前状态重新判断。钱包不会用 BTC 上的 GAS 支付 ETH 操作。`FeeRange` 使用对应来源链标识，ETH 区间的视图同时固定 BTC 登记分支与 ETH 区块，金额为归集额。

[BroadcastETHAccount](ethereum_plan_submit.go) 在隔离开发构建中接收网络和已签原件。它核对本地 Geth dev 的链 ID 1337、创世块、收发地址、签名和账户指令，经同一 Indexer 的 `/v1/xap/broadcast` 提交一次。该入口不代替签名前的余额授权。收到 `submitted` 或 `ErrBroadcastUnknown` 后，使用返回的 `HostTxID`（不含 `0x`）调用 `ETHTransaction`，分别核对宿主回执与 XAP 结果。SDK 不自动重发。

以上接口只用于[一次性三链验收](E2E.md#方案-a-本地三链联调)。BTC 转到 ETH 的公开 T 收入列在 `ETHTHistory` 的 `Deposits` 中。按登记顺序在 E 块末入账，分页跨越 E 时只计一次，最早在 E + 1 消费。

## Bitcoin 开发网 M 账户

以下步骤使用本地 BTC regtest 和固定的聪网确认夹具。用 `xap_account_regtest,xap_m_account_research,xap_m_compact,xap_m_plan_a` 构建 SDK，配套 Indexer 使用后三个标签。使用长确认夹具时两侧都加 `xap_m_long_prefix`。原快照实验单独构建，不能混用参数。流程和限制见[技术实现文档第 5.6 节](../../../../xaplib/docs/xap-implementation-latest.md)。

1. 收款人通过 `BTCMInvoice` 签发收款描述。T→M 使用公开资金和当前登记，直接调用 `PrepareBTCM`。三链方案 A 构建直接发行到 M 时，先核对 `BTCMintBatch` 返回的部署和整批金额。在 `PrepareBTCM` 中传 `Mode: account.MintM`、部署 ID、整批金额、收款描述、BTC 前序、宿主费用预算和 `GasFee`，`Source` 留空。铸造人用本链已有的 T GAS 付费。SDK 先核对条款、收入证明和费用，再生成独立铸造授权，随后按第 4 步签署并提交宿主原件。只给 M 增加收入。
2. M 付款人用已知 HD 子账户调用 `IndexClient.RestoreBTCM`。同一端点的地址记录和全局历史须逐项一致。冷恢复还要用已收录原件和有序前序重验付款授权、费用授权及收款描述。Indexer 负责核对规范块和前序来源。不预先指定资产时，`BTCMAccount.Holdings()` 在本机按 ticker 列出非零持仓、部署交易 ID、精度、已收余额和可花数。`Balance` 包含已收录的待成熟铸造收入，`Immature` 单列其中的待成熟量，无待成熟量时为 `nil`。第 h 块的直接铸造从 h + 6 块首计入收入树，只有选中的认证引用覆盖这笔收入后才可以使用。可花数为 `nil` 表示需要等待认证或换用有效引用。查看持仓不请求网络，也不改变准备结果。按部署交易 ID 调用 `Balance` 得到已收录余额，调用 `Spendable` 查询当前认证范围内可用于证明的金额。未覆盖的收入不计入可付金额。最近扣款未覆盖时返回未就绪。恢复未完成时不得显示零余额。`ProofRef()` 返回本次证明所选的块末引用，`State().Ref` 是该地址最近一次更新查看绑定的交易 ID。重导后用 `RestoreBTCMAt` 选择仍有效的旧块末。当前认证历史中查不到该引用时返回 `indexapi.ErrNotFound`。已知 BTC 块高和规范块哈希时可直接调用 `RestoreBTCMBlock(ctx, wallet, system, block)`。`block` 使用 `indexapi.TransactionBlock`，哈希不匹配返回 `indexapi.ErrChanged`，尚未覆盖返回 `indexapi.ErrNotReady`。`ProofPosition()` 返回选定的 BTC 块和首次覆盖它的聪网观察窗口。无 M 事件的空块同样适用。选择在本机完成，仍重放到当前链头。若该资产后续已扣款，旧引用下的 `Spendable` 返回 `indexapi.ErrNotReady`，`Balance` 仍反映最新收支。
3. 选定一种资产后调用 `BTCMAccount.PrepareIncome`，指定 `account.SendM` 或 `account.ToT`。准备结果仅保留在本次恢复的内存对象中。选择金额、收款人和宿主资金后，将该对象作为 `BTCMRequest.Source` 交给 `PrepareBTCM`。M→T 只提供收款地址。每次生成付款需有一份独立的准备结果。
4. 用同一客户端调用 `SignBTCAccount` 和 `BroadcastBTCAccount`。消费 M 余额时，签名前在同一端点查询连续块、认证引用和已用标记，拟用标记只在钱包本地比较。若签名后仅链头前进，SendM 和 M→T 首次提交会在原实例复核分支、扣款、授权、BTC 前序及费用，仍然有效时提交原件。若账本重开或原分支失效，应重新读取。确认范围不足时返回 `indexapi.ErrNotReady`。`xap_plan_chain` 使用本地聪网确认块，单独的 BTC 验收构建使用固定的聪网历史夹具。冷恢复按块重放全部公开 M 事件，只在本机解密本人收支。

多方 M 收付使用同一套构建标签和独立的四把验证钥配置。每位付款人用 `OfferBTCJoint` 合并本笔同资产扣款，指定的本地组装方用 `AssembleBTCJoint` 按收款描述分配收入。各出资钱包按同一交易约定分别调用 `SignBTCJoint`，签齐后调用 `FinishBTCJoint` 和 `BroadcastBTCAccount`。签名人按实际收款输出顺序提供自己的收款明细，每个输出内按资产合并。首次收款也可用重导时核对过的登记确认资产。末组承担协议费、矿工费和收款输出尘额。每组剩余 BTC 退回本组地址。本地组装方可见本次私密分配，出资钱包可复核公开路由以及本人的扣款与自收。串行协作仅在临时 SDK 进程内进行。详见[多方验收](E2E.md#方案-a-的-btc-多方收付)。

**仅查看 M 收支。** 在同一开发构建中，调用 [ViewBTCM](bitcoin_plan_view.go) 只需本地查看能力。给 `PersonalKeys` 提供匹配实例的 `Universe` 和 `ViewSecret`，用 `BindBitcoinAccount` 绑定该 BTC 子账户的公开支付密钥。调用 `client.ViewBTCM(ctx, keys, system)`，使用本地与实例匹配的证明系统。此入口不要求传入签名钱包、助记词、消费密钥、收款描述或指定资产。查看密钥仅在本机使用，调用方负责用完清理。

`Movements` 只列本人成功的 M 收付。直接发行到 M 的收入按收录位置记录一次，`MatureAt` 为成熟高度，其他记录该字段为零。按交易顺序先列扣款再列收入。同资产多个支出去向合并一次，自转保留两个方向，数量均为正的最小单位。代付的 T GAS 单独查透明账户记录。即使余额已经付清，历史收支仍保留。用 `View` 核对账本位置，用 `ProofBlock` 核对本次可引用的块末。未完成核验时不会返回部分数据。付款时仍须重导签名钱包并重新核对当前账本。

**按项披露与核验。** 从已核实的 `Movements` 中选择完整一行，显式调用 [client.DiscloseBTCM(ctx, keys, system, item)](bitcoin_plan_disclosure.go)。`Ordinal` 从零开始，按原件中同一账户、同一方向的出现顺序计数。联付的付款项披露该人的该资产总扣款，收款项只披露一项收入。返回材料包含实例、公开账户、该行和对应盲化量。由持有人自行交给指定核验方。SDK 不写入本地存储，不向索引服务发送这份材料，普通流水不包含盲化量。

核验方连接同一实例，用 `client.VerifyBTCMDisclosure(ctx, disclosure)` 检查公开登记、当前分支的成功记录、宿主原件与该项承诺。核验方依赖该 Indexer 对区块收录和业务证明的判定，无需钱包、查看密钥或生成证明的参数。成功仅说明所示收付项与原件相符。单付单收的双方共用同一付款承诺，因此不能据此识别披露人，也不能证明账户余额。交易撤链后原材料失效。同一原件换块重收时，须按新位置重新选择。

## 历史 sUTXO 和 PSXT 接入

> 2026-11-12：当前接口已迁移为长OutPoint=`TxID:n`。`PreparedAction.TxID()`和`SignedCarrier.TxID()`返回XAP交易哈希；`SignedCarrier.HostTxID()`明确标识外层宿主交易。完整输入/输出ID为wire.OutPoint，不再是32字节派生哈希，也不保留ActionID兼容包装。专项通过；本轮真实三链状态和证据见[迁移执行记录](https://github.com/sat20-labs/xaplib/blob/1cbd7ef0fbf7139593fe009664544ac318236a47/docs/xap-txid-migration-20261112.md)。位置型ShortID及聪网原生执行另行实现。

更新：2026-11-12。开发目录为 `sat20wallet_dev/sdk/wallet/xap`，与钱包共用Go模块，不建立独立xap-sdk或兼容转发层。SDK主线本轮已快进至 `96ee569a11aae325d578d80692c8670cb30c3d99`；本地XAP源码保留。身份迁移前的编译、常规包及真实三链复验通过（主用例726.07秒，runner退出0），历史证据见[本轮工作记录](https://github.com/sat20-labs/xaplib/blob/1cbd7ef0fbf7139593fe009664544ac318236a47/docs/xap-upstream-stage1-20261112.md)。

协议、账本和SDK的上一轮提交前审查已完成，修复后真实三链主用例627.70秒、runner退出0，见[已完成审查](https://github.com/sat20-labs/xaplib/blob/1cbd7ef0fbf7139593fe009664544ac318236a47/docs/xap-sutxo-review-20261110.md)。该历史结果不替代本次拉取新钱包代码后的复验。旧NF/隐藏输入/成员路径接口、单资产格式和旧版容量说明不再作为接入依据。

## 分层与安全边界

```text
自有三链节点 -> xap-indexer原始索引与有效账本 -> 一个固定HTTP端点
                                               -> wallet/xap本地构造/证明/恢复
                                               -> sdk/common提供的钱包本地签名
```

本生产包不导入上层wallet.Manager、account、DKVS或Indexer服务实现；外部E2E测试可以导入真实钱包。XAP不要求账户管理激活或DKVS同步，仍要求基础钱包解锁和签名授权。不直连任意宿主RPC、不跟随重定向、不上传秘密。

输入显式引用完整36字节OutPoint（32字节TxHash＋4字节全局输出索引），文本为TxID:n；每个sUTXO持有同一控制能力、同一SpendChain下的有序资产集合。整篮消费，未支付资产必须回到新输出；公开和私密条目可以共存。交易依赖图可见，不承诺不可追踪。双花按当前认证账本中的sUTXOID消费状态检查，不再发送NF，也不依赖全局树成员路径。

## 当前接入流程

1. 用固定服务地址和实例ID建立 `NewIndexClient`。`Status`核验实例、三链边界和已配置关系。`CompactNetwork`固定Gas策略、chainSlot映射及资源预算，不从不可信签名请求更换这些参数。
2. 用 `DerivePersonalKeys` 在本地从钱包私有HD分支取得能力，`CompactRecipient`产生收款能力。通过 `CompactBlock`/`ScanPage` 扫描已接受动作，再用 `RecoverCompactAction` 解密接收或发送记录；`RecoverCompactFee`恢复确定的基金会系统输出。
3. `SUTXOs`取得认证的原输出、成熟/可用状态，`Spent`查询当前消费状态；恢复历史可读取已消费原输出，但选币必须以当前可用性为准。来源未取得不是零余额，待成熟不是立即可支付。
4. `PrepareCompact`统一构造DEPLOY、MINT、TRANSFER，显式提供输入、全部输出/找零和额外费用；选择与动作、角色、各sUTXO条目数完全匹配的本地Prover/Verifier。`checkedProfile`核对关系和服务器指纹，未知关系拒绝，不在请求路径生成参数，不偷偷拆单。
5. 从 `PreparedAction`读取不可变公共交易意图。`CheckPrepared`在签名前后及首次提交前核对当前视图、成熟和消费状态；它不是未来成交保证或链上锁。
6. 使用本链费用资料及明确预算调用 `SignBitcoinCarrier`、`SignSatoshiNetCarrier`或`SignEthereumCarrier`，最后显式 `BroadcastSigned`。宿主成功包含不等于XAP已接受，需再查询 `TransactionStatus`。

原始发布关系通过当前 `NotePublication` 方法查询（此方法名仍沿用既有命名）：sUTXOID→宿主txid/创建动作/输出序号，并可通过交易结果取得相关输入输出。孤立记录仅提供来源，不恢复资产。交易回池用于等待，不能当作成熟或有效性证明。

## 多资产、Gas与证明容量

每个资产条目用u128数量、精度0–38；按AssetRef规范排序，完整AssetKey独立守恒。Gas可与业务资产同篮，实际差额作为费用；不得吞掉非出售资产或找零。首个Gas部署和合法初始固定供应铸造豁免内层费用，其余动作按固定实例策略计费。

协议没有4资产或8输入的永久业务上限，但实际部署只能处理已离线启用的关系。SDK不把“编码支持变长”解释为“任何形状都有证明参数”。当前开发验收采用有限规格，库级5资产/9输入测试不等于该形状已经加入每个服务实例。参数清单是能力来源，不再写死旧1–4输入说明。

自动选币、订单占用和完整钱包生命周期仍是后续独立任务；当前接口接收调用方明确选择的sUTXO。不能把手工选择输入的E2E冒充自动选币完成。

## PSXT

A使用 `CreatePSXT` 导出冻结报价，明确SellKey/WantKey、出售/收取数量、收款和整篮剩余资产。B使用 `ReviewPSXT`核验资产身份与报价摘要，再将其填入`ConfirmedOffer`并调用 `CompletePSXT`。B只使用自己的秘密，A可以离线。

最终只有一份Inputs和一份Outputs，授权范围选择共享列表中的相关项；不是两份完整交易分区。A的未出售资产逐项返还，B支付完整交换费用；Gas可以是成交资产之一。B补全和广播前都需重新检查来源、成熟、未消费及有效期。

本地发布/导出后的持久占用尚未完成，不是Indexer订单状态。撤单只撤回本地/市场报价，不能让已经给出的签名自动失效；需要链上确定失效时，正常消费原输入或等到报价过期。整篮共用消费状态，不能只锁其中一项资产。

## 钱包能力与宿主费用

XAP私有根为 `m/1019'/0'/i'/0'/0'`，按固定Universe和用途派生。当前只有SpendSecret、ViewSecret、SenderRecovery，仍保留原用途编号0/2/3和固定测试向量；不重排、改域或恢复NF秘密。ETH独立使用 `m/44'/60'/0'/0/i`，不复用BTC签名密钥。

`HostWallet`固定独立子账户视图，不改变调用者当前账户。BTC/SN使用本链wire/PSBT，核对原始费用输出、网络genesis、P2TR能力、预算及找零，再本地验证最终签名。聪网含其他TxAssets的费用输入拒绝；BTC前序原文不能证明不存在覆盖层资产，费用选币安全由调用方提供。

ETH使用EIP-1559 type-2、零ETH向自己的EOA发送，XAP收款对象位于虚拟载荷。费用资料提供pending nonce、余额和gas估算，不预留nonce，也不自动加价或重发。

`BroadcastSigned`提交准确已签字节。结果不确定时保留本地txid及原字节，先查询；只有调用方明确选择才通过 `RebroadcastSigned`重发相同字节，不自动重签或构造第二笔付款。

## 恢复与验收范围

自有花费/查看/发送恢复能力，加已认证的Index历史，可重扫动作、解密资产并核验当前消费。只有助记词不能恢复未广播草稿和本地备注；已知子账户恢复不等于自动发现全部子账户。私密能力禁止JSON序列化，使用完调用Clear。

当前开发验收覆盖三链发行、六方向跨链、多资产拆合、费用恢复再消费、A离线交换、过期/撤单/竞争、自动稳定深重组及同库冷恢复。Geth开发链和聪网本地网络不是生产共识认证；生产来源策略、生产参数、独立密码学审查、40位定位、WASM/PWA及钱包上层生命周期仍有独立验收门槛。

运行入口：

```sh
# SDK XAP常规包：网络用例未配置节点时的Skip不算E2E通过。
go test -mod=readonly -tags=badger -count=1 ./wallet/xap
# 真实三链：在已有runner中一次搭建并串行完成。
sh scripts/psxt-e2e.sh
# 跨仓专项由xaplib/scripts/sutxo-final-check.sh执行，绝非SDK全仓。
```

长任务使用已部署MCP任务ID机制，查询原任务日志和结果，不因请求中断重建网络。完整入口与证据见[E2E说明](E2E.md)。本目录依赖改动留在工作区，由用户决定提交；不要修改原sat20wallet工作区。
