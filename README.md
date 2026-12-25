<div align="center">

# 💡 jiachao-lamp-bridge

**让不再支持小爱同学的家超睡眠灯（LT-955），借助巴法云重新接入米家与小爱语音控制**

[![Release](https://img.shields.io/github/v/release/Nosedive22/jiachao-lamp-bridge?style=flat-square&color=blue)](https://github.com/Nosedive22/jiachao-lamp-bridge/releases)
[![Go](https://img.shields.io/badge/Go-1.24+-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Platform-Windows%20%7C%20Linux%20%7C%20macOS-555555?style=flat-square)](#快速开始)
[![MQTT](https://img.shields.io/badge/Bemfa-MQTT%20over%20TLS%209503-2EA44F?style=flat-square)](https://cloud.bemfa.com/)
[![License](https://img.shields.io/github/license/Nosedive22/jiachao-lamp-bridge?style=flat-square)](LICENSE)

[项目由来](#为什么有这个项目) · [工作原理](#工作原理) · [核心特性](#核心特性) · [快速开始](#快速开始) · [常用命令](#常用命令) · [致谢](#致谢)

</div>

---

## 为什么有这个项目

之前买了**家超睡眠灯（DreamCatcher IoT，型号 LT-955）**，本来日常靠小爱同学语音开关灯很方便，结果后来家超不再支持接入米家和小爱同学，只能每次掏手机点自家 APP。

起初以为以后只能拆换一个支持米家的 WiFi 灯泡来接回小爱；后来借助 AI 梳理了一下家超的通信方式，发现完全**不需要模拟器、不需要改硬件**——只要家里有一台常开的电脑（或者 NAS / 树莓派），跑一个几 MB 的轻量桥接程序，通过**[巴法云（Bemfa）](https://cloud.bemfa.com/)**中转接入米家，就能重新用小爱同学语音和定时开关灯。

目前我自己只需要**开灯和关灯**，这套方案已经稳定日用很久；亮度、色温暂未接入，后续如有需要再考虑补充。把脱敏后的版本开源出来，希望能帮到同样买了这款灯的朋友。

---

## 工作原理

```mermaid
flowchart LR
    A["🎙️ 小爱同学 / 米家 APP"] -- "语音 / 定时指令" --> B["☁️ 巴法云 Bemfa<br/>MQTT over TLS :9503"]
    B -- "订阅主题 xxx002" --> C["💻 jiachao-lamp<br/>电脑常驻桥接服务"]
    C -- "HTTPS PUT 控制" --> D["🌐 家超云端接口<br/>iotdreamcatcher.net.cn"]
    D -- "开灯 / 关灯" --> E["💡 家超睡眠灯 LT-955"]
    C -. "回传 on/off 到 xxx002/set<br/>同步米家开关状态" .-> B
```

---

## 核心特性

| 维度 | 说明 |
| --- | --- |
| **极轻单文件** | 纯 Go 编译为单个可执行文件（约 6~7MB，运行时内存限制约 8MB），无 Python / NSSM / 第三方 MQTT 库依赖 |
| **原生后台服务** | Windows 支持一键注册为最小权限原生系统服务（`LocalService`，开机自启 + 崩溃拉起 + 无窗口）；同时支持 Linux / macOS |
| **零抓包查设备** | 内置 `devices` 命令，一行命令列出账号下所有家超设备的 `device_id` 和 `dtype` |
| **加密与自愈** | 巴法云走 **TLS 9503** 加密连接，断网自动指数退避重连（5s ~ 60s），独立协程执行 HTTP 不阻塞心跳 |
| **防 Token 假成功** | 针对家超“Token 过期仍假返回 HTTP 200 `success` 但灯不动”的坑，内置**过期前 24h 主动刷新 + 每 12h 只读自检** |
| **可选异常告警** | 预留飞书自定义机器人 Webhook 告警钩子（默认关闭，支持持续断线告警与恢复通知） |

### 当前功能范围

- ✅ 小爱语音 / 米家 APP / 定时任务 **开灯、关灯**
- ✅ 执行成功后自动上报状态到 `topic/set`，米家 APP 同步开关状态
- ✅ 兼容小爱下发的 `on#亮度#RGB` 格式（按开灯处理，不报错）
- ⏳ 亮度 / 色温调节（暂未接入，当前专注把开关灯做到稳定省心）

---

## 快速开始

### 第 1 步：配置巴法云并绑定米家

1. 打开 [巴法云控制台](https://cloud.bemfa.com/) 注册并登录，复制页面顶部的 **私钥（UID）**。
2. 在「MQTT 设备云」中新建一个主题，**主题名最后三位必须是 `002`**（例如 `bedroomlamp002`），巴法云会自动将其识别为灯类设备。
3. 打开手机 **米家 APP → 我的 → 连接其他平台 → 添加 → 选择「巴法」**，绑定巴法云账号并同步设备。之后就可以给灯改名、分房间，直接喊小爱同学开关灯。

### 第 2 步：下载程序（或自行编译）

推荐直接前往 **[Releases 页面](https://github.com/Nosedive22/jiachao-lamp-bridge/releases)** 下载对应平台的预编译包（Windows 用户直接下载 `jiachao-lamp-v2.1.0-windows-amd64.zip` 解压即可）。

如需自行编译（需要 Go 1.24+）：

```powershell
# Windows
$env:CGO_ENABLED="0"
go build -trimpath -ldflags="-s -w" -o jiachao-lamp.exe .
```

```bash
# Linux / macOS
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o jiachao-lamp .
```

### 第 3 步：查询你的家超设备 ID

在程序目录打开终端，运行以下命令查出账号下设备的 `device_id` 和 `dtype`（只读查询，不操作设备）：

```powershell
.\jiachao-lamp.exe devices --phone 你的手机号 --password 你的家超密码
```

输出示例：

```text
共找到 1 台设备:
  [1] 名称=卧室睡眠灯  device_id=123456  dtype=LT  房间=卧室  权限=owner
```

### 第 4 步：填写 `config.json`

将 `config.example.json` 复制并重命名为 `config.json`，填入你的参数：

```json
{
  "bemfa": {
    "host": "bemfa.com",
    "port": 9503,
    "uid": "你的巴法云私钥",
    "topic": "你的灯类主题名_末尾必须002",
    "subscribe_set_topic": false,
    "keepalive_sec": 60
  },
  "jiachao": {
    "base_url": "https://dc02.iotdreamcatcher.net.cn:12443",
    "phone": "你的家超手机号",
    "password": "你的家超密码",
    "password_md5": "",
    "device_id": "上一步查到的 device_id（字符串）",
    "dtype": "LT",
    "sid_open": 11,
    "sid_close": 12
  }
}
```

> [!TIP]
> `password`（明文，程序运行时自动转小写 MD5）和 `password_md5`（32 位小写 MD5）**任填其一即可**。不想在本地文件留明文密码，可以把 `password` 留空、只填 `password_md5`。

### 第 5 步：测试并安装常驻服务

先用命令行实测开关灯，确认物理灯正常响应：

```powershell
.\jiachao-lamp.exe status   # 校验账号、Token 和设备信息
.\jiachao-lamp.exe on       # 开灯
.\jiachao-lamp.exe off      # 关灯
```

确认无误后部署常驻：

- **Windows（推荐）**：右键用 PowerShell 运行 `.\service_install.ps1`（会自动弹出管理员授权），一键注册为开机自启的 `JiachaoLampSvc` 原生系统服务；卸载运行 `.\service_uninstall.ps1`。
- **Linux / macOS / 调试**：直接运行 `./jiachao-lamp run`（或配合 `systemd` 托管）。

<details>
<summary>📌 展开查看：Windows 服务管理 / Linux systemd / 飞书异常告警配置</summary>

#### Windows 常用服务管理（管理员 PowerShell）

```powershell
Get-Service JiachaoLampSvc        # 查看运行状态
Restart-Service JiachaoLampSvc    # 修改 config.json 后重启生效
Stop-Service JiachaoLampSvc       # 停止服务
```

#### Linux systemd 示例（`/etc/systemd/system/jiachao-lamp.service`）

```ini
[Unit]
Description=Jiachao Lamp Bemfa MQTT Bridge
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/opt/jiachao-lamp
ExecStart=/opt/jiachao-lamp/jiachao-lamp run
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

#### 可选：开启飞书异常告警

在 `config.json` 的 `alert` 段填入飞书自定义机器人 Webhook 并重启即可（留空则关闭，同类告警默认 1 小时冷却防刷屏）：

```json
"alert": {
  "feishu_webhook": "https://open.feishu.cn/open-apis/bot/v2/hook/你的HookID",
  "feishu_secret": "如开启签名校验填密钥，否则留空",
  "disconnect_alert_after_sec": 300,
  "cooldown_sec": 3600
}
```

</details>

---

## 常用命令

| 命令 | 说明 |
| --- | --- |
| `jiachao-lamp devices` | 列出家超账号下所有设备（支持直接传 `--phone` / `--password`） |
| `jiachao-lamp run` | 前台运行巴法云桥接（`Ctrl+C` 优雅退出） |
| `jiachao-lamp on` | 立即开灯 |
| `jiachao-lamp off` | 立即关灯 |
| `jiachao-lamp status` | 查询设备信息并校验 Token 剩余有效期 |
| `jiachao-lamp login` | 强制重新登录并更新 `token.json` |
| `jiachao-lamp version` | 打印版本号 |

> 支持通过 `--config <路径>` 指定自定义配置文件路径。

---

## 注意事项

> [!IMPORTANT]
> **同一个巴法云私钥（UID）任何时候只允许运行一个实例。** 巴法云以私钥作为 MQTT `client_id`，双开会互相踢下线。本地执行 `run` 调试前请先停止后台服务。

- **保护个人凭据**：`config.json`、`token.json`、`bridge.log` 均已加入 `.gitignore`，切勿上传到公开仓库。
- **宿主机在线依赖**：宿主机关机、休眠或断网期间语音控制会暂停，联网开机后自动重连恢复。
- **TLS 证书说明**：家超云端 `dc02.iotdreamcatcher.net.cn:12443` 使用非标准证书链，默认仅对该接口开启 `insecure_skip_verify: true`；巴法云 `9503` 端口始终启用标准 TLS 证书校验。

---

## 开发与测试

```bash
go test -v ./...
```

---

## 致谢

衷心感谢以下平台、开源项目与工具，没有它们就没有这个小项目：

| 项目 / 平台 | 链接 | 说明 |
| --- | --- | --- |
| **巴法云（Bemfa）** | [官网控制台](https://cloud.bemfa.com/) · [github.com/bemfa](https://github.com/bemfa) | 免费、稳定地提供 MQTT 物联网接入与米家 / 小爱同学云端桥接，让个人设备无需公网 IP 就能轻松接入小爱 |
| **bemfa/bemfa_cloud_ha** | [github.com/bemfa/bemfa_cloud_ha](https://github.com/bemfa/bemfa_cloud_ha) | 巴法云官方维护的 Home Assistant 集成，在设备同步与协议细节上提供了权威参考 |
| **larry-wong/bemfa** | [github.com/larry-wong/bemfa](https://github.com/larry-wong/bemfa) | 经典的巴法云开源接入项目，为灯类 `002` 主题规范、控制指令与状态回传提供了清晰参考 |
| **skddyj/bemfa** | [github.com/skddyj/bemfa](https://github.com/skddyj/bemfa) | 社区持续维护的巴法云接入项目，参考了 MQTT 兼容性与稳定性实践 |
| **AI 编程助手** | — | 协助完成了通信流程梳理、Go 原生重构与单元测试编写 |

---

## 免责声明与许可证

本项目仅供个人学习与自有设备自用折腾，与家超（DreamCatcher IoT）、巴法云或小米无任何官方关联。如厂商后续调整接口，可能导致功能失效。

基于 [MIT License](LICENSE) 开源。
