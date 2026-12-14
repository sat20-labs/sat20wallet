# SAT20 Wallet 移动 App

仅适用于 `app/`。遵循 [钱包规则](../AGENTS.md) 和 `~/github/AGENTS.md`。PWA 位于同级 `pwa/`，有独立的启动和构建流程。

## 开发入口

- 从 `main.ts` 和 `entrypoints/popup/App.vue` 查启动流程。先完成 `loadWasm()` 和 `walletStorage.initializeState()`，再恢复语言、注册插件并挂载。WASM 加载见 `utils/wasm.ts`，资源见 `public/wasm/`。
- `store/global.ts` 按 `dev/test/prd` 选择 `config/` 中的端点。存储统一走 `lib/walletStorage.ts` 的 `getValue`、`setValue` 和 `batchUpdate`。查询沿用 `apis/` 和 Vue Query。
- Vue 3 用 `<script setup lang="ts">`、类型化 props/emits 和 Pinia 组合式 store。组件名用 PascalCase，组合函数用 `useXxx.ts`，新 store 和工具文件用 kebab-case。
- TypeScript 开启严格检查。对象优先用 `interface`，联合和交叉类型用 `type`。禁止 `any`、`as any`、`@ts-ignore`、`@ts-expect-error`。按 Vue、第三方库、`@/`、相对路径排序导入。`@/` 指向 `app/`。
- 复用 `components/ui/` 的 Shadcn-Vue、Radix-Vue 和 `cn()` 合并 Tailwind 类名。保留键盘操作、焦点顺序和可访问名称。表单沿用 Zod 和 Vee-Validate，异步错误保留诊断信息并提供用户可读提示。

## 在 app/ 下执行

| 任务 | 命令与检查 |
| --- | --- |
| 安装与开发 | `bun install`、`bun run dev`。Ionic 入口为 `npm run ionic:serve` |
| 仅类型检查 | `bun run compile` |
| Web 构建与预览 | `bun run build` 先做类型检查再构建。`npm run ionic:build` 调用同一构建。用 `bun run preview` 预览 |
| 仅打包 | `bun run build:skip-check` 跳过类型检查，交付时注明 |
| 同步原生资源 | Web 构建完成后执行 `bun run sync`，再构建目标平台 |

`package.json` 当前没有自动测试入口。按影响验证实际流程，区分类型检查、Web 构建、原生构建和设备验收。

## 仅在对应发布任务中执行

1. **版本**。按 SemVer 核对版本。`bun run bump-version` 只递增 `package.json` 的补丁号。另行核对 `public/version.json` 的版本、发布说明、强制更新、最低版本和发布时间，以及原生版本字段。构建和同步后检查生成的版本文件。
2. **签名**。沿用同一发布签名身份。Android 由 `android/app/build.gradle` 读取 Gradle 的 `MYAPP_UPLOAD_*` 属性。凭据通过本机受控配置提供，禁止在规则、日志或仓库中记录口令、密钥库或其备份。
3. **Android**。完成 Web 构建和同步后，在 `android/` 执行 `./gradlew clean assembleRelease`。核对 `android/app/build/outputs/apk/release/` 下的本次产物，按发布命名放到 `app/release/SAT20-Wallet-v<版本>-release-signed.apk`。`bun run copy-latest-build` 只从 `dist/` 查找已有的 `SAT20-Wallet-*.apk`。
4. **验证**。回到 `app/` 执行 `./verify-apk.sh <实际版本>` 核对证书指纹，避免默认版本指向旧包。再用 `jarsigner -verify <APK路径>` 核对完整性，检查验证结果和警告。签名不一致时先查签名身份。
5. **iOS**。用 Xcode Archive 和 Apple Developer 证书构建签名。仅在获准发布时上传对应商店。
