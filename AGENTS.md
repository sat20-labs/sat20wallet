# SAT20 钱包

先核对 `~/github/AGENTS.md` 的审批边界和编码规则。跨仓库依赖以 `sdk/go.mod` 为准。

- 钱包和客户端 SDK 位于 `sdk/`。涉及 L1/L2 查询、交易构造或签名时，从 SDK 查起；面向前端的 WASM 封装见 `sdk/wasm/`。更改公共接口时核对上层调用方，包括 `transcend`。
- PWA 从 `pwa/main.ts` 和 `pwa/wallet-bootstrap.ts` 查启动流程，命令见 `pwa/package.json`。
- 移动 App 的开发、构建和签名约定见 [app/AGENTS.md](app/AGENTS.md)，仅适用于 `app/`。
