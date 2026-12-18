# SAT20 钱包

先核对 `~/github/AGENTS.md` 的审批边界和编码规则。跨仓库依赖以 `sdk/go.mod` 为准，当前 SDK 引用 `satoshinet_dev`。

- L1/L2 查询、交易构造和签名查 `sdk/`，WASM 封装见 `sdk/wasm/`。更改公共接口时核对上层调用方。`transcend/go.mod` 当前引用主线 `sat20wallet/sdk`，其运行结果不能直接验证本分支。
- XAP 开发与验收先读 [sdk/wallet/xap/AGENTS.md](sdk/wallet/xap/AGENTS.md)，与钱包主线区分。
- PWA 从 `pwa/main.ts` 和 `pwa/wallet-bootstrap.ts` 查启动流程，命令见 `pwa/package.json`。
- 移动 App 的开发、构建和签名约定见 [app/AGENTS.md](app/AGENTS.md)，仅适用于 `app/`。
