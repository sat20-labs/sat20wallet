# PWA 独立发布脚本：使用和站点接入

`pwa-only-release.sh` 是可执行客户端；默认只读核验本地制品。它不会重构建官网、不调用现有整站脚本，也不会自己 SSH、提交代码、改强制更新或删除远端。接好可信的专用控制器后，`--apply` 实际调用 `preflight → stage → activate → verify`；`--rollback` 是单独批准的实际动作。**现在可核包，不可直接上线**：人工 Testnet4 清单未完成，现网也未验证有符合契约的 PWA 专用控制器及原子入口。

## 可立即做：只读核包

在原工作目录使用已经构建的、绝对规范路径的 `dist`，不复制仓库。Python 3 和 Bash 为本机依赖。

```bash
bash pwa-only-release.sh --inspect --dist /canonical/path/to/dist
bash pwa-only-release.sh --dist /canonical/path/to/dist \
  --receipt /canonical/path/to/approved-ui-result.json \
  --receipt-sha256 <从验收负责人独立取得的摘要>
```

`--inspect` 只产 Build/manifest/WASM/SW 与完整制品树摘要；**不是手工结果，更不是上线批准**。第二条校验同一包的验收文件；也不碰服务。UI 回执由验收负责人在实际全通过后提供：`schema=sat20-pwa-acceptance-v1`、`network=testnet4`、`method=manual-ui`、`result=PASS`、`base=/pwa/`，加 inspect 返回的 `buildId, releaseId, treeSha256, releaseManifestSha256`；`gates` 的 `candidate, wallet_and_network, account_and_recovery, rgb_l1, rgb_cross_layer, iris, ux_and_upgrade` 都须是 `PASS`。不要照样例为还在测试的包自填通过或替换 Build ID。

## 实际上线前由谁补什么

由 **sat20.org 的网站/部署负责人** 在已获准环境里提供并证明：

1. **真实的 PWA 专用控制器**：正式可执行文件的规范绝对路径与独立发布的 SHA-256，已验证服务身份。客户端不会从现有整站 Actions 或 `rsync --delete` 猜权限。控制器端必须独立查验审批、调用权限及验收签发来源；本地 SHA 只是绑定档案，不是授权或数字签名。
2. **隔离的根与回退能力**：同一可信 origin `https://sat20.org` 的确切 `/pwa/` 子树、专用物理根和同卷原子切换点，整站部署不会覆盖它；旧代已验证可回退，旧安装还可取对应版本的 HTML、资产、WASM/清单，CDN 不把不同 `?release=` 合并。线上 `version.json` 保持原有控制语义，不能为旧 SW 固定到失效的强更/关闭设置。主站首页和受管的非钱包入口前后可比。
3. **本轮操作签发**：包含操作编号、预期线上 Build、这份已验收制品的完整摘要以及短时效的批准回执。和 policy 的 SHA-256 分别经已核渠道交给操作者。回退另签，指定不可变旧 Build、完整树/manifest/SW 摘要；不假设浏览器已装的 service worker 会立即回退。

## 有可信配置才执行的命令

```bash
bash pwa-only-release.sh --apply --dist /canonical/path/to/dist \
  --receipt /canonical/path/to/approved-ui-result.json --receipt-sha256 <验收摘要> \
  --policy /canonical/path/to/pwa-owner.json --policy-sha256 <owner策略摘要> \
  --approval /canonical/path/to/approved-op.json --approval-sha256 <操作批准摘要>
# 网络断开/返回不确定：使用同一 policy/approval，改用 --status（无 --dist/--receipt）。
# 已另获准回退：用新的 rollback approval 加同一 policy 运行 --rollback。
```

**控制器接口**：`ABS_OWNER_CTL <preflight|stage|activate|verify|rollback|status> --policy ABS_POLICY --approval ABS_APPROVAL --request-json -`。标准输入是一份 `sat20-pwa-owner-request-v1` JSON。标准输出是一份不超过 16 KiB 的 `sat20-pwa-owner-receipt-v1` JSON，回传 `ownerId, origin, scope, targetRoot, operationId, phase, status`；成功返回 0。不能打印凭据或原文件内容。操作编号必须幂等；未确认写端时只查状态，不自动复试或盲回退。

- Policy JSON：`schema=sat20-pwa-owner-policy-v1`、`ownerId, origin, scope, targetRoot, driverPath, driverSha256`。真实 `targetRoot` 必须是独立 PWA 根，不是站点根；控制器在远端校验，不能信任任意本地路径。
- Approval JSON：`schema=sat20-pwa-owner-approval-v1`、`ownerId, origin, scope, policySha256, operationId, expectedActiveBuildId, action, expiresAt`。Apply 增 `buildId, releaseId, treeSha256, releaseManifestSha256, acceptanceSha256`；rollback 增 `restoreBuildId, restoreTreeSha256, restoreReleaseManifestSha256, restoreServiceWorkerSha256`。此为接入格式，不是已签发的样例。
- `preflight` 返回当前 `activeBuildId` 和 true 的 `pwaOnly, approvalVerified, activeBuildCAS, atomicSameVolume, previousRetained, legacyReleaseRoutes, updateControlsUnchanged, websiteGuardCaptured`。只有完整通过才 staging，禁止用调用者预置的 true 代替现场检查。
- `stage` 在受护的同卷 staging 重哈希并返回 `stageToken, treeSha256, releaseManifestSha256, serviceWorkerSha256`，未核一致不切换。`activate` 在 owner 持锁下复核操作、旧当前值、stage token 和 staging 的树摘要，同卷一次原子切。返回 `activeBuildId, activeTreeSha256, activeReleaseManifestSha256, activeServiceWorkerSha256`。
- `verify` 在实际源站与边缘分别 GET 正文及 MIME，返回活动版本/三摘要，且 `originAssetsExact, edgeAssetsExact, legacyReleaseRoutes, updateControlsUnchanged, websiteUnchanged` 均为 true 才算客户端核验完成。首页不只比较 HTTP 200。恢复只按同样原子前置与已批准旧代摘要；现场抢占、失败或未知不能直接覆盖。

## 已验证／未验证

- 真实本地 T010903Z 制品使用 `--inspect` 读取 28 个文件，核过完整制品树、发布清单、WASM、SW 和生产 HTML 的 WASM CSP 设置；没有运行真实上线。
- 完全本地、无网络的合成专用控制器用于验证脚本调用流、失败停、状态和回退。它不是现网控制器，也不是 PWA 验收回执。正式源站、CDN、防整站覆盖和回退仍未在现场验证。
