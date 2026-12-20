# 节点智选 (smartselect)

OpenWrt / ImmortalWrt 旁路由插件：接管 OpenClash 的手动策略组，基于真实流量被动采集（首字节、吞吐、稳定性）+ 周期探针，为每组自动选最优节点。选节点只看速度与稳定，不看倍率。

## 现状（重要）

- 现行版 **v3.0-go**：Go 原生引擎 + WebSocket 实时流，2026-12-19 上机。
- **Go 源码已补进 `src/`**（`src/go.mod`、`src/main.go`、`src/ws.go`，纯标准库零外部依赖），与路由器 2026-12-19 上机运行的现行版 `v3.0-go`（下方 `bin/smartselect`）**完全对应、零源码差异**。本仓库同时保留路由器拉回的现行二进制分片 `bin/base64-parts/` + init 脚本 + LuCI 前端 + 脱敏配置模板，支持源码构建与灾难恢复。
- `legacy-lua/smartselect.lua` 是 Lua 时代的最后版本（v2.9 前后），仅作参考/回滚，已脱敏（硬编码密钥已移除，改从 UCI 读）。

二进制校验（2026-12-20 从 192.168.1.4 拉回，大小 6852768 字节与路由器一致）：

```
51a1206eedfe463216e32894a03bc71ab682ed9eb7a72163ad04a6e433585463  bin/smartselect
```

注：GitHub 连接器只能推送 UTF-8 文本且单请求限大小，二进制以 base64 分片 `bin/base64-parts/part-*`（共 10 片）入仓，还原：`cat bin/base64-parts/part-* | base64 -d > bin/smartselect && chmod +x bin/smartselect`，还原后用上表 sha256 校验。

## 功能

- 托管手动策略组（默认五组：洛杉矶/硅谷/香港/三毛/良心手动），自动组交给 mihomo smart 内核，互不打架。
- 被动采集真实连接的带宽与首字节，只有扛过真实流量的节点才有带宽记录；周期探针测延迟。
- 切换迟滞：`switch_margin` + `confirm_rounds` 防乒乓切换。
- 停滞视频流踢断（v2.8 引入）：真故障时秒切并断开卡死连接。
- LuCI 页面（`openwrt/www/.../v29.js`）看状态、改配置。

## 从源码构建

- **Go 版本**：要求 `Go 1.21+`（2026-12-19 上机二进制由 `go1.27.3` 交叉编译）。源码仅使用 Go 标准库，无第三方依赖（因此无 `go.sum` / `vendor`）。
- **目标平台**：`linux/amd64`，`CGO_ENABLED=0` 纯静态链接。
- **构建命令**：

```sh
cd src
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o ../bin/smartselect .
```

Windows PowerShell：

```powershell
Set-Location src
$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="amd64"
go build -trimpath -ldflags="-s -w" -o ..\bin\smartselect .
```

- **产物与 `bin/smartselect` 对应关系**：`src/` 即编译出上机版 `bin/smartselect`（`6852768` 字节，sha256 `51a1206eedfe...`）的同一份 `v3.0-go` 源码。跨目录重编因 Go 嵌入 `buildid` 不同 sha256 会有差异，但产物大小（`6852768` 字节）与功能逻辑完全一致。

## 部署

把 `openwrt/` 下文件按路径拷到路由器对应位置，`bin/smartselect` 放 `/usr/bin/smartselect` 并 `chmod +x`，然后：

```sh
# 改 /etc/config/smartselect：api_secret 填 OpenClash 控制器 secret，groups 改成自己的组名
/etc/init.d/smartselect enable
/etc/init.d/smartselect start
```

## 运行文件（不入仓库）

| 路径 | 说明 |
|---|---|
| `/etc/config/smartselect` | UCI 配置（含 api_secret，勿提交真值） |
| `/tmp/smartselect_status.json` | 实时状态（LuCI 读） |
| `/tmp/smartselect.log` | 日志 |
| `/etc/smartselect_history.json` | 学习数据（持久化） |
| `/etc/smartselect_bw.json` | 带宽记录 |
| `/tmp/smartselect_groups.json` | 组状态 |

## 维护约定

- 改代码先经用户点头；只看速度与稳定，倍率不参与评分。
- 每次更新二进制，同步更新本 README 的 sha256 与版本说明。
- 密钥、订阅链接、状态/日志文件永不提交（.gitignore 已排除）。
- 与魔改 Smart 内核（lxc093210/mihomo）分工：智选管手动组，smart 管自动组。
- 每次改动同步更新下方「更新日志」（改了什么 / 为什么 / 验证证据）。

## 更新日志

### 2026-12-20 — 补齐 v3.0-go 源码至 `src/`
- **改了什么**：新增 `src/go.mod`、`src/main.go`、`src/ws.go`（与 2026-12-19 上机版 `v3.0-go` 完全一致，零逻辑改动）；更新 README「现状」、新增「从源码构建」与「更新日志」。未改动 `bin/base64-parts/` 与 README 中的 `bin/smartselect` sha256，未触碰路由器现行运行环境。
- **为什么**：此前仓库仅存路由器拉回的二进制，补齐 Go 源码后可独立审查与长期维护构建。
- **验证证据**：
  - `go vet ./...` 通过（`go1.27.3`）；
  - `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w"` 独立构建通过，产物体积 `6852768` 字节（与现行上机版一致；原编译目录产物 sha256 核对为 `51a1206eedfe463216e32894a03bc71ab682ed9eb7a72163ad04a6e433585463`，与 README 存档完全一致）；
  - 密钥红线扫描（`api_secret`/控制器密钥/订阅链接/状态日志）0 命中。
