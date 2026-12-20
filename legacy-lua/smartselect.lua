#!/usr/bin/lua
-- OpenWrt SmartSelect v2.7:
-- 1. 自动发现 OpenClash 配置内全部纯节点手动组（自动过滤业务分流组）
-- 2. 兼容静态代理与 proxy-providers 机场节点测速（双目标混合探测 + 分源抖动）
-- 3. 大分组(>10节点)启用“两阶段漏斗”：Mihomo 并发海选 + 4 并发精英多包精测（历史保送 Top4）
-- 4. 分段延迟打分 + 首包冷启动去噪 + 24h 时段自学习 + 手动保护 & 防乒乓
-- 5. 10 秒心跳采样 /connections：连续传输慢速判定(免误伤长连接) + 死连接聚合 + 分级冷却 + 被动带宽

local jsonc = require("luci.jsonc")
local uci = require("luci.model.uci").cursor()

local STATUS_FILE = "/tmp/smartselect_status.json"
local GROUPS_FILE = "/tmp/smartselect_groups.json"
local LOG_FILE = "/tmp/smartselect.log"
local HIST_TMP = "/tmp/smartselect_history.json"
local HIST_DISK = "/etc/smartselect_history.json"
local RESET_FLAG = "/tmp/smartselect_reset_learning"
local BW_TMP = "/tmp/smartselect_bw.json"
local BW_DISK = "/etc/smartselect_bw.json"
local VERSION = "2.7.1"
local MY_PID = (function()
  local f = io.open("/proc/self/stat", "r")
  if f then
    local pid = f:read("*n")
    f:close()
    if pid then return tostring(pid) end
  end
  return tostring(os.time())
end)()

local round_counter = 0
local last_stats_by_name = {}
local pending_switch = {}

local EMA_ALPHA = 0.25
local MAX_HIST_WEIGHT = 0.30
local FLUSH_EVERY = 10
local FUNNEL_THRESHOLD = 10
local FUNNEL_TOP_LIVE = 10
local FUNNEL_TOP_HIST = 4
local PROBE_CONCURRENCY = 4
local TICK_SEC = 10

local DEAD_WINDOW = 900          -- 15 分钟死连接聚合窗口
local DEAD_MIN_HOSTS = 2         -- 至少 2 个不同主域名触发
local DEAD_MIN_EVENTS = 3        -- 或累计 3 次触发
local COOLDOWN_TIERS = { 600, 1800, 3600 } -- 分级退避冷却：10m -> 30m -> 60m
local COOLDOWN_RESET_SEC = 7200  -- 2 小时无异常则复位冷却等级
local COOLDOWN_DEDUP_SEC = 600   -- 同节点同站点 10 分钟内不重复叠扣
local MANUAL_HOLD_SEC = 1200     -- 检测到用户手动选点后保护 20 分钟
local SWITCH_HOLD_SEC = 360      -- 自动热切后 6 分钟防乒乓保护
local BW_DECAY_SEC = 43200       -- 带宽加分 12 小时线性衰减
local BW_MIN_DELTA_BYTES = 5242880 -- 单节点单次采样总新增 >=5MB 计入被动带宽
local BW_MIN_MBPS = 10           -- 低于 10 Mbps 的低速流量不拉低节点带宽记录
local BW_LOG_INTERVAL = 600      -- 同节点带宽日志最少间隔 10 分钟，防刷屏
local SITE_BASELINE_MAX = 500    -- 站点基线表上限

local TWO_LEVEL_TLDS = {
  ["co.uk"] = true, ["org.uk"] = true, ["com.cn"] = true, ["net.cn"] = true,
  ["com.hk"] = true, ["com.tw"] = true, ["co.jp"] = true, ["com.sg"] = true,
  ["com.au"] = true, ["co.kr"] = true,
}

-- 主域名归一化：将 rr2---sn-xxx.googlevideo.com 等随机 CDN 子域名归并到 googlevideo.com
local function normalize_site(host)
  if type(host) ~= "string" or host == "" then return "" end
  local h = host:lower():gsub("%.$", "")
  if h:find(":") or h:match("^%d+%.%d+%.%d+%.%d+$") then return h end
  local parts = {}
  for seg in h:gmatch("[^%.]+") do parts[#parts + 1] = seg end
  local n = #parts
  if n <= 2 then return h end
  local last2 = parts[n - 1] .. "." .. parts[n]
  if TWO_LEVEL_TLDS[last2] and n >= 3 then
    return parts[n - 2] .. "." .. last2
  end
  return last2
end

local function url_encode(str)
  if not str then return "" end
  return (str:gsub("([^%w%-_%.~])", function(c)
    return string.format("%%%02X", string.byte(c))
  end))
end

local function shell_escape(str)
  return "'" .. tostring(str):gsub("'", "'\\''") .. "'"
end

local function round1(n)
  return math.floor(n * 10 + 0.5) / 10
end

local function log_msg(msg)
  local line = os.date("%Y-%m-%d %H:%M:%S ") .. msg
  local lines = {}
  local f = io.open(LOG_FILE, "r")
  if f then
    for l in f:lines() do lines[#lines + 1] = l end
    f:close()
  end
  lines[#lines + 1] = line
  local start_idx = math.max(1, #lines - 99)
  local wf = io.open(LOG_FILE, "w")
  if wf then
    for i = start_idx, #lines do
      wf:write(lines[i], "\n")
    end
    wf:close()
  end
end

local function read_json_file(path)
  local f = io.open(path, "r")
  if not f then return nil end
  local txt = f:read("*a")
  f:close()
  if not txt or txt == "" then return nil end
  return jsonc.parse(txt)
end

local function write_json_atomic(path, tbl)
  local tmp = path .. ".tmp"
  local f = io.open(tmp, "w")
  if f then
    f:write(jsonc.stringify(tbl))
    f:close()
    os.rename(tmp, path)
  end
end

local function http_get(url, secret, timeout_sec)
  local cmd = string.format(
    "/usr/bin/curl -s -m %d -H %s %s 2>/dev/null",
    timeout_sec or 6,
    shell_escape("Authorization: Bearer " .. (secret or "")),
    shell_escape(url)
  )
  local p = io.popen(cmd, "r")
  if not p then return nil end
  local out = p:read("*a")
  p:close()
  if not out or out == "" then return nil end
  return jsonc.parse(out)
end

local function http_get_status(url, secret, timeout_sec)
  local cmd = string.format(
    "/usr/bin/curl -s -m %d -w '\\n%%{http_code}' -H %s %s 2>/dev/null",
    timeout_sec or 6,
    shell_escape("Authorization: Bearer " .. (secret or "")),
    shell_escape(url)
  )
  local pipe = io.popen(cmd, "r")
  if not pipe then return nil, 0 end
  local out = pipe:read("*a") or ""
  pipe:close()
  local body, code = out:match("^(.*)\n(%d%d%d)%s*$")
  if not body then return nil, 0 end
  code = tonumber(code) or 0
  if body == "" then return nil, code end
  return jsonc.parse(body), code
end

local function http_put_json_retry(url, secret, payload_tbl)
  local body = jsonc.stringify(payload_tbl)
  local cmd = string.format(
    "/usr/bin/curl -s -o /dev/null -w '%%{http_code}' -m 5 -X PUT -H %s -H 'Content-Type: application/json' -d %s %s 2>/dev/null",
    shell_escape("Authorization: Bearer " .. (secret or "")),
    shell_escape(body),
    shell_escape(url)
  )
  local code = 0
  for attempt = 1, 2 do
    local p = io.popen(cmd, "r")
    if p then
      code = tonumber(p:read("*a")) or 0
      p:close()
    end
    if code == 204 or code == 200 then return code end
    if attempt == 1 then os.execute("sleep 2") end
  end
  return code
end

local function load_cfg()
  uci:unload("smartselect")
  local enabled = uci:get("smartselect", "global", "enabled") == "1"
  local learning_val = uci:get("smartselect", "global", "learning_enabled")
  local learning_enabled = (learning_val == nil) or (learning_val == "1")
  local api_url = uci:get("smartselect", "global", "api_url") or "http://192.168.1.4:9090"
  local api_secret = uci:get("smartselect", "global", "api_secret") or ""
  local test_url = uci:get("smartselect", "global", "test_url") or "https://cp.cloudflare.com/generate_204"
  local interval = tonumber(uci:get("smartselect", "global", "interval")) or 120
  local probes = tonumber(uci:get("smartselect", "global", "probes")) or 4
  local timeout = tonumber(uci:get("smartselect", "global", "timeout")) or 3500
  local switch_margin = tonumber(uci:get("smartselect", "global", "switch_margin")) or 15
  local confirm_rounds = tonumber(uci:get("smartselect", "global", "confirm_rounds")) or 2

  local groups = uci:get_list("smartselect", "global", "groups")
  if type(groups) ~= "table" or #groups == 0 then
    local raw = uci:get("smartselect", "global", "groups")
    groups = {}
    if type(raw) == "string" and raw ~= "" then
      for token in raw:gmatch("%S+") do
        groups[#groups + 1] = token
      end
    end
  end

  if interval < 15 then interval = 15 end
  if probes < 2 then probes = 2 end
  if probes > 8 then probes = 8 end
  if timeout < 1000 then timeout = 1000 end
  if confirm_rounds < 1 then confirm_rounds = 1 end

  return {
    enabled = enabled,
    learning_enabled = learning_enabled,
    api_url = api_url:gsub("/+$", ""),
    api_secret = api_secret,
    test_url = test_url,
    interval = interval,
    probes = probes,
    timeout = timeout,
    switch_margin = switch_margin,
    confirm_rounds = confirm_rounds,
    groups = groups,
  }
end

-- 自动扫描 OpenClash 里所有“纯节点手动组”（Selector 且成员均为真实节点，自动过滤业务/策略组）
local GROUP_TYPES = {
  Selector = true, URLTest = true, Fallback = true, LoadBalance = true, Relay = true, Smart = true
}

local function discover_selector_groups(cfg)
  local data = http_get(cfg.api_url .. "/proxies", cfg.api_secret, 6)
  if not data or type(data.proxies) ~= "table" then
    return nil
  end
  local proxies = data.proxies
  local list = {}
  for name, info in pairs(proxies) do
    if type(info) == "table" and info.type == "Selector" and name ~= "GLOBAL" then
      local all = info.all or {}
      local leaf_cnt, group_cnt = 0, 0
      for _, member in ipairs(all) do
        if member ~= "DIRECT" and member ~= "REJECT" then
          local m = proxies[member]
          if m and GROUP_TYPES[m.type] then
            group_cnt = group_cnt + 1
          else
            leaf_cnt = leaf_cnt + 1
          end
        end
      end
      if leaf_cnt > 0 and group_cnt == 0 then
        list[#list + 1] = {
          name = name,
          kind = "node_group",
          count = #all,
          leaf_count = leaf_cnt,
          now = info.now or "",
        }
      end
    end
  end
  table.sort(list, function(a, b)
    return a.name < b.name
  end)
  write_json_atomic(GROUPS_FILE, {
    updated_at = os.date("%Y-%m-%d %H:%M:%S"),
    groups = list,
  })
  return proxies
end

-- 建立 proxy-providers 节点归属映射表（机场订阅节点需走 /providers/proxies/{provider}/{node}/healthcheck）
local function build_provider_map(cfg)
  local map = {}
  local data = http_get(cfg.api_url .. "/providers/proxies", cfg.api_secret, 6)
  if not data or type(data.providers) ~= "table" then
    return map
  end
  for prov_name, prov in pairs(data.providers) do
    if type(prov) == "table" and prov.vehicleType ~= "Compatible" and type(prov.proxies) == "table" then
      for _, node in ipairs(prov.proxies) do
        if type(node) == "table" and type(node.name) == "string" then
          map[node.name] = prov_name
        end
      end
    end
  end
  return map
end

local history = read_json_file(HIST_TMP) or read_json_file(HIST_DISK) or {}
if type(history) ~= "table" then history = {} end

local function update_and_blend(node_name, live_score, hour_key, learning_enabled)
  if type(history[hour_key]) ~= "table" then
    history[hour_key] = {}
  end
  local rec = history[hour_key][node_name]
  local prev_ema, prev_samples
  if type(rec) == "table" and type(rec.ema) == "number" then
    prev_ema = rec.ema
    prev_samples = tonumber(rec.samples) or 0
    local ts = tonumber(rec.ts)
    if ts and (os.time() - ts) > 86400 then
      prev_samples = math.floor(prev_samples / 2)
      prev_ema = prev_ema + (live_score - prev_ema) * 0.5
    end
  end

  local new_ema, new_samples
  if prev_ema == nil then
    new_ema = live_score
    new_samples = 1
  else
    new_ema = prev_ema * (1.0 - EMA_ALPHA) + live_score * EMA_ALPHA
    new_samples = math.min(prev_samples + 1, 9999)
  end
  new_ema = round1(new_ema)
  history[hour_key][node_name] = { ema = new_ema, samples = new_samples, ts = os.time() }

  if not learning_enabled then
    return live_score, new_ema, new_samples
  end

  local hist_weight = math.min(new_samples * 0.10, MAX_HIST_WEIGHT)
  local final_score = round1(live_score * (1.0 - hist_weight) + new_ema * hist_weight)
  return final_score, new_ema, new_samples
end

-- ===== v2.6 真实流量闭环（主域名归一化 + 死连接聚合 + 分级退避冷却 + 被动带宽） =====
local cooldown_until = {}   -- node -> 到期时间戳
local cooldown_note = {}    -- node -> 说明
local cooldown_strikes = {} -- node -> {count=n, last_ts=ts} 分级退避计数
local cooldown_dedup = {}   -- node\1site -> 上次扣分时间戳
local site_slow_nodes = {}  -- site -> {node=ts} 近30分钟慢过的节点（站点免责判定）
local dead_events = {}      -- node -> { {ts=..., site=...}, ... } 15分钟内死连接聚合
local conn_track = {}       -- id -> {node,host,first_seen,last_seen,last_dl,last_ul,seen_count,first1mb_at,dead_reported}
local site_baseline = {}    -- site -> {best=最快首1MB秒数, samples=n, last_ts=ts}
local last_known_now = {}   -- group -> 上轮结束时 OpenClash 当前节点（用于识别手动切换）
local manual_hold_until = {} -- group -> 手动选择保护到期时间戳
local switch_hold_until = {} -- group -> 自动热切后防乒乓冷静期到期时间戳

local bw_data = read_json_file(BW_TMP) or read_json_file(BW_DISK) or {}
if type(bw_data) ~= "table" then bw_data = {} end
bw_data.nodes = (type(bw_data.nodes) == "table") and bw_data.nodes or {}
local bw_dirty = false
local bw_last_log = {}      -- node -> 上次写带宽日志时间戳

local function apply_cooldown(node, site, reason)
  local now = os.time()
  local key = node .. "\1" .. site
  if cooldown_dedup[key] and (now - cooldown_dedup[key]) < COOLDOWN_DEDUP_SEC then return end
  -- 站点免责：同主域名近30分钟在另一节点也异常 -> 站点本身问题，不扣
  local slow = site_slow_nodes[site]
  if slow then
    for n, t in pairs(slow) do
      if n ~= node and (now - t) < 1800 then
        log_msg(string.format("[闭环] %s 在 %s 异常，但同站其他节点也异常，免除扣分", node, site))
        return
      end
    end
  end
  local st = cooldown_strikes[node]
  local cnt = 1
  if st and (now - st.last_ts) < COOLDOWN_RESET_SEC then
    cnt = math.min(st.count + 1, #COOLDOWN_TIERS)
  end
  cooldown_strikes[node] = { count = cnt, last_ts = now }
  local dur = COOLDOWN_TIERS[cnt]
  local mins = math.floor(dur / 60)

  cooldown_dedup[key] = now
  site_slow_nodes[site] = site_slow_nodes[site] or {}
  site_slow_nodes[site][node] = now
  cooldown_until[node] = now + dur
  cooldown_note[node] = string.format("%s/%dm", reason, mins)
  log_msg(string.format("[闭环] %s 冷却扣10分/%d分钟（第%d级 | %s @ %s）", node, mins, cnt, reason, site))
end

local function record_dead_event(node, site, now)
  local evs = dead_events[node]
  if not evs then
    evs = {}
    dead_events[node] = evs
  end
  -- 清理过期窗口
  local kept = {}
  local hosts = {}
  local host_cnt = 0
  for _, e in ipairs(evs) do
    if (now - e.ts) < DEAD_WINDOW then
      kept[#kept + 1] = e
      if not hosts[e.site] then
        hosts[e.site] = true
        host_cnt = host_cnt + 1
      end
    end
  end
  kept[#kept + 1] = { ts = now, site = site }
  if not hosts[site] then
    hosts[site] = true
    host_cnt = host_cnt + 1
  end
  dead_events[node] = kept

  if host_cnt >= DEAD_MIN_HOSTS or #kept >= DEAD_MIN_EVENTS then
    apply_cooldown(node, site, string.format("死连接 %d站/%d次", host_cnt, #kept))
    dead_events[node] = nil
  end
end

local function cooldown_penalty(node)
  local until_ts = cooldown_until[node]
  if until_ts and os.time() < until_ts then
    return 10, cooldown_note[node] or "冷却中"
  end
  return 0, nil
end

local function record_passive_bw(node, mbps, now)
  local rec = bw_data.nodes[node]
  local new_mbps = mbps
  if type(rec) == "table" and type(rec.mbps) == "number" and type(rec.ts) == "number" and (now - rec.ts) < BW_DECAY_SEC then
    if mbps > rec.mbps then
      new_mbps = round1(rec.mbps * 0.4 + mbps * 0.6)
    else
      new_mbps = round1(rec.mbps * 0.8 + mbps * 0.2)
    end
  end
  local old_mbps = (type(rec) == "table" and rec.mbps) or 0
  bw_data.nodes[node] = { mbps = new_mbps, ts = now }
  bw_dirty = true
  write_json_atomic(BW_TMP, bw_data)
  local last_log = bw_last_log[node] or 0
  if (now - last_log) >= BW_LOG_INTERVAL or (old_mbps > 0 and new_mbps >= old_mbps * 1.3) then
    bw_last_log[node] = now
    log_msg(string.format("[带宽] 被动采集 %s 实测 %.1f Mbps（综合 %.1f Mbps）", node, mbps, new_mbps))
  end
end

local function bw_bonus(node)
  local rec = bw_data.nodes[node]
  if type(rec) ~= "table" or type(rec.mbps) ~= "number" or type(rec.ts) ~= "number" then
    return 0, nil
  end
  local age = os.time() - rec.ts
  if age >= BW_DECAY_SEC then return 0, rec.mbps end
  local base = 0
  if rec.mbps >= 80 then base = 2
  elseif rec.mbps >= 40 then base = 1
  end
  return round1(base * (1 - age / BW_DECAY_SEC)), rec.mbps
end

-- 10 秒心跳采样 /connections：死连接聚合 + 慢传输 + 真实流量被动带宽
local function sample_connections(cfg)
  local data = http_get(cfg.api_url .. "/connections", cfg.api_secret, 4)
  if not data or type(data.connections) ~= "table" then return end
  local now = os.time()
  local seen = {}
  local node_delta = {} -- node -> {bytes, max_dt} 按节点聚合本周期所有连接的总下载增量
  for _, c in ipairs(data.connections) do
    if type(c) == "table" and c.id and type(c.chains) == "table" and c.chains[1] then
      local node = c.chains[1]
      if node ~= "" and node ~= "DIRECT" and node ~= "REJECT" then
        local meta = type(c.metadata) == "table" and c.metadata or {}
        local host = (type(meta.host) == "string" and meta.host ~= "" and meta.host)
          or (type(meta.sniffHost) == "string" and meta.sniffHost ~= "" and meta.sniffHost)
          or ""
        local dl = tonumber(c.download) or 0
        local ul = tonumber(c.upload) or 0
        seen[c.id] = true
        local tr = conn_track[c.id]
        if not tr then
          conn_track[c.id] = {
            node = node,
            host = host,
            first_seen = now,
            last_seen = now,
            last_dl = dl,
            last_ul = ul,
            seen_count = 1,
            dead_reported = false,
            active_dl_start = nil,
            active_dl_bytes = 0,
          }
          tr = conn_track[c.id]
        else
          local dt = now - tr.last_seen
          local d_dl = dl - tr.last_dl
          if dt >= 2 and dt <= 30 and d_dl > 0 then
            local agg = node_delta[node]
            if not agg then
              node_delta[node] = { bytes = d_dl, max_dt = dt }
            else
              agg.bytes = agg.bytes + d_dl
              if dt > agg.max_dt then agg.max_dt = dt end
            end
          end
          -- 连续活跃下载窗口追踪：闲置/慢滴(10s 内不足 16KB，如 ChatGPT/Telegram 长连接)清零，避免误判慢传输
          if dt >= 2 and dt <= 30 and d_dl >= 16384 then
            if not tr.active_dl_start then
              tr.active_dl_start = tr.last_seen
              tr.active_dl_bytes = 0
            end
            tr.active_dl_bytes = tr.active_dl_bytes + d_dl
          else
            tr.active_dl_start = nil
            tr.active_dl_bytes = 0
          end
          tr.last_seen = now
          tr.last_dl = dl
          tr.last_ul = ul
          tr.seen_count = tr.seen_count + 1
          if tr.host == "" and host ~= "" then tr.host = host end
        end

        -- 存活期间持续卡死判定：跨 >=2 次采样、持续 >=20s、有上传但 0 下载
        local site = normalize_site(tr.host)
        if (not tr.dead_reported) and site ~= "" and tr.seen_count >= 2
           and tr.last_ul > 0 and tr.last_dl == 0 and (now - tr.first_seen) >= 20 then
          tr.dead_reported = true
          record_dead_event(tr.node, site, now)
        end

        -- 慢传输判定（仅在连续活跃传输累计满 1MB 时计算实际传输耗时，彻底消除 HTTP/2 长连接误伤）
        if site ~= "" and (not tr.first1mb_at) and tr.active_dl_start and tr.active_dl_bytes >= 1048576 then
          tr.first1mb_at = now
          local cost = math.max(now - tr.active_dl_start, 1)
          local bl = site_baseline[site]
          if bl and bl.samples >= 3 and cost >= bl.best * 3 and cost >= 20 then
            apply_cooldown(node, site, "慢传输首1MB")
          end
          if not bl then
            site_baseline[site] = { best = cost, samples = 1, last_ts = now }
          else
            if cost < bl.best then bl.best = cost end
            bl.samples = bl.samples + 1
            bl.last_ts = now
          end
        end
      end
    end
  end

  -- 按节点汇总本周期总吞吐（支持多线程并发下载，且低于 10 Mbps 不拉低高速节点）
  for node, agg in pairs(node_delta) do
    if agg.bytes >= BW_MIN_DELTA_BYTES and agg.max_dt >= 2 then
      local mbps = round1((agg.bytes * 8) / (agg.max_dt * 1000000))
      if mbps >= BW_MIN_MBPS and mbps <= 10000 then
        record_passive_bw(node, mbps, now)
      end
    end
  end

  for id, tr in pairs(conn_track) do
    if not seen[id] then
      -- 连接消失时，仅当跨 >=2 次采样且已观测存活 >=15s、有上传 0 下载才记一次死连接
      local site = normalize_site(tr.host)
      if (not tr.dead_reported) and site ~= "" and tr.seen_count >= 2
         and tr.last_ul > 0 and tr.last_dl == 0 and (tr.last_seen - tr.first_seen) >= 15 then
        record_dead_event(tr.node, site, now)
      end
      conn_track[id] = nil
    end
  end
end

-- 定期清理过期内存表，防止软路由长期运行内存膨胀
local function cleanup_memory_tables(cfg)
  local now = os.time()
  for n, ts in pairs(cooldown_until) do
    if ts <= now then
      cooldown_until[n] = nil
      cooldown_note[n] = nil
    end
  end
  for n, st in pairs(cooldown_strikes) do
    if (now - st.last_ts) >= COOLDOWN_RESET_SEC then
      cooldown_strikes[n] = nil
    end
  end
  for k, ts in pairs(cooldown_dedup) do
    if (now - ts) >= COOLDOWN_DEDUP_SEC then
      cooldown_dedup[k] = nil
    end
  end
  for n, evs in pairs(dead_events) do
    local kept = {}
    for _, e in ipairs(evs) do
      if (now - e.ts) < DEAD_WINDOW then kept[#kept + 1] = e end
    end
    dead_events[n] = (#kept > 0) and kept or nil
  end
  for site, slow in pairs(site_slow_nodes) do
    local any = false
    for n, ts in pairs(slow) do
      if (now - ts) >= 1800 then
        slow[n] = nil
      else
        any = true
      end
    end
    if not any then site_slow_nodes[site] = nil end
  end

  -- 限制 site_baseline 上限 500
  local bl_list = {}
  for site, bl in pairs(site_baseline) do
    bl_list[#bl_list + 1] = { site = site, samples = bl.samples or 0, last_ts = bl.last_ts or 0 }
  end
  if #bl_list > SITE_BASELINE_MAX then
    table.sort(bl_list, function(a, b)
      if a.samples ~= b.samples then return a.samples < b.samples end
      return a.last_ts < b.last_ts
    end)
    local remove_cnt = #bl_list - SITE_BASELINE_MAX
    for i = 1, remove_cnt do
      site_baseline[bl_list[i].site] = nil
    end
  end

  -- 清理超过 7 天的带宽旧记录及过期日志节流表
  for n, rec in pairs(bw_data.nodes) do
    if type(rec) ~= "table" or type(rec.ts) ~= "number" or (now - rec.ts) > 604800 then
      bw_data.nodes[n] = nil
      bw_dirty = true
    end
  end
  for n, ts in pairs(bw_last_log) do
    if (now - ts) > BW_LOG_INTERVAL * 2 then
      bw_last_log[n] = nil
    end
  end

  -- 清理已取消托管的分组状态
  local active_groups = {}
  for _, gname in ipairs(cfg.groups) do
    if gname and gname ~= "" then active_groups[gname] = true end
  end
  for gname in pairs(last_stats_by_name) do
    if not active_groups[gname] then last_stats_by_name[gname] = nil end
  end
  for gname in pairs(pending_switch) do
    if not active_groups[gname] then pending_switch[gname] = nil end
  end
  for gname in pairs(last_known_now) do
    if not active_groups[gname] then last_known_now[gname] = nil end
  end
  for gname, ts in pairs(manual_hold_until) do
    if not active_groups[gname] or ts <= now then manual_hold_until[gname] = nil end
  end
  for gname, ts in pairs(switch_hold_until) do
    if not active_groups[gname] or ts <= now then switch_hold_until[gname] = nil end
  end
end

local function get_secondary_test_url(cfg)
  local u = (cfg.test_url or ""):lower()
  if u:find("gstatic", 1, true) then
    return "https://cp.cloudflare.com/generate_204"
  end
  return "https://www.gstatic.com/generate_204"
end

local function build_probe_endpoint(cfg, node_name, provider_map, test_url_override)
  local enc_node = url_encode(node_name)
  local enc_url = url_encode(test_url_override or cfg.test_url)
  local prov_name = provider_map and provider_map[node_name]
  if prov_name then
    return string.format(
      "%s/providers/proxies/%s/%s/healthcheck?timeout=%d&url=%s",
      cfg.api_url, url_encode(prov_name), enc_node, cfg.timeout, enc_url
    )
  end
  return string.format(
    "%s/proxies/%s/delay?timeout=%d&url=%s",
    cfg.api_url, enc_node, cfg.timeout, enc_url
  )
end

local function finalize_probe_result(cfg, node_name, hour_key, delays, timeout_cnt, delays_by_src)
  local ok_cnt = #delays
  local valid_cnt = ok_cnt + timeout_cnt
  if valid_cnt == 0 then
    local rec = history[hour_key] and history[hour_key][node_name]
    return {
      name = node_name,
      loss = 100,
      avg = 0,
      jitter = 0,
      live_score = 0,
      hist_score = (type(rec) == "table" and rec.ema) or 0,
      hist_samples = (type(rec) == "table" and rec.samples) or 0,
      score = 0,
      ok = 0,
      total = cfg.probes,
      api_error = true,
    }
  end

  local loss_pct = math.floor(((valid_cnt - ok_cnt) * 100 / valid_cnt) + 0.5)
  local avg, jitter, live_score = 0, 0, 0

  local function calc_series_jitter(arr)
    local n = #arr
    if n < 2 then return 0 end
    local min_v, max_v = arr[1], arr[1]
    for i = 2, n do
      if arr[i] < min_v then min_v = arr[i] end
      if arr[i] > max_v then max_v = arr[i] end
    end
    if n >= 3 and arr[1] == max_v then
      local rest_max = arr[2]
      for i = 2, n do
        if arr[i] > rest_max then rest_max = arr[i] end
      end
      return rest_max - min_v
    end
    return max_v - min_v
  end

  if ok_cnt > 0 then
    local sum = 0
    for _, d in ipairs(delays) do sum = sum + d end
    avg = math.floor((sum / ok_cnt) + 0.5)
    -- 双源测速按各自目标源分别算抖动取较大值，避免不同目标站本身的物理距离差被误算成节点抖动
    if type(delays_by_src) == "table" and (#(delays_by_src[1] or {}) >= 2 or #(delays_by_src[2] or {}) >= 2) then
      local j1 = calc_series_jitter(delays_by_src[1] or {})
      local j2 = calc_series_jitter(delays_by_src[2] or {})
      jitter = math.max(j1, j2)
    else
      jitter = calc_series_jitter(delays)
    end
    -- 分段延迟扣分：<=120ms 轻扣(avg/12)，>120ms 加重扣分((avg-120)/6)
    -- 抖动扣分封顶 20 分(jitter/15)，防止单包偶发毛刺把 0 丢包节点打穿
    local delay_pen = (avg <= 120) and (avg / 12.0) or (10.0 + (avg - 120.0) / 6.0)
    local jitter_pen = math.min(jitter / 15.0, 20.0)
    live_score = 100.0 - (loss_pct * 0.85) - delay_pen - jitter_pen
    if live_score < 0 then live_score = 0 end
    live_score = round1(live_score)
  end

  local final_score, hist_ema, hist_samples = update_and_blend(node_name, live_score, hour_key, cfg.learning_enabled)
  if ok_cnt == 0 then
    final_score = 0
  end
  local cd_pen, cd_note = cooldown_penalty(node_name)
  local bw_add, bw_mbps = bw_bonus(node_name)
  -- 冷却期内禁止用历史带宽加分抵消当前故障扣分
  if cd_pen > 0 then bw_add = 0 end
  if ok_cnt > 0 then
    final_score = round1(math.max(0, final_score - cd_pen + bw_add))
  end

  return {
    name = node_name,
    loss = loss_pct,
    avg = avg,
    jitter = jitter,
    live_score = live_score,
    hist_score = hist_ema,
    hist_samples = hist_samples,
    score = final_score,
    ok = ok_cnt,
    total = cfg.probes,
    cooldown = cd_note,
    bw_mbps = bw_mbps,
    bw_bonus = (bw_add and bw_add > 0) and bw_add or nil,
  }
end

local function probe_node(cfg, node_name, hour_key, provider_map)
  local delays = {}
  local delays_by_src = { {}, {} }
  local req_timeout = math.ceil(cfg.timeout / 1000) + 2
  local ep1 = build_probe_endpoint(cfg, node_name, provider_map, cfg.test_url)
  local ep2 = build_probe_endpoint(cfg, node_name, provider_map, get_secondary_test_url(cfg))

  local fail_streak = 0
  local api_err_cnt = 0
  local timeout_cnt = 0
  for i = 1, cfg.probes do
    local src_idx = (i % 2 == 1) and 1 or 2
    local endpoint = (src_idx == 1) and ep1 or ep2
    local res, code = http_get_status(endpoint, cfg.api_secret, req_timeout)
    if res and type(res.delay) == "number" and res.delay > 0 then
      delays[#delays + 1] = res.delay
      delays_by_src[src_idx][#delays_by_src[src_idx] + 1] = res.delay
      fail_streak = 0
    elseif code == 504 or code == 408 then
      timeout_cnt = timeout_cnt + 1
      fail_streak = fail_streak + 1
      if #delays == 0 and fail_streak >= 2 then break end
    else
      api_err_cnt = api_err_cnt + 1
      if api_err_cnt >= 2 and #delays == 0 then break end
    end
    if i < cfg.probes then
      os.execute("usleep 120000 2>/dev/null || true")
    end
  end

  return finalize_probe_result(cfg, node_name, hour_key, delays, timeout_cnt, delays_by_src)
end

-- 原生 4 并发双目标精测：奇数包测主测速源，偶数包测备用源(gstatic/cloudflare)
local function probe_nodes_concurrent(cfg, node_list, hour_key, provider_map)
  local results = {}
  if #node_list <= 1 then
    for _, n in ipairs(node_list) do
      results[#results + 1] = probe_node(cfg, n, hour_key, provider_map)
    end
    return results
  end

  local req_timeout = math.ceil(cfg.timeout / 1000) + 2
  local auth_esc = shell_escape("Authorization: Bearer " .. (cfg.api_secret or ""))
  local sec_url = get_secondary_test_url(cfg)
  local probes = cfg.probes
  local seq_parts = {}
  for p = 1, probes do seq_parts[#seq_parts + 1] = tostring(p) end
  local probe_seq = table.concat(seq_parts, " ")

  local idx = 1
  while idx <= #node_list do
    local batch_end = math.min(idx + PROBE_CONCURRENCY - 1, #node_list)
    local cmds = {}
    local files = {}
    for k = idx, batch_end do
      local n = node_list[k]
      local ep1 = build_probe_endpoint(cfg, n, provider_map, cfg.test_url)
      local ep2 = build_probe_endpoint(cfg, n, provider_map, sec_url)
      local outf = string.format("/tmp/smartselect_p_%s_%d.out", MY_PID, k)
      files[k] = outf
      cmds[#cmds + 1] = string.format(
        "(rm -f %s; u1=%s; u2=%s; ok=0; fs=0; ae=0; for p in %s; do " ..
        "if [ $((p %% 2)) -eq 1 ]; then u=\"$u1\"; else u=\"$u2\"; fi; " ..
        "out=$(/usr/bin/curl -s -m %d -w '\\n%%{http_code}' -H %s \"$u\" 2>/dev/null); " ..
        "code=$(printf '%%s\\n' \"$out\" | tail -n 1); " ..
        "body=$(printf '%%s\\n' \"$out\" | sed '$d' | tr -d '\\r\\n'); " ..
        "printf '%%s|%%s\\n' \"$code\" \"$body\" >> %s; " ..
        "case \"$body\" in *'\"delay\":'*) ok=$((ok+1)); fs=0 ;; " ..
        "*) if [ \"$code\" = \"504\" ] || [ \"$code\" = \"408\" ]; then " ..
        "fs=$((fs+1)); [ \"$ok\" -eq 0 ] && [ \"$fs\" -ge 2 ] && break; " ..
        "else ae=$((ae+1)); [ \"$ok\" -eq 0 ] && [ \"$ae\" -ge 2 ] && break; fi ;; esac; " ..
        "[ \"$p\" -lt %d ] && (usleep 120000 2>/dev/null || true); " ..
        "done) &",
        shell_escape(outf), shell_escape(ep1), shell_escape(ep2), probe_seq, req_timeout, auth_esc,
        shell_escape(outf), probes
      )
    end
    cmds[#cmds + 1] = "wait"
    os.execute(table.concat(cmds, " "))

    for k = idx, batch_end do
      local n = node_list[k]
      local outf = files[k]
      local delays = {}
      local delays_by_src = { {}, {} }
      local timeout_cnt = 0
      local line_idx = 0
      local f = io.open(outf, "r")
      if f then
        for line in f:lines() do
          line_idx = line_idx + 1
          local src_idx = (line_idx % 2 == 1) and 1 or 2
          local code_s, body = line:match("^(%d*)|(.*)$")
          local code = tonumber(code_s) or 0
          local res = (body and body ~= "") and jsonc.parse(body) or nil
          if res and type(res.delay) == "number" and res.delay > 0 then
            delays[#delays + 1] = res.delay
            delays_by_src[src_idx][#delays_by_src[src_idx] + 1] = res.delay
          elseif code == 504 or code == 408 then
            timeout_cnt = timeout_cnt + 1
          end
        end
        f:close()
      end
      os.remove(outf)
      results[#results + 1] = finalize_probe_result(cfg, n, hour_key, delays, timeout_cnt, delays_by_src)
    end
    idx = batch_end + 1
  end

  return results
end

-- 大分组两阶段漏斗：调用 Mihomo 并发海选接口，选出“当前节点 + 实时延迟前10 + 历史稳定前2 + 探索2”进入精测
local function select_funnel_candidates(cfg, group_name, valid_nodes, current, hour_key)
  local valid_set = {}
  for _, n in ipairs(valid_nodes) do valid_set[n] = true end

  local screen_timeout = math.min(cfg.timeout, 2500)
  local url = string.format(
    "%s/group/%s/delay?timeout=%d&url=%s",
    cfg.api_url, url_encode(group_name), screen_timeout, url_encode(cfg.test_url)
  )
  local res = http_get(url, cfg.api_secret, math.ceil(screen_timeout / 1000) + 6)

  local live_ranked = {}
  local alive_cnt = 0
  if type(res) == "table" then
    for n, d in pairs(res) do
      if valid_set[n] and type(d) == "number" and d > 0 then
        alive_cnt = alive_cnt + 1
        live_ranked[#live_ranked + 1] = { name = n, delay = d }
      end
    end
  end
  table.sort(live_ranked, function(a, b) return a.delay < b.delay end)

  local chosen = {}
  local seen = {}
  local function add_candidate(n)
    if n and n ~= "" and valid_set[n] and not seen[n] then
      seen[n] = true
      chosen[#chosen + 1] = n
    end
  end

  add_candidate(current)

  for i = 1, math.min(FUNNEL_TOP_LIVE, #live_ranked) do
    add_candidate(live_ranked[i].name)
  end

  local hslot = history[hour_key]
  if cfg.learning_enabled and type(hslot) == "table" then
    local hist_ranked = {}
    for _, n in ipairs(valid_nodes) do
      local rec = hslot[n]
      if type(rec) == "table" and type(rec.ema) == "number" and rec.ema > 0 then
        hist_ranked[#hist_ranked + 1] = { name = n, ema = rec.ema }
      end
    end
    table.sort(hist_ranked, function(a, b) return a.ema > b.ema end)
    for i = 1, math.min(FUNNEL_TOP_HIST, #hist_ranked) do
      add_candidate(hist_ranked[i].name)
    end
  end

  if #valid_nodes > 0 then
    local offset = (round_counter * 2) % #valid_nodes
    local added = 0
    for i = 0, #valid_nodes - 1 do
      if added >= 2 then break end
      local cand = valid_nodes[((offset + i) % #valid_nodes) + 1]
      if not seen[cand] then
        add_candidate(cand)
        added = added + 1
      end
    end
  end

  if #chosen == 0 then
    for i = 1, math.min(FUNNEL_TOP_LIVE, #valid_nodes) do
      add_candidate(valid_nodes[i])
    end
  end

  return chosen, alive_cnt
end

local function evaluate_group(cfg, group_name, hour_key, all_proxies, provider_map)
  local ginfo = (all_proxies and all_proxies[group_name])
    or http_get(cfg.api_url .. "/proxies/" .. url_encode(group_name), cfg.api_secret, 5)
  if not ginfo or type(ginfo.all) ~= "table" then
    return {
      name = group_name,
      error = "无法读取分组（请确认 OpenClash 已启动且分组名存在）",
      now = "",
      nodes = {},
    }
  end

  local current = ginfo.now or ""
  local now_ts = os.time()
  if last_known_now[group_name] and last_known_now[group_name] ~= "" and current ~= "" and current ~= last_known_now[group_name] then
    manual_hold_until[group_name] = now_ts + MANUAL_HOLD_SEC
    pending_switch[group_name] = nil
    log_msg(string.format("[%s] 检测到手动切换至 %s，开启 20 分钟手动保护（非严重丢包不切走）", group_name, current))
  end

  local valid_nodes = {}
  for _, node_name in ipairs(ginfo.all) do
    if node_name ~= "DIRECT" and node_name ~= "REJECT" then
      valid_nodes[#valid_nodes + 1] = node_name
    end
  end

  local probe_list = valid_nodes
  local funnel_mode = false
  local alive_nodes = #valid_nodes
  if #valid_nodes > FUNNEL_THRESHOLD then
    funnel_mode = true
    probe_list, alive_nodes = select_funnel_candidates(cfg, group_name, valid_nodes, current, hour_key)
  end

  local results = probe_nodes_concurrent(cfg, probe_list, hour_key, provider_map)
  local cur_stat = nil
  local best_stat = nil

  for _, st in ipairs(results) do
    if st.name == current then cur_stat = st end
    if (not best_stat) or (st.score > best_stat.score) then
      best_stat = st
    end
  end

  table.sort(results, function(a, b)
    if a.score ~= b.score then return a.score > b.score end
    return a.avg < b.avg
  end)

  local all_api_error = (#results > 0)
  for _, st in ipairs(results) do
    if not st.api_error then all_api_error = false break end
  end

  local action = "保持当前"
  if all_api_error then
    action = "接口异常，本轮跳过（不写历史分）"
    pending_switch[group_name] = nil
  elseif best_stat and best_stat.score > 0 and best_stat.name ~= current then
    local cur_loss = cur_stat and cur_stat.loss or 100
    local cur_score = cur_stat and cur_stat.score or 0
    local urgent = (cur_loss >= 50 and best_stat.loss < cur_loss)
    local better = ((best_stat.score - cur_score) >= cfg.switch_margin)

    if urgent or better then
      local m_until = manual_hold_until[group_name]
      local s_until = switch_hold_until[group_name]
      if (not urgent) and m_until and now_ts < m_until then
        pending_switch[group_name] = nil
        action = string.format("手动保护中（剩 %d 分钟）", math.max(1, math.ceil((m_until - now_ts) / 60)))
      elseif (not urgent) and s_until and now_ts < s_until then
        pending_switch[group_name] = nil
        action = string.format("切后保护中（剩 %d 分钟）", math.max(1, math.ceil((s_until - now_ts) / 60)))
      else
        local p = pending_switch[group_name]
        if p and p.candidate == best_stat.name then
          p.count = p.count + 1
        else
          p = { candidate = best_stat.name, count = 1 }
          pending_switch[group_name] = p
        end

        if urgent or p.count >= cfg.confirm_rounds then
          local code = http_put_json_retry(
            cfg.api_url .. "/proxies/" .. url_encode(group_name),
            cfg.api_secret,
            { name = best_stat.name }
          )
          if code == 204 or code == 200 then
            local reason = urgent
              and string.format("当前严重丢包 %d%% -> 秒切", cur_loss)
              or string.format("连续 %d 轮综合分领先 %.1f 分", p.count, best_stat.score - cur_score)
            log_msg(string.format(
              "[%s] %s -> %s (%s | 实时%.1f 历史%.1f 综合%.1f)",
              group_name, current, best_stat.name, reason, best_stat.live_score, best_stat.hist_score, best_stat.score
            ))
            current = best_stat.name
            cur_stat = best_stat
            action = "已热切换至 " .. best_stat.name
            pending_switch[group_name] = nil
            manual_hold_until[group_name] = nil
            switch_hold_until[group_name] = now_ts + SWITCH_HOLD_SEC
          else
            log_msg(string.format("[%s] 切换失败 HTTP %d（可能 OpenClash 正在重载）", group_name, code))
            action = "切换失败 (HTTP " .. tostring(code) .. ")"
          end
        else
          action = string.format("观察中 (%d/%d): 候选 %s", p.count, cfg.confirm_rounds, best_stat.name)
        end
      end
    else
      pending_switch[group_name] = nil
    end
  else
    pending_switch[group_name] = nil
  end

  last_known_now[group_name] = current

  return {
    name = group_name,
    now = current,
    now_loss = cur_stat and cur_stat.loss or nil,
    now_avg = cur_stat and cur_stat.avg or nil,
    now_score = cur_stat and cur_stat.score or nil,
    best = best_stat and best_stat.name or "",
    action = action,
    funnel_mode = funnel_mode,
    total_nodes = #valid_nodes,
    alive_nodes = alive_nodes,
    probed_nodes = #probe_list,
    nodes = results,
  }
end

local function check_reset_flag()
  local rf = io.open(RESET_FLAG, "r")
  if rf then
    rf:close()
    os.remove(RESET_FLAG)
    history = {}
    write_json_atomic(HIST_TMP, history)
    write_json_atomic(HIST_DISK, history)
    log_msg("已清空所有 24 小时时段自学习历史记忆")
    return true
  end
  return false
end

local run_once = (arg[1] == "--once")
if not run_once then
  os.execute("rm -f /tmp/smartselect_p_*.out 2>/dev/null")
end
log_msg("SmartSelect v2.7.1 节点智选（抖动封顶20 + 冷却禁抵扣 + 轻带宽加分 + 连续传输闭环）启动")

while true do
  check_reset_flag()

  local cfg = load_cfg()
  local all_proxies = discover_selector_groups(cfg)

  if not cfg.enabled and not run_once then
    write_json_atomic(STATUS_FILE, {
      version = VERSION,
      running = false,
      learning_enabled = cfg.learning_enabled,
      updated_at = os.date("%Y-%m-%d %H:%M:%S"),
      groups = {},
    })
    os.execute("sleep 10")
  else
    local provider_map = build_provider_map(cfg)
    local hour_key = os.date("%H")
    local any_error = (all_proxies == nil)
    for _, gname in ipairs(cfg.groups) do
      if gname and gname ~= "" then
        local st = evaluate_group(cfg, gname, hour_key, all_proxies, provider_map)
        if st.error then any_error = true end
        last_stats_by_name[gname] = st
        local group_stats = {}
        for _, name in ipairs(cfg.groups) do
          if name and name ~= "" and last_stats_by_name[name] then
            group_stats[#group_stats + 1] = last_stats_by_name[name]
          end
        end
        write_json_atomic(STATUS_FILE, {
          version = VERSION,
          running = true,
          learning_enabled = cfg.learning_enabled,
          hour_slot = hour_key .. ":00-" .. hour_key .. ":59",
          updated_at = os.date("%Y-%m-%d %H:%M:%S"),
          interval = cfg.interval,
          probes = cfg.probes,
          groups = group_stats,
        })
      end
    end

    if #cfg.groups == 0 then
      write_json_atomic(STATUS_FILE, {
        version = VERSION,
        running = true,
        learning_enabled = cfg.learning_enabled,
        hour_slot = hour_key .. ":00-" .. hour_key .. ":59",
        updated_at = os.date("%Y-%m-%d %H:%M:%S"),
        interval = cfg.interval,
        probes = cfg.probes,
        groups = {},
      })
    end

    pcall(sample_connections, cfg)
    round_counter = round_counter + 1
    write_json_atomic(HIST_TMP, history)
    if run_once or (round_counter % FLUSH_EVERY == 0) then
      pcall(cleanup_memory_tables, cfg)
      write_json_atomic(HIST_DISK, history)
      if bw_dirty or run_once then
        write_json_atomic(BW_DISK, bw_data)
        bw_dirty = false
      end
    end

    collectgarbage("collect")
    if run_once then break end

    -- 10 秒心跳休眠：期间持续采样 /connections 与响应重置请求
    local total_sleep = any_error and 10 or cfg.interval
    local slept = 0
    while slept < total_sleep do
      local step = math.min(TICK_SEC, total_sleep - slept)
      os.execute("sleep " .. tostring(step))
      slept = slept + step
      if check_reset_flag() then break end
      pcall(sample_connections, cfg)
    end
  end
end
