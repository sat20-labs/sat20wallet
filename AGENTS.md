# SAT20 钱包

跨项目联调遵循 `~/github/AGENTS.md`。

- 钱包和客户端 SDK 位于 `sdk/`。涉及 L1/L2 查询、交易构造或签名时，从 SDK 查起；面向前端的 WASM 封装见 `sdk/wasm/`。更改公共接口时核对上层调用方，包括 `transcend`。
- 移动 App 的开发、构建和签名约定见 `app/AGENTS.md`，适用范围是 `app/`。
