# XAP 已签交易广播与发送结果查询

日期：2026-11-01。对应用户明确要求“完成已签交易广播和发送结果查询”。本次通过正常MCP写入成功，没有重现先前的工具安全拦截，也没有修改MCP、execute_command或权限配置。

## 1. 本次交付与边界

个人钱包现在可以使用同一个xap-indexer端点完成费用资料查询、在本地签名、提交已签载体、查询宿主及XAP处理结果。三条链均复用已有NodeSource、原始索引和有效Ledger；没有新的服务、数据库表、提交任务队列、nonce租约、自动选币或重试后台。

```text
本地构造/证明/自验证
  -> 通过xap-indexer读取宿主费用事实
  -> 本地Bitcoin/聪网P2TR或Ethereum BIP44/60签名
  -> xap-indexer向配置中的本链节点发送原始已签字节
  -> 宿主观察 + 原始区块证据 + 有效账本位置结果
  -> SDK区分节点接收、宿主入块、XAP生效与稳定
```

不上传私钥、助记词、Spend/View/NF/SenderRecovery能力或私密证明见证。广播不修改nonce、gas、输入、收款输出或签名字节，不为用户代签。服务端只使用启动时固定的链、genesis和RPC配置，不接受客户端指定URL、方法或节点凭据。

仍是显式trusted-regtest开发模式。真实Geth使用--dev共识，聪网采用既有pre-POS-v2环境；不是生产来源认证、主网参数安全或PWA操作验收。

## 2. HTTP与SDK接口

新增：

```text
POST /v1/xap/broadcast
POST /v1/xap/transaction
```

原`/v1/xap/host/fees`和五类有效查询保持不变。请求固定instance、chain、genesis，严格JSON且拒绝多余字段/尾随内容；广播必须application/json，原始签名字节最大32KiB，继续受HTTP整体预算限制。

SDK入口：

```go
BroadcastSigned(ctx, prepared, signedCarrier)
RebroadcastSigned(ctx, executionChain, signedCarrier)
TransactionStatus(ctx, executionChain, txid)
```

`BroadcastSigned`用于首次提交：只接受三类SDK已生成的不可变SignedCarrier，核对执行链和ActionID，并在调用前检查原PreparedAction的live视图和NF。初次发送不能使用已过期草稿绕过预检。

`RebroadcastSigned`是调用方明确选择的“原字节重发”，不是自动重试。它允许原准备视图已过期或NF已因首次发送而消费，因为这恰恰可能说明第一笔已成功；它不构造新的付款，不修改原签名。调用方应先查txid，再决定是否重发原字节。

任一HTTP调用已经可能发出后，超时、连接中断、格式错误或错误txid响应都返回原本地txid和unknown；SDK同时给出ErrBroadcastUnknown。不要把这个错误当作“资金未动”，也不要立即签另一笔交易。

HTTP中的txid统一为小写64位十六进制，不带0x。SDK的查询方法可接受Ethereum带0x形式并规范化。原签名对象的TxID接口未改变。

## 3. 广播结果不是XAP成功

| Result | 含义 |
|---|---|
| submitted | 配置节点返回相同的本地txid，或提交响应不明确后查询确认节点已知该txid |
| rejected | 节点明确拒绝本次提交；不宣称该txid在全网永远不存在 |
| unknown | 无法确认本次提交结果，包括响应丢失或宽泛的RPC错误；保留txid用于查询 |

服务端每次调用最多发送一次广播RPC，没有内部重播。若节点回复已经知道交易，先查相同txid，而不把“already known”直接当失败。Ethereum宽泛的-32000错误不直接视为确定拒绝；只有明确拒绝本次请求的错误码才返回rejected。外部RPC错误文字、URL、凭据不转发给SDK。

BTC/SN个人载体只允许当前SDK支持的原生格式：一项完整XAP载荷、个人P2TR key-path费用输入和原生找零。Bitcoin版本2，聪网使用其本身的wire.TxVersion（当前1），不混用wire编码；聪网输出含TxAssets拒绝。

Ethereum个人载体是规范签名的EIP-1559 type-2零ETH自地址交易，验证chainID、签名、sender/to、gas关系、载荷和规范字节。拒绝合约创建、第三方调用、非空access list，以及pending状态下已经带代码/委托代码的自地址，避免暗中扩大到合约执行授权。

这些是当前个人提交入口的限制，不修改底层XAP协议允许的完整载体集合。完整宿主脚本/UTXO/nonce合法性由节点判断；XAP证明及业务有效性由Ledger判断。SDK自验证不等于节点必然接受，节点接收更不等于XAP生效。

## 4. 查询返回两层状态和稳定标记

`HostState`：unknown、pending、mined、reverted。unknown表示该节点当前无法定位，不是全网未广播或确定失败；节点不可用/响应格式错误则返回错误，不伪装unknown。

`XAPState`：

| 状态 | 含义 |
|---|---|
| unobserved | 宿主未入块或该节点未定位，还不能声明XAP结果 |
| awaiting_index | 已定位规范链区块，但有效索引尚未处理完该高度 |
| outside_scope | 早于本实例配置的索引起点 |
| not_xap | 已处理的完整原始目录中没有该交易的格式正确XAP动作 |
| accepted | 本交易被识别的XAP动作全部接受 |
| rejected | 本交易被识别的XAP动作全部拒绝，逐项返回固定原因 |
| mixed | 一个非本SDK单动作格式的宿主交易携带多项动作，存在不同结果；按项展示 |

当前SDK一次发送仍只承载一项完整XAP动作，其多输入多输出是整体生效或整体拒绝。mixed不表示允许一个XAP发送的部分输出成功，也不引入跨多动作的额外原子承诺。

每项结果包含载体索引、完整载荷SHA256、accepted/rejected、合法ActionID或固定拒绝原因。PayloadHash只是传输核对字段，不是协议ActionID或新链上字段。拒绝原因使用已有host_reverted、invalid_encoding、invalid_source、invalid_action。

`Stable`以统一有效账本的稳定前缀为准，包含跨链来源依赖，不只看宿主确认数。即使目标宿主已稳定，所依赖的来源未稳定，也不能将相关XAP后继标成稳定。

### 不能只按ActionID查成功

同一个XAP动作可能先进入执行失败的Ethereum交易，再用新nonce成功执行，或被另一笔交易重放。原ActionID曾经成功，不代表之后所有携带同一ActionID的交易都成功。

查询实际按“链 + 区块height/hash + txIndex + carrierIndex”匹配已有Ledger接受/拒绝记录；在读到动作结果后，再核对规范hash和当前有效视图。实际节点回执status=1但XAP重复消费的交易返回mined + rejected，不借用原动作成功记录。

来源读取、完整区块/回执检查都在Ledger锁之外。查询不直接改变NF、Note或账本，只读取已有记录；不新增txid状态表。重组后旧结果不缓存为永久成功：可能回到pending/unobserved、unknown，或返回view_changed要求重查。稳定冲突仍按原管理器规则停服。

## 5. 节点查询要求与适配修复

按txid查询已确认Bitcoin交易要求节点启用并完成txindex及保有所需历史。本次真实验收首先发现测试Core没有-txindex，交易已入块但无法按txid查询。只在自有新regtest运行器中加了-txindex=1，没有改用户生产节点。

BTC收到“找不到交易”时，检查getindexinfo中的txindex已启用、synced且跟上观察高度；否则返回not_ready，而不是给出假的否定观察。聪网已有--txindex测试配置；线上使用也需提供对应历史查询能力。被裁剪或不完整的数据源不能支持完整历史结果查询。

聪网RPC和交易格式保持原生：getrawtransaction的verbose是整数1，不能直接套Core的布尔true；SDK构造的聪网交易版本为1，不能要求等于Bitcoin的2。两项均用真实失败定位，补充原生契约负例，再最小修复新适配层。未修改聪网节点本身。

RPC客户端保留严格版本/id/结果检查，但允许从HTTP500中读取有效JSON-RPC错误码。缺错误码、结果与错误同时非空、错误页、错误id都不是确定的拒绝理由。原异常文本不外泄。

## 6. 真实验收结果

最终自有运行目录：`/tmp/xap-sdk-btc-sn.g5sJ8c`。

先复跑既有真实三链十个有效动作（私密六方向、2入3出、全部原输出再消费、多出生链合并、Ethereum失败回执重试和XAP重放拒绝），然后用新端点查询所有历史结果，准确区别真实reverted和status=1但invalid_action的交易。

管理器BTC122重组场景中的提交已改用SDK→服务端广播，入块前查询pending，入块后accepted，实际invalidateblock和替代块后撤下旧Note/NF，查询回到unobserved。测试只控制出块和故障，不调用ApplyBlock/Finalize代替常驻管理器。

独立根目录xap-indexer第一个进程中，新增三笔私密发送全部经服务完成：

| 执行链 | txid | 最终结果 |
|---|---|---|
| Bitcoin | ab696232ca0008bdddce19c88782c9ebbd7b15fb84aec847cfbc7cef967e1250 | accepted，随后有效稳定 |
| 聪网 | e48362b0e39bc610fadbc6009913f1db201bc6460a687b6fcfd774b3024b3248 | accepted且有效稳定 |
| Ethereum | cc56d8e5b95416c076a9fe3fd3b564f622536ca04cf166fac99f9f0beda1007f | accepted，随后有效稳定 |

每条链还显式重发完全相同的签名字节，返回相同txid，不产生第二笔付款。Ethereum另用测试负例的新nonce重复已消费动作，经同一个服务发送，宿主执行成功而XAP正确拒绝。

原生测试资金创建、出块和最终性推进由运行器控制；新增业务交易的广播和结果查询由产品接口承担。三链私密输出均恢复正确，总量仍10.00，gas独立核算。

服务正常退出后，第二个新进程复用同库，全部历史及新增接受/拒绝结果、稳定标记和私密资产再次恢复。重组后恢复的同一输入后来被合法新交易消费，第二次启动的正确NF为已稳定消费；测试已明确检查这个状态转换，同时原孤块输出保持不存在，没有修改生产账本逻辑。

真实网络日志（相对开发钱包sdk/.cache/script-logs）：

`script-1793468961896-6f85340f-783e-4d86-ac39-ce9fa66589ad.log`

含REAL_SIGNED_SERVICE_SEND（三链）、REAL_TRANSACTION_HISTORY_PASS、REAL_SUBMISSION_RESTART_PASS、REAL_XAP_SERVICE_PROCESS_PASS、REAL_CONTINUOUS_MANAGER_PASS与G19_REAL_ETHEREUM_EXIT=0。最终工具返回exit0、未超时、未截断；前面的失败运行日志保留，不覆盖。

## 7. 组件及安全边界回归

`xap-submission-check.sh`最终exit0，日志：

`script-1793469300590-896cec39-6db4-493a-96ce-5516d35ac5a6.log`

范围：SDK/HTTP/Ledger真实证明组件race；完整三链原始模块、NodeSource、读端、根命令及RPC客户端race；xap-indexer全仓vet、SDK XAP子包vet、共享indexapi race。包括响应丢失不自动重试、原字节重发、入块但待索引、宿主revert不占NF、同ActionID不同位置重放拒绝、稳定依赖、重组撤下、网络期间不持Ledger锁，以及伪造实例/链/genesis/txid/动作/视图/稳定标记的拒绝。

完整XAP子包race兼容回归已通过（502.014秒）；集中三链模块/读端race、相关vet与原BTC/SN宿主编译检查均通过，完整日志`script-1793469445580-259b90e7-eaa4-4a98-a3aa-0e5ceefa998b.log`以XAP_MIGRATION_CHECK_EXIT=0结束。工具等待曾超时，只回读同一轮日志，没有重复启动。XAP js/wasm子包、完整钱包WASM和PWA类型检查也通过，日志`script-1793470010549-f6672bfb-bde6-4c5e-b37f-4127c3fa6978.log`；产物仅写独占/tmp，未复制到原钱包。根目录可执行文件已重新make构建并运行-h。上述不是全钱包所有业务或浏览器实际XAP操作验收。macOS仍有原有LC_DYSYMTAB链接警告，没有race报告。

```sh
cd /Users/yingfeng/github/sat20wallet_dev/sdk
sh scripts/xap-submission-check.sh
sh scripts/xap-g19-ethereum-regtest.sh
sh scripts/xap-migration-check.sh

cd /Users/yingfeng/github/xap-indexer
make
./xap-indexer -h
```

## 8. 尚未交付的范围

本次没有自动费用选币、nonce分配、自动加价/替换、持久发送队列、PWA操作界面或浏览器真实证明性能验收。调用方仍需保存自己尚不确定结果的已签字节/txid以便查询或原字节重发；这不要求账户管理或DKVS，也不声称公共链能恢复尚未入链的草稿。

生产PoW/POS-v2/Beacon来源认证、生产证明参数和主网安全审查仍待完成。当前Ethereum只支持个人EOA载体，合约和多签按既定优先级后置。

未修改原sat20wallet、MCP、旧证明参数、XAP协议编码/密钥派生或数据库结构，未提交/推送/部署生产。

## 9. 中断后的恢复核验（2026-11-01）

再次接到继续请求后，核实前次已写入完整广播/结果查询实现，且已完成真实三链、独立进程重开和完整XAP回归。此次没有重复实施生产代码或重新启动节点。将根程序、HTTP适配、原生广播/定位、账本位置查询与前次最终记录的源码SHA256逐项比对，全部一致；真实运行目录两份报告及四组验收日志与证据记录逐项一致。

本次重新执行`xap-submission-check.sh`：SDK/HTTP/Ledger交易提交和查询边界race、三链原始模块/读端/根入口/RPC客户端race、共享indexapi及相关vet全部通过，最终`XAP_SUBMISSION_CHECK_EXIT=0`。新日志为`sdk/.cache/script-logs/script-1793502579979-c7bbd8b9-66cc-410c-a78d-09b23b792a95.log`。

根目录重新`go build -tags=badger .`并执行`./xap-indexer -h`均exit0。真实三链广播、重组和同库重启引用前次已核实的完整记录，不冒充此次再次出块。最终无本任务遗留验收进程，未修改原钱包、MCP、协议参数、暂存区或发布状态。
