# trafficbar

English | [简体中文](README.zh-CN.md)

A menu bar app that records traffic from the mihomo core and shows it by policy, host, and process. Verified on macOS (Apple Silicon); Windows support is experimental. It is a single Go binary with an embedded collector and SQLite storage, and supports multi-device aggregation over HTTP and read-only SQL queries for AI agents.

## Features

- **Client-agnostic**: works with any client that exposes the mihomo External Controller (`GET /connections`), such as FlClash, Clash Verge Rev, and Mihomo Party.
- **Single binary**: native tray icon and flyout panel built with [MyGo](https://github.com/egoist/mygo), with an embedded collector that polls every second and writes in 10-second batches. No separate daemon or external database.
- **Multi-device aggregation**: optionally serve a read-only HTTP API with a Bearer token, and combine traffic from this machine and other devices on your LAN or overlay network in one panel.
- **Bilingual UI**: English and Simplified Chinese, following the system language (English by default).
- **Agent-friendly**: the same binary provides a read-only `trafficbar sql` subcommand with JSON output, and the repository ships an Agent Skill at [`skills/trafficbar/SKILL.md`](skills/trafficbar/SKILL.md).

## Install

Download from [Releases](https://github.com/shan-mx/trafficbar/releases):

- **macOS (Apple Silicon)**: `trafficbar-<version>-arm64.dmg`
- **Windows (experimental, not fully verified)**: `trafficbar-setup-<version>-amd64.exe`

## Prerequisites

Enable the External Controller in your mihomo client (it usually listens on `http://127.0.0.1:9090`) and note its `secret`, if one is set.

## Configuration

On first launch the panel opens automatically. Enter the External Controller address and secret, then click Connect. Once the connection succeeds, the settings are saved to `~/.config/trafficbar/config.toml` (`%USERPROFILE%\.config\trafficbar\config.toml` on Windows).

Advanced options such as multi-device aggregation require editing that file by hand:

```toml
controller = "http://127.0.0.1:9090"
secret = ""

# Optional: let other devices aggregate this one or run remote sql queries
# listen = "0.0.0.0:9091"
# token = "replace-with-a-random-token"

# Optional: add other devices
# [[peers]]
# name = "win-pc"
# url = "http://192.168.1.20:9091"
# token = "same-token-as-peer"
```

- Setting `listen` requires a `token`. Leave `listen` empty to open no port (and avoid the Windows firewall prompt).
- Peer names must be unique and cannot be `all` or `local`. The same names are used by `trafficbar sql --device <name>`.
- Data is stored in `~/.local/share/trafficbar/traffic.db` (SQLite in WAL mode; history is kept indefinitely).
- **Security**: when `listen` is enabled, only expose it on a trusted LAN or an encrypted overlay network such as Tailscale or WireGuard. Do not expose the port to the public internet.

## CLI and Agent Skill

```sh
# Start the tray app
trafficbar

# Query the local database read-only (no config.toml needed; prints a JSON array to stdout)
trafficbar sql "SELECT policy, SUM(up + down) AS total FROM traffic GROUP BY policy ORDER BY total DESC LIMIT 10"

# Query a configured peer read-only (--device all is not supported)
trafficbar sql --device win-pc "SELECT COUNT(*) AS rows FROM traffic"
```

Copy [`skills/trafficbar`](skills/trafficbar/SKILL.md) into your agent's skills directory to let an AI agent analyze your traffic with `trafficbar sql`.

## Build from source

Requires Go 1.27+:

```sh
# Run tests
go test -race ./...

# Package the app for the current platform with the pinned MyGo toolchain (output in build/)
go tool mygo build
```

## First launch (unsigned builds)

Release builds are not notarized by Apple or code-signed for Windows:

- **macOS**: if macOS says the developer cannot be verified, run `xattr -dr com.apple.quarantine /Applications/trafficbar.app` and open the app again, or allow it under System Settings → Privacy & Security.
- **Windows**: if SmartScreen blocks the first run, choose "More info → Run anyway".

## License

[MIT](LICENSE)
