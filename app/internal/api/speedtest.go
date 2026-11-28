package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"singbox-panel/internal/model"
	"singbox-panel/internal/service/engine"
)

// speedBusy 串行化带宽测速：selector 是全局的，并发切换会互相干扰，
// 测出来的速率也不可信。
var speedBusy atomic.Bool

// apiError 携带 HTTP 状态与业务码的错误，speedTestImpl 用它向调用方回传。
type apiError struct {
	status int
	kind   string
	msg    string
}

// SpeedProg 带宽测速的实时进度。
type SpeedProg struct {
	Running bool   `json:"running"`
	Current string `json:"current"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
}

type tagDelay struct {
	Tag string `json:"tag"`
	MS  int    `json:"ms"`
}

// measureDelays 全量实测一批节点的延迟（不走缓存），并发数取设置里的延迟测速并发。
// 手动测速接口、选路监控与订阅更新后的自动测速共用：结果写进 clash 客户端的
// 内存延迟缓存。
func (s *Server) measureDelays(ctx context.Context, tags []string) []tagDelay {
	workers := s.store.Settings().DelayWorkers
	if workers <= 0 {
		workers = 3
	}
	if workers > 16 {
		workers = 16
	}
	if workers > len(tags) {
		workers = len(tags)
	}
	out := make([]tagDelay, len(tags))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				cctx, cancel := context.WithTimeout(ctx, 6*time.Second)
				ms, err := s.clash.Delay(cctx, tags[idx], 5000)
				cancel()
				if err != nil || ms < 0 {
					ms = -1
				}
				out[idx] = tagDelay{Tag: tags[idx], MS: ms}
			}
		}()
	}
	for i := range tags {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return out
}

/* ------------------------------------------------------------ 带宽测速 */

// speedNodes 带宽测速：逐节点测带宽。临时把 proxy 组切到目标节点，经本机
// mixed 入站下载测速文件，测完恢复原选择。必须串行——selector 是全局的，
// 并发切换会互相干扰。结果持久化到 speeds.json，作为「上次测速速度」展示。
func (s *Server) speedNodes(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Tags []string `json:"tags"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
	if !speedBusy.CompareAndSwap(false, true) {
		writeErr(w, 409, "speed_busy", "已有带宽测速正在进行，请稍候")
		return
	}
	defer speedBusy.Store(false)

	// 进度状态：前端轮询 /nodes/speed/status 在节点表上做动态特效
	s.speedMu.Lock()
	s.speedProg = SpeedProg{Running: true}
	s.speedMu.Unlock()
	defer func() {
		s.speedMu.Lock()
		s.speedProg = SpeedProg{}
		s.speedMu.Unlock()
	}()

	out, aerr := s.speedTestImpl(r.Context(), in.Tags)
	if aerr != nil {
		writeErr(w, aerr.status, aerr.kind, aerr.msg)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) speedTestImpl(ctx context.Context, tagsIn []string) (any, *apiError) {
	if !s.sup.Running() {
		return nil, &apiError{409, "core_stopped", engine.Label(s.engineName()) + " 未运行，无法测速"}
	}
	set := s.store.Settings()
	mixedPort := set.MixedPort
	if mixedPort <= 0 {
		mixedPort = 7890
	}
	testURL := strings.TrimSpace(set.SpeedTestURL)
	if testURL == "" {
		testURL = model.DefaultSpeedTestURL
	}
	timeout := set.SpeedTimeoutSec
	if timeout < 3 {
		timeout = 3
	}
	if timeout > 60 {
		timeout = 60
	}
	tags, err := normalizeDelayTags(tagsIn, s.store.AllNodes())
	if err != nil {
		return nil, &apiError{400, "no_tags", err.Error()}
	}
	group := "proxy"
	original, perr := s.clash.ProxyNow(ctx, group)
	if perr != nil {
		return nil, &apiError{502, "clash_error", "读取当前出口失败：" + perr.Error()}
	}

	s.speedMu.Lock()
	s.speedProg.Total = len(tags)
	s.speedMu.Unlock()

	type spdResult struct {
		Tag string `json:"tag"`
		BPS int64  `json:"bps"`
	}
	proxy := fmt.Sprintf("http://127.0.0.1:%d", mixedPort)
	results := make([]spdResult, 0, len(tags))
	for _, tag := range tags {
		s.speedMu.Lock()
		s.speedProg.Current = tag
		s.speedMu.Unlock()
		bps := int64(-1)
		if s.clash.SelectProxy(ctx, group, tag) == nil {
			pctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
			v, serr := s.clash.SpeedProbe(pctx, proxy, testURL, time.Duration(timeout)*time.Second)
			cancel()
			if serr == nil {
				bps = v
			}
			s.store.SetSpeed(tag, bps)
		} else {
			// 节点不在策略组里（未启用）或内核拒绝切换
			s.store.SetSpeed(tag, -1)
		}
		s.speedMu.Lock()
		s.speedProg.Done++
		s.speedProg.Current = ""
		s.speedMu.Unlock()
		results = append(results, spdResult{Tag: tag, BPS: bps})
	}
	// 恢复原选择；原成员已失效（如刚被自动停用）时兜底切回 auto
	if s.clash.SelectProxy(ctx, group, original) != nil && original != "auto" {
		_ = s.clash.SelectProxy(ctx, group, "auto")
	}
	speeds := s.store.Speeds()
	speedsAny := make(map[string]any, len(speeds))
	for t, v := range speeds {
		speedsAny[t] = v
	}
	return map[string]any{"results": results, "speeds": speedsAny}, nil
}

// speedStatus 带宽测速实时进度：{"running","current","done","total"}。
func (s *Server) speedStatus(w http.ResponseWriter, r *http.Request) {
	s.speedMu.Lock()
	p := s.speedProg
	s.speedMu.Unlock()
	writeJSON(w, 200, p)
}

/* ------------------------------------------------------------ 测速设置 */

// normMode 归一自动选优方式：空值按 interval 处理（兼容旧配置）。
func normMode(m string) string {
	if m == "failover" || m == "speed" {
		return m
	}
	return "interval"
}

func (s *Server) speedtestGet(w http.ResponseWriter, r *http.Request) {
	set := s.store.Settings()
	delayURL := strings.TrimSpace(set.DelayTestURL)
	if delayURL == "" {
		delayURL = model.DefaultDelayTestURL
	}
	speedURL := strings.TrimSpace(set.SpeedTestURL)
	if speedURL == "" {
		speedURL = model.DefaultSpeedTestURL
	}
	itv := set.UrltestIntervalMin
	if itv <= 0 {
		itv = 10
	}
	tol := set.UrltestTolerance
	if tol <= 0 {
		tol = 50
	}
	sto := set.SpeedTimeoutSec
	if sto <= 0 {
		sto = 10
	}
	writeJSON(w, 200, map[string]any{
		"auto_select_mode":     normMode(set.AutoSelectMode),
		"urltest_interval_min": itv,
		"urltest_tolerance":    tol,
		"delay_test_url":       delayURL,
		"speed_test_url":       speedURL,
		"speed_timeout_sec":    sto,
		"auto_disable_timeout": set.AutoDisableEnabled(),
		"delay_workers":        set.DelayWorkers,
	})
}

// speedtestPut 保存测速设置。涉及内核策略组的字段（间隔/容差/延迟测速 URL/
// 选优方式）变更时自动重新渲染并下发配置；apply 失败回滚设置，渲染失败
// （典型：没有启用的节点）只保存设置并返回 applied=false + 原因。
func (s *Server) speedtestPut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AutoSelectMode     *string `json:"auto_select_mode"`
		UrltestIntervalMin *int    `json:"urltest_interval_min"`
		UrltestTolerance   *int    `json:"urltest_tolerance"`
		DelayTestURL       *string `json:"delay_test_url"`
		SpeedTestURL       *string `json:"speed_test_url"`
		SpeedTimeoutSec    *int    `json:"speed_timeout_sec"`
		AutoDisableTimeout *bool   `json:"auto_disable_timeout"`
		DelayWorkers       *int    `json:"delay_workers"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeErr(w, 400, "bad_request", "无法解析请求体")
		return
	}
	for _, p := range []struct{ key string; v *string }{
		{"delay_test_url", in.DelayTestURL},
		{"speed_test_url", in.SpeedTestURL},
	} {
		if p.v == nil {
			continue
		}
		u := strings.TrimSpace(*p.v)
		if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			writeErr(w, 400, "bad_url", p.key+" 必须是 http:// 或 https:// 开头的地址")
			return
		}
	}
	if in.AutoSelectMode != nil &&
		*in.AutoSelectMode != "interval" && *in.AutoSelectMode != "failover" && *in.AutoSelectMode != "speed" {
		writeErr(w, 400, "bad_mode", "自动选优方式只能是 interval / failover / speed")
		return
	}

	set := s.store.Settings()
	prev := set
	if in.AutoSelectMode != nil {
		set.AutoSelectMode = *in.AutoSelectMode
	}
	// 数值字段只在请求里真的带了（>0）才覆盖：部分更新不会把缺省字段
	// 意外压成下限值
	if in.UrltestIntervalMin != nil && *in.UrltestIntervalMin > 0 {
		v := *in.UrltestIntervalMin
		if v > 1440 {
			v = 1440
		}
		if v < 1 {
			v = 1
		}
		set.UrltestIntervalMin = v
	}
	if in.UrltestTolerance != nil && *in.UrltestTolerance > 0 {
		v := *in.UrltestTolerance
		if v > 1000 {
			v = 1000
		}
		if v < 1 {
			v = 1
		}
		set.UrltestTolerance = v
	}
	if in.SpeedTimeoutSec != nil && *in.SpeedTimeoutSec > 0 {
		v := *in.SpeedTimeoutSec
		if v > 60 {
			v = 60
		}
		if v < 3 {
			v = 3
		}
		set.SpeedTimeoutSec = v
	}
	if in.AutoDisableTimeout != nil {
		set.AutoDisableTimeout = in.AutoDisableTimeout
	}
	if in.DelayTestURL != nil {
		set.DelayTestURL = strings.TrimSpace(*in.DelayTestURL)
	}
	if in.SpeedTestURL != nil {
		set.SpeedTestURL = strings.TrimSpace(*in.SpeedTestURL)
	}
	if in.DelayWorkers != nil && *in.DelayWorkers > 0 {
		w := *in.DelayWorkers
		if w > 16 {
			w = 16
		}
		if w < 1 {
			w = 1
		}
		set.DelayWorkers = w
	}

	kernelChanged := normMode(set.AutoSelectMode) != normMode(prev.AutoSelectMode) ||
		set.UrltestIntervalMin != prev.UrltestIntervalMin ||
		set.UrltestTolerance != prev.UrltestTolerance ||
		set.DelayTestURL != prev.DelayTestURL

	applied := false
	reason := ""
	if kernelChanged {
		raw, rerr := s.renderConfig(set)
		if rerr != nil {
			// 渲染失败（典型：还没有启用的节点）不是设置本身的错：
			// 设置照常落盘，等启用节点后点「生成配置」时生效
			if serr := s.store.SaveSettings(set); serr != nil {
				writeErr(w, 500, "save_failed", serr.Error())
				return
			}
			reason = rerr.Error()
		} else {
			if serr := s.store.SaveSettings(set); serr != nil {
				writeErr(w, 500, "save_failed", serr.Error())
				return
			}
			actx, cancel := context.WithTimeout(context.Background(), applyTimeout)
			defer cancel()
			if aerr := s.app.Apply(actx, raw, "测速设置变更"); aerr != nil {
				_ = s.store.SaveSettings(prev)
				s.failSafeNetwork()
				writeErr(w, 400, "apply_failed", aerr.Error())
				return
			}
			applied = true
		}
	} else if serr := s.store.SaveSettings(set); serr != nil {
		writeErr(w, 500, "save_failed", serr.Error())
		return
	}
	s.clash.SetDelayURL(set.DelayTestURL)

	settings := map[string]any{
		"auto_select_mode":     normMode(set.AutoSelectMode),
		"urltest_interval_min": set.UrltestIntervalMin,
		"urltest_tolerance":    set.UrltestTolerance,
		"delay_test_url":       set.DelayTestURL,
		"speed_test_url":       set.SpeedTestURL,
		"speed_timeout_sec":    set.SpeedTimeoutSec,
		"auto_disable_timeout": set.AutoDisableEnabled(),
		"delay_workers":        set.DelayWorkers,
	}
	if settings["delay_test_url"] == "" {
		settings["delay_test_url"] = model.DefaultDelayTestURL
	}
	if settings["speed_test_url"] == "" {
		settings["speed_test_url"] = model.DefaultSpeedTestURL
	}
	writeJSON(w, 200, map[string]any{"ok": true, "applied": applied, "reason": reason, "settings": settings})
}

/* ------------------------------------------------------------ 选路监控 */

// StartSelectionMonitor 选路监控（failover / speed 两种面板接管模式共用）：
// - failover：平时只探测当前节点（30 秒一次、一个 204 请求），连续 2 次
//   失败才全量延迟重测并切到延迟最低的可用节点；
// - speed（带宽优先）：流量固定在带宽测速结果最高的节点（高出当前 25%
//   才切换，防抖动）；当前节点故障时按带宽从高到低逐个探活切换，
//   无带宽数据时回落到延迟选优。
// 内核侧的定时全测在这两种模式下已降到 24h 兜底，日常工作由本任务承担。
func (s *Server) StartSelectionMonitor(ctx context.Context) {
	const (
		probeEvery    = 30 * time.Second
		failThreshold = 2
		// 带宽升级门槛：候选要高出当前 25% 才切换，防止测速抖动来回跳
		speedUpgradeRatio = 1.25
	)
	failCount := 0
	ticker := time.NewTicker(probeEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		mode := normMode(s.store.Settings().AutoSelectMode)
		if mode != "failover" && mode != "speed" {
			continue
		}
		if !s.sup.Running() {
			continue
		}
		// 当前真正承载流量的节点（顺着 selector → urltest 解析到底）
		actx, acancel := context.WithTimeout(context.Background(), 3*time.Second)
		active := s.clash.ResolveActive(actx, "proxy")
		acancel()
		if active == "" || active == "DIRECT" {
			// DIRECT 是用户手动选的直连，不参与自动切换
			continue
		}
		// 探测当前节点（结果顺带写进延迟缓存，UI 里就是实时的）
		if s.nodeAlive(active) {
			failCount = 0
			if mode == "speed" {
				s.upgradeToFasterNode(active, speedUpgradeRatio)
			}
			continue
		}
		failCount++
		if failCount < failThreshold {
			continue
		}
		failCount = 0
		// 当前节点挂了：按模式选替换节点
		if mode == "speed" && s.failoverByBandwidth(active) {
			continue
		}
		if mode == "speed" {
			log.Printf("选路: 无可用带宽候选，回落到延迟选优")
		}
		s.failoverByLatency(active)
	}
}

// nodeAlive 探活单个节点（结果顺带写延迟缓存），活着返回 true。
func (s *Server) nodeAlive(tag string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	ms, err := s.clash.Delay(ctx, tag, 5000)
	return err == nil && ms >= 0
}

// bandwidthCandidates 带宽候选：启用节点里带有效带宽测速结果（bps >= 0）的，
// 按 Mbps 从高到低。
func (s *Server) bandwidthCandidates(exclude string) []struct {
	Tag string
	BPS int64
} {
	speeds := s.store.Speeds()
	type cand = struct {
		Tag string
		BPS int64
	}
	var cands []cand
	for _, n := range s.store.AllNodes() {
		if !n.Enabled || n.Tag == exclude {
			continue
		}
		if sp, ok := speeds[n.Tag]; ok && sp.BPS >= 0 {
			cands = append(cands, cand{Tag: n.Tag, BPS: sp.BPS})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].BPS > cands[j].BPS })
	return cands
}

// upgradeToFasterNode speed 模式：当前节点活着，看有没有带宽明显更高
// （≥ ratio）的候选，有则探活后切换。当前节点自己没有带宽数据时不动作
//（等带宽测速覆盖）。
func (s *Server) upgradeToFasterNode(active string, ratio float64) {
	speeds := s.store.Speeds()
	sp, ok := speeds[active]
	if !ok || sp.BPS < 0 {
		return
	}
	cands := s.bandwidthCandidates(active)
	if len(cands) == 0 {
		return
	}
	cand := cands[0]
	if float64(cand.BPS) < float64(sp.BPS)*ratio {
		return
	}
	if !s.nodeAlive(cand.Tag) {
		// 探活失败：带宽结果标记为失败，下一轮不再作为候选
		s.store.SetSpeed(cand.Tag, -1)
		return
	}
	if err := s.clash.SelectProxy(context.Background(), "proxy", cand.Tag); err == nil {
		log.Printf("选路: 带宽优先，%s（%.1f Mbps）→ %s（%.1f Mbps）",
			active, float64(sp.BPS)/1e6, cand.Tag, float64(cand.BPS)/1e6)
	}
}

// failoverByBandwidth speed 模式故障切换：按带宽从高到低逐个探活，切到
// 第一个活着的。探活失败的候选把带宽结果标记为 -1（下一轮不再候选）。
// 返回 true 表示已处理（切换成功或确认无可切）；false = 没有带宽数据，
// 回落延迟选优。
func (s *Server) failoverByBandwidth(dead string) bool {
	cands := s.bandwidthCandidates(dead)
	if len(cands) == 0 {
		return false
	}
	for _, cand := range cands {
		if s.nodeAlive(cand.Tag) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := s.clash.SelectProxy(ctx, "proxy", cand.Tag)
			cancel()
			if err == nil {
				log.Printf("选路: 当前节点 %s 故障，按带宽切换到 %s（%.1f Mbps）",
					dead, cand.Tag, float64(cand.BPS)/1e6)
				return true
			}
		} else {
			s.store.SetSpeed(cand.Tag, -1)
		}
	}
	// 带宽候选全部探活失败：回落到延迟全测（可能找到没测过带宽的活节点）
	return false
}

// failoverByLatency failover 模式的替换策略：全量延迟重测，切到延迟最低
// 的可用节点。
func (s *Server) failoverByLatency(dead string) {
	var tags []string
	for _, n := range s.store.AllNodes() {
		if n.Enabled {
			tags = append(tags, n.Tag)
		}
	}
	if len(tags) == 0 {
		log.Printf("选路: 当前节点 %s 故障，但没有启用节点", dead)
		return
	}
	measured := s.measureDelays(context.Background(), tags)
	best := ""
	bestMS := -1
	for _, m := range measured {
		if m.MS < 0 {
			continue
		}
		if best == "" || m.MS < bestMS {
			best, bestMS = m.Tag, m.MS
		}
	}
	switch {
	case best != "" && best != dead:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := s.clash.SelectProxy(ctx, "proxy", best)
		cancel()
		if err == nil {
			log.Printf("选路: 当前节点 %s 故障，已切换到 %s", dead, best)
		} else {
			log.Printf("选路: 切换到 %s 失败，保持 %s", best, dead)
		}
	case best != "":
		// 最快的仍是当前节点（探测抖动），保持不动
	default:
		log.Printf("选路: 当前节点 %s 故障，全量测速无可用节点", dead)
	}
}

/* ------------------------------------------------------------ 订阅更新收尾 */

// spawnReapplyAndTest 订阅更新成功（含 204）后，后台补一轮「重新下发配置 →
// 延迟测速」。关键点：节点库变了不等于内核变了——机场轮换 REALITY 参数后，
// 内核还拿着旧出站跑，探活/流量会全部失败，必须重新渲染下发。
func (s *Server) spawnReapplyAndTest(sub model.Subscription) {
	go s.reapplyAndTestAfterRefresh(sub)
}

// reapplyAndTestAfterRefresh 订阅更新后的完整收尾：重新渲染并与当前生效配置
// 对比，变了才 apply（内容未变不重启核心），最后测一轮延迟、按设置停用超时节点。
// apply 失败时跳过测速——内核还是旧配置，测了必然全超时，会把刚启用的节点
// 全部误杀。
func (s *Server) reapplyAndTestAfterRefresh(sub model.Subscription) {
	if !s.sup.Running() {
		log.Printf("订阅 %s 更新：核心未运行，跳过重新下发与测速", sub.Name)
		return
	}
	ready := false
	raw, rerr := s.renderConfig(s.store.Settings())
	if rerr != nil {
		log.Printf("订阅 %s 更新：重新渲染失败，跳过测速: %v", sub.Name, rerr)
	} else {
		cur, _ := s.store.Config()
		if bytes.Equal(cur, raw) {
			log.Printf("订阅 %s 更新：节点配置未变化，跳过重新下发", sub.Name)
			ready = true
		} else {
			actx, cancel := context.WithTimeout(context.Background(), applyTimeout)
			defer cancel()
			if aerr := s.app.Apply(actx, raw, fmt.Sprintf("订阅 %s 更新，节点变更", sub.Name)); aerr != nil {
				log.Printf("订阅 %s 更新：重新下发配置失败，跳过测速: %v", sub.Name, aerr)
			} else {
				log.Printf("订阅 %s 更新：配置已重新下发", sub.Name)
				ready = true
			}
		}
	}
	if ready {
		s.testSubNodesAfterRefresh(sub)
	}
}

// testSubNodesAfterRefresh 订阅刷新成功后默认来一遍延迟测速：实测该订阅全部
// 启用节点（不走缓存，刷新的初衷就是拿到新节点清单，旧缓存可能已失真）。
// 超时节点按「超时自动停用」设置处理。核心未运行时跳过。
func (s *Server) testSubNodesAfterRefresh(sub model.Subscription) {
	if !s.sup.Running() {
		return
	}
	nodes, err := s.store.Nodes(sub.ID)
	if err != nil {
		return
	}
	var tags []string
	for _, n := range nodes {
		if n.Enabled {
			tags = append(tags, n.Tag)
		}
	}
	if len(tags) == 0 {
		return
	}
	measured := s.measureDelays(context.Background(), tags)
	ok := 0
	for _, m := range measured {
		if m.MS >= 0 {
			ok++
		}
	}
	log.Printf("订阅 %s 更新后测速完成：%d/%d 个节点可用", sub.Name, ok, len(measured))
	if !s.store.Settings().AutoDisableEnabled() {
		return
	}
	all := s.store.AllNodes()
	for _, m := range measured {
		if m.MS >= 0 {
			continue
		}
		for _, n := range all {
			if n.Tag == m.Tag && n.Enabled {
				if err := s.store.SetNodeEnabled(n.ID, false); err == nil {
					log.Printf("订阅 %s 更新后测速超时，已自动停用 %s", sub.Name, m.Tag)
				}
				break
			}
		}
	}
}

// clampInt 把 v 限制在 [lo, hi]。
func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// itoa strconv 的简写别名，避免各处 import。
func itoa(v int) string { return strconv.Itoa(v) }
