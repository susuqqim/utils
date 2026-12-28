# `X-Device-Token` 按号隔离外置供给脚本（可选）

本目录提供一个**零依赖、默认关闭、纯外置**的 Node.js 供给脚本 `feeder.cjs`，用于在已安装官方 WorkBuddy 桌面端（Windows / macOS）的机器上调用本机官方 `native/turing-sdk` 生成真实 `v3:` 设备令牌，并按账号推送到 `workbuddy2api` 网关内存槽。

> **重要声明**
> - 本仓库**不内置、不下载、不分发**任何官方闭源 SDK / DLL，也不伪造 `X-Device-Token`。
> - Go 网关主程序完全不依赖本脚本；未运行本脚本时网关安全省略 `X-Device-Token`。
> - **隐私与同机多号关联提示**：
>   1. 调用本机官方 `TuringShieldSDK` 会按官方客户端一致的方式采集本机软硬件/进程特征并上报腾讯风控服务，请确认知情并按需手动启用。
>   2. 按号隔离 `LOCALAPPDATA` / `TEMP` 只能隔离 SDK 的**本地软件缓存状态（缓存 GUID）**，**无法改变同一台物理机的底层硬件指纹与公网出口 IP**；若在同一台电脑上同时挂大量 CN 账号高频并发，上游风控仍有能力从硬件指纹/IP 维度识别同机多号。建议单机克制在线账号数量（如 1–2 个），国际版默认禁止共用全局令牌（`upstream.device_token_intl: false`）。

## 为什么采用按号隔离档案目录

网关已支持 6 层优先级（**按号推送 > 按号目录 > 账号凭证 > 全局推送 > 全局配置 > 全局文件**）。若多枚国内版（CN）账号长期共用同一个全局设备令牌文件，存在多号关联风险。

`feeder.cjs` 为每个启用的 CN 账号在 `--profiles-dir`（默认 `~/.workbuddy2api/device-profiles/<uid>`）下创建独立持久化目录，并在独立短生命周期子进程中重定向 `LOCALAPPDATA` / `APPDATA` / `USERPROFILE` / `TEMP` / `TMP` 后调用本机 `turing-sdk`，再分别推送至：

- `PUT /panel/api/accounts/{uid}/device_token`（各账号独立设备令牌，不落盘，支持 TTL 自动过期）
- `PUT /panel/api/device_token`（独立 `_login_default` 档案，专门供扫码/浏览器 OAuth 登录阶段 `auth/state` 与 `auth/token` 使用，不与已在线账号共用档案）

## 快速使用

### 1. 先做干跑验证（不推送、不写盘、不打印令牌正文）

```bash
node scripts/device-token/feeder.cjs --once --dry-run
```

如果官方 WorkBuddy 安装在自定义目录，可显式传 `--sdk`：

```bash
node scripts/device-token/feeder.cjs --once --dry-run --sdk "C:\Program Files\WorkBuddy\resources\app.asar.unpacked\native\turing-sdk"
```

### 2. 单次推送到本机网关

```bash
node scripts/device-token/feeder.cjs --once --push http://127.0.0.1:17963
```

如网关配置了 `api_key`，追加 `--api-key <你的密钥>` 或设置环境变量 `WB2A_API_KEY`。

### 3. 后台常驻定时刷新（默认每 240 秒刷新，TTL 900 秒）

```bash
node scripts/device-token/feeder.cjs --daemon --push http://127.0.0.1:17963 --interval 240 --ttl 900
```

也可在本地 Windows/macOS 电脑运行本脚本，通过 `--push https://你的网关域名 --api-key <密钥>` 推送给远端 Linux 服务器上的 `workbuddy2api`。

### 4. 仅写按号目录文件（配合 `upstream.device_token_file` 指向目录）

```bash
node scripts/device-token/feeder.cjs --once --push "" --uid <uid> --out-dir ./device-tokens
```

## 注意事项

1. **老会话需要带令牌重登一次**：在启用本脚本之前已登录的 CN 账号，登录阶段的 `auth/state` / `auth/token` 未携带 `X-Device-Token` 且未持久化 `device_id`。启动本脚本并确认 `GET /panel/api/device_token` 显示 `global_push_active: true` 后，请在面板重新登录受影响的 CN 账号。
2. **渠道防呆校验**：脚本自动读取 `turing-sdk-variant.json`，拒绝将 `domestic` 变体用于海外渠道号（`400111`/`400101`）或反向混用。
3. **日志安全**：脚本仅打印令牌字节长度、前缀（如 `v3:`）与耗时，绝不打印令牌正文或 `api_key`。
