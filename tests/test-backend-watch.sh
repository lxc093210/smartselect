#!/bin/sh
# 本地模拟：mock uci/curl/lua 验证双向切换、手动组自动识别、兜底与防抖
# 本地无 lua，fake-lua 用 python3 实现与 smartselect-discover.lua 相同契约；
# 真 lua 脚本在路由器上用真实 /proxies 输出单独验证。
set -e
TMP=$(mktemp -d); STATE="$TMP/state"; : > "$STATE"
cat > "$TMP/uci" <<'MOCK'
#!/bin/sh
cmd="$1"; shift
case "$cmd" in
 -q) cmd="$1"; shift ;;
esac
case "$cmd" in
 get) key="${1#smartselect.global.}"; grep "^$key=" "$STATE" | head -1 | cut -d= -f2- ;;
 set) kv="${1#smartselect.global.}"; k="${kv%%=*}"; grep -v "^$k=" "$STATE" > "$STATE.tmp" || true; mv "$STATE.tmp" "$STATE"; echo "$kv" >> "$STATE" ;;
 delete) k="${1#smartselect.global.}"; grep -v "^$k=" "$STATE" > "$STATE.tmp" || true; mv "$STATE.tmp" "$STATE" ;;
 add_list) kv="${1#smartselect.global.}"; k="${kv%%=*}"; v="${kv#*=}"; cur=$(grep "^$k=" "$STATE" | head -1 | cut -d= -f2-); grep -v "^$k=" "$STATE" > "$STATE.tmp" || true; mv "$STATE.tmp" "$STATE"; echo "$k=$cur $v" >> "$STATE" ;;
 commit) ;;
esac
MOCK
cat > "$TMP/curl" <<'MOCK'
#!/bin/sh
url=""
for a in "$@"; do case "$a" in http*) url="$a" ;; esac; done
case "$url" in
 *9090/version) [ "$ALIVE1" = 1 ] && echo '{"version":"v1"}' && exit 0 || exit 7 ;;
 *9095/version) [ "$ALIVE2" = 1 ] && echo '{"version":"v1"}' && exit 0 || exit 7 ;;
 *9090/proxies) [ "$ALIVE1" = 1 ] && cat "$PROXIES1" && exit 0 || exit 7 ;;
 *9095/proxies) [ "$ALIVE2" = 1 ] && cat "$PROXIES2" && exit 0 || exit 7 ;;
esac
exit 7
MOCK
cat > "$TMP/fake-lua" <<'MOCK'
#!/usr/bin/env python3
import sys, os, json
try:
    obj = json.load(sys.stdin)
    proxies = obj["proxies"]
except Exception:
    sys.exit(1)
blacklist = set(os.environ.get("SS_BLACKLIST", "").split())
groups = [n for n, p in proxies.items()
          if isinstance(p, dict) and p.get("type") == "Selector"
          and "手动" in n and isinstance(p.get("all"), list)
          and len(p["all"]) >= 2 and n not in blacklist]
for n in sorted(groups):
    print(n)
MOCK
chmod +x "$TMP/uci" "$TMP/curl" "$TMP/fake-lua"

# Open-Box /proxies 样例：含用户新建香港手动、总组、自动组、单成员组
cat > "$TMP/proxies2.json" <<'JSON'
{"proxies":{
 "洛杉矶-手动":{"type":"Selector","all":["a","b","c"]},
 "硅谷-手动":{"type":"Selector","all":["a","b"]},
 "日本-手动":{"type":"Selector","all":["a","b"]},
 "香港手动":{"type":"Selector","all":["a","b","c","d"]},
 "所有-手动":{"type":"Selector","all":["a","b","c","d","e"]},
 "自建-手动":{"type":"Selector","all":["a","b","c"]},
 "节点选择":{"type":"Selector","all":["a","b"]},
 "自建-香港自动":{"type":"URLTest","all":["a","b"]},
 "小手动":{"type":"Selector","all":["a"]},
 "01｜香港 SaaS":{"type":"Vless","all":[]}
}}
JSON
# OpenClash /proxies 样例：6 组手动
cat > "$TMP/proxies1.json" <<'JSON'
{"proxies":{
 "洛杉矶手动":{"type":"Selector","all":["a","b"]},
 "硅谷手动":{"type":"Selector","all":["a","b"]},
 "香港手动":{"type":"Selector","all":["a","b"]},
 "日本手动":{"type":"Selector","all":["a","b"]},
 "三毛手动":{"type":"Selector","all":["a","b"]},
 "良心手动":{"type":"Selector","all":["a","b"]},
 "漏网之鱼":{"type":"Selector","all":["a","b"]}
}}
JSON
echo 'not json' > "$TMP/proxies-bad.json"

export STATE UCI_CMD="$TMP/uci" CURL_CMD="$TMP/curl" LUA_CMD="$TMP/fake-lua" \
  SS_WATCH_ONCE=1 SS_NO_RESTART=1 SS_LOG="$TMP/log" \
  SS_CANDIDATE_FILE="$TMP/candidate" \
  PROXIES1="$TMP/proxies1.json" PROXIES2="$TMP/proxies2.json"
W="$(dirname "$0")/../openwrt/usr/bin/smartselect-backend-watch"
seed() { # $1=active $2=groups
cat > "$STATE" <<SEED
enabled=1
backend1_url=http://192.168.1.4:9090
backend1_secret=x
backend2_url=http://127.0.0.1:9095
backend2_secret=x
active_backend=$1
api_url=x
groups=$2
groups_openclash=洛杉矶手动 硅谷手动 香港手动 日本手动 三毛手动 良心手动
groups_openbox=洛杉矶-手动 硅谷-手动 日本-手动
SEED
rm -f "$TMP/candidate"
}
groups_line() { grep '^groups=' "$STATE" | head -1; }

# 1: openclash死 openbox活 -> 切openbox，自动识别含香港手动、排除总组/自动/单成员
seed openclash "洛杉矶手动"; ALIVE1=0 ALIVE2=1 sh "$W"
grep -q '^active_backend=openbox' "$STATE"; grep -q '^api_url=http://127.0.0.1:9095' "$STATE"
groups_line | grep -q '香港手动'; groups_line | grep -q '洛杉矶-手动'
! groups_line | grep -q '所有-手动'; ! groups_line | grep -q '自建-手动'
! groups_line | grep -q '小手动'; ! groups_line | grep -q '香港自动'
echo "PASS1 switch to openbox + auto-discover 香港手动, blacklist ok"
# 2: 反向切 openclash，识别 6 组
seed openbox "洛杉矶-手动"; ALIVE1=1 ALIVE2=0 sh "$W"
grep -q '^active_backend=openclash' "$STATE"
groups_line | grep -q '三毛手动'; groups_line | grep -q '良心手动'
echo "PASS2 switch to openclash + auto-discover 6 groups"
# 3: 当前活着且组一致 -> 不动
seed openbox "日本-手动 洛杉矶-手动 硅谷-手动 香港手动"; ALIVE1=1 ALIVE2=1 sh "$W"
grep -q '^active_backend=openbox' "$STATE"
[ ! -f "$TMP/candidate" ]; echo "PASS3 stay when both alive and groups match"
# 4: 都死不动
seed openclash "洛杉矶手动"; ALIVE1=0 ALIVE2=0 sh "$W"
grep -q '^active_backend=openclash' "$STATE"; echo "PASS4 none alive no-op"
# 5: 同后端新组出现（香港手动）：第一轮待确认不改，第二轮纳入
seed openbox "洛杉矶-手动 硅谷-手动 日本-手动"; ALIVE1=0 ALIVE2=1 sh "$W"
! groups_line | grep -q '香港手动'; [ -f "$TMP/candidate" ]
ALIVE1=0 ALIVE2=1 sh "$W"
groups_line | grep -q '香港手动'; [ ! -f "$TMP/candidate" ]
echo "PASS5 new group auto-added after 2-tick confirm"
# 6: 组消失自动移除（proxies2 去掉香港手动的版本）
python3 -c "
import json; d=json.load(open('$TMP/proxies2.json')); del d['proxies']['香港手动']
json.dump(d, open('$TMP/proxies2-nohk.json','w'), ensure_ascii=False)"
seed openbox "洛杉矶-手动 硅谷-手动 日本-手动 香港手动"
PROXIES2="$TMP/proxies2-nohk.json" ALIVE1=0 ALIVE2=1 sh "$W"
PROXIES2="$TMP/proxies2-nohk.json" ALIVE1=0 ALIVE2=1 sh "$W"
! groups_line | grep -q '香港手动'; groups_line | grep -q '洛杉矶-手动'
echo "PASS6 removed group auto-dropped"
# 7: 同后端识别失败 -> 保持现状不乒乓
seed openbox "洛杉矶-手动 硅谷-手动 日本-手动 香港手动"
PROXIES2="$TMP/proxies-bad.json" ALIVE1=0 ALIVE2=1 sh "$W"
groups_line | grep -q '香港手动'; [ ! -f "$TMP/candidate" ]
echo "PASS7 discover fail keeps current groups"
# 8: 切后端识别失败 -> 写死映射兜底
seed openclash "洛杉矶手动"
PROXIES2="$TMP/proxies-bad.json" ALIVE1=0 ALIVE2=1 sh "$W"
grep -q '^active_backend=openbox' "$STATE"
groups_line | grep -q '洛杉矶-手动'; ! groups_line | grep -q '香港手动'
echo "PASS8 switch with discover fail falls back to static map"
# 9: UCI 黑名单追加生效
seed openbox "洛杉矶-手动 硅谷-手动 日本-手动"
echo "groups_blacklist=香港手动" >> "$STATE"
ALIVE1=0 ALIVE2=1 sh "$W"; ALIVE1=0 ALIVE2=1 sh "$W"
! groups_line | grep -q '香港手动'
echo "PASS9 UCI blacklist addition honored"
# 10: 用户在 LuCI 去掉一个组（groups 已删 + 黑名单已记，UI 保存同步）-> 守护不得加回
seed openclash "洛杉矶手动 硅谷手动 香港手动 日本手动 三毛手动"
echo "groups_blacklist=良心手动" >> "$STATE"
ALIVE1=1 ALIVE2=0 sh "$W"; ALIVE1=1 ALIVE2=0 sh "$W"; ALIVE1=1 ALIVE2=0 sh "$W"
! groups_line | grep -q '良心手动'; groups_line | grep -q '洛杉矶手动'
[ ! -f "$TMP/candidate" ]
echo "PASS10 user-removed group not re-added by auto-discover"
# 11: 用户勾回（黑名单移除）-> 守护重新纳入
seed openclash "洛杉矶手动 硅谷手动 香港手动 日本手动 三毛手动"
ALIVE1=1 ALIVE2=0 sh "$W"; ALIVE1=1 ALIVE2=0 sh "$W"
groups_line | grep -q '良心手动'
echo "PASS11 re-checked group re-added after blacklist removal"
# 12: 切后端识别失败走兜底映射时同样尊重黑名单
seed openclash "洛杉矶手动"
echo "groups_blacklist=香港手动" >> "$STATE"
PROXIES2="$TMP/proxies-bad.json" ALIVE1=0 ALIVE2=1 sh "$W"
grep -q '^active_backend=openbox' "$STATE"
groups_line | grep -q '洛杉矶-手动'; ! groups_line | grep -q '香港手动'
echo "PASS12 fallback static map honors blacklist"
echo ALL_PASS
