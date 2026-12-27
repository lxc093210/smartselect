# 节点智选 (smartselect)

OpenWrt / ImmortalWrt 旁路由插件：接管 OpenClash 的手动策略组，基于真实流量被动采集（首字节、吞吐、稳定性）+ 周期探针，为每组自动选最优节点。选节点只看速度与稳定，不看倍率。

## 现状（重要）

- 现行版 **v3.0-go**：Go 原生引擎 + WebSocket 实时流，2026-12-19 上机。
- ⚠️ **Go 源码不在本仓库**（由 Antigravity 在用户电脑上开发，未同步到此）。本仓库保存的是路由器上拉回的**现行二进制** `bin/smartselect`（x86-64 静态链接，sha256 见下方）+ init 脚本 + LuCI 前端 + 配置模板，用于长期持有与灾难恢复。拿到 Go 源码后应补进 `src/` 并改为源码构建。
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
- LuCI 页面（`openwrt/www/.../v29.js`）看状态、改配置。顶部开关键与表单 enabled 保存后显式执行 init 的 enable/start 或 disable/stop 与配置对齐（2026-12-26 修复：服务未 enable 时 procd 未注册 reload trigger，只改 uci enabled 不会启停进程）。

## 部署

把 `openwrt/` 下文件按路径拷到路由器对应位置，`bin/smartselect` 放 `/usr/bin/smartselect` 并 `chmod +x`，然后：

```sh
# 改 /etc/config/smartselect：api_secret 填 OpenClash 控制器 secret，groups 改成自己的组名
/etc/init.d/smartselect enable
/etc/init.d/smartselect start
```

注意文件权限：LuCI 静态 JS 必须 other 可读（644），否则 uhttpd 返回 403、页面报 NetworkError（2026-12-26 v31.js 以 640 部署实踩）。拷完统一修正并回验：

```sh
chmod 644 /www/luci-static/resources/view/smartselect/*.js
chmod 755 /usr/bin/smartselect* /etc/init.d/smartselect
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1/luci-static/resources/view/smartselect/v32.js  # 应为 200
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

## 双后端（2026-12-26）

同时支持 OpenClash（9090）与 Open-Box mihomo（127.0.0.1:9095）：守护脚本
`openwrt/usr/bin/smartselect-backend-watch` 每 20 秒探测两边控制器，哪个活着就把
`api_url/api_secret/groups` 切到哪个并重启引擎，切换面板不用改配置。canonical 配置：
`backend1_url/secret`（OpenClash）、`backend2_url/secret`（Open-Box），LuCI 可编辑；
组名映射 `groups_openclash`（洛杉矶手动等 6 组）/ `groups_openbox`
（洛杉矶-手动/硅谷-手动/日本-手动，缺组跳过）。两个都活时保持当前后端防乒乓。
模拟测试：`sh tests/test-backend-watch.sh`。注：Go 引擎源码不在本仓库，双后端以守护脚本实现，未改选路逻辑。

## 手动组自动识别 + 学习数据后端隔离（2026-12-26）

- 自动识别：守护每轮扫当前后端 `/proxies`（`smartselect-discover.lua` 解析），
  Selector + 名称含「手动」+ 成员≥2 自动托管；新建手动组自动纳入、消失自动移除，
  变化连续两轮一致才应用防面板重载乒乓。默认黑名单排除总组
  （节点选择/漏网之鱼/GLOBAL/所有-手动/自建-手动等），UCI `groups_blacklist`
  可追加（LuCI 有字段）。识别失败：切后端用 `groups_openclash/groups_openbox`
  写死映射兜底（兜底同样过黑名单），同后端保持现状。
- 节点组选择与黑名单同步（2026-12-27 修「去掉的组被加回」，v32 定版）：LuCI
  「节点组选择」取消勾选保存时，未勾选组自动并入 `groups_blacklist`、勾选组
  自动移出，守护识别即排除，去掉的组不会再被自动加回，勾回即恢复托管。
  只改 `groups` 不记黑名单仍会被守护覆盖，手动改 UCI 时注意。v32 三处关键：
  ①黑名单同步挂在 `groups.write` + `forcewrite` 上（挂黑名单字段 write 会被
  表单旧值覆盖、保存不生效）；②JS 改名 v32.js 破浏览器缓存（菜单 json 同步
  指向 smartselect/v32）；③黑名单里的组补回选择列表显示，否则去掉的组在页面上
  消失、勾不回来。
- 数据隔离：引擎状态路径写死且无源码，init 启动前跑 `smartselect-state-swap`
  按 `active_backend` 交换 canonical 文件
  （history/bw/state）与 `/etc/smartselect-state/<backend>/` 存档；
  选路只用当前后端数据，切换不串、历史不丢。隔离上线前的旧数据归 OpenClash，
  Open-Box 从干净数据新起。
- 模拟测试：`sh tests/test-backend-watch.sh`、`sh tests/test-state-swap.sh`。
