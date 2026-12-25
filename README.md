# jiachao-lamp-bridge

让不再支持小爱同学的**家超睡眠灯（DreamCatcher IoT，实测型号 LT-955）**通过**巴法云（Bemfa）**重新接入米家和小爱同学的轻量 Go 桥接服务。

## 为什么做这个项目

之前买了家超的睡眠灯，后来家超停掉了对小爱同学 / 米家的支持，只能打开自家 APP 手动点。本来以为以后只能自己换一个支持米家的 WiFi 灯泡来接回小爱，后来抱着试试看的心态借助 AI 梳理了它的通信流程，发现不需要模拟器、不需要改硬件，只要有一台常开的电脑（或 NAS / 树莓派）跑一个很小的常驻服务，再通过巴法云桥接到米家，就能重新用小爱同学语音和定时开关灯。

目前我日常只需要**开灯和关灯**，这部分已经长期稳定跑通，够用省心；亮度、色温调节暂未接入，后续有需要再考虑补充。把这个脱敏后的版本分享出来，希望能帮到同样买了家超灯、又想继续用小爱控制的朋友。

## 工作原理

```text
小爱同学（语音 / 米家定时）
  → 米家 APP（绑定巴法云平台）
  → 巴法云 MQTT（TLS 9503 加密）
  → jiachao-lamp（电脑常驻桥接服务）
  → 家超云端 HTTPS 接口
  → 睡眠灯开关 + 状态回传米家
```

## 特性

- **单文件极轻量**：Go 编译为单个可执行文件（约 7MB，运行时内存限制约 8MB），不依赖 Python、NSSM 或第三方 MQTT 库（内置 MQTT 3.1.1 over TLS 实现）。
- **原生后台服务**：Windows 下支持一键安装为原生系统服务（最小权限 `LocalService` 账号，开机自启 + 崩溃自动拉起，无黑框窗口）；同时支持 Linux / macOS 前台或配合 `systemd` 运行。
- **开箱查设备**：内置 `devices` 命令，一行命令列出账号下所有家超设备的 `device_id` 和 `dtype`，不用抓包也能配好。
- **长期稳定运行**：
  - 巴法云连接走 **9503 TLS 加密端口**，断网自动指数退避重连（5s ~ 60s），不崩溃不退出。
  - 针对家超接口「Token 过期后仍假返回 HTTP 200 `success` 但灯实际不动」的问题，内置 **Token 过期前 24 小时主动刷新** + **每 12 小时只读自检**。
  - 独立协程执行控制请求，不阻塞 MQTT 心跳；执行完自动上报状态到 `topic/set`，并过滤自身回环。
- **可选告警**：预留飞书自定义机器人 Webhook 告警钩子（默认关闭，支持断线超时告警与恢复通知）。

## 功能边界

- ✅ 语音 / 米家 APP / 定时 **开灯、关灯**
- ✅ 执行后同步开关状态回米家 APP
- ✅ 兼容小爱下发的 `on#亮度#RGB` 格式（按开灯处理）
- ❌ 亮度 / 色温调节（暂未实现）

## 快速开始

### 1. 配置巴法云并绑定米家

1. 前往 [巴法云控制台](https://cloud.bemfa.com/) 注册并登录，复制页面顶部的 **私钥（UID）**。
2. 在「MQTT 设备云」中新建一个主题，**主题名最后三位必须是 `002`**（例如 `bedroomlamp002`），巴法云会自动将其识别为灯类设备。
3. 打开手机 **米家 APP → 我的 → 连接其他平台 → 添加 → 选择「巴法」**，登录巴法云账号并同步设备。同步后即可在米家里修改灯的名称和房间，直接喊小爱同学开关灯。

### 2. 获取程序

从本仓库自行编译（需要 Go 1.24+），或下载 Releases 中的预编译版本：

```powershell
# Windows 编译
$env:CGO_ENABLED="0"
go build -trimpath -ldflags="-s -w" -o jiachao-lamp.exe .
```

```bash
# Linux / macOS 编译
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o jiachao-lamp .
```

### 3. 查询你的家超设备 ID

运行以下命令（仅使用家超登录接口查询设备列表，不修改设备状态）：

```powershell
.\jiachao-lamp.exe devices --phone 你的手机号 --password 你的家超密码
```

输出类似：

```text
共找到 1 台设备:
  [1] 名称=卧室睡眠灯  device_id=123456  dtype=LT  房间=卧室  权限=owner
```

记下目标设备的 `device_id` 和 `dtype`。

### 4. 填写配置文件

将 `config.example.json` 复制一份并重命名为 `config.json`，填入你的参数：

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

> 说明：`password`（明文，程序启动时自动转小写 MD5）和 `password_md5`（32 位小写 MD5）**任填其一即可**；如果不想在磁盘留明文密码，把 `password` 留空、只填 `password_md5` 即可。

### 5. 测试并安装后台服务

先手动测试命令行开关灯，确认物理灯正常响应：

```powershell
.\jiachao-lamp.exe status   # 校验账号、Token 和设备信息
.\jiachao-lamp.exe on       # 开灯
.\jiachao-lamp.exe off      # 关灯
```

确认无误后：

- **Windows 一键安装为开机自启系统服务**（会自动请求管理员权限）：
  ```powershell
  .\service_install.ps1
  ```
  卸载服务运行 `.\service_uninstall.ps1`。常用管理命令：
  ```powershell
  Get-Service JiachaoLampSvc
  Restart-Service JiachaoLampSvc
  Stop-Service JiachaoLampSvc
  ```
- **Linux / macOS 或调试运行**：
  ```bash
  ./jiachao-lamp run
  ```

## 常用命令

| 命令 | 说明 |
| --- | --- |
| `jiachao-lamp devices` | 列出家超账号下所有设备（支持直接传 `--phone` / `--password`） |
| `jiachao-lamp run` | 前台运行巴法云桥接（`Ctrl+C` 优雅退出） |
| `jiachao-lamp on` | 立即开灯 |
| `jiachao-lamp off` | 立即关灯 |
| `jiachao-lamp status` | 查询设备信息并校验 Token 剩余有效期 |
| `jiachao-lamp login` | 强制刷新登录并写入 `token.json` |
| `jiachao-lamp version` | 查看版本号 |

支持通过 `--config <路径>` 指定自定义配置文件位置。

## 可选：飞书异常告警

如需在长时间断网或自检失败时收到通知，在 `config.json` 的 `alert` 段填入飞书自定义机器人 Webhook 并重启服务即可（留空则关闭，同类告警默认 1 小时冷却防刷屏）：

```json
"alert": {
  "feishu_webhook": "https://open.feishu.cn/open-apis/bot/v2/hook/你的HookID",
  "feishu_secret": "如开启签名校验填密钥，否则留空",
  "disconnect_alert_after_sec": 300,
  "cooldown_sec": 3600
}
```

## 注意事项

1. **同一巴法云私钥（UID）不要多处同时运行**：巴法云使用私钥作为 MQTT `client_id`，同时跑两个实例会互相踢下线。前台调试 `run` 前请先停止后台服务。
2. **妥善保管个人凭据**：`config.json`、`token.json` 和 `bridge.log` 均已加入 `.gitignore`，切勿上传到公开仓库。
3. **仅支持在线常开宿主机**：电脑关机、休眠或断网期间语音桥接会暂停，联网开机后自动恢复。
4. **证书校验说明**：家超云端 `dc02.iotdreamcatcher.net.cn:12443` 使用非标准证书链，因此默认开启了针对该接口的 `insecure_skip_verify: true`；巴法云 9503 端口始终启用标准 TLS 证书校验。

## 开发与测试

```bash
go test -v ./...
```

## 致谢

- 特别感谢 **[巴法云（Bemfa）](https://cloud.bemfa.com/)** 长期免费、稳定地提供 MQTT 物联网接入与米家 / 小爱同学云端对接服务，让个人 DIY 和第三方设备无需公网 IP 就能重新接入小爱语音控制。
- 感谢 GitHub 上巴法云灯具与智能家居生态的开源项目与社区贡献者，包括巴法云官方 Home Assistant 集成 **[bemfa/bemfa_cloud_ha](https://github.com/bemfa/bemfa_cloud_ha)** 以及社区经典的 **[larry-wong/bemfa](https://github.com/larry-wong/bemfa)** 等项目，为灯类 `002` 主题规则、指令约定和状态同步提供了重要参考。
- 感谢 AI 工具在协议梳理、代码实现与重构过程中提供的帮助。

## 免责声明与许可证

本项目仅供个人学习与自有设备自用折腾，与家超（DreamCatcher IoT）、巴法云或小米无任何官方关联。如厂商后续调整接口，可能导致功能失效。

基于 [MIT License](LICENSE) 开源。
