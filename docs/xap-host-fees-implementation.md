> 后续状态（2026-11-01）：用户再次授权后，已签交易广播及发送结果模块通过正常MCP写入并完成真实三链/独立进程验收。当前实现见xap-signed-submission-implementation.md。下文保留费用模块阶段的实际记录，包括当时的工具拦截，不作为当前未完成项。

# XAP 统一宿主费用资料：本轮实施与验收

本轮交付只读费用资料，不包含交易广播或交易结果聚合服务。继承既有三链集中索引、根目录主程序、个人BIP44/60签名及XAP1019长期密钥，不改变协议编码、证明关系、密钥派生或数据库结构。

## 1. 已接通的调用链

```text
钱包 wallet/xap.QueryFeeFacts / EthereumFeeFacts
    -> 唯一 xap-indexer HTTP
    -> POST /v1/xap/host/fees
    -> 已配置 NodeSource
    -> 自有 Bitcoin / 聪网 / Ethereum 节点
```

根目录主程序注册`api.NewFeeHandler`，复用现有有效账本查询。没有新增业务进程、持久队列、重试任务、nonce分配器、地址余额索引或任意RPC转发。网络读取不持有账本锁；单次HTTP费用请求有15秒上下文期限。

接口显式绑定Instance、Chain及Genesis。SDK从自己已固定的实例取得Host配置，再校验响应；服务器只使用启动时配置的节点，客户端不能传入URL、RPC方法、私钥或新的节点配置。未就绪实例、错误网络、未知字段、过大请求或不完整响应明确失败，失败不返回前面已成功的部分费用结果。

JSON仅用于HTTP。Wei、原生最小单位、nonce、gas均使用规范十进制整数或明确无符号整数；Bitcoin/SN节点的JSON小数值先按有理数精确换算为最小单位再比较，不通过float64计算。

## 2. 三条链的资料与保证范围

### Bitcoin

调用方明确给出候选费用UTXO的前序交易原文和vout，不进行自动选币或全地址扫描。服务端解析Bitcoin原生交易、核对规范编码、txid、输出索引、正数量和个人P2TR脚本，再向节点查询当前UTXO。响应返回数量、脚本、确认数、coinbase及Unspent观察结果。

查询采用gettxout(include_mempool=true)，响应`MempoolSpendsChecked=true`。null表示本次观察没有可返回的未花费输出；网络断开、缺字段或畸形响应仍是错误，不能伪装成已花费或空余额。

`NativeAssetsChecked=false`：Bitcoin的UTXO查询不能证明没有Ordinals/Runes等覆盖层资产。也不因为没有XAP记录就认为费用币安全。自动选币、其他资产保护、费率建议及最终coinbase成熟度决策仍不属于本次功能。

### 聪网

采用聪网原生wire编解码，不转换成Bitcoin交易。前序输出含TxAssets则拒绝作为本模块的费用输入；节点返回的Assets也必须明确存在且为空。`NativeAssetsChecked=true`仅指这个原生资产字段，不扩张成所有覆盖层资产的完整证明。

核对当前rpcserver.go的handleGetTxOut后发现：该实现不会排除已被内存池交易花费的已挖出UTXO。当前接口因此明确返回`MempoolSpendsChecked=false`；不修改聪网节点，也不偷偷扫描整个mempool建立另一份消费索引。该资料不是资金锁，最终竞争仍由后续节点交易准入判断。

### Ethereum

只支持当前个人EOA路径，不隐式执行合约或委托代码。费用查询绑定准确From及完整PreparedAction公开载荷，检查发送地址代码为空，然后读取pending nonce、pending余额、最新区块base fee、建议priority fee，并对零ETH自地址载体调用estimateGas。

读取期间校验chainID/genesis、固定规范链头；尾部再次核对nonce和链头，发生变化则返回view_changed。链头相同不能证明mempool快照绝对原子；这些值明确是观察，不是nonce预留、余额冻结或未来执行gas保证。用户仍需确认gas limit、max fee和总费用预算，再调用既有本地签名器。

本次真实验证将返回的nonce及gas资料交给BIP44/60个人签名器，得到内容一致的已签字节，但不发布该新增交易。费用资料的读取不消费任何XAP NF，也不创建Note。

## 3. SDK 与错误边界

`QueryFeeFacts`继续只使用同一个IndexClient端点，无宿主节点fallback。对UTXO响应，SDK还会独立解析调用方原始交易，重算txid并比较数量、脚本和vout，拒绝索引器替换输出。响应不能伪造“Bitcoin覆盖层资产已检查”的保证。

`EthereumFeeFacts`进一步绑定本次PreparedAction、HostWallet固定Ethereum身份和调用方可信EthereumNetwork，签名前后仍使用原CheckPrepared检查有效视图/NF。没有更改个人密钥、公开收款描述或签名授权。

RPC客户端新增明确的NullResultError：完整合法JSON-RPC响应中的null与缺失result、错误ID、RPC错误及传输失败分开。原Call仍对null返回错误；只有明确认识此语义的费用查询解释它。原区块/回执验证路径并未将null视为正常空块。

实现文件：

- xaplib/indexapi/host.go：只读费用请求、响应与规范校验。
- xap-indexer/indexer/host_fees.go：三链事实读取与交叉检查。
- xap-indexer/api/fees.go、根main.go：统一HTTP接入。
- sdk/wallet/xap/host_fees.go：SDK查询及本地prevout复核。

原型阶段写入但未启用的广播/交易状态类型已经移除。本轮没有留下声称可用、实际没有实现的发布接口。

## 4. 已实际执行的验证

### 定向race与接口边界

`sh sdk/scripts/xap-fees-check.sh`返回exit0，包含：

- 三链费用源、原生解析、精确整数、重复输入、尾部垃圾数据；
- 金额/脚本不一致、SN含资产/缺资产字段、网络断开、链头变化、nonce变化、缺base fee、非个人EOA；
- null与缺失/畸形RPC结果区分；
- 真实Ledger/HTTP/SDK链路、任意URL/方法拒绝、错误实例与未知字段拒绝；
- SDK拒绝伪造实例、genesis、chain、金额格式、nonce、gas、地址、混合响应及替换prevout；
- 来源/集中原始模块/读端/根入口race，相关全xap-indexer vet与SDK XAP子包vet。

日志：`sdk/.cache/script-logs/script-1793463117602-9429253f-5721-43ff-8474-bdeaa5a005c9.log`。

最终标记`XAP_FEES_CHECK_EXIT=0`。这是定向回归，不称为整个钱包所有业务又全部跑过。

### 真实三链与独立服务

复用现有真实Bitcoin/聪网/Geth运行器，独占新目录`/tmp/xap-sdk-btc-sn.USX3Di`。原有六方向、私密2入3出、输出再消费、多出生链合并、Ethereum失败/重试/重放、自动BTC122重组和稳定恢复均再次通过。

在实际根目录程序的两次独立启动中，SDK通过该进程的HTTP查询真实BTC/SN候选费用输入及Geth费用信息，并用新BIP44/60地址完成本地签名。两次观测均记录nonce=30、gas estimate=46252；这些只是该笔测试载荷与当时开发链状态的结果，不是协议固定gas值。

测试新增断言没有广播交易；原运行器仍负责既有场景的广播和出块。这不算统一发布服务已经完成。

日志：`sdk/.cache/script-logs/script-1793463414164-b2efc4e5-d7a4-481c-bc9c-59cf894eb659.log`。

包含两次`REAL_HOST_FEE_FACTS_PASS`、`REAL_XAP_SERVICE_PROCESS_PASS`、`REAL_CONTINUOUS_MANAGER_PASS`及最终`G19_REAL_ETHEREUM_EXIT=0`。工具等待曾超时，之后读取同一完整日志确认结束，未重复启动。自有节点与服务进程最终均退出。

Geth仍为真实执行/模拟开发共识，聪网仍为既有pre-POS-v2开发环境；没有宣称生产最终性认证通过。macOS仍有既有链接器警告，未报告数据竞争。

## 5. 本轮未完成的部分

尝试创建交易发布模块时，工具返回“此工具调用被OpenAI的安全检查屏蔽”。没有改用脚本、二进制写入或修改MCP绕过；`indexer/host_publish.go`没有创建。广播、发送结果聚合查询因此仍未实施，不能把旧测试运行器的发布能力当成产品接口。

后续继续保留此前约定：本地生成完整证明和签名，只向已配置网络提交准确字节；响应丢失属于结果未知，不能自动换nonce重建付款；宿主成功和XAP接受分别判断。不新增托管私钥或持久重试队列。

仍未完成自动安全费用选币、BTC/SN费率建议、认证个人收款描述、完整PWA界面、生产来源认证及生产参数安全验收。账户管理和DKVS仍不是运行前提。

## 6. 运行入口与参考

```sh
cd /Users/yingfeng/github/sat20wallet_dev/sdk
sh scripts/xap-fees-check.sh
sh scripts/xap-g19-ethereum-regtest.sh

cd /Users/yingfeng/github/xap-indexer
make
./xap-indexer -h
```

公开RPC语义参考：

- https://bitcoincore.org/en/doc/31.0.0/rpc/blockchain/gettxout/
- https://ethereum.org/developers/docs/apis/json-rpc/
- https://ethereum.github.io/execution-apis/

未修改原sat20wallet、MCP、execute_command、聪网节点实现、生产数据库或旧证明参数；无暂存、提交、推送或生产部署。
