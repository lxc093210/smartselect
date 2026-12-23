package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	Version          = "3.3.1-go"
	EMAAlpha         = 0.25
	MaxHistWeight    = 0.30
	FlushEvery       = 10
	FunnelThreshold  = 10
	FunnelTopLive    = 10
	FunnelTopHist    = 4
	ProbeConcurrency = 8

	DeadWindow       = 900 // 15m
	DeadMinHosts     = 2
	DeadMinEvents    = 3
	CooldownResetSec = 7200 // 2h
	CooldownDedupSec = 600  // 10m
	SwitchHoldSec    = 360  // 6m
	BWDecaySec       = 43200
	BWMinMbps        = 0.5
	BWUnknownPen     = -3.5
	HistPrior        = 75.0
	HistPriorWeight  = 10.0
	BWLogInterval    = 600
	SiteBaselineMax  = 500
	BadLossPct       = 50
	BadP90MS         = 800
	BadStreakLimit   = 3
	BackupCount      = 3
)

// 可变路径：单测可指向临时目录，避免写路由器路径。
var (
	UCIPath     = "/etc/config/smartselect"
	StatusFile  = "/tmp/smartselect_status.json"
	GroupsFile  = "/tmp/smartselect_groups.json"
	LogFile     = "/tmp/smartselect.log"
	AuditFile   = "/etc/smartselect_audit.log"
	StateFile   = "/etc/smartselect_state.json"
	HistTmp     = "/tmp/smartselect_history.json"
	HistDisk    = "/etc/smartselect_history.json"
	BWTmp       = "/tmp/smartselect_bw.json"
	BWDisk      = "/etc/smartselect_bw.json"
	ResetFlag   = "/tmp/smartselect_reset_learning"
	ReprobeFlag = "/tmp/smartselect_reprobe"
	AvoidFile   = "/tmp/smartselect_avoid.json"
)

var cooldownTiers = []int64{600, 1800, 3600}

var groupTypes = map[string]bool{
	"Selector": true, "URLTest": true, "Fallback": true,
	"LoadBalance": true, "Relay": true, "Smart": true,
}

var twoLevelTLDs = map[string]bool{
	"co.uk": true, "org.uk": true, "com.cn": true, "net.cn": true,
	"com.hk": true, "com.tw": true, "co.jp": true, "com.sg": true,
	"com.au": true, "co.kr": true,
}

type Config struct {
	Enabled         bool
	LearningEnabled bool
	APIURL          string
	APISecret       string
	TestURL         string
	Interval        int
	Probes          int
	TimeoutMS       int
	SwitchMargin    float64
	ConfirmRounds   int
	WatchInterval   int
	ScanInterval    int
	ManualHoldMin   int
	Groups          []string
	LockGroups      []string
}

func (c Config) hasGroup(group string) bool {
	for _, g := range c.Groups {
		if g == group {
			return true
		}
	}
	return false
}

func (c Config) isLocked(group string) bool {
	for _, g := range c.LockGroups {
		if g == group {
			return true
		}
	}
	return false
}

type HistRec struct {
	EMA     float64 `json:"ema"`
	Samples int     `json:"samples"`
	TS      int64   `json:"ts"`
}

type BWRec struct {
	Mbps    float64 `json:"mbps"`
	TS      int64   `json:"ts"`
	Samples int     `json:"samples,omitempty"`
}

type BWStore struct {
	Nodes map[string]*BWRec `json:"nodes"`
}

type NodeStat struct {
	Name        string   `json:"name"`
	Loss        int      `json:"loss"`
	Avg         int      `json:"avg"`
	Jitter      int      `json:"jitter"`
	P90         int      `json:"p90,omitempty"`
	LiveScore   float64  `json:"live_score"`
	HistScore   float64  `json:"hist_score"`
	HistSamples int      `json:"hist_samples"`
	Score       float64  `json:"score"`
	OK          int      `json:"ok"`
	Total       int      `json:"total"`
	APIError    bool     `json:"api_error,omitempty"`
	Cooldown    string   `json:"cooldown,omitempty"`
	BWMbps      *float64 `json:"bw_mbps,omitempty"`
	BWBonus     *float64 `json:"bw_bonus,omitempty"`
}

type GroupStat struct {
	Name        string     `json:"name"`
	Error       string     `json:"error,omitempty"`
	Now         string     `json:"now"`
	NowLoss     *int       `json:"now_loss,omitempty"`
	NowAvg      *int       `json:"now_avg,omitempty"`
	NowScore    *float64   `json:"now_score,omitempty"`
	Best        string     `json:"best,omitempty"`
	Backups     []string   `json:"backups,omitempty"`
	BadStreak   int        `json:"bad_streak,omitempty"`
	Manual      bool       `json:"manual,omitempty"`
	Locked      bool       `json:"locked,omitempty"`
	Action      string     `json:"action,omitempty"`
	FunnelMode  bool       `json:"funnel_mode"`
	TotalNodes  int        `json:"total_nodes"`
	AliveNodes  int        `json:"alive_nodes"`
	ProbedNodes int        `json:"probed_nodes"`
	Nodes       []NodeStat `json:"nodes"`
}

type StatusOutput struct {
	Version         string       `json:"version"`
	Running         bool         `json:"running"`
	LearningEnabled bool         `json:"learning_enabled"`
	HourSlot        string       `json:"hour_slot,omitempty"`
	UpdatedAt       string       `json:"updated_at"`
	Interval        int          `json:"interval,omitempty"`
	WatchInterval   int          `json:"watch_interval,omitempty"`
	ScanInterval    int          `json:"scan_interval,omitempty"`
	Probes          int          `json:"probes,omitempty"`
	Groups          []*GroupStat `json:"groups"`
}

type DiscoveredGroup struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Count     int    `json:"count"`
	LeafCount int    `json:"leaf_count"`
	Now       string `json:"now"`
}

type GroupsOutput struct {
	UpdatedAt string            `json:"updated_at"`
	Groups    []DiscoveredGroup `json:"groups"`
}

type deadEvent struct {
	TS   int64
	Site string
}

type strikeRec struct {
	Count  int
	LastTS int64
}

type baselineRec struct {
	Best    int64
	Samples int
	LastTS  int64
}

type connTrackRec struct {
	Node          string
	Host          string
	FirstSeen     int64
	LastSeen      int64
	LastDL        int64
	LastUL        int64
	SeenCount     int
	First1MBAt    int64
	DeadReported  bool
	ActiveDLStart int64
	ActiveDLBytes int64
}

type bwWindowRec struct {
	Start int64
	Last  int64
	Bytes int64
	Sites map[string]bool
}

type pendingRec struct {
	Candidate string
	Count     int
}

type manualRec struct {
	Node  string `json:"node"`
	Since int64  `json:"since"`
}

// persistedState 手动状态与 lastKnownNow 落盘，重启后仍有效。
type persistedState struct {
	LastKnownNow map[string]string    `json:"last_known_now"`
	Manual       map[string]manualRec `json:"manual"`
}

type Engine struct {
	httpClient *http.Client

	mu              sync.Mutex
	cfg             Config
	history         map[string]map[string]*HistRec
	bwData          BWStore
	bwDirty         bool
	bwLastLog       map[string]int64
	bwHighStreak    map[string]int
	bwWindow        map[string]*bwWindowRec
	ipToNode        map[string]string
	cooldownUntil   map[string]int64
	cooldownNote    map[string]string
	cooldownStrikes map[string]*strikeRec
	cooldownDedup   map[string]int64
	siteSlowNodes   map[string]map[string]int64
	deadEvents      map[string][]deadEvent
	connTrack       map[string]*connTrackRec
	siteBaseline    map[string]*baselineRec
	lastStats       map[string]*GroupStat
	pendingSwitch   map[string]*pendingRec
	lastKnownNow    map[string]string
	manual          map[string]manualRec
	badStreak       map[string]int
	backups         map[string][]string
	lastScanAt      map[string]int64
	lastWatchAt     map[string]int64
	switchHoldUntil map[string]int64
	nodeErrTimes    map[string][]int64
	slowEvents      map[string][]deadEvent
	lastFastTrig    map[string]int64
	logLines        []string
	roundCounter    int

	fastTrigger chan string
}

func newEngine() *Engine {
	tr := &http.Transport{
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   4 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	e := &Engine{
		httpClient:      &http.Client{Transport: tr},
		history:         make(map[string]map[string]*HistRec),
		bwData:          BWStore{Nodes: make(map[string]*BWRec)},
		bwLastLog:       make(map[string]int64),
		bwHighStreak:    make(map[string]int),
		bwWindow:        make(map[string]*bwWindowRec),
		ipToNode:        make(map[string]string),
		cooldownUntil:   make(map[string]int64),
		cooldownNote:    make(map[string]string),
		cooldownStrikes: make(map[string]*strikeRec),
		cooldownDedup:   make(map[string]int64),
		siteSlowNodes:   make(map[string]map[string]int64),
		deadEvents:      make(map[string][]deadEvent),
		connTrack:       make(map[string]*connTrackRec),
		siteBaseline:    make(map[string]*baselineRec),
		lastStats:       make(map[string]*GroupStat),
		pendingSwitch:   make(map[string]*pendingRec),
		lastKnownNow:    make(map[string]string),
		manual:          make(map[string]manualRec),
		badStreak:       make(map[string]int),
		backups:         make(map[string][]string),
		lastScanAt:      make(map[string]int64),
		lastWatchAt:     make(map[string]int64),
		switchHoldUntil: make(map[string]int64),
		nodeErrTimes:    make(map[string][]int64),
		slowEvents:      make(map[string][]deadEvent),
		lastFastTrig:    make(map[string]int64),
		fastTrigger:     make(chan string, 16),
	}
	e.loadLogs()
	e.loadHistory()
	e.loadBW()
	e.loadState()
	return e
}

func round1(v float64) float64 {
	return math.Floor(v*10+0.5) / 10
}

func normalizeSite(host string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return ""
	}
	if strings.Contains(h, ":") || net.ParseIP(h) != nil {
		return h
	}
	parts := strings.Split(h, ".")
	n := len(parts)
	if n <= 2 {
		return h
	}
	last2 := parts[n-2] + "." + parts[n-1]
	if twoLevelTLDs[last2] && n >= 3 {
		return parts[n-3] + "." + last2
	}
	return last2
}

func writeJSONAtomic(path string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func (e *Engine) loadLogs() {
	b, err := os.ReadFile(LogFile)
	if err != nil {
		return
	}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			e.logLines = append(e.logLines, l)
		}
	}
	if len(e.logLines) > 100 {
		e.logLines = e.logLines[len(e.logLines)-100:]
	}
}

func (e *Engine) logMsg(msg string) {
	line := time.Now().Format("2006-01-02 15:04:05 ") + msg
	e.mu.Lock()
	e.logLines = append(e.logLines, line)
	if len(e.logLines) > 100 {
		e.logLines = e.logLines[len(e.logLines)-100:]
	}
	out := strings.Join(e.logLines, "\n") + "\n"
	e.mu.Unlock()
	_ = os.WriteFile(LogFile, []byte(out), 0644)
	if isAuditEvent(msg) {
		auditAppend(line)
	}
}

// isAuditEvent 关键决策事件进审计日志；[带宽] 等高频流水不进。
func isAuditEvent(msg string) bool {
	if strings.HasPrefix(msg, "[带宽]") {
		return false
	}
	for _, kw := range []string{" -> ", "urgent", "踢断", "[闭环]", "全组超时", "接口异常", "手动切换", "手动保护", "临时避让", "切换失败", "报错", "立即复测", "启动", "退出", "变差", "锁定", "备用"} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

var auditMu sync.Mutex

// auditAppend 低频追加；超 2000 行截断保留最新 1500 行。
func auditAppend(line string) {
	auditMu.Lock()
	defer auditMu.Unlock()
	f, err := os.OpenFile(AuditFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Close()
	b, err := os.ReadFile(AuditFile)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > 2000 {
		_ = os.WriteFile(AuditFile, []byte(strings.Join(lines[len(lines)-1500:], "\n")+"\n"), 0644)
	}
}

func (e *Engine) loadHistory() {
	for _, p := range []string{HistTmp, HistDisk} {
		b, err := os.ReadFile(p)
		if err != nil || len(b) == 0 {
			continue
		}
		var h map[string]map[string]*HistRec
		if json.Unmarshal(b, &h) == nil && h != nil {
			e.history = h
			return
		}
	}
}

func (e *Engine) loadBW() {
	for _, p := range []string{BWTmp, BWDisk} {
		b, err := os.ReadFile(p)
		if err != nil || len(b) == 0 {
			continue
		}
		var store BWStore
		if json.Unmarshal(b, &store) == nil && store.Nodes != nil {
			e.bwData = store
			return
		}
	}
}

func (e *Engine) loadState() {
	b, err := os.ReadFile(StateFile)
	if err != nil || len(b) == 0 {
		return
	}
	var st persistedState
	if json.Unmarshal(b, &st) != nil {
		return
	}
	if st.LastKnownNow != nil {
		e.lastKnownNow = st.LastKnownNow
	}
	if st.Manual != nil {
		e.manual = st.Manual
	}
}

// saveStateLocked 调用方须持有 e.mu；只写手动状态与 lastKnownNow，不含密钥。
func (e *Engine) saveStateLocked() {
	st := persistedState{
		LastKnownNow: make(map[string]string, len(e.lastKnownNow)),
		Manual:       make(map[string]manualRec, len(e.manual)),
	}
	for k, v := range e.lastKnownNow {
		st.LastKnownNow[k] = v
	}
	for k, v := range e.manual {
		st.Manual[k] = v
	}
	writeJSONAtomic(StateFile, st)
}

func unquoteUCI(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		return s[1 : len(s)-1]
	}
	return s
}

func loadUCIConfig() Config {
	cfg := Config{
		Enabled:         false,
		LearningEnabled: true,
		APIURL:          "http://192.168.1.4:9090",
		TestURL:         "https://cp.cloudflare.com/generate_204",
		Interval:        120,
		Probes:          6,
		TimeoutMS:       3500,
		SwitchMargin:    8,
		ConfirmRounds:   2,
		WatchInterval:   60,
		ScanInterval:    1200,
		ManualHoldMin:   0,
	}
	f, err := os.Open(UCIPath)
	if err != nil {
		return cfg
	}
	defer f.Close()

	inGlobal := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "config ") {
			fields := strings.Fields(line)
			inGlobal = (len(fields) >= 3 && unquoteUCI(fields[2]) == "global")
			continue
		}
		if !inGlobal {
			continue
		}
		var kind, key, val string
		if strings.HasPrefix(line, "option ") {
			kind = "option"
			rest := strings.TrimSpace(strings.TrimPrefix(line, "option "))
			sp := strings.IndexAny(rest, " \t")
			if sp <= 0 {
				continue
			}
			key = strings.TrimSpace(rest[:sp])
			val = unquoteUCI(rest[sp:])
		} else if strings.HasPrefix(line, "list ") {
			kind = "list"
			rest := strings.TrimSpace(strings.TrimPrefix(line, "list "))
			sp := strings.IndexAny(rest, " \t")
			if sp <= 0 {
				continue
			}
			key = strings.TrimSpace(rest[:sp])
			val = unquoteUCI(rest[sp:])
		} else {
			continue
		}

		if kind == "list" && key == "groups" {
			if val != "" {
				cfg.Groups = append(cfg.Groups, val)
			}
			continue
		}
		if kind == "list" && key == "lock_groups" {
			if val != "" {
				cfg.LockGroups = append(cfg.LockGroups, val)
			}
			continue
		}
		switch key {
		case "enabled":
			cfg.Enabled = (val == "1")
		case "learning_enabled":
			cfg.LearningEnabled = (val == "1")
		case "api_url":
			if val != "" {
				cfg.APIURL = strings.TrimRight(val, "/")
			}
		case "api_secret":
			cfg.APISecret = val
		case "test_url":
			if val != "" {
				cfg.TestURL = val
			}
		case "interval":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.Interval = n
			}
		case "probes":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.Probes = n
			}
		case "timeout":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.TimeoutMS = n
			}
		case "switch_margin":
			if n, err := strconv.ParseFloat(val, 64); err == nil {
				cfg.SwitchMargin = n
			}
		case "confirm_rounds":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.ConfirmRounds = n
			}
		case "watch_interval":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.WatchInterval = n
			}
		case "scan_interval":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.ScanInterval = n
			}
		case "manual_hold_min":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.ManualHoldMin = n
			}
		case "lock_groups":
			if val != "" {
				cfg.LockGroups = append(cfg.LockGroups, val)
			}
		case "groups":
			if len(cfg.Groups) == 0 && val != "" {
				cfg.Groups = append(cfg.Groups, strings.Fields(val)...)
			}
		}
	}

	if cfg.Interval < 15 {
		cfg.Interval = 15
	}
	if cfg.Probes < 6 {
		cfg.Probes = 6
	}
	if cfg.Probes > 8 {
		cfg.Probes = 8
	}
	if cfg.TimeoutMS < 1000 {
		cfg.TimeoutMS = 1000
	}
	if cfg.ConfirmRounds < 1 {
		cfg.ConfirmRounds = 1
	}
	if cfg.WatchInterval < 15 {
		cfg.WatchInterval = 15
	}
	if cfg.ScanInterval < cfg.WatchInterval {
		cfg.ScanInterval = cfg.WatchInterval
	}
	if cfg.ManualHoldMin < 0 {
		cfg.ManualHoldMin = 0
	}
	// interval 为旧配置兼容：未设 watch_interval 时由 interval 兜底已在默认值处理，
	// 主循环只用 watch/scan。
	return cfg
}

func (e *Engine) httpGetJSON(ctx context.Context, rawURL, secret string, timeout time.Duration, dst any) (int, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return resp.StatusCode, err
	}
	if dst != nil && len(body) > 0 {
		if err := json.Unmarshal(body, dst); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (e *Engine) httpPutJSONRetry(ctx context.Context, rawURL, secret string, payload any) int {
	b, _ := json.Marshal(payload)
	code := 0
	for attempt := 0; attempt < 2; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		req, err := http.NewRequestWithContext(cctx, http.MethodPut, rawURL, bytes.NewReader(b))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			if secret != "" {
				req.Header.Set("Authorization", "Bearer "+secret)
			}
			resp, derr := e.httpClient.Do(req)
			if derr == nil {
				code = resp.StatusCode
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}
		cancel()
		if code == 204 || code == 200 {
			return code
		}
		if attempt == 0 {
			time.Sleep(2 * time.Second)
		}
	}
	return code
}

type proxyInfo struct {
	Type string   `json:"type"`
	Now  string   `json:"now"`
	All  []string `json:"all"`
}

func (e *Engine) discoverSelectorGroups(ctx context.Context, cfg Config) map[string]proxyInfo {
	var resp struct {
		Proxies map[string]proxyInfo `json:"proxies"`
	}
	if _, err := e.httpGetJSON(ctx, cfg.APIURL+"/proxies", cfg.APISecret, 6*time.Second, &resp); err != nil || resp.Proxies == nil {
		return nil
	}
	var list []DiscoveredGroup
	for name, info := range resp.Proxies {
		if info.Type == "Selector" && name != "GLOBAL" {
			leafCnt, groupCnt := 0, 0
			for _, m := range info.All {
				if m != "DIRECT" && m != "REJECT" {
					if mi, ok := resp.Proxies[m]; ok && groupTypes[mi.Type] {
						groupCnt++
					} else {
						leafCnt++
					}
				}
			}
			if leafCnt > 0 && groupCnt == 0 {
				list = append(list, DiscoveredGroup{
					Name:      name,
					Kind:      "node_group",
					Count:     len(info.All),
					LeafCount: leafCnt,
					Now:       info.Now,
				})
			}
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	writeJSONAtomic(GroupsFile, GroupsOutput{
		UpdatedAt: time.Now().Format("2006-01-02 15:04:05"),
		Groups:    list,
	})
	return resp.Proxies
}

func (e *Engine) buildProviderMap(ctx context.Context, cfg Config) map[string]string {
	m := make(map[string]string)
	var resp struct {
		Providers map[string]struct {
			VehicleType string `json:"vehicleType"`
			Proxies     []struct {
				Name string `json:"name"`
			} `json:"proxies"`
		} `json:"providers"`
	}
	if _, err := e.httpGetJSON(ctx, cfg.APIURL+"/providers/proxies", cfg.APISecret, 6*time.Second, &resp); err != nil {
		return m
	}
	for pName, prov := range resp.Providers {
		if prov.VehicleType != "Compatible" {
			for _, n := range prov.Proxies {
				if n.Name != "" {
					m[n.Name] = pName
				}
			}
		}
	}
	return m
}

func getSecondaryTestURL(cfg Config) string {
	if strings.Contains(strings.ToLower(cfg.TestURL), "gstatic") {
		return "https://cp.cloudflare.com/generate_204"
	}
	return "https://www.gstatic.com/generate_204"
}

func buildProbeEndpoint(cfg Config, nodeName string, provMap map[string]string, testURL string) string {
	encNode := url.PathEscape(nodeName)
	encURL := url.QueryEscape(testURL)
	if prov, ok := provMap[nodeName]; ok && prov != "" {
		return fmt.Sprintf("%s/providers/proxies/%s/%s/healthcheck?timeout=%d&url=%s",
			cfg.APIURL, url.PathEscape(prov), encNode, cfg.TimeoutMS, encURL)
	}
	return fmt.Sprintf("%s/proxies/%s/delay?timeout=%d&url=%s",
		cfg.APIURL, encNode, cfg.TimeoutMS, encURL)
}

func calcSeriesJitter(arr []int) int {
	n := len(arr)
	if n < 2 {
		return 0
	}
	minV, maxV := arr[0], arr[0]
	for _, v := range arr[1:] {
		if v < minV {
			minV = v
		}
		if v > maxV {
			maxV = v
		}
	}
	if n >= 3 && arr[0] == maxV {
		restMax := arr[1]
		for _, v := range arr[1:] {
			if v > restMax {
				restMax = v
			}
		}
		return restMax - minV
	}
	return maxV - minV
}

func histShrink(ema float64, samples int) float64 {
	return round1((ema*float64(samples) + HistPrior*HistPriorWeight) / (float64(samples) + HistPriorWeight))
}

func (e *Engine) updateAndBlendLocked(nodeName string, liveScore float64, hourKey string, learningEnabled bool) (float64, float64, int) {
	slot, ok := e.history[hourKey]
	if !ok {
		slot = make(map[string]*HistRec)
		e.history[hourKey] = slot
	}
	now := time.Now().Unix()
	rec := slot[nodeName]
	var newEMA float64
	var newSamples int
	if rec == nil {
		// 跨小时继承：以最近其它时段 EMA 为先验，样本减半封顶，避免每小时冷启动。
		var seed *HistRec
		for hk, sl := range e.history {
			if hk == hourKey {
				continue
			}
			if r := sl[nodeName]; r != nil && (seed == nil || r.TS > seed.TS) {
				seed = r
			}
		}
		if seed != nil && (now-seed.TS) < 7*86400 {
			prevSamples := seed.Samples / 2
			if prevSamples > 20 {
				prevSamples = 20
			}
			newEMA = seed.EMA*0.75 + liveScore*0.25
			newSamples = prevSamples + 1
		} else {
			newEMA = liveScore
			newSamples = 1
		}
	} else {
		prevEMA := rec.EMA
		prevSamples := rec.Samples
		dt := now - rec.TS
		if dt > 86400 {
			prevSamples = prevSamples / 2
			prevEMA = prevEMA + (liveScore-prevEMA)*0.5
		}
		// EMA 时间衰减：半衰期约 15 分钟，间隔越久新样本权重越大，坏样本不毒整小时。
		alpha := 1.0 - math.Pow(0.5, float64(dt)/900.0)
		if alpha < 0.15 {
			alpha = 0.15
		}
		if alpha > 0.65 {
			alpha = 0.65
		}
		newEMA = prevEMA*(1.0-alpha) + liveScore*alpha
		newSamples = prevSamples + 1
		if newSamples > 9999 {
			newSamples = 9999
		}
	}
	newEMA = round1(newEMA)
	slot[nodeName] = &HistRec{EMA: newEMA, Samples: newSamples, TS: now}
	shrunk := histShrink(newEMA, newSamples)
	if !learningEnabled {
		return liveScore, shrunk, newSamples
	}
	w := math.Min(float64(newSamples)/20.0, MaxHistWeight)
	final := round1(liveScore*(1.0-w) + shrunk*w)
	return final, shrunk, newSamples
}

func (e *Engine) cooldownPenaltyLocked(node string) (float64, string) {
	if until, ok := e.cooldownUntil[node]; ok && time.Now().Unix() < until {
		note := e.cooldownNote[node]
		if note == "" {
			note = "冷却中"
		}
		return 10.0, note
	}
	return 0, ""
}

func bwAdjustment(mbps float64, age int64, has bool) float64 {
	if !has || mbps <= 0 {
		return BWUnknownPen
	}
	adj := math.Log2(mbps/5.0) * 2.0
	if adj < -8 {
		adj = -8
	}
	if adj > 4 {
		adj = 4
	}
	// 样本越旧越向未知惩罚回归，旧高值不能长期冒充当前吞吐。
	if age > 0 {
		frac := float64(age) / float64(BWDecaySec)
		if frac > 1 {
			frac = 1
		}
		adj = adj*(1-frac) + BWUnknownPen*frac
	}
	return round1(adj)
}

func (e *Engine) bwBonusLocked(node string) (float64, *float64) {
	rec, ok := e.bwData.Nodes[node]
	if !ok || rec == nil || rec.Mbps <= 0 {
		return BWUnknownPen, nil
	}
	mbps := rec.Mbps
	age := time.Now().Unix() - rec.TS
	if age >= BWDecaySec {
		return BWUnknownPen, nil
	}
	return bwAdjustment(mbps, age, true), &mbps
}

func p90Of(arr []int) int {
	if len(arr) == 0 {
		return 0
	}
	cp := append([]int(nil), arr...)
	sort.Ints(cp)
	idx := int(math.Ceil(float64(len(cp))*0.9)) - 1
	if idx < 0 {
		idx = 0
	}
	return cp[idx]
}

func endpointScore(delays []int, timeouts int) (float64, bool) {
	total := len(delays) + timeouts
	if total == 0 || len(delays) == 0 {
		return 0, false
	}
	lossPct := float64(timeouts) * 100.0 / float64(total)
	p90 := p90Of(delays)
	var delayPen float64
	if p90 <= 120 {
		delayPen = float64(p90) / 12.0
	} else {
		delayPen = 10.0 + float64(p90-120)/6.0
	}
	if delayPen > 35 {
		delayPen = 35
	}
	jitterPen := math.Min(float64(calcSeriesJitter(delays))/6.0, 15.0)
	score := 100.0 - lossPct*0.45 - delayPen - jitterPen
	if score < 0 {
		score = 0
	}
	return round1(score), true
}

// probeNode 全组扫描用：连续 2 包超时且无成功样本即早停，省流量。
func (e *Engine) probeNode(ctx context.Context, cfg Config, nodeName, hourKey string, provMap map[string]string) NodeStat {
	return e.probeNodeMode(ctx, cfg, nodeName, hourKey, provMap, false)
}

// probeNodeThorough watch 盯当前节点 / 复测备用用：不 2 包早停，
// 至少连续 4 包全超时（或完整跑完）再判，避免瞬断把丢包放大成 100% 变差。
func (e *Engine) probeNodeThorough(ctx context.Context, cfg Config, nodeName, hourKey string, provMap map[string]string) NodeStat {
	return e.probeNodeMode(ctx, cfg, nodeName, hourKey, provMap, true)
}

func (e *Engine) probeNodeMode(ctx context.Context, cfg Config, nodeName, hourKey string, provMap map[string]string, thorough bool) NodeStat {
	ep1 := buildProbeEndpoint(cfg, nodeName, provMap, cfg.TestURL)
	ep2 := buildProbeEndpoint(cfg, nodeName, provMap, getSecondaryTestURL(cfg))
	reqTimeout := time.Duration(cfg.TimeoutMS)*time.Millisecond + 2*time.Second

	probes := cfg.Probes
	if probes < 6 {
		probes = 6
	}
	if probes > 8 {
		probes = 8
	}
	var delays []int
	var bySrc [2][]int
	var timeoutBySrc [2]int
	failStreak, apiErrCnt, timeoutCnt := 0, 0, 0

probeLoop:
	for i := 0; i < probes; i++ {
		srcIdx := i % 2
		ep := ep1
		if srcIdx == 1 {
			ep = ep2
		}
		var res struct {
			Delay int `json:"delay"`
		}
		code, err := e.httpGetJSON(ctx, ep, cfg.APISecret, reqTimeout, &res)
		if err == nil && res.Delay > 0 {
			delays = append(delays, res.Delay)
			bySrc[srcIdx] = append(bySrc[srcIdx], res.Delay)
			failStreak = 0
		} else if code == 504 || code == 408 || code == 503 {
			timeoutCnt++
			timeoutBySrc[srcIdx]++
			failStreak++
			earlyStop := 2
			if thorough {
				earlyStop = 4
			}
			if len(delays) == 0 && failStreak >= earlyStop {
				break
			}
		} else {
			apiErrCnt++
			if apiErrCnt >= 2 && len(delays) == 0 {
				break
			}
		}
		if i < probes-1 {
			select {
			case <-ctx.Done():
				break probeLoop
			case <-time.After(120 * time.Millisecond):
			}
		}
	}

	okCnt := len(delays)
	validCnt := okCnt + timeoutCnt

	e.mu.Lock()
	defer e.mu.Unlock()

	if validCnt == 0 {
		var hScore float64
		var hSamples int
		if slot, ok := e.history[hourKey]; ok {
			if rec, ok2 := slot[nodeName]; ok2 {
				hScore = rec.EMA
				hSamples = rec.Samples
			}
		}
		return NodeStat{
			Name: nodeName, Loss: 100, HistScore: hScore, HistSamples: hSamples,
			Total: probes, APIError: true,
		}
	}

	lossPct := int(math.Floor(float64(validCnt-okCnt)*100.0/float64(validCnt) + 0.5))
	avg, jitter, p90 := 0, 0, 0
	liveScore := 0.0
	if okCnt > 0 {
		sum := 0
		for _, d := range delays {
			sum += d
		}
		avg = int(math.Floor(float64(sum)/float64(okCnt) + 0.5))
		p90 = p90Of(delays)
		j1 := calcSeriesJitter(bySrc[0])
		j2 := calcSeriesJitter(bySrc[1])
		jitter = j1
		if j2 > jitter {
			jitter = j2
		}
		s0, ok0 := endpointScore(bySrc[0], timeoutBySrc[0])
		s1, ok1 := endpointScore(bySrc[1], timeoutBySrc[1])
		switch {
		case ok0 && ok1:
			// 双端点取低者为主、高者为辅，避免单端点尖峰把 live 打到 0。
			liveScore = math.Min(s0, s1)*0.7 + math.Max(s0, s1)*0.3
		case ok0:
			liveScore = math.Max(0, s0-15)
		case ok1:
			liveScore = math.Max(0, s1-15)
		}
		liveScore = round1(liveScore)
	}

	finalScore, histEMA, histSamples := e.updateAndBlendLocked(nodeName, liveScore, hourKey, cfg.LearningEnabled)
	if okCnt == 0 {
		finalScore = 0
	}
	cdPen, cdNote := e.cooldownPenaltyLocked(nodeName)
	bwAdd, bwMbps := e.bwBonusLocked(nodeName)
	if cdPen > 0 && bwAdd > 0 {
		bwAdd = 0
	}
	if okCnt > 0 {
		finalScore = round1(math.Max(0, finalScore-cdPen+bwAdd))
	}

	var bwBonusPtr *float64
	if bwAdd != 0 {
		v := bwAdd
		bwBonusPtr = &v
	}

	return NodeStat{
		Name: nodeName, Loss: lossPct, Avg: avg, Jitter: jitter, P90: p90,
		LiveScore: liveScore, HistScore: histEMA, HistSamples: histSamples,
		Score: finalScore, OK: okCnt, Total: probes,
		Cooldown: cdNote, BWMbps: bwMbps, BWBonus: bwBonusPtr,
	}
}

func (e *Engine) probeNodesConcurrent(ctx context.Context, cfg Config, nodes []string, hourKey string, provMap map[string]string) []NodeStat {
	results := make([]NodeStat, len(nodes))
	if len(nodes) == 0 {
		return results
	}
	sem := make(chan struct{}, ProbeConcurrency)
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, node string) {
			defer wg.Done()
			defer func() { <-sem }()
			results[idx] = e.probeNode(ctx, cfg, node, hourKey, provMap)
		}(i, n)
	}
	wg.Wait()
	return results
}

func (e *Engine) selectFunnelCandidates(ctx context.Context, cfg Config, groupName string, validNodes []string, current, hourKey string) ([]string, int) {
	validSet := make(map[string]bool, len(validNodes))
	for _, n := range validNodes {
		validSet[n] = true
	}

	screenTimeout := cfg.TimeoutMS
	if screenTimeout > 2500 {
		screenTimeout = 2500
	}
	screenURL := fmt.Sprintf("%s/group/%s/delay?timeout=%d&url=%s",
		cfg.APIURL, url.PathEscape(groupName), screenTimeout, url.QueryEscape(cfg.TestURL))

	var res map[string]int
	_, _ = e.httpGetJSON(ctx, screenURL, cfg.APISecret, time.Duration(screenTimeout)*time.Millisecond+5*time.Second, &res)

	type livePair struct {
		name  string
		delay int
	}
	var liveRanked []livePair
	aliveCnt := 0
	for n, d := range res {
		if validSet[n] && d > 0 {
			aliveCnt++
			liveRanked = append(liveRanked, livePair{n, d})
		}
	}
	sort.Slice(liveRanked, func(i, j int) bool { return liveRanked[i].delay < liveRanked[j].delay })

	var chosen []string
	seen := make(map[string]bool)
	addCand := func(n string) {
		if n != "" && validSet[n] && !seen[n] {
			seen[n] = true
			chosen = append(chosen, n)
		}
	}

	addCand(current)
	for i := 0; i < len(liveRanked) && i < FunnelTopLive; i++ {
		addCand(liveRanked[i].name)
	}

	if cfg.LearningEnabled {
		type histPair struct {
			name string
			ema  float64
		}
		var histRanked []histPair
		e.mu.Lock()
		if slot, ok := e.history[hourKey]; ok {
			for _, n := range validNodes {
				if rec, ok2 := slot[n]; ok2 && rec.EMA > 0 {
					histRanked = append(histRanked, histPair{n, rec.EMA})
				}
			}
		}
		roundCnt := e.roundCounter
		e.mu.Unlock()

		sort.Slice(histRanked, func(i, j int) bool { return histRanked[i].ema > histRanked[j].ema })
		for i := 0; i < len(histRanked) && i < FunnelTopHist; i++ {
			addCand(histRanked[i].name)
		}

		// 轮换探索 2 个节点
		if len(validNodes) > 0 {
			offset := (roundCnt * 2) % len(validNodes)
			added := 0
			for i := 0; i < len(validNodes) && added < 2; i++ {
				cand := validNodes[(offset+i)%len(validNodes)]
				if !seen[cand] {
					addCand(cand)
					added++
				}
			}
		}
	}

	if len(chosen) == 0 {
		for i := 0; i < len(validNodes) && i < FunnelTopLive; i++ {
			addCand(validNodes[i])
		}
	}
	return chosen, aliveCnt
}

func loadAvoidMap() map[string]int64 {
	out := make(map[string]int64)
	b, err := os.ReadFile(AvoidFile)
	if err != nil {
		return out
	}
	var raw map[string]int64
	if json.Unmarshal(b, &raw) != nil {
		return out
	}
	now := time.Now().Unix()
	for n, until := range raw {
		if until > now {
			out[n] = until
		}
	}
	return out
}

func (e *Engine) kickOldConnections(ctx context.Context, cfg Config, groupName, oldNode string) int {
	var snap struct {
		Connections []struct {
			ID     string   `json:"id"`
			Chains []string `json:"chains"`
		} `json:"connections"`
	}
	code, err := e.httpGetJSON(ctx, cfg.APIURL+"/connections", cfg.APISecret, 5*time.Second, &snap)
	if err != nil || code != 200 {
		return 0
	}
	kicked := 0
	for _, c := range snap.Connections {
		if c.ID == "" || len(c.Chains) == 0 || c.Chains[0] != oldNode {
			continue
		}
		inGroup := false
		for _, ch := range c.Chains {
			if ch == groupName {
				inGroup = true
				break
			}
		}
		if !inGroup {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		req, rerr := http.NewRequestWithContext(cctx, http.MethodDelete, cfg.APIURL+"/connections/"+url.PathEscape(c.ID), nil)
		if rerr == nil {
			if cfg.APISecret != "" {
				req.Header.Set("Authorization", "Bearer "+cfg.APISecret)
			}
			resp, derr := e.httpClient.Do(req)
			if derr == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 || resp.StatusCode == 204 {
					kicked++
				}
			}
		}
		cancel()
	}
	return kicked
}

func statDetail(st *NodeStat) string {
	if st == nil {
		return "无样本"
	}
	bw := "未知"
	if st.BWMbps != nil {
		bw = fmt.Sprintf("%.1fMbps", *st.BWMbps)
	}
	return fmt.Sprintf("loss=%d%% avg=%d p90=%d jitter=%d live=%.1f hist=%.1f samples=%d bw=%s score=%.1f", st.Loss, st.Avg, st.P90, st.Jitter, st.LiveScore, st.HistScore, st.HistSamples, bw, st.Score)
}

// isBadStat 变差定义：丢包 >=50% 或 p90 > 800ms。接口报错不算变差。
func isBadStat(st *NodeStat) bool {
	if st == nil || st.APIError {
		return false
	}
	return st.Loss >= BadLossPct || st.P90 > BadP90MS
}

// isUsableStat 可作备用的正常节点：有成功样本、未变差、非接口报错。
func isUsableStat(st *NodeStat) bool {
	return st != nil && !st.APIError && st.OK > 0 && !isBadStat(st)
}

func (e *Engine) fetchGroup(ctx context.Context, cfg Config, groupName string, allProxies map[string]proxyInfo) (proxyInfo, bool) {
	ginfo, ok := allProxies[groupName]
	if ok && len(ginfo.All) > 0 {
		return ginfo, true
	}
	if _, err := e.httpGetJSON(ctx, cfg.APIURL+"/proxies/"+url.PathEscape(groupName), cfg.APISecret, 5*time.Second, &ginfo); err != nil || len(ginfo.All) == 0 {
		return proxyInfo{}, false
	}
	return ginfo, true
}

// noteObserved 记录本轮看到的当前节点；与上次已知不同即视为手动切换。
// 返回是否刚检测到手动切换。仅状态真有变化时才落盘，稳态 0 写盘护闪存。
func (e *Engine) noteObserved(groupName, current string) bool {
	now := time.Now().Unix()
	e.mu.Lock()
	prev, has := e.lastKnownNow[groupName]
	changed := has && prev != "" && current != "" && current != prev
	if changed {
		e.manual[groupName] = manualRec{Node: current, Since: now}
		e.badStreak[groupName] = 0
		delete(e.pendingSwitch, groupName)
	}
	if current != "" {
		e.lastKnownNow[groupName] = current
	}
	if changed || !has || prev != current {
		e.saveStateLocked()
	}
	e.mu.Unlock()
	if changed {
		e.logMsg(fmt.Sprintf("[%s] 检测到手动切换至 %s，手动优先：不因分数高切走，连续 %d 轮变差才换", groupName, current, BadStreakLimit))
	}
	return changed
}

func (e *Engine) groupMeta(groupName string) (backups []string, streak int, manual bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	backups = append([]string(nil), e.backups[groupName]...)
	_, manual = e.manual[groupName]
	return backups, e.badStreak[groupName], manual
}

func (e *Engine) finishGroupStat(gs *GroupStat, cfg Config) *GroupStat {
	backups, streak, manual := e.groupMeta(gs.Name)
	gs.Backups = backups
	gs.BadStreak = streak
	gs.Manual = manual
	gs.Locked = cfg.isLocked(gs.Name)
	if gs.Best == "" && len(backups) > 0 {
		gs.Best = backups[0]
	}
	if gs.Nodes == nil {
		gs.Nodes = []NodeStat{}
	}
	e.mu.Lock()
	e.lastStats[gs.Name] = gs
	e.mu.Unlock()
	return gs
}

// deprioritizeAvoidCooldown 临时避让/冷却中的节点不作首选：排到后面，
// 只有没有其他可用候选时才会轮到它们。
func (e *Engine) deprioritizeAvoidCooldown(candidates []string, avoidMap map[string]int64) []string {
	now := time.Now().Unix()
	e.mu.Lock()
	cooling := make(map[string]bool)
	for _, n := range candidates {
		if until, ok := e.cooldownUntil[n]; ok && until > now {
			cooling[n] = true
		}
	}
	e.mu.Unlock()
	var first, rest []string
	for _, n := range candidates {
		if _, av := avoidMap[n]; av || cooling[n] {
			rest = append(rest, n)
		} else {
			first = append(first, n)
		}
	}
	return append(first, rest...)
}

// doSwitch 执行切换并写清日志：从哪个切到哪个、原因、切换前数据。
func (e *Engine) doSwitch(ctx context.Context, cfg Config, groupName, oldNode, target, reason string, curStat, targetStat *NodeStat, kick bool) bool {
	code := e.httpPutJSONRetry(ctx, cfg.APIURL+"/proxies/"+url.PathEscape(groupName), cfg.APISecret, map[string]string{"name": target})
	if code != 204 && code != 200 {
		e.logMsg(fmt.Sprintf("[%s] 切换失败 HTTP %d（%s -> %s 未执行，原因：%s | 切换前 %s）", groupName, code, oldNode, target, reason, statDetail(curStat)))
		return false
	}
	e.logMsg(fmt.Sprintf("[%s] %s -> %s（原因：%s | 切换前 %s | 目标 %s）", groupName, oldNode, target, reason, statDetail(curStat), statDetail(targetStat)))
	if kick {
		if kicked := e.kickOldConnections(ctx, cfg, groupName, oldNode); kicked > 0 {
			e.logMsg(fmt.Sprintf("[%s] 踢断旧节点 %s 的卡死连接 %d 条", groupName, oldNode, kicked))
		}
	}
	e.mu.Lock()
	e.lastKnownNow[groupName] = target
	delete(e.manual, groupName)
	e.badStreak[groupName] = 0
	delete(e.pendingSwitch, groupName)
	e.switchHoldUntil[groupName] = time.Now().Unix() + SwitchHoldSec
	var kept []string
	for _, b := range e.backups[groupName] {
		if b != target {
			kept = append(kept, b)
		}
	}
	e.backups[groupName] = kept
	e.saveStateLocked()
	e.mu.Unlock()
	return true
}

// attemptFailover 连续变差达阈值后才调用：按备用顺序复测，切第一个正常的；
// 备用都不行立即全组扫描；全部超时/无可用则保持不动。
func (e *Engine) attemptFailover(ctx context.Context, cfg Config, groupName, hourKey, current string, curStat *NodeStat, allProxies map[string]proxyInfo, provMap map[string]string) (string, string, *NodeStat) {
	reason := fmt.Sprintf("当前节点连续 %d 轮变差（丢包>=%d%% 或 p90>%dms）", BadStreakLimit, BadLossPct, BadP90MS)
	avoidMap := loadAvoidMap()
	e.mu.Lock()
	candidates := append([]string(nil), e.backups[groupName]...)
	e.mu.Unlock()
	var filtered []string
	for _, c := range candidates {
		if c != "" && c != current {
			filtered = append(filtered, c)
		}
	}
	filtered = e.deprioritizeAvoidCooldown(filtered, avoidMap)
	tried := make(map[string]bool)
	for _, cand := range filtered {
		tried[cand] = true
		st := e.probeNodeThorough(ctx, cfg, cand, hourKey, provMap)
		if isUsableStat(&st) {
			if e.doSwitch(ctx, cfg, groupName, current, cand, reason+"，备用复测正常", curStat, &st, true) {
				return cand, "已切换至备用 " + cand, &st
			}
			return current, "切换失败，保持当前", nil
		}
		e.logMsg(fmt.Sprintf("[%s] 备用 %s 复测不正常（%s），试下一个", groupName, cand, statDetail(&st)))
	}
	// 备用都不行（或还没有备用）：立即全组扫描，用扫描结果选第一个正常节点。
	scan := e.scanGroup(ctx, cfg, groupName, hourKey, allProxies, provMap, false)
	if scan != nil && scan.Now != current {
		// scanGroup 在 allowScoreSwitch=false 时不会自行切换，此处仅防御。
		var tgt *NodeStat
		for i := range scan.Nodes {
			if scan.Nodes[i].Name == scan.Now {
				tgt = &scan.Nodes[i]
			}
		}
		return scan.Now, scan.Action, tgt
	}
	if scan != nil {
		byName := make(map[string]*NodeStat)
		for i := range scan.Nodes {
			byName[scan.Nodes[i].Name] = &scan.Nodes[i]
		}
		for _, cand := range scan.Backups {
			if cand == current || tried[cand] {
				continue
			}
			st := byName[cand]
			if isUsableStat(st) {
				if e.doSwitch(ctx, cfg, groupName, current, cand, reason+"，备用全失效后全组扫描选中", curStat, st, true) {
					return cand, "已切换至 " + cand, st
				}
				return current, "切换失败，保持当前", nil
			}
		}
	}
	// 无可用节点（含全组超时）：保持不动，变差计数清零，
	// 避免每轮 watch 都全组扫描；再连续变差满阈值才重试。
	e.mu.Lock()
	e.badStreak[groupName] = 0
	e.mu.Unlock()
	e.logMsg(fmt.Sprintf("[%s] %s，但无可用备用（含全组超时），保持 %s 不动 | 切换前 %s", groupName, reason, current, statDetail(curStat)))
	return current, "连续变差但无可用备用，保持当前", nil
}

// watchOpts watch 轮选项：preCur 为本轮已预探的当前节点样本（本地断网判定
// 先探一遍时复用，避免重复测）；suppressBad 为疑似本地断网时不计变差。
type watchOpts struct {
	preCur      *NodeStat
	suppressBad bool
}

// isLocalOutage watch 轮 >=2 组同时 100% 丢包，视作疑似本地断网。
func isLocalOutage(stats []*NodeStat) bool {
	if len(stats) < 2 {
		return false
	}
	for _, st := range stats {
		if st == nil || st.APIError || st.OK > 0 || st.Loss < 100 {
			return false
		}
	}
	return true
}

// filterWatchDue 本轮已全组扫描的组跳过 watch：scan 若已切换，旧 allProxies
// 里的 Now 还是旧节点，紧接着 watch 会误判“用户手动切回”并白测一遍。
func filterWatchDue(scanDue, watchDue []string) []string {
	scanned := make(map[string]bool, len(scanDue))
	for _, g := range scanDue {
		scanned[g] = true
	}
	var out []string
	for _, g := range watchDue {
		if !scanned[g] {
			out = append(out, g)
		}
	}
	return out
}

// evaluateGroup 平时 watch 轮：只测当前节点。少测、少切、手动优先。
// 内核报错快速复测也走这里，同一套判断，不绕过连续变差阈值。
func (e *Engine) evaluateGroup(ctx context.Context, cfg Config, groupName, hourKey string, allProxies map[string]proxyInfo, provMap map[string]string) *GroupStat {
	return e.evaluateGroupOpts(ctx, cfg, groupName, hourKey, allProxies, provMap, watchOpts{})
}

func (e *Engine) evaluateGroupOpts(ctx context.Context, cfg Config, groupName, hourKey string, allProxies map[string]proxyInfo, provMap map[string]string, opts watchOpts) *GroupStat {
	ginfo, ok := e.fetchGroup(ctx, cfg, groupName, allProxies)
	if !ok {
		return &GroupStat{Name: groupName, Error: "无法读取分组（请确认 OpenClash 已启动且分组名存在）", Nodes: []NodeStat{}}
	}
	current := ginfo.Now
	e.noteObserved(groupName, current)
	var validNodes []string
	for _, n := range ginfo.All {
		if n != "DIRECT" && n != "REJECT" {
			validNodes = append(validNodes, n)
		}
	}
	locked := cfg.isLocked(groupName)
	if current == "DIRECT" || current == "REJECT" {
		e.mu.Lock()
		e.badStreak[groupName] = 0
		delete(e.pendingSwitch, groupName)
		e.mu.Unlock()
		return e.finishGroupStat(&GroupStat{Name: groupName, Now: current, Action: "手动直连/拒绝，不接管", TotalNodes: len(validNodes), Nodes: []NodeStat{}}, cfg)
	}
	inGroup := false
	for _, n := range validNodes {
		if n == current {
			inGroup = true
		}
	}
	if !inGroup {
		return e.finishGroupStat(&GroupStat{Name: groupName, Now: current, Action: "当前指向非本组节点，只监测不切换", TotalNodes: len(validNodes), Nodes: []NodeStat{}}, cfg)
	}

	var cur NodeStat
	if opts.preCur != nil && opts.preCur.Name == current {
		cur = *opts.preCur
	} else {
		cur = e.probeNodeThorough(ctx, cfg, current, hourKey, provMap)
	}
	e.mu.Lock()
	e.lastWatchAt[groupName] = time.Now().Unix()
	e.mu.Unlock()

	action := "保持当前"
	nowNode := current
	nowStat := &cur
	var targetStat *NodeStat
	if cur.APIError {
		// 接口报错不计入变差，也不清零已有计数，本轮不切换、不踢连接。
		action = "当前节点接口异常，本轮不切换"
		e.mu.Lock()
		delete(e.pendingSwitch, groupName)
		e.mu.Unlock()
	} else if isBadStat(&cur) && opts.suppressBad {
		// 疑似本地断网：不计变差、不清零，避免断网恢复后误切。
		action = "疑似本地断网，本轮不计变差"
		e.logMsg(fmt.Sprintf("[%s] 当前节点 %s 丢包 %d%%，但多组同时全丢，疑似本地断网，本轮不计变差", groupName, current, cur.Loss))
	} else if isBadStat(&cur) {
		e.mu.Lock()
		e.badStreak[groupName]++
		streak := e.badStreak[groupName]
		e.mu.Unlock()
		if locked {
			action = fmt.Sprintf("锁定组只监测不切换（变差 %d/%d）", streak, BadStreakLimit)
		} else if streak >= BadStreakLimit {
			nowNode, action, targetStat = e.attemptFailover(ctx, cfg, groupName, hourKey, current, &cur, allProxies, provMap)
			if nowNode != current && targetStat != nil {
				nowStat = targetStat
			}
		} else {
			action = fmt.Sprintf("当前节点变差 %d/%d，继续观察", streak, BadStreakLimit)
			e.logMsg(fmt.Sprintf("[%s] 当前节点 %s 变差 %d/%d（%s）", groupName, current, streak, BadStreakLimit, statDetail(&cur)))
		}
	} else {
		e.mu.Lock()
		e.badStreak[groupName] = 0
		e.mu.Unlock()
		if locked {
			action = "锁定组只监测不切换"
		}
	}

	// 状态页节点列表沿用最近一次全组扫描，只更新当前节点一行；
	// 当前节点不在上次列表（漏斗外手动选的）时把本轮样本插到首位，
	// failover 切换后同步刷新目标行。
	nodes := []NodeStat{cur}
	total, alive, probed := len(validNodes), 0, 1
	funnel := false
	e.mu.Lock()
	if prev := e.lastStats[groupName]; prev != nil && len(prev.Nodes) > 1 {
		nodes = append([]NodeStat(nil), prev.Nodes...)
		total, alive, probed, funnel = prev.TotalNodes, prev.AliveNodes, prev.ProbedNodes, prev.FunnelMode
		foundCur := false
		for i := range nodes {
			if nodes[i].Name == current {
				nodes[i] = cur
				foundCur = true
			}
		}
		if !foundCur {
			nodes = append([]NodeStat{cur}, nodes...)
		}
	}
	e.mu.Unlock()
	if targetStat != nil && nowNode != current {
		foundTgt := false
		for i := range nodes {
			if nodes[i].Name == targetStat.Name {
				nodes[i] = *targetStat
				foundTgt = true
			}
		}
		if !foundTgt {
			nodes = append([]NodeStat{*targetStat}, nodes...)
		}
	}

	gs := &GroupStat{Name: groupName, Now: nowNode, Action: action, FunnelMode: funnel, TotalNodes: total, AliveNodes: alive, ProbedNodes: probed, Nodes: nodes}
	if nowStat != nil {
		l, a, sc := nowStat.Loss, nowStat.Avg, nowStat.Score
		gs.NowLoss, gs.NowAvg, gs.NowScore = &l, &a, &sc
	}
	return e.finishGroupStat(gs, cfg)
}

// scanGroup 全组扫描：更新可用前 3 名备用。默认不因分数切换；
// 仅 manual_hold_min>0 且保护期已过/非手动节点时，才允许按分差+confirm_rounds 切。
// allowScoreSwitch=false 用于 failover 内部扫描，杜绝 urgent/confirm 绕过规则。
func (e *Engine) scanGroup(ctx context.Context, cfg Config, groupName, hourKey string, allProxies map[string]proxyInfo, provMap map[string]string, allowScoreSwitch bool) *GroupStat {
	ginfo, ok := e.fetchGroup(ctx, cfg, groupName, allProxies)
	if !ok {
		return &GroupStat{Name: groupName, Error: "无法读取分组（请确认 OpenClash 已启动且分组名存在）", Nodes: []NodeStat{}}
	}
	current := ginfo.Now
	e.noteObserved(groupName, current)
	var validNodes []string
	for _, n := range ginfo.All {
		if n != "DIRECT" && n != "REJECT" {
			validNodes = append(validNodes, n)
		}
	}
	locked := cfg.isLocked(groupName)
	if current == "DIRECT" || current == "REJECT" {
		return e.finishGroupStat(&GroupStat{Name: groupName, Now: current, Action: "手动直连/拒绝，不接管", TotalNodes: len(validNodes), Nodes: []NodeStat{}}, cfg)
	}

	probeList := validNodes
	funnelMode := false
	aliveNodes := len(validNodes)
	if len(validNodes) > FunnelThreshold {
		funnelMode = true
		probeList, aliveNodes = e.selectFunnelCandidates(ctx, cfg, groupName, validNodes, current, hourKey)
	}
	e.mu.Lock()
	histSnap := make(map[string]*HistRec)
	if slot, ok := e.history[hourKey]; ok {
		for _, n := range probeList {
			if rec, ok2 := slot[n]; ok2 && rec != nil {
				cp := *rec
				histSnap[n] = &cp
			}
		}
	}
	e.mu.Unlock()

	results := e.probeNodesConcurrent(ctx, cfg, probeList, hourKey, provMap)
	sort.Slice(results, func(i, j int) bool {
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		return results[i].Avg < results[j].Avg
	})
	avoidMap := loadAvoidMap()
	aliveCnt := 0
	for i := range results {
		if !results[i].APIError && results[i].OK > 0 {
			aliveCnt++
		}
		if _, av := avoidMap[results[i].Name]; av {
			results[i].Cooldown = "临时避让中"
		}
	}
	allDead := len(results) >= 2 && aliveCnt == 0
	if allDead {
		e.mu.Lock()
		if slot, ok := e.history[hourKey]; ok {
			for _, n := range probeList {
				if old, has := histSnap[n]; has {
					slot[n] = old
				} else {
					delete(slot, n)
				}
			}
		}
		e.mu.Unlock()
	}
	var curStat, bestStat *NodeStat
	allAPIError := len(results) > 0
	for i := range results {
		st := &results[i]
		if !st.APIError {
			allAPIError = false
		}
		if st.Name == current {
			curStat = st
		}
		if st.Name != current && isUsableStat(st) && bestStat == nil {
			if _, av := avoidMap[st.Name]; !av {
				bestStat = st
			}
		}
	}

	e.mu.Lock()
	e.lastScanAt[groupName] = time.Now().Unix()
	e.lastWatchAt[groupName] = time.Now().Unix()
	if !allDead && !allAPIError {
		e.backups[groupName] = e.rankBackupsLocked(results, current, avoidMap)
	}
	backups := append([]string(nil), e.backups[groupName]...)
	manual, isManual := e.manual[groupName]
	e.mu.Unlock()

	action := "扫描完成，保持当前"
	nowNode := current
	// manual_hold_min=0：手动优先，绝不按分切；>0 且非手动/手动记录已失效/
	// 保护期已过时，允许按分差+confirm 优选（切完删手动记录后仍可继续优选）。
	manualExpired := isManual && manual.Node == current &&
		time.Now().Unix()-manual.Since >= int64(cfg.ManualHoldMin)*60
	allowScore := allowScoreSwitch && cfg.ManualHoldMin > 0 &&
		(!isManual || manual.Node != current || manualExpired)
	switch {
	case locked:
		action = "锁定组只监测不切换（备用已更新）"
	case allDead:
		action = "全组超时，疑似本地网络波动，保持不动"
		auditAppend(time.Now().Format("2006-01-02 15:04:05 ") + "[" + groupName + "] " + action)
	case allAPIError:
		action = "接口异常，本轮跳过（不写历史分）"
		auditAppend(time.Now().Format("2006-01-02 15:04:05 ") + "[" + groupName + "] " + action)
	case curStat != nil && curStat.APIError:
		action = "当前节点接口异常，本轮不切换"
	case allowScore && bestStat != nil && curStat != nil && !isBadStat(curStat):
		// 手动保护期已过：才允许分数切换，且仍要过分差+连续确认。
		effMargin := cfg.SwitchMargin
		effConfirm := cfg.ConfirmRounds
		if bestStat.HistSamples < 20 || curStat.HistSamples < 20 {
			if effMargin < 12 {
				effMargin = 12
			}
			if effConfirm < 4 {
				effConfirm = 4
			}
		}
		if bestStat.Score-curStat.Score >= effMargin {
			e.mu.Lock()
			p := e.pendingSwitch[groupName]
			if p != nil && p.Candidate == bestStat.Name {
				p.Count++
			} else {
				p = &pendingRec{Candidate: bestStat.Name, Count: 1}
				e.pendingSwitch[groupName] = p
			}
			cnt := p.Count
			e.mu.Unlock()
			if cnt >= effConfirm {
				reason := fmt.Sprintf("手动保护时长 %d 分钟已启用且保护期已过/非手动节点，连续 %d 次扫描综合分领先 %.1f 分", cfg.ManualHoldMin, cnt, bestStat.Score-curStat.Score)
				if e.doSwitch(ctx, cfg, groupName, current, bestStat.Name, reason, curStat, bestStat, false) {
					nowNode = bestStat.Name
					action = "已热切换至 " + bestStat.Name
					curStat = bestStat
				} else {
					action = "切换失败，保持当前"
				}
			} else {
				action = fmt.Sprintf("分数优选观察中 (%d/%d): 候选 %s", cnt, effConfirm, bestStat.Name)
			}
		} else {
			e.mu.Lock()
			delete(e.pendingSwitch, groupName)
			e.mu.Unlock()
		}
	case isManual && manual.Node == current:
		switch {
		case cfg.ManualHoldMin == 0:
			action = "手动优先保持当前（直到节点失效）"
		case manualExpired:
			action = "手动保护期已过，保持当前（无更优候选）"
		default:
			action = "手动保护中，保持当前"
		}
	}
	_ = backups

	gs := &GroupStat{Name: groupName, Now: nowNode, Action: action, FunnelMode: funnelMode, TotalNodes: len(validNodes), AliveNodes: aliveNodes, ProbedNodes: len(probeList), Nodes: results}
	if curStat != nil {
		l, a, s := curStat.Loss, curStat.Avg, curStat.Score
		gs.NowLoss, gs.NowAvg, gs.NowScore = &l, &a, &s
	}
	if bestStat != nil {
		gs.Best = bestStat.Name
	}
	return e.finishGroupStat(gs, cfg)
}

// rankBackupsLocked 与 rankBackups 相同逻辑，调用方已持有 e.mu 时用。
func (e *Engine) rankBackupsLocked(results []NodeStat, current string, avoidMap map[string]int64) []string {
	now := time.Now().Unix()
	penalized := func(n string) bool {
		if _, av := avoidMap[n]; av {
			return true
		}
		until, ok := e.cooldownUntil[n]
		return ok && until > now
	}
	var usable []*NodeStat
	for i := range results {
		st := &results[i]
		if st.Name != current && isUsableStat(st) {
			usable = append(usable, st)
		}
	}
	sort.SliceStable(usable, func(i, j int) bool {
		pi, pj := penalized(usable[i].Name), penalized(usable[j].Name)
		if pi != pj {
			return !pi
		}
		return usable[i].Score > usable[j].Score
	})
	var names []string
	for _, st := range usable {
		names = append(names, st.Name)
		if len(names) >= BackupCount {
			break
		}
	}
	return names
}

func (e *Engine) applyCooldownLocked(node, site, reason string) string {
	now := time.Now().Unix()
	key := node + "\x01" + site
	if ts, ok := e.cooldownDedup[key]; ok && (now-ts) < CooldownDedupSec {
		return ""
	}
	if slow, ok := e.siteSlowNodes[site]; ok {
		for n, t := range slow {
			if n != node && (now-t) < 1800 {
				return fmt.Sprintf("[闭环] %s 在 %s 异常，但同站其他节点也异常，免除扣分", node, site)
			}
		}
	}
	cnt := 1
	if st, ok := e.cooldownStrikes[node]; ok && (now-st.LastTS) < CooldownResetSec {
		cnt = st.Count + 1
		if cnt > len(cooldownTiers) {
			cnt = len(cooldownTiers)
		}
	}
	e.cooldownStrikes[node] = &strikeRec{Count: cnt, LastTS: now}
	dur := cooldownTiers[cnt-1]
	mins := dur / 60

	e.cooldownDedup[key] = now
	if e.siteSlowNodes[site] == nil {
		e.siteSlowNodes[site] = make(map[string]int64)
	}
	e.siteSlowNodes[site][node] = now
	e.cooldownUntil[node] = now + dur
	e.cooldownNote[node] = fmt.Sprintf("%s/%dm", reason, mins)
	return fmt.Sprintf("[闭环] %s 冷却扣10分/%d分钟（第%d级 | %s @ %s）", node, mins, cnt, reason, site)
}

func (e *Engine) recordDeadEventLocked(node, site string, now int64) string {
	evs := e.deadEvents[node]
	var kept []deadEvent
	hosts := make(map[string]bool)
	for _, ev := range evs {
		if (now - ev.TS) < DeadWindow {
			kept = append(kept, ev)
			hosts[ev.Site] = true
		}
	}
	kept = append(kept, deadEvent{TS: now, Site: site})
	hosts[site] = true
	e.deadEvents[node] = kept

	if len(hosts) >= DeadMinHosts || len(kept) >= DeadMinEvents {
		delete(e.deadEvents, node)
		return e.applyCooldownLocked(node, site, fmt.Sprintf("死连接 %d站/%d次", len(hosts), len(kept)))
	}
	return ""
}

type wsConnPayload struct {
	Connections []struct {
		ID       string   `json:"id"`
		Upload   int64    `json:"upload"`
		Download int64    `json:"download"`
		Chains   []string `json:"chains"`
		Metadata struct {
			Host          string `json:"host"`
			SniffHost     string `json:"sniffHost"`
			DestinationIP string `json:"destinationIP"`
		} `json:"metadata"`
	} `json:"connections"`
}

func (e *Engine) processConnectionsSnapshot(msg []byte) {
	var snap wsConnPayload
	if err := json.Unmarshal(msg, &snap); err != nil {
		return
	}
	now := time.Now().Unix()
	seen := make(map[string]bool, len(snap.Connections))
	type deltaAgg struct {
		bytes int64
		maxDT int64
		sites map[string]bool
	}
	nodeDelta := make(map[string]*deltaAgg)
	var logsToEmit []string

	e.mu.Lock()
	for _, c := range snap.Connections {
		if c.ID == "" || len(c.Chains) == 0 {
			continue
		}
		node := c.Chains[0]
		if node == "" || node == "DIRECT" || node == "REJECT" {
			continue
		}
		if c.Metadata.DestinationIP != "" {
			e.ipToNode[c.Metadata.DestinationIP] = node
		}
		host := c.Metadata.Host
		if host == "" {
			host = c.Metadata.SniffHost
		}
		seen[c.ID] = true
		tr := e.connTrack[c.ID]
		if tr == nil {
			tr = &connTrackRec{
				Node: node, Host: host, FirstSeen: now, LastSeen: now,
				LastDL: c.Download, LastUL: c.Upload, SeenCount: 1,
			}
			e.connTrack[c.ID] = tr
		} else {
			dt := now - tr.LastSeen
			dDL := c.Download - tr.LastDL
			if dt >= 1 && dt <= 10 && dDL > 0 {
				agg := nodeDelta[node]
				if agg == nil {
					nodeDelta[node] = &deltaAgg{bytes: dDL, maxDT: dt, sites: map[string]bool{}}
					agg = nodeDelta[node]
				} else {
					agg.bytes += dDL
					if dt > agg.maxDT {
						agg.maxDT = dt
					}
				}
				// 只有占到 64KB/s 以上的连接才算“这个网站也慢”的证据
				if st := normalizeSite(tr.Host); st != "" && dDL/dt >= 65536 {
					agg.sites[st] = true
				}
			}
			// 1 秒级连续活跃下载窗口：每秒增量 >= 4KB 视为活跃传输，闲置立即清零，彻底免误伤长连接
			if dt >= 1 && dt <= 10 && dDL >= 4096 {
				if tr.ActiveDLStart == 0 {
					tr.ActiveDLStart = tr.LastSeen
					tr.ActiveDLBytes = 0
				}
				tr.ActiveDLBytes += dDL
			} else if dt >= 1 {
				tr.ActiveDLStart = 0
				tr.ActiveDLBytes = 0
			}
			tr.LastSeen = now
			tr.LastDL = c.Download
			tr.LastUL = c.Upload
			tr.SeenCount++
			if tr.Host == "" && host != "" {
				tr.Host = host
			}
		}

		site := normalizeSite(tr.Host)
		if !tr.DeadReported && site != "" && tr.SeenCount >= 3 && tr.LastUL > 0 && tr.LastDL == 0 && (now-tr.FirstSeen) >= 15 {
			tr.DeadReported = true
			if l := e.recordDeadEventLocked(tr.Node, site, now); l != "" {
				logsToEmit = append(logsToEmit, l)
			}
		}

		if site != "" && tr.First1MBAt == 0 && tr.ActiveDLStart > 0 && tr.ActiveDLBytes >= 1048576 {
			tr.First1MBAt = now
			cost := now - tr.ActiveDLStart
			if cost < 1 {
				cost = 1
			}
			bl := e.siteBaseline[site]
			if bl != nil && (now-bl.LastTS) > 86400 && cost > bl.Best {
				bl.Best = bl.Best + (cost-bl.Best)/2
			}
			if bl != nil && bl.Samples >= 3 && cost >= bl.Best*3 && cost >= 15 {
				evs := e.slowEvents[node]
				var kept []deadEvent
				for _, ev := range evs {
					if (now - ev.TS) < 900 {
						kept = append(kept, ev)
					}
				}
				kept = append(kept, deadEvent{TS: now, Site: site})
				e.slowEvents[node] = kept
				if len(kept) >= 2 {
					e.slowEvents[node] = nil
					if l := e.applyCooldownLocked(node, site, "慢传输首1MB(15分钟内2次)"); l != "" {
						logsToEmit = append(logsToEmit, l)
					}
				}
			}
			if bl == nil {
				e.siteBaseline[site] = &baselineRec{Best: cost, Samples: 1, LastTS: now}
			} else {
				if cost < bl.Best {
					bl.Best = cost
				}
				bl.Samples++
				bl.LastTS = now
			}
		}
	}

	// 真实吞吐滚动窗口：高低速都落盘。活跃窗口 >=5 秒且 >=2MB 才评估，
	// 避免小流量浏览误判；低速持续大流量触发 provisional 冷却兜底。
	bwChanged := false
	for node, agg := range nodeDelta {
		if agg.bytes < 65536 {
			continue
		}
		w := e.bwWindow[node]
		if w == nil || now-w.Last > 15 {
			w = &bwWindowRec{Start: now - agg.maxDT, Last: now, Bytes: agg.bytes}
			e.bwWindow[node] = w
		} else {
			w.Bytes += agg.bytes
			w.Last = now
		}
		if w.Sites == nil {
			w.Sites = map[string]bool{}
		}
		for st := range agg.sites {
			w.Sites[st] = true
		}
		dur := w.Last - w.Start
		if dur < 5 || w.Bytes < 2097152 {
			continue
		}
		if dur > 15 {
			// 超长窗口多为零散小流量，不代表节点吞吐，丢弃重开。
			w.Start, w.Bytes, w.Sites = now, 0, nil
			continue
		}
		mbps := round1(float64(w.Bytes*8) / float64(dur*1000000))
		winBytes, winDur, winSites := w.Bytes, dur, len(w.Sites)
		w.Start, w.Bytes, w.Sites = now, 0, nil
		if mbps < BWMinMbps || mbps > 10000 || (mbps < 3 && winSites < 2) {
			continue
		}
		rec := e.bwData.Nodes[node]
		newMbps, oldMbps, samples := mbps, 0.0, 1
		if rec != nil && (now-rec.TS) < BWDecaySec {
			oldMbps = rec.Mbps
			samples = rec.Samples + 1
			if mbps > rec.Mbps {
				newMbps = round1(rec.Mbps*0.4 + mbps*0.6)
			} else {
				// 低速快速下修，不让旧高值掩盖当前塌陷。
				newMbps = round1(rec.Mbps*0.5 + mbps*0.5)
			}
		}
		e.bwData.Nodes[node] = &BWRec{Mbps: newMbps, TS: now, Samples: samples}
		e.bwDirty = true
		bwChanged = true
		if (now-e.bwLastLog[node]) >= BWLogInterval || (oldMbps > 0 && (newMbps >= oldMbps*1.3 || newMbps <= oldMbps*0.6)) {
			e.bwLastLog[node] = now
			logsToEmit = append(logsToEmit, fmt.Sprintf("[带宽] 实时流采集 %s %.1f Mbps（综合 %.1f Mbps，窗口 %ds）", node, mbps, newMbps, winDur))
		}
		// 真实吞吐兜底：当前选中节点持续 <3Mbps 大流量，provisional 冷却 30 分钟
		// （大于 scan_interval 默认 1200s，保证下轮扫描排备用时仍在冷却）。
		if mbps < 3 && winBytes >= 2097152 && winDur >= 8 {
			isCurrent := false
			for _, cur := range e.lastKnownNow {
				if cur == node {
					isCurrent = true
				}
			}
			if isCurrent && e.cooldownUntil[node] <= now {
				e.cooldownUntil[node] = now + 1800
				e.cooldownNote[node] = "真实吞吐<3Mbps/30m"
				logsToEmit = append(logsToEmit, fmt.Sprintf("[闭环] %s 真实吞吐 %.1fMbps 持续 %ds，provisional 冷却扣10分/30分钟", node, mbps, winDur))
			}
		}
	}
	for node, w := range e.bwWindow {
		if now-w.Last > 15 {
			delete(e.bwWindow, node)
		}
	}

	for id, tr := range e.connTrack {
		if !seen[id] {
			site := normalizeSite(tr.Host)
			if !tr.DeadReported && site != "" && tr.SeenCount >= 3 && tr.LastUL > 0 && tr.LastDL == 0 && (tr.LastSeen-tr.FirstSeen) >= 15 {
				if l := e.recordDeadEventLocked(tr.Node, site, now); l != "" {
					logsToEmit = append(logsToEmit, l)
				}
			}
			delete(e.connTrack, id)
		}
	}
	var bwCopy BWStore
	if bwChanged {
		bwCopy.Nodes = make(map[string]*BWRec, len(e.bwData.Nodes))
		for k, v := range e.bwData.Nodes {
			cp := *v
			bwCopy.Nodes[k] = &cp
		}
	}
	e.mu.Unlock()

	if bwChanged {
		writeJSONAtomic(BWTmp, bwCopy)
	}
	for _, l := range logsToEmit {
		e.logMsg(l)
	}
}

func (e *Engine) processLogEvent(msg []byte) {
	var ev struct {
		Type    string `json:"type"`
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal(msg, &ev); err != nil || ev.Payload == "" {
		return
	}
	pl := ev.Payload
	low := strings.ToLower(pl)
	if strings.Contains(low, "remote error:") || strings.Contains(low, "ws closed: 1000") || strings.Contains(low, "ws closed: 1001") {
		return
	}
	if !strings.Contains(low, "timeout") && !strings.Contains(low, "dial") && !strings.Contains(low, "eof") && !strings.Contains(low, "refused") {
		return
	}

	now := time.Now().Unix()
	var trigGroup, trigNode string

	e.mu.Lock()
	for gname, curNode := range e.lastKnownNow {
		if curNode == "" {
			continue
		}
		matched := containsName(pl, curNode)
		if !matched {
			for ip, n := range e.ipToNode {
				if n == curNode && containsName(pl, ip) {
					matched = true
					break
				}
			}
		}
		if matched {
			times := e.nodeErrTimes[curNode]
			var kept []int64
			for _, t := range times {
				if (now - t) < 60 {
					kept = append(kept, t)
				}
			}
			kept = append(kept, now)
			e.nodeErrTimes[curNode] = kept
			if len(kept) >= 5 && (now-e.lastFastTrig[gname]) >= 45 {
				e.lastFastTrig[gname] = now
				e.nodeErrTimes[curNode] = nil
				trigGroup = gname
				trigNode = curNode
			}
			break
		}
	}
	e.mu.Unlock()

	if trigGroup != "" {
		e.logMsg(fmt.Sprintf("[实时感知] 检测到 %s 在 60s 内连续 5 次内核拨号/超时报错，立刻触发 %s 快速复测", trigNode, trigGroup))
		select {
		case e.fastTrigger <- trigGroup:
		default:
		}
	}
}

func isASCIIAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// containsName 避免“香港 1”匹配到“香港 10”
func containsName(s, name string) bool {
	if name == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(s[from:], name)
		if i < 0 {
			return false
		}
		i += from
		j := i + len(name)
		left := i > 0 && isASCIIAlnum(s[i-1]) && isASCIIAlnum(name[0])
		right := j < len(s) && isASCIIAlnum(s[j]) && isASCIIAlnum(name[len(name)-1])
		if !left && !right {
			return true
		}
		from = i + 1
	}
}

func httpToWSURL(apiURL, path, secret string) string {
	wsBase := strings.Replace(apiURL, "https://", "wss://", 1)
	wsBase = strings.Replace(wsBase, "http://", "ws://", 1)
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	if secret != "" {
		return wsBase + path + sep + "token=" + url.QueryEscape(secret)
	}
	return wsBase + path
}

func (e *Engine) runWSLoop(ctx context.Context, path string, handler func([]byte)) {
	backoff := 2 * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		e.mu.Lock()
		cfg := e.cfg
		e.mu.Unlock()
		if cfg.APIURL == "" {
			time.Sleep(2 * time.Second)
			continue
		}
		wsURL := httpToWSURL(cfg.APIURL, path, cfg.APISecret)
		auth := ""
		if cfg.APISecret != "" {
			auth = "Bearer " + cfg.APISecret
		}
		conn, err := dialWS(ctx, wsURL, auth)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 10*time.Second {
				backoff += 2 * time.Second
			}
			continue
		}
		backoff = 2 * time.Second
		for {
			msg, rerr := conn.ReadMessage(35 * time.Second)
			if rerr != nil {
				conn.Close()
				break
			}
			if len(msg) > 0 {
				handler(msg)
			}
		}
	}
}

func (e *Engine) cleanupMemoryTables(cfg Config) {
	now := time.Now().Unix()
	activeGroups := make(map[string]bool)
	for _, g := range cfg.Groups {
		if g != "" {
			activeGroups[g] = true
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	// 活跃连接每秒会重新填入，定期整表清空即可
	e.ipToNode = make(map[string]string)
	for n, ts := range e.cooldownUntil {
		if ts <= now {
			delete(e.cooldownUntil, n)
			delete(e.cooldownNote, n)
		}
	}
	for n, st := range e.cooldownStrikes {
		if (now - st.LastTS) >= CooldownResetSec {
			delete(e.cooldownStrikes, n)
		}
	}
	for k, ts := range e.cooldownDedup {
		if (now - ts) >= CooldownDedupSec {
			delete(e.cooldownDedup, k)
		}
	}
	for n, evs := range e.deadEvents {
		var kept []deadEvent
		for _, ev := range evs {
			if (now - ev.TS) < DeadWindow {
				kept = append(kept, ev)
			}
		}
		if len(kept) == 0 {
			delete(e.deadEvents, n)
		} else {
			e.deadEvents[n] = kept
		}
	}
	for site, slow := range e.siteSlowNodes {
		for n, ts := range slow {
			if (now - ts) >= 1800 {
				delete(slow, n)
			}
		}
		if len(slow) == 0 {
			delete(e.siteSlowNodes, site)
		}
	}
	if len(e.siteBaseline) > SiteBaselineMax {
		type item struct {
			site    string
			samples int
			lastTS  int64
		}
		var all []item
		for s, b := range e.siteBaseline {
			all = append(all, item{s, b.Samples, b.LastTS})
		}
		sort.Slice(all, func(i, j int) bool {
			if all[i].samples != all[j].samples {
				return all[i].samples < all[j].samples
			}
			return all[i].lastTS < all[j].lastTS
		})
		for i := 0; i < len(all)-SiteBaselineMax; i++ {
			delete(e.siteBaseline, all[i].site)
		}
	}
	for n, rec := range e.bwData.Nodes {
		if (now - rec.TS) > 604800 {
			delete(e.bwData.Nodes, n)
			e.bwDirty = true
		}
	}
	for n, ts := range e.bwLastLog {
		if (now - ts) > BWLogInterval*2 {
			delete(e.bwLastLog, n)
		}
	}
	for slotKey, slot := range e.history {
		for n, rec := range slot {
			if rec == nil || (now-rec.TS) > 7*86400 {
				delete(slot, n)
			}
		}
		if len(slot) == 0 {
			delete(e.history, slotKey)
		}
	}
	for g := range e.lastStats {
		if !activeGroups[g] {
			delete(e.lastStats, g)
		}
	}
	for g := range e.pendingSwitch {
		if !activeGroups[g] {
			delete(e.pendingSwitch, g)
		}
	}
	stateChanged := false
	for g := range e.lastKnownNow {
		if !activeGroups[g] {
			delete(e.lastKnownNow, g)
			stateChanged = true
		}
	}
	for g, ts := range e.switchHoldUntil {
		if !activeGroups[g] || ts <= now {
			delete(e.switchHoldUntil, g)
		}
	}
	for g := range e.badStreak {
		if !activeGroups[g] {
			delete(e.badStreak, g)
		}
	}
	for g := range e.backups {
		if !activeGroups[g] {
			delete(e.backups, g)
		}
	}
	for g := range e.lastScanAt {
		if !activeGroups[g] {
			delete(e.lastScanAt, g)
		}
	}
	for g := range e.lastWatchAt {
		if !activeGroups[g] {
			delete(e.lastWatchAt, g)
		}
	}
	for g := range e.manual {
		if !activeGroups[g] {
			delete(e.manual, g)
			stateChanged = true
		}
	}
	if stateChanged {
		e.saveStateLocked()
	}
}

func (e *Engine) checkResetFlag() bool {
	if _, err := os.Stat(ResetFlag); err == nil {
		_ = os.Remove(ResetFlag)
		e.mu.Lock()
		e.history = make(map[string]map[string]*HistRec)
		e.mu.Unlock()
		writeJSONAtomic(HistTmp, e.history)
		writeJSONAtomic(HistDisk, e.history)
		e.logMsg("已清空所有 24 小时时段自学习历史记忆")
		return true
	}
	return false
}

func (e *Engine) writeStatusSnapshot(cfg Config, hourKey string) {
	e.mu.Lock()
	stats := make([]*GroupStat, 0, len(cfg.Groups))
	for _, g := range cfg.Groups {
		if st, ok := e.lastStats[g]; ok && st != nil {
			stats = append(stats, st)
		}
	}
	e.mu.Unlock()
	writeJSONAtomic(StatusFile, StatusOutput{
		Version:         Version,
		Running:         true,
		LearningEnabled: cfg.LearningEnabled,
		HourSlot:        hourKey + ":00-" + hourKey + ":59",
		UpdatedAt:       time.Now().Format("2006-01-02 15:04:05"),
		Interval:        cfg.WatchInterval,
		WatchInterval:   cfg.WatchInterval,
		ScanInterval:    cfg.ScanInterval,
		Probes:          cfg.Probes,
		Groups:          stats,
	})
}

func (e *Engine) flushPersistence(toDisk bool) {
	e.mu.Lock()
	histSnap := make(map[string]map[string]*HistRec, len(e.history))
	for h, m := range e.history {
		nm := make(map[string]*HistRec, len(m))
		for k, v := range m {
			cp := *v
			nm[k] = &cp
		}
		histSnap[h] = nm
	}
	dirty := e.bwDirty
	var bwSnap BWStore
	if toDisk && dirty {
		bwSnap.Nodes = make(map[string]*BWRec, len(e.bwData.Nodes))
		for k, v := range e.bwData.Nodes {
			cp := *v
			bwSnap.Nodes[k] = &cp
		}
		e.bwDirty = false
	}
	e.mu.Unlock()

	writeJSONAtomic(HistTmp, histSnap)
	if toDisk {
		writeJSONAtomic(HistDisk, histSnap)
		if dirty {
			writeJSONAtomic(BWDisk, bwSnap)
		}
	}
}

func initOpenWrtTimezone() {
	// OpenWrt 使用 /etc/TZ（如 CST-8）而非 /usr/share/zoneinfo，Go 默认会退回 UTC
	_, offset := time.Now().Zone()
	if offset != 0 {
		return
	}
	b, err := os.ReadFile("/etc/TZ")
	if err != nil {
		time.Local = time.FixedZone("CST", 8*3600)
		return
	}
	tz := strings.TrimSpace(string(b))
	if strings.HasPrefix(tz, "CST-8") || strings.Contains(tz, "UTC-8") || tz == "" {
		time.Local = time.FixedZone("CST", 8*3600)
	}
}

func main() {
	initOpenWrtTimezone()
	runOnce := flag.Bool("once", false, "run one evaluation round and exit")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	eng := newEngine()
	cfg := loadUCIConfig()
	eng.mu.Lock()
	eng.cfg = cfg
	eng.mu.Unlock()

	eng.logMsg("SmartSelect v" + Version + " 启动（少测少切手动优先：watch 只盯当前、scan 更新备用、连续变差才切）")

	if !*runOnce {
		go eng.runWSLoop(ctx, "/connections", eng.processConnectionsSnapshot)
		go eng.runWSLoop(ctx, "/logs?level=warning", eng.processLogEvent)
	}

	for {
		if ctx.Err() != nil {
			break
		}
		eng.checkResetFlag()
		cfg = loadUCIConfig()
		eng.mu.Lock()
		eng.cfg = cfg
		eng.mu.Unlock()

		if !cfg.Enabled && !*runOnce {
			eng.discoverSelectorGroups(ctx, cfg)
			writeJSONAtomic(StatusFile, StatusOutput{
				Version:         Version,
				Running:         false,
				LearningEnabled: cfg.LearningEnabled,
				UpdatedAt:       time.Now().Format("2006-01-02 15:04:05"),
				Groups:          []*GroupStat{},
			})
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
			continue
		}

		// 少测：watch_interval 只测各组当前节点；scan_interval 才全组扫描更新备用。
		// 启动时 lastScanAt/lastWatchAt 为空，首轮先扫描再 watch。
		now := time.Now().Unix()
		var scanDue, watchDue []string
		eng.mu.Lock()
		for _, gname := range cfg.Groups {
			if gname == "" {
				continue
			}
			if *runOnce || now-eng.lastScanAt[gname] >= int64(cfg.ScanInterval) {
				scanDue = append(scanDue, gname)
			}
			if *runOnce || now-eng.lastWatchAt[gname] >= int64(cfg.WatchInterval) {
				watchDue = append(watchDue, gname)
			}
		}
		eng.mu.Unlock()

		if len(scanDue) > 0 || len(watchDue) > 0 {
			allProxies := eng.discoverSelectorGroups(ctx, cfg)
			provMap := eng.buildProviderMap(ctx, cfg)
			hourKey := time.Now().Format("15")
			for _, gname := range scanDue {
				if ctx.Err() != nil {
					break
				}
				eng.scanGroup(ctx, cfg, gname, hourKey, allProxies, provMap, true)
				eng.writeStatusSnapshot(cfg, hourKey)
			}
			// 本轮已扫描的组跳过 watch，防旧 allProxies 误判手动切回。
			watchDue = filterWatchDue(scanDue, watchDue)
			// 本地断网保护：先探各组当前节点（样本在 evaluate 里复用，不重复测），
			// >=2 组同时 100% 丢包则本轮不计变差。
			preStats := make(map[string]*NodeStat)
			var watchSamples []*NodeStat
			for _, gname := range watchDue {
				ginfo, ok := eng.fetchGroup(ctx, cfg, gname, allProxies)
				if !ok || ginfo.Now == "" || ginfo.Now == "DIRECT" || ginfo.Now == "REJECT" {
					continue
				}
				inGroup := false
				for _, n := range ginfo.All {
					if n == ginfo.Now {
						inGroup = true
					}
				}
				if !inGroup {
					continue
				}
				st := eng.probeNodeThorough(ctx, cfg, ginfo.Now, hourKey, provMap)
				preStats[gname] = &st
				watchSamples = append(watchSamples, &st)
			}
			outage := isLocalOutage(watchSamples) && len(watchSamples) == len(watchDue)
			if outage {
				eng.logMsg(fmt.Sprintf("[本地断网保护] %d 组同时 100%% 丢包，疑似本地断网，本轮 watch 不计变差", len(watchSamples)))
			}
			for _, gname := range watchDue {
				if ctx.Err() != nil {
					break
				}
				eng.evaluateGroupOpts(ctx, cfg, gname, hourKey, allProxies, provMap,
					watchOpts{preCur: preStats[gname], suppressBad: outage})
				eng.writeStatusSnapshot(cfg, hourKey)
			}
			if len(cfg.Groups) == 0 {
				eng.writeStatusSnapshot(cfg, hourKey)
			}
			eng.mu.Lock()
			eng.roundCounter++
			rc := eng.roundCounter
			eng.mu.Unlock()
			flushDisk := *runOnce || (rc%FlushEvery == 0)
			if flushDisk {
				eng.cleanupMemoryTables(cfg)
			}
			eng.flushPersistence(flushDisk)
		}

		if *runOnce {
			break
		}

		// 等到下一轮 watch 到期；期间处理立即复测与内核报错快速复测。
		deadline := time.Now().Add(time.Duration(cfg.WatchInterval) * time.Second)
	waitLoop:
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				break waitLoop
			case <-time.After(1 * time.Second):
				if eng.checkResetFlag() {
					break waitLoop
				}
				if _, err := os.Stat(ReprobeFlag); err == nil {
					_ = os.Remove(ReprobeFlag)
					eng.logMsg("收到立即复测请求，全组扫描一轮（不绕过手动优先/连续变差规则）")
					eng.mu.Lock()
					for _, gname := range cfg.Groups {
						delete(eng.lastScanAt, gname)
						delete(eng.lastWatchAt, gname)
					}
					eng.mu.Unlock()
					break waitLoop
				}
			case fastGroup := <-eng.fastTrigger:
				if !cfg.hasGroup(fastGroup) {
					continue
				}
				// 内核报错快速复测：只测当前节点，走同一套连续变差判断。
				fProxies := eng.discoverSelectorGroups(ctx, cfg)
				fProv := eng.buildProviderMap(ctx, cfg)
				fHour := time.Now().Format("15")
				eng.evaluateGroup(ctx, cfg, fastGroup, fHour, fProxies, fProv)
				eng.writeStatusSnapshot(cfg, fHour)
			}
		}
	}

	// 优雅退出：落盘保存记忆与带宽数据
	eng.flushPersistence(true)
	eng.logMsg("SmartSelect v" + Version + " 收到停止信号，已保存数据并优雅退出")
}
