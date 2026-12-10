# PWA 自动化：Linux 与 macOS 入口

两套入口共用已有业务用例、真实 Regtest 和验收断言，不共用平台启动与清理脚本。使用各自的原项目工作目录，不复制工作区、不接管别的测试进程或手工浏览器会话。

## Linux：103 一键全量或指定分组

在仓库根目录：

```sh
pwa/scripts/verify/test-pwa-all.sh --plan
pwa/scripts/verify/test-pwa-all.sh
pwa/scripts/verify/test-pwa-group.sh pwa-rgb-market-shared --plan
pwa/scripts/verify/test-pwa-group.sh pwa-rgb-market-shared
```

分组名使用全量计划中 `queue[].id` 的原始值，不是底层 Go 用例名。分组入口重用原 Regtest 启停、完整断言和退出码，并只报告所选组，不代表全量通过。后备项不能脱离父组单跑，脚本会提示对应父组；别名也不代替原组。如果缺少本组所需配置或可用选择器，不启动 Regtest。两个入口默认从 `pwa/scripts/verify/configs/.local/` 取现有本机配置路径；相应的 `--official-in-config` 或 `--official-out-config` 可显式覆盖。不存在的默认文件不注入，缺口仍由原测试入口报告。不要把本机配置提交到仓库。

`--plan` 只读，不经过 103 launcher。实跑先通过同一计划校验，然后走 103 已配置的 launcher 和现有的 `workspace-pwa-linux.mjs`，两者须已安装。办公 Mac 只可预览计划，实际定向验证仍走下文现有 macOS 入口。

这两个 Shell 入口固定复用 103 既有的 `/data1/dev-tmp/sat20-tests/run`，不创建或修改它。测试目录、缓存和 Regtest 工具选择仍由原 launcher 和原 runner 管理。`--plan` 和实跑预检都从调用终端的 `PATH` 找 Node；若 103 非交互终端没有 `node`，先把现有 Node 22.22.3 的 `bin` 加入 `PATH`，不必安装或切换工具链。仅在最外层写 Node 的绝对路径，不能让测试子进程找到 `node`。Linux 的 `workspace-pwa-linux.mjs` 使用 `process.execve`，把退出码和信号直接交给原 runner。沿用 launcher 的标准 `node SCRIPT` 调用，不加 Node 自身的命令行标志；PWA 参数写在脚本路径后。启动前从调用环境去掉 `NODE_OPTIONS`（仅设为空仍会拒绝）。

先看计划（不会启动测试环境）：

```sh
node pwa/scripts/verify/workspace-pwa-all.mjs \
  --plan \
  --official-in-config /absolute/private/rgb-in.json \
  --official-out-config /absolute/private/rgb-out.json
```

检查计划后，用下面**一条命令**跑全部已启用组：

```sh
/data1/dev-tmp/sat20-tests/run node pwa/scripts/verify/workspace-pwa-linux.mjs \
  --official-in-config /absolute/private/rgb-in.json \
  --official-out-config /absolute/private/rgb-out.json
```

把示例换成已批准的本机私有配置（0600）。`--plan` 成功不是配置验证或测试通过。两个配置对应官方 RGB CLI 的两个方向，缺哪个，原全量入口就单独报告该方向覆盖缺口。默认全量包含已有检查点的首收备份、同设备重开和到账，以及双笔 Proxy Invoice 冷重开。旧的 `--rgb-cold-existing-checkpoint` 参数仍兼容，但不再需要。

全量摘要将无旧检查点的首收时序单列为诊断，默认标为 `NOT_RUN`。需要单独复验时，沿原 owner 跑该叶，不重复双笔用例：

```sh
/data1/dev-tmp/sat20-tests/run node pwa/scripts/verify/workspace-e2e.mjs \
  --rgb-cold-no-checkpoint --only pwa-rgb-cold-probe --tests TestPWARegtestRGBColdProbe
```

诊断条件未命中仍记 `NOT_HIT`，退出非零，不得计作通过。

Linux 入口直接交给 [现有全量 runner](../scripts/verify/workspace-pwa-all.mjs)，不改变分组、依赖或结果。同组用同一套 Regtest。失败时先记首错并确认该组已清理，再继续无依赖的组；清理不能证明时不继续占用原资源。用原摘要和退出码报告，未运行、未命中和受阻不是通过。

## macOS：办公 Mac 逐组定向验证

macOS 侧先支持下列独立组，用于修复后定向，不是完整 PWA 一键验收：

```sh
node pwa/scripts/verify/workspace-pwa-macos.mjs \
  --only pwa-rgb-offline-force-close \
  --tests TestPWARegtestRGBOfflineCloseBrowser
```

查看计划时，把 `--plan` 写在脚本名后、`--only` 前。它只列出该组的四个前置步骤和唯一的离线强关用例，不检查工具链、锁或端口，不编译、联网或启动节点和浏览器。实际执行不带 `--plan`，使用办公 Mac x64 上的 Node 22.22.3 和系统用户临时目录，不自定义 `TMPDIR`；在原 `sat20wallet` 目录使用已批准的测试工具和本机 Regtest。保持同组前置、原真实浏览器动作和链上断言。只关闭本次启动的测试资源，锁或端口冲突不抢占；不要改用 Linux 入口、数据副本或手工浏览器来替代。某组没通过就继续定位、修复并在 Mac 上复验同组，通过后再处理下一组。开发期尚未接入的组明确记为未运行。
