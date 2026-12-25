#!/bin/sh
# 本地模拟：mock uci/curl 验证双向切换与保持现状
set -e
TMP=$(mktemp -d); STATE="$TMP/state"; : > "$STATE"
cat > "$TMP/uci" <<'MOCK'
#!/bin/sh
# state file lines: key=value ; list keys space-separated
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
for a in "$@"; do case "$a" in *9090*) [ "$ALIVE1" = 1 ] && echo '{"version":"v1"}' && exit 0 || exit 7;; *9095*) [ "$ALIVE2" = 1 ] && echo '{"version":"v1"}' && exit 0 || exit 7;; esac; done
exit 7
MOCK
chmod +x "$TMP/uci" "$TMP/curl"
export STATE UCI_CMD="$TMP/uci" CURL_CMD="$TMP/curl" SS_WATCH_ONCE=1 SS_NO_RESTART=1 SS_LOG="$TMP/log"
W="$(dirname "$0")/../openwrt/usr/bin/smartselect-backend-watch"
seed() {
cat > "$STATE" <<SEED
enabled=1
backend1_url=http://192.168.1.4:9090
backend1_secret=s1
backend2_url=http://127.0.0.1:9095
backend2_secret=s2
active_backend=$1
api_url=x
groups_openclash=洛杉矶手动 硅谷手动 香港手动 日本手动 三毛手动 良心手动
groups_openbox=洛杉矶-手动 硅谷-手动 日本-手动
SEED
}
# 1: openclash死 openbox活 -> 切openbox 3组
seed openclash; ALIVE1=0 ALIVE2=1 sh "$W"
grep -q '^active_backend=openbox' "$STATE"; grep -q '^api_url=http://127.0.0.1:9095' "$STATE"
grep -q '洛杉矶-手动' "$STATE"; echo "PASS1 switch to openbox"
# 2: 反向
seed openbox; ALIVE1=1 ALIVE2=0 sh "$W"
grep -q '^active_backend=openclash' "$STATE"; grep -q '香港手动' "$STATE"; echo "PASS2 switch to openclash"
# 3: 当前活着保持
seed openbox; ALIVE1=1 ALIVE2=1 sh "$W"
grep -q '^active_backend=openbox' "$STATE"; echo "PASS3 stay when both alive"
# 4: 都死不动
seed openclash; ALIVE1=0 ALIVE2=0 sh "$W"
grep -q '^active_backend=openclash' "$STATE"; echo "PASS4 none alive no-op"
echo ALL_PASS
