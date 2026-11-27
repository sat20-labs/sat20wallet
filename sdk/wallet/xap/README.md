# 钱包 XAP 子包：TxID:n、多资产 sUTXO

> 2026-11-12：当前接口已迁移为长OutPoint=`TxID:n`。`PreparedAction.TxID()`和`SignedCarrier.TxID()`返回XAP交易哈希；`SignedCarrier.HostTxID()`明确标识外层宿主交易。完整输入/输出ID为wire.OutPoint，不再是32字节派生哈希，也不保留ActionID兼容包装。专项通过；本轮真实三链状态和证据见[迁移执行记录](../../../../xaplib/docs/xap-txid-migration-20261112.md)。位置型ShortID及聪网原生执行另行实现。

更新：2026-11-12。开发目录为 `sat20wallet_dev/sdk/wallet/xap`，与钱包共用Go模块，不建立独立xap-sdk或兼容转发层。SDK主线本轮已快进至 `96ee569a11aae325d578d80692c8670cb30c3d99`；本地XAP源码保留。身份迁移前的编译、常规包及真实三链复验通过（主用例726.07秒，runner退出0），历史证据见[本轮工作记录](../../../../xaplib/docs/xap-upstream-stage1-20261112.md)。

协议、账本和SDK的上一轮提交前审查已完成，修复后真实三链主用例627.70秒、runner退出0，见[已完成审查](../../../../xaplib/docs/xap-sutxo-review-20261110.md)。该历史结果不替代本次拉取新钱包代码后的复验。旧NF/隐藏输入/成员路径接口、单资产格式和旧版容量说明不再作为接入依据。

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
