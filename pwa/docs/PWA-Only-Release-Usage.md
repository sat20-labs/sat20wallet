# PWA 打包与部署

在 `sat20wallet/pwa` 目录执行。先打包，成功后按目标站选择一条部署命令。

| 操作 | 命令 | 结果 |
| --- | --- | --- |
| 打包 | `npm run build` | 重编钱包 WASM、生成版本和完整性信息、执行类型检查并打包到 `dist/` |
| 只发公测 | `npm run deploy -- test` | 更新 https://test.sat20.org/pwa/ |
| 只发正式 | `npm run deploy -- prod` | 更新 https://sat20.org/pwa/ |
| 两站同包发布 | `npm run deploy` | 先发公测，通过公网核验并确认本地制品未变后，再发正式 |
| 查看用法 | `npm run deploy -- --help` | 只显示用法，不发布 |

部署直接读取当前 `dist/` 的 Build 和摘要，不重新构建。两站发布只生成一次临时归档，两站复用同一份归档；不要在两站之间重新构建、替换 `dist/` 或修改构建记录。若必须等普通浏览器验收通过后才发正式，请用两条单站命令，中间保持本次构建结果不变。

构建和部署使用同一份 `latest.json`。设置了 `SAT20_PWA_BUILD_STATUS_DIR` 时，相对路径从 `pwa/` 解析，绝对路径直接使用。未设置或值为空时，默认目录为 `pwa/.build-status/`。

连接服务器前，脚本检查最近一次构建是否为 `PASSED` 且退出码为 0，并确认 `public/version.json` 与 `dist/version.json` 内容一致，`publishedAt` 落在该次构建的起止时间内。记录缺失、仍在构建、构建失败或版本不属于同一轮时会停止，避免误发残留的旧包。请先完成 `npm run build`。

只有本次明确授权两站发布时才用不带参数的 `npm run deploy`。未知目标或多个参数会报错退出，不联网、不写远端。

## 发布和失败处理

部署使用本机 Python 3、Bash、tar 和已配置的 SSH 别名 `SAT20_177`。脚本复用 `pwa-only-release.sh` 检查制品，在远端持有现有的 `/var/www/test.sat20.org-pwa/deploy.lock`，只核对和切换所选站点。

上传并校验制品和独立编译器后，若 Build 相同，脚本会比较完整目录的文件名、大小和 SHA-256。完全相同返回 `already_current`，仍核验公网，不切换也不清理旧版本。内容不同则拒绝覆盖。新 Build 必须晚于该站当前 Build，钱包版本按三段数字比较，禁止降级。

- 公测写入 `/var/www/test.sat20.org-pwa/releases/<Build>/dist`，再原子替换 `active` 软链接。
- 正式在同卷暂存，原子交换 `/var/www/sat20.org/pwa` 目录。公网核验通过后，再持锁确认新旧目录摘要并清理本次暂存。

Solidity 编译器保持按需加载。脚本比对当前 Service Worker 的 SOLC 配置和 Solidity Worker 的虚拟路径，只复用所选站点当前目录下同名且大小、SHA-256 都匹配的独立文件。缺失或不匹配时会显示所需文件和摘要，在切换前停止。

公网核验只访问所选站点的 HTTPS 地址，不跟随重定向。脚本核对 `/pwa/` 首页、`/pwa/wasm/sat20wallet.wasm` 和编译器的 SHA-256 与 MIME，核对版本文件、发布清单和 Service Worker 摘要，并确认虚拟路径直接请求返回 404。

- SSH 发布后未收到有效且一致的回执时，所选站可能已切换，先查线上版本，不要重发或回退。
- 已收到回执但公网读回失败时，按提示区分已切换和同包未切换。只有本次正式站确实切换且公网核验通过，才会清理本轮交换出的旧目录。清理未确认时请核对回执中的暂存位置。
- 两站发布时，公测回执不明、读回失败或本地制品复核不一致，均不开始正式发布。正式失败时分别报告两站状态，不自动回退公测。远端回执的 `treeSha256` 必须等于本地同一制品的 `combinedSha256`（包括独立编译器）。

<details>
<summary>独立控制器接口参考（仅适用于原 pwa-only-release.sh 的控制器模式）</summary>

日常 npm 部署只使用该脚本的本地核包功能。下列接口约定与控制器模式的验收、审批有关，不参与上述 SSH 部署。

**控制器接口**：`ABS_OWNER_CTL <preflight|stage|activate|verify|rollback|status> --policy ABS_POLICY --approval ABS_APPROVAL --request-json -`。标准输入是一份 `sat20-pwa-owner-request-v1` JSON。标准输出是一份不超过 16 KiB 的 `sat20-pwa-owner-receipt-v1` JSON，回传 `ownerId, origin, scope, targetRoot, operationId, phase, status`；成功返回 0。不能打印凭据或原文件内容。操作编号必须幂等；未确认写端时只查状态，不自动复试或盲回退。

- Policy JSON：`schema=sat20-pwa-owner-policy-v1`、`ownerId, origin, scope, targetRoot, driverPath, driverSha256`。真实 `targetRoot` 必须是独立 PWA 根，不是站点根；控制器在远端校验，不能信任任意本地路径。
- Approval JSON：`schema=sat20-pwa-owner-approval-v1`、`ownerId, origin, scope, policySha256, operationId, expectedActiveBuildId, action, expiresAt`。Apply 增 `buildId, releaseId, treeSha256, releaseManifestSha256, acceptanceSha256`；rollback 增 `restoreBuildId, restoreTreeSha256, restoreReleaseManifestSha256, restoreServiceWorkerSha256`。此为接入格式，不是已签发的样例。
- `preflight` 返回当前 `activeBuildId` 和 true 的 `pwaOnly, approvalVerified, activeBuildCAS, atomicSameVolume, previousRetained, legacyReleaseRoutes, updateControlsUnchanged, websiteGuardCaptured`。只有完整通过才 staging，禁止用调用者预置的 true 代替现场检查。
- `stage` 在受护的同卷 staging 重哈希并返回 `stageToken, treeSha256, releaseManifestSha256, serviceWorkerSha256`，未核一致不切换。`activate` 在 owner 持锁下复核操作、旧当前值、stage token 和 staging 的树摘要，同卷一次原子切。返回 `activeBuildId, activeTreeSha256, activeReleaseManifestSha256, activeServiceWorkerSha256`。
- `verify` 在实际源站与边缘分别 GET 正文及 MIME，返回活动版本/三摘要，且 `originAssetsExact, edgeAssetsExact, legacyReleaseRoutes, updateControlsUnchanged, websiteUnchanged` 均为 true 才算客户端核验完成。首页不只比较 HTTP 200。恢复只按同样原子前置与已批准旧代摘要；现场抢占、失败或未知不能直接覆盖。

</details>
