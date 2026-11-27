# XAP 集中索引与钱包迁移实施记录

更新：2026-10-31。本记录区分已执行迁移、从既有完整日志核验的回归、本轮构建收尾，以及尚未完成的个人系统功能。原 sat20wallet 工作区、MCP/execute_command、用户密钥及生产数据均不在本轮修改范围内。

## 1. 已落地的结构

三条宿主的 XAP 原始子索引已集中到：

- xap-indexer/indexer/bitcoin
- xap-indexer/indexer/satoshinet
- xap-indexer/indexer/ethereum（含原 eth-indexer 的 Reader、Badger 原始存储及 RPC 客户端）

原 Bitcoin/聪网索引器中的 XAP 配置、Base 原始回调、管理器挂载和 XAP 专用 HTTP 路由已移除。完整目录和区块/回执绑定检查没有删掉；集中路径使用 chainreader.NewLocalIndex 读取同进程模块，接入现有 state.Ledger。历史 HTTP 读端仅保留为协议测试/诊断能力，不是三链部署的必需中转服务。

原独立 xap-sdk 的生产代码和测试迁入 sdk/wallet/xap，采用同一 sdk/go.mod，未引入第二个钱包/助记词数据库或兼容转发模块。xaplib 保持独立协议库。新包运行时只依赖 xaplib、必要 sdk/common 钱包接口及原生交易类型，不 import 上层 wallet.Manager、账户管理、DKVS 或 xap-indexer 的服务实现。节点控制和真实有效账本只出现在外部测试包中。

迁移清单 data/xap-migration-20261031.json 共记录 46 项：30 个 Go 源码/测试文件、13 个测试入口和3份工程文档。清单内原文件、旧 xap-sdk 的 go.mod/go.sum 及原 eth-indexer 可执行源码均已删除。旧目录可能仍有空子目录、Git元数据或历史日志；这些不是兼容运行工程，未通过脚本删除历史日志或访问受限 Git 内容。

## 2. 账户独立与恢复边界

XAP 不要求开启账户管理、不等待 DKVS 同步，也不调用账户管理的同步门禁。基础钱包的解锁和签名权限仍由调用方负责，不是绕过用户授权。

本地资产记录是可重建缓存。持有人自己的花费、查看、NF 和发送恢复能力，加上唯一 xap-indexer 有效接口，可重扫三条出生链的已接受动作、解密 Note、查询其消费链 NF，并恢复接收与发送历史。索引器不取得这些私密能力。

既有 TestXAPStandaloneIndexRecoveryAndRespend 不创建账户管理器/DKVS，不传入本地 NoteID 清单，完成全历史扫描、解密、三份输出再次消费、服务器稳定重启及再次恢复。

这仍不是“只输入助记词即可自动恢复”的交付证明：长期确定性派生、账户/地址发现及认证个人收款描述尚未冻结和实现。公共索引不能恢复私钥、未广播草稿或本地备注。不能把公开测试秘密注册进生产 WASM/PWA 来假装解决这些问题。

## 3. 本轮恢复检查与新修复

先核对当前文件及最后一轮日志，没有重复迁移代码或重复启动真实网络测试。此前待收尾的 xap-migration-check.sh 已完整结束，最终 XAP_MIGRATION_CHECK_EXIT=0，不再是正在运行的任务。

发现开发副本 sdk/wasm/Makefile 仍把产物复制到 ~/github/sat20wallet。用 make -n 得到真实命令，隔离检查先失败（exit 1），再将目标改为按 Makefile 自身位置计算的 WALLET_ROOT。修复后的 dry-run 只指向 sat20wallet_dev/client 与 sat20wallet_dev/pwa。本轮实际构建产物只写入独占 /tmp，不调用复制动作，不改原钱包产物。

新增可重复的 sdk/scripts/xap-browser-build-check.sh，检查开发输出边界、XAP 运行时依赖、XAP js/wasm 编译、完整钱包 WASM 编译和 PWA 类型检查。首次运行完整 WASM 成功，但因开发副本无 node_modules/vue-tsc，类型检查 exit127。离线 npm ci 因缺缓存失败；随后按现有锁文件 npm ci --ignore-scripts --no-audit --no-fund 补齐开发依赖，package.json 与 package-lock.json 指纹前后一致，没有升级依赖或执行安装生命周期脚本。最终全部构建检查 exit0。

完整钱包 WASM 为 38,347,361 字节，位于 /tmp/xap-wallet-wasm.nBuKqE/sat20wallet.wasm。该入口尚未注册 XAP 导出方法；编译通过只证明当前依赖组合可构建，不能称为 XAP 已在浏览器完成证明或 PWA 可发送资产。

修正 xap-indexer/scripts/effective-ledger-check.sh、host-index-check.sh 中指向已删除 xap-sdk 的调用，改为开发钱包 wallet/xap 包；验收脚本不再顺带 gofmt 生产源码。xap-g19-final-check.sh 显式使用 Badger，并将“全SDK”标签纠正为“完整迁移XAP子包”，避免扩大测试范围声明。本轮只对这些脚本做路径/语法核对，不将它们视为又完整执行了一轮全库回归。

删除已经被集中模块验收替代的七个分散宿主脚本：xap-confirmation-check.sh、xap-raw-check.sh、xap-raw-final-check.sh、xap-sn-check.sh、xap-unified-evidence-check.sh、xap-module-sn-check.sh、xap-raw-module-check.sh。实际 Go 测试留在迁移后的模块，未用删除失败断言的方式使测试通过。历史文档内这些脚本的名字仅是当时的执行记录。

## 4. 验收证据

下列路径均相对于 sdk/.cache/script-logs/：

| 范围 | 证据 | 本轮方式 |
|---|---|---|
| 迁移后 XAP 全包 race，集中三链/读端 race 与 vet，原宿主移除挂载后的编译 | script-1793427772856-53c641df-b0cd-43a6-b9db-bf91e851ba1f.log，XAP_MIGRATION_CHECK_EXIT=0 | 回读完整既有结果；不是全钱包所有业务测试 |
| 无账户管理/DKVS 的重扫恢复和再次消费，XAP WASM 子包与依赖边界 | script-1793426832232-465a6498-06a0-42f6-8c29-b7fb827d9383.log，XAP_STANDALONE_CHECK_EXIT=0 | 回读既有结果 |
| 迁移后的真实 Bitcoin/聪网/Geth 六方向、失败回执、重放和稳定重启 | script-1793427007668-c1b53bd1-7b1e-43a3-868a-77473e422488.log，G19_REAL_ETHEREUM_EXIT=0 | 回读既有结果；本轮未重新出块 |
| Makefile 输出隔离红例 | script-1793428918206-0d3a93ad-0dc1-4aa9-9ac2-d35dacf86011.log，exit1 | 本轮执行 |
| 安装固定开发依赖及 PWA 类型检查 | script-1793429288213-79e7349d-a7d3-41cc-b60f-f8032598d246.log，XAP_PWA_PREPARE_EXIT=0 | 本轮执行 |
| 修复后完整钱包 WASM、XAP 子包、依赖边界、PWA 类型检查 | script-1793429747724-ebeeb110-3b85-4b2d-a62f-5d686c0997c2.log，XAP_BROWSER_BUILD_CHECK_EXIT=0 | 本轮执行 |

真实三链结果使用新模块进程内读取与有效 HTTP；10个有效动作，Bitcoin稳定115/tip121、聪网22、Ethereum开发finalized32。Ethereum宿主签名是公开测试账户，Geth --dev 是真实执行而非生产 Beacon 共识验收；聪网仍为原 pre-POS-v2 开发环境。没有把这些边界升级成生产安全保证。

## 5. 后续仍需完成的工作

1. 一个正式的 IndexerMgr/常驻服务入口，管理三链读取、来源检查、依赖等待、重组重放及稳定提交。当前测试仍显式调度 ApplyBlock/Finalize，不是常驻进程已经独立完成同步。
2. 正式个人密钥派生与收款描述：复用钱包密钥体系，XAP 自己域分离，不依赖账户管理或 DKVS。需要先确认具体规则，再接入 Manager/WASM。
3. 统一费用资料、已签字节发布、发送结果查询，以及正式 Ethereum 本地签名。不得让 PWA/SDK 直接连接节点或让服务端持有私密证明见证。
4. PWA 资产列表、收款、发行/铸造、多目标发送、历史、锁定/切换账户及重扫恢复入口；参考 RGB 的交互组织，但不复制 RGB 特有的恢复和登记语义。
5. 浏览器内真实证明及性能验收、生产来源认证/参数/安全验收。合约在个人系统之后，多签再后。

## 6. 当前运行入口

```sh
cd /Users/yingfeng/github/sat20wallet_dev/sdk
sh scripts/xap-standalone-check.sh
sh scripts/xap-migration-check.sh
sh scripts/xap-g19-ethereum-regtest.sh
sh scripts/xap-browser-build-check.sh
python3 scripts/xap-migration-status.py
```

本轮未暂存、提交、推送或部署；未启动新的常驻任务，未修改 MCP 或原 sat20wallet 工作区。
