# 节点智选 (smartselect)

OpenWrt / ImmortalWrt 旁路由插件：接管 OpenClash 的手动策略组，基于真实流量被动采集（首字节、吞吐、稳定性）+ 周期探针，为每组自动选最优节点。选节点只看速度与稳定，不看倍率。

## 现状（重要）

- 仓库版 **v3.3.1-go**（少测、少切、手动优先 + 反重力评审 12 项修复，2026-12-23 部署路由器）。
- **Go 源码已补进 `src/`**（`src/go.mod`、`src/main.go`、`src/ws.go`，纯标准库零外部依赖），与路由器 2026-12-19 上机运行的现行版 `v3.0-go`（下方 `bin/smartselect`）**完全对应、零源码差异**。仓库含 init 脚本 + LuCI 前端 + 脱敏配置模板，源码为唯一正本。
- `legacy-lua/smartselect.lua` 是 Lua 时代的最后版本（v2.9 前后），仅作参考/回滚，已脱敏（硬编码密钥已移除，改从 UCI 读）。

## 功能

- 托管手动策略组（默认五组：洛杉矶/硅谷/香港/三毛/良心手动），自动组交给 mihomo smart 内核，互不打架。
- **少测**：`watch_interval`（默认 60 秒）只测各组当前节点；`scan_interval`（默认 1200 秒）才全组扫描，保存可用前 3 名备用。
- **少切 / 手动优先**：手动选的节点不因分数高被切走。当前节点变差（丢包 ≥50% 或 p90 >800ms）连续 3 轮才启动切换，一轮正常清零，接口报错不计变差；切换时按备用顺序复测、切第一个正常的，备用都不行立即全组扫描，全部超时保持不动。临时避让/冷却中的节点不作首选。内核报错快速复测走同一套判断，`confirm_rounds`/urgent 不绕过连续变差规则。
- `manual_hold_min`：0 = 手动节点保持到失效（默认）；>0 时保护期过后扫描才允许按 `switch_margin` + `confirm_rounds` 分数切换。`list lock_groups` 锁定的组只监测、永不切换。手动状态与 lastKnownNow 持久化到 `/etc/smartselect_state.json`，重启有效。
- 被动采集真实连接的带宽与首字节；低于 3Mbps 的带宽样本至少两个网站达到 64KB/s 才记录，防单站慢误判。
- LuCI 页面（`openwrt/www/.../v31.js`）看状态、改配置。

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

- **产物对应关系**：`src/` 为上机版 `v3.0-go` 同一份源码；上机二进制由 go1.27.3 编译（6852768 字节），不同 Go 版本重编大小/sha256 会有差异，功能逻辑一致。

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
| `/etc/smartselect_state.json` | 手动状态与 lastKnownNow（持久化） |
| `/tmp/smartselect_groups.json` | 组状态 |

## 维护约定

- 改代码先经用户点头；只看速度与稳定，倍率不参与评分。
- 每次改动同步更新版本说明。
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

### 2026-12-20 — 删除二进制 base64 分片
- **改了什么**：删除 `bin/base64-parts/part-00`～`part-09`，README 现状改为源码为唯一正本。
- **为什么**：Go 源码已补齐并经独立复查构建确认，分片不再需要。
- **验证证据**：宥宥本地 go1.26 vet 通过、独立构建成功（产物 6328482 字节，与上机版大小差源于 Go 版本不同，构建参数一致）；密钥扫描无真值。


## 更新日志

### v3.1-go（2026-12-22）
- 修复 HTTP 503 被误判 API 异常：503 纳入真实节点失败（504/408/503），坏节点可触发 urgent 秒切。
- urgent 严重丢包秒切成功后精准踢断旧节点卡死连接（chains 含该组且底层为旧节点），常规切换不踢。
- 日志秒触发过滤 remote error / ws closed 1000/1001；全组超时（有效≥2 且存活=0）判定本地网络波动，不写历史、不切换。
- 慢传输首 1MB 防误杀：站点基准 24h 未刷新向新样本平滑回归；15 分钟内同节点累计 2 次才冷却 10 分钟。
- 历史记忆清理超 7 天陈旧节点，护闪存。
- LuCI v31.js：顶部「立即复测」按钮；节点行「避让/取消避让」（2 小时，/tmp 文件，重启清空，全组无可用自动兜底）。
- 关键决策审计日志 `/etc/smartselect_audit.log`：仅记录切换/urgent 踢断/闭环冷却/全组超时门控/手动保护/临时避让/切换失败等关键事件（跳过 [带宽] 流水），低频追加，超 2000 行截断保留最新 1500 行；不影响 /tmp/smartselect.log 100 行展示。

### v3.2-go（2026-12-22）
- 带宽连续评分 `clamp(log2(Mbps/5)*2,-8,+4)`，无样本/过期样本 -3.5 分未知惩罚；真实吞吐滚动窗口（≥5 秒且 ≥2MB）高低速都落盘，低速快速下修旧高值。候选无带宽样本且当前 ≥20Mbps 时非 urgent 不切换。
- 冷启动置信收缩：历史分向 75 分先验收缩，权重 samples/20 封顶 0.30；候选或当前样本 <20 时 margin 至少 12、confirm 至少 4 轮。
- 丢包平滑：探针至少 6 次，丢包系数 0.85→0.45。
- 双端点分别评分取低者，延迟用 p90，抖动扣分 min(jitter/6,15)。
- EMA 时间衰减（半衰期约 15 分钟）+ 跨小时继承先验，不再每小时冷启动。
- 真实吞吐兜底：当前节点持续 <3Mbps 且窗口 ≥2MB/8 秒，provisional 冷却 10 分钟；日志触发支持按连接 destinationIP 映射节点。
- 审计补全：切换/观察日志同时记录候选与当前节点的 loss/avg/p90/jitter/live/hist/samples/bw/score。
- 验证：go vet、go test（带宽/收缩/单次超时/跨小时继承）通过，linux/amd64 构建成功。

### v3.3-go（2026-12-22，未部署）
- **修 bug（smartselect-fix.patch 7 项）**：DIRECT/REJECT 不接管；当前节点接口报错本轮不切换不踢连接；<3Mbps 带宽样本至少两站达 64KB/s 才记录；日志按完整节点名匹配（“香港 1”≠“香港 10”）；ipToNode 定期清空；probeNode 标签 break；probes 默认/下限统一 6。
- **少测少切手动优先**：watch 60 秒只盯当前节点，变差（丢包 ≥50% 或 p90 >800ms）连续 3 轮才切、一轮正常清零、接口报错不计；scan 1200 秒全组扫描存可用前 3 名备用，切换按序复测、备用全失效立即全组扫描、全超时保持不动；避让/冷却不作首选；手动状态与 lastKnownNow 落盘 `/etc/smartselect_state.json`；新增 UCI `watch_interval`/`scan_interval`/`manual_hold_min`/`list lock_groups`，LuCI v31.js 同步配置项。切换日志写清从哪个切到哪个、原因、切换前数据。
- **验证证据**：`go vet ./...`、`go test -race ./...`（httptest 覆盖 DIRECT/接口报错/全组超时不切换、手动后更高分不切换、连续 3 轮变差切备用、差 2 轮恢复不切换、锁定组不切换、重启手动状态保留、watch 只测当前、备用失效全组扫描、p90 变差、配置解析）、`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build` 均通过。未部署路由器。

### v3.3.1-go（2026-12-23，反重力评审修复）
- **必修**：noteObserved 仅状态变化才写 `/etc/smartselect_state.json`（稳态 0 写盘护闪存）；同轮已扫描的组跳过 watch，防旧 allProxies 误判手动切回；状态页当前节点不在上次漏斗列表时插入首行，failover 切换后同步刷新目标行与 NowLoss/NowAvg/NowScore；`manual_hold_min>0` 且非手动/记录失效/保护期已过时允许按分优选（切完仍可继续），=0 语义不变；fastTrigger 先校验组仍在托管列表，ipToNode 日志匹配改完整边界匹配防 IP 前缀误配。
- **边界**：provisional 低速冷却 600s→1800s（大于 scan_interval，排备用时抓得到）；watch/复测备用探针不 2 包早停（连续 4 包全超时或跑完），全组扫描保留 2 包早停；本地断网保护（watch 轮 ≥2 组同时 100% 丢包不计变差）；删死代码 `manualHoldUntil`/`ManualHoldSec`。
- **LuCI**：卡片头展示锁定/手动优先/变差 x/3/备用前 3 名；action pill 配色适配新文案（已切换至绿、变差/观察黄、锁定/手动优先紫）；lock_groups 复用 groups 抽屉多选。
- **验证证据**：`go vet ./...`、`go test -race ./...`（新增单测：无变化不写 state 文件、scan 切完同轮不误判手动、漏斗外当前节点插入、failover 刷新 Now*、manual_hold>0 持续优选、thorough 探针不早停、本地断网抑制、IP 边界匹配）、`node --check v31.js`、`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build` 均通过后部署路由器 .4（旧版备份 `/tmp/smartselect-v32.bak`）。
