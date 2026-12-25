#!/bin/sh
# 本地模拟：学习数据按后端隔离（旧数据归openclash、切换不串、历史不丢、同后端无操作）
set -e
TMP=$(mktemp -d)
export SS_STATE_BASE="$TMP/state" SS_ETC_DIR="$TMP/etc" SS_TMP_DIR="$TMP/tmp" SS_LOG="$TMP/log"
mkdir -p "$SS_ETC_DIR" "$SS_TMP_DIR"
S="$(dirname "$0")/../openwrt/usr/bin/smartselect-state-swap"

# 旧数据（OpenClash 时代积累）+ 运行时状态
echo OC-HISTORY > "$SS_ETC_DIR/smartselect_history.json"
echo OC-HISTORY > "$SS_TMP_DIR/smartselect_history.json"
echo OC-BW > "$SS_ETC_DIR/smartselect_bw.json"
echo OC-STATE > "$SS_ETC_DIR/smartselect_state.json"
echo STATUS > "$SS_TMP_DIR/smartselect_status.json"

# 1: 首次隔离、当前 openbox -> 旧数据存 openclash，canonical 清空新起
sh "$S" openbox
[ "$(cat "$SS_STATE_BASE/openclash/history.json")" = "OC-HISTORY" ]
[ ! -f "$SS_ETC_DIR/smartselect_history.json" ]
[ ! -f "$SS_TMP_DIR/smartselect_status.json" ]
[ "$(cat "$SS_STATE_BASE/current-backend")" = "openbox" ]
echo "PASS1 legacy data archived to openclash, openbox starts clean"

# 2: openbox 跑出自己的数据，切回 openclash -> 不串、OC 数据恢复
echo OB-HISTORY > "$SS_TMP_DIR/smartselect_history.json"
echo OB-HISTORY > "$SS_ETC_DIR/smartselect_history.json"
echo OB-BW > "$SS_TMP_DIR/smartselect_bw.json"
sh "$S" openclash
[ "$(cat "$SS_ETC_DIR/smartselect_history.json")" = "OC-HISTORY" ]
[ "$(cat "$SS_TMP_DIR/smartselect_history.json")" = "OC-HISTORY" ]
[ "$(cat "$SS_STATE_BASE/openbox/history.json")" = "OB-HISTORY" ]
[ "$(cat "$SS_STATE_BASE/openbox/bw.json")" = "OB-BW" ]
echo "PASS2 switch back restores openclash, openbox data kept separate"

# 3: 再切 openbox -> OB 数据恢复，OC 存档仍在（历史不丢）
sh "$S" openbox
[ "$(cat "$SS_ETC_DIR/smartselect_history.json")" = "OB-HISTORY" ]
[ "$(cat "$SS_STATE_BASE/openclash/history.json")" = "OC-HISTORY" ]
echo "PASS3 switch again restores openbox, openclash history preserved"

# 4: 同后端重复调用无操作
echo OB-NEWER > "$SS_ETC_DIR/smartselect_history.json"
sh "$S" openbox
[ "$(cat "$SS_ETC_DIR/smartselect_history.json")" = "OB-NEWER" ]
echo "PASS4 same backend no-op"

# 5: 无 marker 且当前 openclash -> 旧数据原地保留只打标记
TMP2=$(mktemp -d)
SS_STATE_BASE="$TMP2/state" SS_ETC_DIR="$TMP2/etc" SS_TMP_DIR="$TMP2/tmp" sh -c '
  mkdir -p "$SS_ETC_DIR" "$SS_TMP_DIR"
  echo OC-HISTORY > "$SS_ETC_DIR/smartselect_history.json"
  sh "$1" openclash
  [ "$(cat "$SS_ETC_DIR/smartselect_history.json")" = "OC-HISTORY" ]
  [ "$(cat "$SS_STATE_BASE/current-backend")" = "openclash" ]
' _ "$S"
echo "PASS5 legacy on openclash keeps data in place"
echo ALL_PASS
