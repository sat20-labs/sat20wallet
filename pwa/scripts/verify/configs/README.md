# PWA 官方 RGB CLI 互操作测试配置

在原 `sat20wallet` 工作目录运行测试。配置模板可提交；实际使用的机器配置放在本目录的 `.local/`，由 Git 忽略。不要把真实钱包数据、助记词、密钥或 Regtest 运行文件放进仓库。

| 方向 | 机器配置 | 模板 |
| --- | --- | --- |
| 官方 CLI → PWA | `.local/rgb-in.json` | `rgb-in.example.json` |
| PWA → 官方 CLI | `.local/rgb-out.json` | `rgb-out.example.json` |

在测试机上按模板填入已批准工具的绝对路径，实际 JSON 文件权限设为 `0600`。两个方向须使用各自匹配校验指纹的 CLI，不能互换。出站文件还供官方无有效期发票的冷启动回归使用。

从仓库根目录把以下参数传给现有 PWA 一键测试入口（预览时加 `--plan`）：

```sh
--official-in-config "$PWD/pwa/scripts/verify/configs/.local/rgb-in.json" \
--official-out-config "$PWD/pwa/scripts/verify/configs/.local/rgb-out.json"
```

计划检查不会校验工具或启动 Regtest。只有实际运行才会验证本机配置的权限、工具指纹与完整业务结果。
