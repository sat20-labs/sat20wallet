# 账户与 RGB 个人备份范围

按当前 SDK 源码核查。个人 DKVS 的 `account/root` 提供恢复入口，`account/index` 管理已登记模块，`account/state` 保存钱包目录及 SilentPay 启用账户。每个已登记 RGB 钱包、子账户和网络作用域使用独立的 `/blob/<accountID>/<entryID>`。`accountEntry` 构造记录身份，`sealAccountPayload` 将 RGB 恢复包加密并绑定账户、网络、键、provider、scope 及 codec。参见 `account/managed_index.go`、`wallet/account_index_sync.go` 和 `wallet/account_module_data.go`。

## 私有 RGB 恢复材料

| 材料 | 恢复用途 |
| --- | --- |
| `proof-*`、关联 `validation-*` 和 `object-*`、最小 `output-*` | 还原载体和已验证分配，包括 Opout、私有封印及 IFA 增发控制额度。`output-*` 仅保留出点、金额、脚本和证明涉及的 RGB 分配。 |
| `pending-*`、`transfer-*`、相关对象与原始签名材料 | 保留确切交易、PSBT、收款人、找零封印和尚待完成的业务边界。已结算发送保留原见证与 owner，以应对重组回退及站外收件人补交；终态的 ACK、信箱游标和投递缓存字段已由恢复包规范化。 |
| `wallet/receive/<requestID>`、`receive-key-*`、`receive-reservation-*`、`prepared-receive-*` | 恢复已开出的发票、收款路径、私有 seal、接收锁和已接受材料。恢复校验检查引擎和投影记录的引用。 |
| `contract-object-*`、对应私有合约和验证对象、`local-name-*` | 恢复已导入合约及用户别名，包括零余额合约。公开技术登记独立保存其公开投影，私有备份仍须能核验对应合约内容。 |

`wallet/rgb11/recovery.go` 形成完整恢复闭包并规范化证明确认数、策略状态和验证时间。`wallet/rgb11_account_provider.go` 按作用域读取和验证快照。导入先比较选定恢复包与本地责任，再按当前链上证据解析出点和分配，通过现有原子批次更新投影、预约与锁。

## 本地落盘与备份编码

- 本地 `pending-*` 保存收件方及自有找零 consignment 的哈希。正文以 `object-<sha256>` 记录保存一次。运行时 `LoadPendingTransfer` 按哈希读取并验证正文，签名派发和原子更新仍使用 journal 的原始字节比较。快照导入和本地候选提交写入哈希引用。拒绝发送后，只有确认无其他 pending、已接收转移、证明、验证回执或合约依赖的对象才会清理。参见 `wallet/rgb11/storage_codec.go`、`wallet/rgb11/store.go` 和 `wallet/rgb11/snapshot.go`。
- `R11K` 内层编码版本为 2，外层使用 Brotli，仅支持当前格式。相同见证交易 ID 的待处理发送记录中 `SignedTx` 和 `SignedPSBT` 均逐字节一致时，包内后续记录引用按键排序的首条记录。解码还原各条签名材料，再校验闭包和规范编码。同一逻辑包产生相同字节。每个记录区最多 16,384 条，单条值上限 1 MiB，展开后的原始包仍按 4 MiB 上限核算。参见 `wallet/rgb11/recovery_codec.go`。
- L1 检查点、信箱处理标记和游标存在 `rgb11-local-<scope>-*`；本地 profile、备份代际和 outbox 由账户管理保存。恢复包从引擎记录和作用域投影生成。公共登记和用于交付的 CoreNode 信箱材料各走原有路径。

本轮验收使用同一版本生成的 SDK、Core 和钱包数据。已有端到端用例覆盖多输出批次收款和冷恢复后再次花费、历史持仓在重组后冷恢复、容量故障下的业务与备份隔离。现有尺寸诊断记录 R11K 原始及压缩字节数与最终 DKVS blob 字节数。批量发送还会在解码后逐条比对交易、PSBT、收款出点、收件方和自有找零对象。
