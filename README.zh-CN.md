# trafficbar

[English](README.md) | 简体中文

mihomo 内核流量统计托盘应用，macOS（Apple Silicon）已验证，Windows 为实验性支持。单语言 Go、单二进制，内嵌采集器与只读 SQLite 存储，支持多设备 HTTP 汇总和 Agent 只读 SQL 查询。

## 特性

- **不绑定客户端**：兼容任何开启了 mihomo External Controller（`GET /connections`）的客户端（FlClash、Clash Verge Rev、Mihomo Party 等）。
- **单二进制**：使用 [MyGo](https://github.com/egoist/mygo) 构建原生托盘与 flyout 面板，内嵌 1s 轮询 / 10s 批量落库采集器，不依赖独立守护进程或外部数据库。
- **多设备汇总**：按需开启只读 HTTP + Bearer token 接口，在面板中汇总本机与局域网/组网内其他设备的流量。
- **中英双语界面**：跟随系统语言，默认英文。
- **Agent 友好**：同一个二进制提供 `trafficbar sql` 只读子命令（JSON 输出），仓库附带 [`skills/trafficbar/SKILL.md`](skills/trafficbar/SKILL.md)。

## 安装

从 [Releases](https://github.com/shan-mx/trafficbar/releases) 下载：

- **macOS（Apple Silicon）**：`trafficbar-<版本>-arm64.dmg`
- **Windows（实验性，尚未完整验证）**：`trafficbar-setup-<版本>-amd64.exe`

## 前置条件

在你的 mihomo 客户端中开启 External Controller（通常默认监听 `http://127.0.0.1:9090`），并确认是否设置了 `secret`。

## 配置

首次启动时面板会自动弹出，填入 External Controller 的地址和密钥（secret）并点击「连接」。连接成功后配置会保存到 `~/.config/trafficbar/config.toml`（Windows 为 `%USERPROFILE%\.config\trafficbar\config.toml`）。

多设备汇总等高级选项需要手动编辑该文件：

```toml
controller = "http://127.0.0.1:9090"
secret = ""

# 可选：供其他设备汇总或远程 sql 查询
# listen = "0.0.0.0:9091"
# token = "replace-with-a-random-token"

# 可选：添加其他设备
# [[peers]]
# name = "win-pc"
# url = "http://192.168.1.20:9091"
# token = "same-token-as-peer"
```

- 设置 `listen` 时必须同时设置 `token`；`listen` 留空则不监听端口（也不会触发 Windows 防火墙弹窗）。
- 设备 `name` 不能重复，且不能使用保留字 `all` 或 `local`；`trafficbar sql --device <name>` 使用同一名称。
- 数据文件保存在 `~/.local/share/trafficbar/traffic.db`（SQLite WAL 模式，永久保留历史数据）。
- **安全提示**：开启 `listen` 后，请仅在可信局域网或通过 Tailscale / WireGuard 等加密组网访问，不要将端口直接暴露到公网。

## CLI 与 Agent Skill

```sh
# 启动托盘应用
trafficbar

# 只读查询本机数据库（不需要 config.toml，stdout 输出 JSON 数组）
trafficbar sql "SELECT policy, SUM(up + down) AS total FROM traffic GROUP BY policy ORDER BY total DESC LIMIT 10"

# 只读查询配置好的远端设备（不支持 --device all）
trafficbar sql --device win-pc "SELECT COUNT(*) AS rows FROM traffic"
```

将 [`skills/trafficbar`](skills/trafficbar/SKILL.md) 放入你的 Agent skills 目录，即可让 AI Agent 直接调用 `trafficbar sql` 分析流量。

## 从源码构建

需要 Go 1.27+：

```sh
# 运行测试
go test -race ./...

# 使用锁定的 MyGo 工具链打包当前平台应用（产物在 build/ 下）
go tool mygo build
```

## 首次打开说明（未签名构建）

第一版发布包不做 Apple 公证与 Windows 代码签名：

- **macOS**：首次打开如提示“无法验证开发者”，可执行 `xattr -dr com.apple.quarantine /Applications/trafficbar.app` 后打开，或在「系统设置 → 隐私与安全性」中允许运行。
- **Windows**：首次运行如触发 SmartScreen，选择「更多信息 → 仍要运行」。

## 许可证

[MIT](LICENSE)
