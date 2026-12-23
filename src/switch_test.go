package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// mockCore 模拟 mihomo 控制器：delay 探针、PUT 切换、connections 踢断。
type mockCore struct {
	mu        sync.Mutex
	now       string
	connNode  string
	delays    map[string]int
	mode      map[string]string // node -> "timeout" | "api"
	failFirst map[string]int    // node -> 前 N 包超时后恢复
	puts      []string
	deletes   int
	probed    map[string]int
}

func newMock(now string) *mockCore {
	return &mockCore{now: now, connNode: now, delays: map[string]int{}, mode: map[string]string{}, failFirst: map[string]int{}, probed: map[string]int{}}
}

func (m *mockCore) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch {
		case r.Method == http.MethodPut:
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.puts = append(m.puts, body.Name)
			m.now = body.Name
			w.WriteHeader(204)
		case r.Method == http.MethodDelete:
			m.deletes++
			w.WriteHeader(204)
		case r.URL.Path == "/connections":
			fmt.Fprintf(w, `{"connections":[{"id":"c1","chains":[%q,"G"]}]}`, m.connNode)
		case strings.HasSuffix(r.URL.Path, "/delay"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			node := parts[len(parts)-2]
			m.probed[node]++
			if m.failFirst[node] > 0 {
				m.failFirst[node]--
				w.WriteHeader(503)
				return
			}
			switch m.mode[node] {
			case "timeout":
				w.WriteHeader(503)
			case "api":
				w.WriteHeader(500)
			default:
				d := m.delays[node]
				if d == 0 {
					d = 100
				}
				fmt.Fprintf(w, `{"delay":%d}`, d)
			}
		default:
			w.Write([]byte(`{}`))
		}
	})
}

func (m *mockCore) proxies(all ...string) map[string]proxyInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(all) == 0 {
		all = []string{"DIRECT", "A", "B", "C"}
	}
	return map[string]proxyInfo{"G": {Now: m.now, All: all}}
}

func (m *mockCore) setNow(n string) { m.mu.Lock(); m.now = n; m.mu.Unlock() }
func (m *mockCore) putList() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.puts...)
}

func testCfg(srv *httptest.Server) Config {
	return Config{APIURL: srv.URL, TimeoutMS: 1000, Probes: 6, SwitchMargin: 8, ConfirmRounds: 2,
		WatchInterval: 60, ScanInterval: 1200, ManualHoldMin: 0, TestURL: "http://x/204", Groups: []string{"G"}}
}

func newTestEngine(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	StateFile = filepath.Join(dir, "state.json")
	LogFile = filepath.Join(dir, "smartselect.log")
	AuditFile = filepath.Join(dir, "audit.log")
	AvoidFile = filepath.Join(dir, "avoid.json")
	HistTmp = filepath.Join(dir, "hist.json")
	HistDisk = filepath.Join(dir, "hist-disk.json")
	BWTmp = filepath.Join(dir, "bw.json")
	BWDisk = filepath.Join(dir, "bw-disk.json")
	return newEngine()
}

func watch(e *Engine, cfg Config, m *mockCore) *GroupStat {
	return e.evaluateGroup(context.Background(), cfg, "G", "12", m.proxies(), map[string]string{})
}
func scan(e *Engine, cfg Config, m *mockCore) *GroupStat {
	return e.scanGroup(context.Background(), cfg, "G", "12", m.proxies(), map[string]string{}, true)
}

func TestNoForcedSwitch(t *testing.T) {
	// DIRECT 不接管
	m := newMock("DIRECT")
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	watch(e, testCfg(srv), m)
	scan(e, testCfg(srv), m)
	if len(m.putList()) != 0 {
		t.Fatal("switched away from DIRECT:", m.putList())
	}
	// 当前节点接口报错：连续多轮也不切换、不计变差
	m2 := newMock("A")
	m2.mode["A"] = "api"
	srv2 := httptest.NewServer(m2.handler())
	defer srv2.Close()
	e2 := newTestEngine(t)
	for i := 0; i < 4; i++ {
		watch(e2, testCfg(srv2), m2)
	}
	if len(m2.putList()) != 0 {
		t.Fatal("switched on API error:", m2.putList())
	}
	if e2.badStreak["G"] != 0 {
		t.Fatal("API error counted as bad streak:", e2.badStreak["G"])
	}
}

func TestAllTimeoutNoSwitch(t *testing.T) {
	m := newMock("A")
	m.mode["A"], m.mode["B"], m.mode["C"] = "timeout", "timeout", "timeout"
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	for i := 0; i < 3; i++ {
		watch(e, testCfg(srv), m)
	}
	if len(m.putList()) != 0 {
		t.Fatal("switched when all timeout:", m.putList())
	}
}

func TestManualHigherScoreNoSwitch(t *testing.T) {
	m := newMock("B")
	m.delays["A"], m.delays["B"], m.delays["C"] = 300, 50, 60
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	watch(e, cfg, m) // 已知当前 B
	m.setNow("A")    // 用户手动切到更慢的 A
	watch(e, cfg, m)
	gs := scan(e, cfg, m)
	scan(e, cfg, m)
	if len(m.putList()) != 0 {
		t.Fatal("manual node switched away for higher score:", m.putList())
	}
	if len(gs.Backups) == 0 || gs.Backups[0] != "B" {
		t.Fatal("backups not saved from scan:", gs.Backups)
	}
}

func TestWatchOnlyProbesCurrent(t *testing.T) {
	m := newMock("A")
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	watch(e, testCfg(srv), m)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.probed["B"] != 0 || m.probed["C"] != 0 || m.probed["A"] == 0 {
		t.Fatal("watch probed non-current nodes:", m.probed)
	}
}

func TestBadStreakSwitchToBackup(t *testing.T) {
	m := newMock("A")
	m.delays["A"], m.delays["B"], m.delays["C"] = 100, 80, 90
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	scan(e, cfg, m) // 备用 B、C
	m.mode["A"] = "timeout"
	watch(e, cfg, m)
	watch(e, cfg, m)
	if len(m.putList()) != 0 {
		t.Fatal("switched before 3 bad rounds:", m.putList())
	}
	watch(e, cfg, m)
	puts := m.putList()
	if len(puts) != 1 || puts[0] != "B" {
		t.Fatal("want switch to backup B, got", puts)
	}
	m.mu.Lock()
	deletes := m.deletes
	m.mu.Unlock()
	if deletes != 1 {
		t.Fatal("old connections not kicked:", deletes)
	}
}

func TestBadTwoThenRecoverNoSwitch(t *testing.T) {
	m := newMock("A")
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	scan(e, cfg, m)
	m.mode["A"] = "timeout"
	watch(e, cfg, m)
	watch(e, cfg, m)
	delete(m.mode, "A") // 恢复，一轮正常清零
	watch(e, cfg, m)
	if e.badStreak["G"] != 0 {
		t.Fatal("streak not cleared on recovery:", e.badStreak["G"])
	}
	m.mode["A"] = "timeout"
	watch(e, cfg, m)
	watch(e, cfg, m)
	if len(m.putList()) != 0 {
		t.Fatal("switched after only 2+2 bad rounds:", m.putList())
	}
}

func TestP90BadSwitch(t *testing.T) {
	m := newMock("A")
	m.delays["A"], m.delays["B"] = 900, 80
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	e.backups["G"] = []string{"B"}
	for i := 0; i < 3; i++ {
		watch(e, cfg, m)
	}
	if puts := m.putList(); len(puts) != 1 || puts[0] != "B" {
		t.Fatal("p90>800 x3 should switch to B, got", puts)
	}
}

func TestBackupFailThenFullScan(t *testing.T) {
	m := newMock("A")
	m.mode["A"], m.mode["B"] = "timeout", "timeout"
	m.delays["C"] = 70
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	e.backups["G"] = []string{"B"}
	for i := 0; i < 3; i++ {
		watch(e, cfg, m)
	}
	if puts := m.putList(); len(puts) != 1 || puts[0] != "C" {
		t.Fatal("backup fail should full-scan and switch to C, got", puts)
	}
}

func TestLockedGroupNeverSwitch(t *testing.T) {
	m := newMock("A")
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	cfg.LockGroups = []string{"G"}
	scan(e, cfg, m)
	m.mode["A"] = "timeout"
	for i := 0; i < 5; i++ {
		watch(e, cfg, m)
	}
	scan(e, cfg, m)
	if len(m.putList()) != 0 {
		t.Fatal("locked group switched:", m.putList())
	}
}

func TestManualStatePersistRestart(t *testing.T) {
	m := newMock("B")
	m.delays["A"], m.delays["B"] = 300, 50
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	watch(e, cfg, m)
	m.setNow("A")
	watch(e, cfg, m) // 手动状态落盘
	// 重启：新引擎读同一 StateFile
	e2 := newEngine()
	if e2.lastKnownNow["G"] != "A" || e2.manual["G"].Node != "A" {
		t.Fatal("manual state not restored:", e2.lastKnownNow, e2.manual)
	}
	scan(e2, cfg, m)
	if len(m.putList()) != 0 {
		t.Fatal("after restart manual node switched for score:", m.putList())
	}
}

func TestConfigParseNewOptions(t *testing.T) {
	dir := t.TempDir()
	UCIPath = filepath.Join(dir, "smartselect")
	content := "config main 'global'\n\toption enabled '1'\n\toption probes '4'\n\toption watch_interval '60'\n\toption scan_interval '1200'\n\toption manual_hold_min '0'\n\tlist groups 'G'\n\tlist lock_groups 'G'\n"
	if err := os.WriteFile(UCIPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := loadUCIConfig()
	if cfg.Probes != 6 || cfg.WatchInterval != 60 || cfg.ScanInterval != 1200 || cfg.ManualHoldMin != 0 {
		t.Fatalf("bad cfg: %+v", cfg)
	}
	if !cfg.isLocked("G") || len(cfg.Groups) != 1 {
		t.Fatalf("lock/groups not parsed: %+v", cfg)
	}
}

func TestContainsName(t *testing.T) {
	if containsName("dial 香港 10 error", "香港 1") || !containsName("dial 香港 1 error", "香港 1") {
		t.Fatal("name match")
	}
	// ipToNode 匹配收紧：1.1.1.1 不误配 11.1.1.10
	if containsName("dial 11.1.1.10:443 timeout", "1.1.1.1") {
		t.Fatal("ip prefix mis-match")
	}
	if !containsName("dial 1.1.1.1:443 timeout", "1.1.1.1") {
		t.Fatal("ip exact match missed")
	}
}

// 1. 无变化不写 state 文件（护闪存）：稳态 noteObserved 不落盘。
func TestNoteObservedNoWriteWhenUnchanged(t *testing.T) {
	e := newTestEngine(t)
	e.noteObserved("G", "A") // 首次：落盘
	if _, err := os.Stat(StateFile); err != nil {
		t.Fatal("first observe should write state:", err)
	}
	if err := os.Remove(StateFile); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if e.noteObserved("G", "A") {
			t.Fatal("unchanged observe reported manual switch")
		}
	}
	if _, err := os.Stat(StateFile); !os.IsNotExist(err) {
		t.Fatal("unchanged observe rewrote state file (flash wear)")
	}
	if !e.noteObserved("G", "B") {
		t.Fatal("changed observe should report manual switch")
	}
	if _, err := os.Stat(StateFile); err != nil {
		t.Fatal("changed observe should write state:", err)
	}
}

// 2. scan 切完同轮 watch 跳过，不误判手动切回。
func TestScanSwitchSameRoundWatchSkipped(t *testing.T) {
	if got := filterWatchDue([]string{"G", "H"}, []string{"G", "H", "I"}); len(got) != 1 || got[0] != "I" {
		t.Fatal("filterWatchDue:", got)
	}
	m := newMock("A")
	m.delays["A"], m.delays["B"], m.delays["C"] = 300, 50, 60
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	cfg.ManualHoldMin = 1
	e.lastKnownNow["G"] = "A"
	e.manual["G"] = manualRec{Node: "A", Since: 1} // 保护期早已过
	for i := 0; i < 4; i++ {                       // 冷启动 confirm 至少 4 轮
		scan(e, cfg, m)
	}
	if puts := m.putList(); len(puts) != 1 || puts[0] != "B" {
		t.Fatal("expired manual should score-switch to B, got", puts)
	}
	// 同轮 watchDue 应被过滤：旧 allProxies.Now=A 不得触发误判
	stale := map[string]proxyInfo{"G": {Now: "A", All: []string{"DIRECT", "A", "B", "C"}}}
	for _, g := range filterWatchDue([]string{"G"}, []string{"G"}) {
		e.evaluateGroup(context.Background(), cfg, g, "12", stale, map[string]string{})
	}
	if rec, ok := e.manual["G"]; ok && rec.Node == "A" {
		t.Fatal("stale watch misjudged as manual switch back to A")
	}
	if e.lastKnownNow["G"] != "B" {
		t.Fatal("lastKnownNow should stay B, got", e.lastKnownNow["G"])
	}
}

// 3a. 当前节点不在上次扫描列表时，状态页首行插入本轮样本。
func TestWatchInsertsCurrentMissingFromPrev(t *testing.T) {
	m := newMock("A")
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	e.lastStats["G"] = &GroupStat{Name: "G", Now: "B", TotalNodes: 3,
		Nodes: []NodeStat{{Name: "B", Score: 90}, {Name: "C", Score: 80}}}
	gs := watch(e, testCfg(srv), m)
	if len(gs.Nodes) != 3 || gs.Nodes[0].Name != "A" {
		t.Fatalf("current missing from prev should be inserted first: %+v", gs.Nodes)
	}
}

// 3b. failover 切换后 Now* 与目标行同步刷新。
func TestFailoverRefreshesNowStat(t *testing.T) {
	m := newMock("A")
	m.delays["A"], m.delays["B"], m.delays["C"] = 100, 80, 90
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	scan(e, cfg, m)
	m.mode["A"] = "timeout"
	var gs *GroupStat
	for i := 0; i < 3; i++ {
		gs = watch(e, cfg, m)
	}
	if gs.Now != "B" || gs.NowLoss == nil || *gs.NowLoss != 0 || gs.NowAvg == nil || *gs.NowAvg != 80 {
		t.Fatalf("now stat not refreshed after failover: now=%s loss=%v avg=%v", gs.Now, gs.NowLoss, gs.NowAvg)
	}
	found := false
	for _, n := range gs.Nodes {
		if n.Name == "B" {
			found = true
			if n.Avg != 80 || gs.NowScore == nil || *gs.NowScore != n.Score {
				t.Fatalf("target row/now_score mismatch: row=%+v now_score=%v", n, gs.NowScore)
			}
		}
	}
	if !found {
		t.Fatal("target row missing in nodes")
	}
}

// 4. manual_hold_min>0：非手动节点可按分优选，切完后仍可继续优选。
func TestManualHoldPositiveScoreSwitchContinues(t *testing.T) {
	m := newMock("A")
	m.delays["A"], m.delays["B"], m.delays["C"] = 300, 50, 60
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	cfg.ManualHoldMin = 30
	e.lastKnownNow["G"] = "A" // 非手动
	for i := 0; i < 4; i++ {
		scan(e, cfg, m)
	}
	if puts := m.putList(); len(puts) != 1 || puts[0] != "B" {
		t.Fatal("non-manual with hold>0 should score-switch to B, got", puts)
	}
	// 切完（manual 已删）后 B 变慢、C 更优：仍应继续按分优选
	m.mu.Lock()
	m.delays["B"], m.delays["C"] = 300, 50
	m.mu.Unlock()
	for i := 0; i < 4; i++ {
		scan(e, cfg, m)
	}
	if puts := m.putList(); len(puts) != 2 || puts[1] != "C" {
		t.Fatal("score switch should continue after first switch, got", puts)
	}
}

// 7. watch 探针不 2 包早停；全组扫描保留 2 包早停。
func TestThoroughProbeNoEarlyStop(t *testing.T) {
	m := newMock("A")
	m.failFirst["A"] = 2 // 前 2 包超时后恢复
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	cfg := testCfg(srv)
	gs := watch(e, cfg, m)
	m.mu.Lock()
	probedA := m.probed["A"]
	m.mu.Unlock()
	if probedA != 6 {
		t.Fatal("watch should probe full 6, got", probedA)
	}
	if gs.NowLoss == nil || *gs.NowLoss != 33 {
		t.Fatalf("2/6 loss should be 33%%, got %v", gs.NowLoss)
	}
	if e.badStreak["G"] != 0 {
		t.Fatal("33%% loss must not count as bad")
	}
	// 扫描：B 前 2 包超时即早停，只测 2 包
	m2 := newMock("A")
	m2.failFirst["B"] = 6
	srv2 := httptest.NewServer(m2.handler())
	defer srv2.Close()
	e2 := newTestEngine(t)
	scan(e2, testCfg(srv2), m2)
	m2.mu.Lock()
	probedB := m2.probed["B"]
	m2.mu.Unlock()
	if probedB != 2 {
		t.Fatal("scan should early-stop at 2 timeouts, got", probedB)
	}
}

// 8. 本地断网保护：多组全丢判定 + suppress 时不计变差不清零。
func TestLocalOutageSuppressBadStreak(t *testing.T) {
	dead := &NodeStat{Name: "A", Loss: 100, OK: 0}
	dead2 := &NodeStat{Name: "B", Loss: 100, OK: 0}
	alive := &NodeStat{Name: "C", Loss: 0, OK: 6}
	if !isLocalOutage([]*NodeStat{dead, dead2}) {
		t.Fatal("2 groups 100% loss should be outage")
	}
	if isLocalOutage([]*NodeStat{dead}) || isLocalOutage([]*NodeStat{dead, alive}) {
		t.Fatal("single group / partial loss is not outage")
	}
	m := newMock("A")
	m.mode["A"] = "timeout"
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	e := newTestEngine(t)
	e.badStreak["G"] = 2
	gs := e.evaluateGroupOpts(context.Background(), testCfg(srv), "G", "12",
		m.proxies(), map[string]string{}, watchOpts{suppressBad: true})
	if e.badStreak["G"] != 2 {
		t.Fatal("outage round must not increment or clear streak:", e.badStreak["G"])
	}
	if len(m.putList()) != 0 || !strings.Contains(gs.Action, "本地断网") {
		t.Fatal("outage round should not switch, action:", gs.Action)
	}
}
