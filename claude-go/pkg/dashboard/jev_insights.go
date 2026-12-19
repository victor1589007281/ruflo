// jev_insights.go 在 /api/jev/stats 的基础聚合之上，补三件确定性的事：
//
//  1. 分时间窗聚合（今天 / 7d / 30d / all）——窗口必须基于全量流水算，不能拿
//     recent（最多 5000 条）在客户端过滤，否则「近 7 天」会被最近的几百条截断。
//     保留 24h 只为兼容旧前端；面板按「今天（本地零点）/ 7 天 / 30 天 / 全部」读。
//  2. 失败归因分类——把 decision_error 里的连接拒绝/超时/上下文溢出/schema
//     分开。这里刻意先判连接与超时，再判 "context"，避免把
//     "context deadline exceeded" 误算成上下文溢出（2026-12-08 的实际教训）。
//  3. 规则诊断 + 服务探测——不调用任何大模型，给出可复现的结论、证据和动作。
//
// 本文件只做只读聚合，不持久化、不改变任何决策行为。
package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// ─── v2 响应类型 ─────────────────────────────────────────────────────────────

// JevWindowStats 是某个时间窗内的聚合。所有比率的分母都是该窗口的 Total。
type JevWindowStats struct {
	Key     string         `json:"key"`
	Since   string         `json:"since,omitempty"`
	Until   string         `json:"until,omitempty"`
	Total   int            `json:"total"`
	ByKind  map[string]int `json:"by_kind"`
	ByModel map[string]int `json:"by_model"`

	FellBack     map[string]int `json:"fell_back"`
	FellBackReal map[string]int `json:"fell_back_real"`
	FBRealRate   float64        `json:"fb_real_rate"`

	// Latency 含回退样本；LatencyOK 只看 fell_back=false 的成功调用。
	Latency   map[string]JevLatencyStats `json:"latency"`
	LatencyOK map[string]JevLatencyStats `json:"latency_ok"`

	// Taxonomy 是该窗口所有回退的原因分类（含 no_candidates）。
	Taxonomy map[string]int `json:"taxonomy"`
	// LastTaxonomyAt 是每种原因最后一次出现的时间（UTC RFC3339）。诊断用它
	// 区分「仍在发生」和「历史存量」——全量超时 600+ 但近 7 天为 0 时，
	// 不该继续报「超时是主要失败原因」的 warn。
	LastTaxonomyAt map[string]string `json:"last_taxonomy_at,omitempty"`
	// ByRole 按角色切片；TopReason 是该角色出现最多的失败原因。
	ByRole map[string]JevRoleStats `json:"by_role"`

	RecallDual  JevRecallDualStats `json:"recall_dual"`
	Recall      JevRecallStats     `json:"recall"`
	QualityGate JevQualityStats    `json:"quality_gate"`

	// Daily 在 today/7d/30d/all 窗口返回，按 UTC 日期升序。
	Daily []JevDailyPoint `json:"daily,omitempty"`

	// Diagnosis 是按该窗口单独计算的确定性诊断（不混入历史存量）。
	Diagnosis []JevFinding `json:"diagnosis,omitempty"`
}

// JevRoleStats 是单个角色的样本与失败切片。
type JevRoleStats struct {
	Count        int     `json:"count"`
	FellBack     int     `json:"fell_back"`
	FellBackReal int     `json:"fell_back_real"`
	FBRealRate   float64 `json:"fb_real_rate"`
	TopReason    string  `json:"top_reason,omitempty"`
	LastAt       string  `json:"last_at,omitempty"`
}

// JevDailyPoint 是每天的量与真实失败原因分布。
type JevDailyPoint struct {
	Date         string         `json:"date"` // YYYY-MM-DD (UTC)
	Total        int            `json:"total"`
	ByKind       map[string]int `json:"by_kind,omitempty"`
	FellBackReal int            `json:"fell_back_real"`
	Taxonomy     map[string]int `json:"taxonomy,omitempty"`

	// 每日趋势图只画 recall（recall_dual 只在成功后写、质量门低频，混在一起
	// 会重复计数）。成功数 = RecallTotal - 各类回退；空候选单列，不算故障。
	RecallTotal        int `json:"recall_total"`
	RecallFellBackReal int `json:"recall_fell_back_real"`
	RecallNoCandidates int `json:"recall_no_candidates"`
	// RecallSkippedBudget 是按设计跳过的条数（objective 超预算），不属于故障。
	RecallSkippedBudget int            `json:"recall_skipped_budget"`
	RecallTaxonomy      map[string]int `json:"recall_taxonomy,omitempty"`
}

// JevFreshness 是某个 kind 的数据新鲜度。
type JevFreshness struct {
	Kind       string `json:"kind"`
	LastAt     string `json:"last_at,omitempty"`
	AgeSeconds int64  `json:"age_seconds"`
	Stale      bool   `json:"stale"`
}

// JevModelStatus 是 Ollaya /api/ps 里的单个模型。
type JevModelStatus struct {
	Name          string `json:"name"`
	Loaded        bool   `json:"loaded"`
	Size          int64  `json:"size,omitempty"`
	SizeVRAM      int64  `json:"size_vram,omitempty"`
	ContextLength int    `json:"context_length,omitempty"`
	Device        string `json:"device,omitempty"`
	ExpiresAt     string `json:"expires_at,omitempty"`
}

// JevServiceStatus 是 dashboard 对 Ollaya 的主动探测结果。
type JevServiceStatus struct {
	URL            string           `json:"url"`
	Reachable      bool             `json:"reachable"`
	ModelsKnown    bool             `json:"models_known"`
	LatencyMS      int64            `json:"latency_ms"`
	CheckedAt      string           `json:"checked_at"`
	Error          string           `json:"error,omitempty"`
	ExpectedModels []string         `json:"expected_models"`
	MissingModels  []string         `json:"missing_models,omitempty"`
	Models         []JevModelStatus `json:"models,omitempty"`
}

// JevFinding 是规则引擎的一条诊断。Filter 可直接驱动前端下钻。
type JevFinding struct {
	Severity string     `json:"severity"` // bad | warn | info | ok
	Code     string     `json:"code"`
	Title    string     `json:"title"`
	Detail   string     `json:"detail"`
	Action   string     `json:"action,omitempty"`
	Filter   *JevFilter `json:"filter,omitempty"`
}

// JevFilter 是前端最近流水列表的过滤条件。
type JevFilter struct {
	Kind         string `json:"kind,omitempty"`
	Role         string `json:"role,omitempty"`
	Reason       string `json:"reason,omitempty"`
	OnlyFailures bool   `json:"only_failures,omitempty"`
}

// ─── 窗口聚合 ────────────────────────────────────────────────────────────────

// enrichJevStats 用全量流水补齐窗口、分类、新鲜度等派生字段。
// now 显式传入，便于测试固定时间。
func enrichJevStats(out *JevStatsResponse, recs []jevRecord, now time.Time) {
	now = now.UTC()
	out.SchemaVersion = 2
	out.GeneratedAt = now.Format(time.RFC3339)
	out.Mode = "dual"
	if os.Getenv("CLAUDE_GO_DECISION_RECALL") == "1" {
		out.Mode = "enabled"
	}
	out.QualityMode = "dual"
	if os.Getenv("CLAUDE_GO_DECISION_QUALITY") == "0" {
		out.QualityMode = "off"
	}

	out.Windows = map[string]JevWindowStats{}
	windows := []struct {
		key string
		dur time.Duration
	}{
		{"today", 0},
		{"24h", 24 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"30d", 30 * 24 * time.Hour},
		{"all", 0},
	}
	for _, w := range windows {
		var since time.Time
		switch w.key {
		case "today":
			since = jevTodayStart(now)
		default:
			if w.dur > 0 {
				since = now.Add(-w.dur)
			}
		}
		withDaily := w.key != "24h"
		out.Windows[w.key] = summarizeWindow(w.key, recs, since, now, withDaily)
	}

	all := out.Windows["all"]
	out.Taxonomy = all.Taxonomy
	out.Freshness = buildFreshness(recs, now)
	out.QualityLastAt = all.QualityGate.LastAt
	out.QualityDistinct = all.QualityGate.DistinctScores
	// 顶层保留旧字段，同时把新增的新鲜度/去重信息同步过去。
	out.QualityGate.LastAt = out.QualityLastAt
	out.QualityGate.DistinctScores = out.QualityDistinct

	// 双跑覆盖率：每次 recall 成功才会写一条 recall_dual；比值明显 < 1
	// 说明后台观察槽满载丢了样本（观察数据缺失，但不影响检索）。
	if succ := all.ByKind["recall"] - all.FellBack["recall"]; succ > 0 {
		out.DualCoverage = float64(all.RecallDual.Count) / float64(succ)
	}
}

func summarizeWindow(key string, recs []jevRecord, since, now time.Time, withDaily bool) JevWindowStats {
	w := JevWindowStats{
		Key:            key,
		ByKind:         map[string]int{},
		ByModel:        map[string]int{},
		FellBack:       map[string]int{},
		FellBackReal:   map[string]int{},
		Latency:        map[string]JevLatencyStats{},
		LatencyOK:      map[string]JevLatencyStats{},
		Taxonomy:       map[string]int{},
		LastTaxonomyAt: map[string]string{},
		ByRole:         map[string]JevRoleStats{},
	}
	taxLast := map[string]time.Time{}

	latAll := map[string][]int64{}
	latOK := map[string][]int64{}
	confidences := []float64{}
	var candSum float64
	var withCand, emptyCand int

	var dualCount, dualAgree int
	var overlapSum, top1Sum, uniqueSum float64

	var qgCount, qgWithJev, qgFB int
	var qgLenSum, qgJevSum, qgDivSum float64
	qgByRole := map[string]*JevQualityRoleStats{}
	qgDistinct := map[string]struct{}{}
	var qgLast time.Time

	type roleAcc struct {
		count, fb, fbReal int
		tax               map[string]int
		last              time.Time
	}
	roles := map[string]*roleAcc{}
	daily := map[string]*JevDailyPoint{}
	var earliest, latest time.Time

	for _, r := range recs {
		t, ok := parseJevTime(r.At)
		if !ok {
			continue
		}
		if !since.IsZero() && t.Before(since) {
			continue
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
		if t.After(latest) {
			latest = t
		}

		w.Total++
		w.ByKind[r.Kind]++
		if r.Model != "" {
			w.ByModel[r.Model]++
		}

		reason := ""
		if r.FellBack {
			w.FellBack[r.Kind]++
			reason = classifyFailure(r)
			w.Taxonomy[reason]++
			if t.After(taxLast[reason]) {
				taxLast[reason] = t
			}
			if !skippedFallback(reason) {
				w.FellBackReal[r.Kind]++
			}
		}

		if r.LatencyMS > 0 {
			latAll[r.Kind] = append(latAll[r.Kind], r.LatencyMS)
			if !r.FellBack {
				latOK[r.Kind] = append(latOK[r.Kind], r.LatencyMS)
			}
		}

		role, _ := r.Extra["role"].(string)
		if role == "" {
			role = "_unknown"
		}
		ra := roles[role]
		if ra == nil {
			ra = &roleAcc{tax: map[string]int{}}
			roles[role] = ra
		}
		ra.count++
		if r.FellBack {
			ra.fb++
			ra.tax[reason]++
			if !skippedFallback(reason) {
				ra.fbReal++
			}
		}
		if t.After(ra.last) {
			ra.last = t
		}

		if withDaily {
			// 「今天」按本地日界线分桶，避免 CST 凌晨的流水被拆到 UTC 昨天。
			date := t.UTC().Format("2006-01-02")
			if key == "today" {
				date = t.In(jevLocalZone).Format("2006-01-02")
			}
			d := daily[date]
			if d == nil {
				d = &JevDailyPoint{Date: date, ByKind: map[string]int{}, Taxonomy: map[string]int{}}
				daily[date] = d
			}
			d.Total++
			d.ByKind[r.Kind]++
			if r.FellBack && !skippedFallback(reason) {
				d.FellBackReal++
				d.Taxonomy[reason]++
			}
			if r.Kind == "recall" {
				d.RecallTotal++
				if r.FellBack {
					// 两类「不算故障」的回退单独计，成功数才不会把它们算进去：
					//   1. 没活可判：0 个候选、只有 1 个候选（Choice 至少 2 项）；
					//   2. 按设计跳过：objective 超出提示词预算，直接走 BM25。
					if trivialFallback(reason) {
						d.RecallNoCandidates++
					} else if deliberateSkip(reason) {
						d.RecallSkippedBudget++
					} else {
						d.RecallFellBackReal++
						if d.RecallTaxonomy == nil {
							d.RecallTaxonomy = map[string]int{}
						}
						d.RecallTaxonomy[reason]++
					}
				}
			}
		}

		switch r.Kind {
		case "recall_dual":
			dualCount++
			bm25 := strSlice(r.Extra["bm25_picks"])
			jev := strSlice(r.Extra["jev_picks"])
			if equalStrSlice(bm25, jev) {
				dualAgree++
			}
			overlapSum += jaccard(bm25, jev)
			if len(bm25) > 0 && len(jev) > 0 && bm25[0] == jev[0] {
				top1Sum++
			}
			uniqueSum += float64(len(diff(jev, bm25))) / float64(max(1, len(jev)))

		case "recall":
			if c, ok := r.Extra["jev_confidence"].(float64); ok {
				confidences = append(confidences, c)
			}
			if nc, ok := r.Extra["n_candidates"].(float64); ok {
				candSum += nc
				if nc > 0 {
					withCand++
				} else {
					emptyCand++
				}
			}

		case "quality_gate":
			qgCount++
			if t.After(qgLast) {
				qgLast = t
			}
			rs := qgByRole[role]
			if rs == nil {
				rs = &JevQualityRoleStats{}
				qgByRole[role] = rs
			}
			rs.Count++
			lc, _ := r.Extra["length_conf"].(float64)
			if r.FellBack {
				qgFB++
				rs.FellBack++
			} else if jc, ok := r.Extra["jev_conf"].(float64); ok {
				qgWithJev++
				qgLenSum += lc
				qgJevSum += jc
				d := lc - jc
				if d < 0 {
					d = -d
				}
				qgDivSum += d
				qgDistinct[fmt.Sprintf("%s|%.3f|%.3f", role, lc, jc)] = struct{}{}
				den := rs.Count - rs.FellBack
				if den > 0 {
					rs.LengthConfAvg = (rs.LengthConfAvg*float64(den-1) + lc) / float64(den)
					rs.JevConfAvg = (rs.JevConfAvg*float64(den-1) + jc) / float64(den)
				}
			}
		}
	}

	if !earliest.IsZero() {
		w.Since = earliest.UTC().Format(time.RFC3339)
	}
	if !latest.IsZero() {
		w.Until = latest.UTC().Format(time.RFC3339)
	}

	if dualCount > 0 {
		w.RecallDual = JevRecallDualStats{
			Count:          dualCount,
			AgreeCount:     dualAgree,
			OverlapAvg:     overlapSum / float64(dualCount),
			Top1MatchRate:  top1Sum / float64(dualCount),
			UniqueToJevAvg: uniqueSum / float64(dualCount),
		}
	}

	w.Recall = JevRecallStats{
		Count:           len(confidences),
		WithCandidates:  withCand,
		EmptyCandidates: emptyCand,
	}
	if len(confidences) > 0 {
		sort.Float64s(confidences)
		w.Recall.ConfidenceAvg = avg(confidences)
		w.Recall.ConfidenceP50 = percentile(confidences, 0.5)
		w.Recall.ConfidenceP95 = percentile(confidences, 0.95)
	}
	if n := withCand + emptyCand; n > 0 {
		w.Recall.CandidatesAvg = candSum / float64(n)
	}

	if qgCount > 0 {
		w.QualityGate = JevQualityStats{
			Count:          qgCount,
			WithJevScore:   qgWithJev,
			FellBackCount:  qgFB,
			ByRole:         map[string]JevQualityRoleStats{},
			DistinctScores: len(qgDistinct),
		}
		if qgWithJev > 0 {
			w.QualityGate.LengthConfAvg = qgLenSum / float64(qgWithJev)
			w.QualityGate.JevConfAvg = qgJevSum / float64(qgWithJev)
			w.QualityGate.DivergenceAvg = qgDivSum / float64(qgWithJev)
		}
		if !qgLast.IsZero() {
			w.QualityGate.LastAt = qgLast.UTC().Format(time.RFC3339)
		}
		for role, rs := range qgByRole {
			w.QualityGate.ByRole[role] = *rs
		}
	}

	for kind, lats := range latAll {
		w.Latency[kind] = latencyStats(lats)
	}
	for kind, lats := range latOK {
		w.LatencyOK[kind] = latencyStats(lats)
	}

	for reason, t := range taxLast {
		w.LastTaxonomyAt[reason] = t.UTC().Format(time.RFC3339)
	}

	w.FBRealRate = ratio(sumIntMap(w.FellBackReal), w.Total)
	for role, ra := range roles {
		w.ByRole[role] = JevRoleStats{
			Count:        ra.count,
			FellBack:     ra.fb,
			FellBackReal: ra.fbReal,
			FBRealRate:   ratio(ra.fbReal, ra.count),
			TopReason:    topKey(ra.tax),
			LastAt:       fmtTime(ra.last),
		}
	}

	if withDaily {
		dates := make([]string, 0, len(daily))
		for d := range daily {
			dates = append(dates, d)
		}
		sort.Strings(dates)
		// all 窗口只保留最近 30 天，避免返回无限长的日序列。
		if key == "all" && len(dates) > 30 {
			dates = dates[len(dates)-30:]
		}
		w.Daily = make([]JevDailyPoint, 0, len(dates))
		for _, d := range dates {
			w.Daily = append(w.Daily, *daily[d])
		}
	}

	return w
}

// ─── 失败归因 ────────────────────────────────────────────────────────────────

// trivialFallback 是「没有可判的活」而非调用失败：0 个候选，或只有 1 个候选
// （Choice 至少需要 2 项，客户端已短路）。它们仍计入 fell_back（调用方确实走了
// BM25），但不计入真实回退率，否则会把经验库为空/候选不足误报成模型故障。
func trivialFallback(reason string) bool {
	return reason == "no_candidates" || reason == "too_few_candidates"
}

// deliberateSkip 是「按设计跳过 Jev 精判」，不是调用失败：objective 超出提示词
// 预算时直接走 BM25。这类记录耗时为毫秒级（根本没发请求），计入真实失败率只会
// 把面板染红、掩盖真正的模型故障。2026-12-13 实测近 24h 50/113 条全是这一类。
func deliberateSkip(reason string) bool {
	return reason == "objective_over_budget" || reason == "objective_constraints_over_budget"
}

// skippedFallback 汇总所有「没活可判/按设计不判」的回退，都不计入真实失败。
func skippedFallback(reason string) bool {
	return trivialFallback(reason) || deliberateSkip(reason)
}

// classifyFailure 把一次回退归到稳定类别。顺序很重要：
// 先判连接拒绝，再判超时，最后才看 "context"——否则
// "context deadline exceeded" 会被误判为上下文溢出。
func classifyFailure(r jevRecord) string {
	reason, _ := r.Extra["reason"].(string)
	if reason == "no_candidates" || reason == "too_few_candidates" {
		return reason
	}
	errStr, _ := r.Extra["error"].(string)
	e := strings.ToLower(errStr)
	switch {
	case strings.Contains(e, "connection refused"):
		return "connection_refused"
	case strings.Contains(e, "context deadline exceeded"),
		strings.Contains(e, "timeout"),
		strings.Contains(e, "timed out"):
		return "timeout"
	case strings.Contains(e, "tokens") &&
		(strings.Contains(e, "context holds") || strings.Contains(e, "prompt is")):
		return "context_overflow"
	case strings.Contains(e, "validation"),
		strings.Contains(e, "invalid_request"),
		strings.Contains(e, "criteria"),
		strings.Contains(e, "dictionary should"):
		return "schema"
	case strings.Contains(e, "http=5"), strings.Contains(e, "status 5"):
		return "http_5xx"
	case reason != "":
		return reason
	case errStr != "":
		return "other_error"
	default:
		return "unknown"
	}
}

// ─── 新鲜度 ──────────────────────────────────────────────────────────────────

func buildFreshness(recs []jevRecord, now time.Time) map[string]JevFreshness {
	last := map[string]time.Time{}
	for _, r := range recs {
		t, ok := parseJevTime(r.At)
		if !ok {
			continue
		}
		if t.After(last[r.Kind]) {
			last[r.Kind] = t
		}
	}
	// 召回类一天没新数据就提示；质量门本来就是低频观察，给 7 天。
	threshold := map[string]time.Duration{
		"recall":       24 * time.Hour,
		"recall_dual":  24 * time.Hour,
		"quality_gate": 7 * 24 * time.Hour,
	}
	out := map[string]JevFreshness{}
	for kind, t := range last {
		age := now.Sub(t)
		th, ok := threshold[kind]
		if !ok {
			th = 7 * 24 * time.Hour
		}
		out[kind] = JevFreshness{
			Kind:       kind,
			LastAt:     t.UTC().Format(time.RFC3339),
			AgeSeconds: int64(age.Seconds()),
			Stale:      age > th,
		}
	}
	return out
}

// ─── Ollaya 服务探测 ─────────────────────────────────────────────────────────

// probeJevService 主动查 Ollaya 的 /api/ps（模型驻留）与 /api/tags（存活）。
// 全程 2.5s 上限，失败只返回状态，不影响流水聚合。
func probeJevService() *JevServiceStatus {
	base := strings.TrimRight(os.Getenv("CLAUDE_GO_DECISION_URL"), "/")
	if base == "" {
		base = "http://127.0.0.1:11435"
	}
	st := &JevServiceStatus{
		URL:            base,
		CheckedAt:      time.Now().UTC().Format(time.RFC3339),
		ExpectedModels: []string{"snap:2b", "jeb:4b"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()

	start := time.Now()
	body, err := httpGetJSON(ctx, base+"/api/ps")
	st.LatencyMS = time.Since(start).Milliseconds()
	if err == nil {
		st.Reachable = true
		st.ModelsKnown = true
		var payload struct {
			Models []struct {
				Name          string `json:"name"`
				Size          int64  `json:"size"`
				SizeVRAM      int64  `json:"size_vram"`
				ContextLength int    `json:"context_length"`
				Device        string `json:"device"`
				ExpiresAt     string `json:"expires_at"`
			} `json:"models"`
		}
		if json.Unmarshal(body, &payload) == nil {
			for _, m := range payload.Models {
				st.Models = append(st.Models, JevModelStatus{
					Name:          m.Name,
					Loaded:        true,
					Size:          m.Size,
					SizeVRAM:      m.SizeVRAM,
					ContextLength: m.ContextLength,
					Device:        m.Device,
					ExpiresAt:     m.ExpiresAt,
				})
			}
		}
	} else {
		st.Error = "ps: " + err.Error()
		// /api/ps 失败时再用 /api/tags 判存活；tags 成功至少说明服务在。
		if _, err2 := httpGetJSON(ctx, base+"/api/tags"); err2 == nil {
			st.Reachable = true
			st.ModelsKnown = false
			st.Error = "ps 不可用，仅确认服务存活: " + err.Error()
		} else {
			st.Error += "; tags: " + err2.Error()
		}
	}

	if st.ModelsKnown {
		loaded := map[string]bool{}
		for _, m := range st.Models {
			loaded[m.Name] = true
		}
		for _, want := range st.ExpectedModels {
			if !loaded[want] {
				st.MissingModels = append(st.MissingModels, want)
			}
		}
	}
	return st
}

func httpGetJSON(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// ─── 规则诊断 ────────────────────────────────────────────────────────────────

// diagnoseJev 是确定性规则引擎：每条结论都给出数字证据和可执行动作，
// 不调用大模型。前端按 severity 排序展示，并可用 Filter 直接下钻流水。
func diagnoseJev(out *JevStatsResponse, now time.Time) []JevFinding {
	var fs []JevFinding
	add := func(sev, code, title, detail, action string, filter *JevFilter) {
		fs = append(fs, JevFinding{
			Severity: sev, Code: code, Title: title,
			Detail: detail, Action: action, Filter: filter,
		})
	}

	w24 := out.Windows["24h"]
	w7 := out.Windows["7d"]
	all := out.Windows["all"]

	// 1. 服务与模型
	if out.Service == nil {
		add("info", "service_unknown", "未探测到 Ollaya 状态",
			"dashboard 没有返回服务探测结果。", "检查 dashboard 的 CLAUDE_GO_DECISION_URL 与网络。", nil)
	} else if !out.Service.Reachable {
		add("bad", "service_unreachable", "Ollaya 决策服务不可达",
			fmt.Sprintf("探测 %s 失败：%s", out.Service.URL, out.Service.Error),
			"检查 ollaya.service 是否 active、宿主防火墙是否放行、以及 Pod 到 172.18.0.1 的连通性。", nil)
	} else if len(out.Service.MissingModels) > 0 {
		add("warn", "model_missing", "决策模型未驻留",
			fmt.Sprintf("服务可达，但 /api/ps 里缺少 %s。", strings.Join(out.Service.MissingModels, ", ")),
			"触发一次对应模型的调用或检查 Ollaya 的模型加载日志；模型未驻留时首次调用会明显变慢。", nil)
	}

	if all.Total == 0 {
		add("warn", "no_data", "没有决策流水",
			"当前 agentDB decision 日志为空，无法评估。", "确认 CLAUDE_GO_AGENTDB_URL 与 decision logger 配置。", nil)
		return sortFindings(fs)
	}

	// 2. 近期真实回退率（recall 单看，质量门低频另算）
	r24n, r24fb := w24.ByKind["recall"], w24.FellBackReal["recall"]
	r7n, r7fb := w7.ByKind["recall"], w7.FellBackReal["recall"]
	rAllN, rAllFb := all.ByKind["recall"], all.FellBackReal["recall"]
	rate24, rate7, rateAll := ratio(r24fb, r24n), ratio(r7fb, r7n), ratio(rAllFb, rAllN)

	if r24n >= 10 && rate24 > 0.20 {
		add("bad", "recent_fallback_bad", "近 24 小时召回回退率过高",
			fmt.Sprintf("recall %d 次，真实回退 %d 次（%.1f%%）。", r24n, r24fb, rate24*100),
			"先看下方失败归因：超时查 Ollaya 负载/驻留，拒连查各 Pod 的 CLAUDE_GO_DECISION_URL。",
			&JevFilter{Kind: "recall", OnlyFailures: true})
	} else if r24n >= 10 && rate24 > 0.05 {
		add("warn", "recent_fallback_warn", "近 24 小时召回回退率偏高",
			fmt.Sprintf("recall %d 次，真实回退 %d 次（%.1f%%）。", r24n, r24fb, rate24*100),
			"观察是否为短时抖动；持续偏高时按失败归因排查。",
			&JevFilter{Kind: "recall", OnlyFailures: true})
	}
	if r7n >= 20 && rate7 > 0.10 && rate24 <= 0.10 {
		add("warn", "recent7_fallback", "近 7 天召回回退率偏高",
			fmt.Sprintf("recall %d 次，真实回退 %d 次（%.1f%%）。", r7n, r7fb, rate7*100),
			"按失败归因定位；注意区分历史存量与近期新增。",
			&JevFilter{Kind: "recall", OnlyFailures: true})
	}
	if rAllN >= 100 && rateAll-rate7 > 0.20 {
		add("info", "historical_dilution", "全窗口回退率被历史拉高",
			fmt.Sprintf("全窗口 %.1f%%（%d/%d），近 7 天 %.1f%%（%d/%d）。大头在 7 天前。",
				rateAll*100, rAllFb, rAllN, rate7*100, r7fb, r7n),
			"看窗口切到「近 7 天/近 24 小时」判断当前是否仍有新增失败。", nil)
	}

	// 3. 失败归因
	realFails := func(tax map[string]int) int {
		n := 0
		for k, v := range tax {
			if !skippedFallback(k) {
				n += v
			}
		}
		return n
	}
	rf7 := realFails(w7.Taxonomy)
	t7 := w7.Taxonomy["timeout"]
	tAll := all.Taxonomy["timeout"]
	if t7 > 0 && rf7 >= 5 && float64(t7)/float64(rf7) > 0.5 {
		// 只在近 7 天仍占主导时告警。全量 600+ 条集中在 11/23–11/25 的
		// poster 流水线高峰期；之后再无超时，继续用全量报警会误导成当前故障。
		add("warn", "timeout_dominant", "超时是主要失败原因",
			fmt.Sprintf("近 7 天真实失败 %d 条，其中超时 %d 条（%.1f%%）。", rf7, t7, float64(t7)/float64(rf7)*100),
			"检查 Ollaya 是否被长任务占满、模型是否驻留；单机单模型时把观察并发降到 1，或缩短 prompt。",
			// 筛选不限定 kind：全量 taxonomy 含质量门的少量超时，限定 recall 会和
			// 结论条数对不上，用户会以为过滤丢了数据。
			&JevFilter{Reason: "timeout", OnlyFailures: true})
	} else if tAll > 0 {
		last := all.LastTaxonomyAt["timeout"]
		lastText := last
		if t, ok := parseJevTime(last); ok {
			lastText = t.UTC().Format("2006-01-02 15:04")
		}
		if t7 == 0 {
			add("info", "timeout_historical", "历史超时已停止",
				fmt.Sprintf("全窗口超时 %d 条，近 7 天 0 条；最后一次在 %s。", tAll, lastText),
				"无需处理，当前召回不受影响。若近 7 天再次出现，先看服务卡片的模型驻留/ctx，再把观察并发降到 1 或缩短 prompt。",
				&JevFilter{Reason: "timeout", OnlyFailures: true})
		} else {
			add("info", "timeout_sporadic", "近 7 天只有零星超时",
				fmt.Sprintf("近 7 天超时 %d 条（真实失败 %d 条）；最后一次在 %s。", t7, rf7, lastText),
				"占比不高时可观察；若继续增长，先看服务卡片的模型驻留/ctx，再把观察并发降到 1 或缩短 prompt。",
				&JevFilter{Reason: "timeout", OnlyFailures: true})
		}
	}
	if n := w7.Taxonomy["connection_refused"]; n > 0 {
		add("warn", "connection_refused", "近 7 天出现决策地址拒连",
			fmt.Sprintf("近 7 天 connection refused %d 条。", n),
			"检查对应 Deployment 的 CLAUDE_GO_DECISION_URL；Pod 内 127.0.0.1 不是宿主。",
			&JevFilter{Reason: "connection_refused", OnlyFailures: true})
	}
	if n := w7.Taxonomy["objective_over_budget"]; n > 0 {
		add("info", "objective_over_budget", "长目标主动跳过 Jev 精判",
			fmt.Sprintf("近 7 天 %d 条 recall 的 objective 在压缩后仍丢掉八成以上内容，已直接走 BM25（不计入真实失败率）。", n),
			"这是有意的 fail-open：snap:2b 只有 8192 上下文，压缩到 5k 后判断质量不如 BM25。长目标现在按「头部 + 约束行 + 尾部」抽取；仍触发说明没有可抽取的约束行。",
			&JevFilter{Reason: "objective_over_budget", OnlyFailures: true})
	}
	if n := w7.Taxonomy["objective_constraints_over_budget"]; n > 0 {
		add("info", "objective_constraints_over_budget", "约束行装不下，跳过 Jev 精判",
			fmt.Sprintf("近 7 天 %d 条 recall 的硬性约束行在 5k 预算内放不下，已直接走 BM25（不计入真实失败率）。", n),
			"缺约束的判断比 BM25 更差，所以不硬判。若这类占比升高，先看是不是同一任务被检索了两次（工作流已按紧凑 objective 判过，session 层不该再用整段 prompt 重跑）；确实是任务描述本身超预算时，应换更大上下文的决策模型。",
			&JevFilter{Reason: "objective_constraints_over_budget", OnlyFailures: true})
	}
	if n := w7.Taxonomy["context_overflow"]; n > 0 {
		add("warn", "context_overflow", "近 7 天出现 prompt 超上下文",
			fmt.Sprintf("近 7 天上下文溢出 %d 条。", n),
			"在调用前按模型上下文截断 objective/候选描述；snap:2b 只有 8192。",
			&JevFilter{Reason: "context_overflow", OnlyFailures: true})
	}
	if n := w7.Taxonomy["schema"]; n > 0 {
		add("warn", "schema_error", "近 7 天出现请求 schema 错误",
			fmt.Sprintf("近 7 天 schema 校验失败 %d 条。", n),
			"检查候选数是否 <2 或选项字典是否为空；这类应在调用前短路，不应打到模型。",
			&JevFilter{Reason: "schema", OnlyFailures: true})
	}

	// 4. 延迟余量
	budgetMS := int64(15000)
	if out.Mode == "enabled" {
		budgetMS = 8000
	}
	if lat := w24.LatencyOK["recall"]; lat.Count >= 10 && lat.P95 > budgetMS*6/10 {
		add("warn", "latency_near_budget", "召回决策延迟接近超时预算",
			fmt.Sprintf("近 24h 成功调用 P95=%dms，预算 %dms。", lat.P95, budgetMS),
			"模型常驻/降低并发；生效模式下 8s 超时会直接回退 BM25。", nil)
	}
	if lat := all.LatencyOK["quality_gate"]; lat.Count >= 5 && lat.P95 > 45000 {
		add("info", "quality_latency_high", "质量门单次打分很慢",
			fmt.Sprintf("质量门成功调用 P95=%dms（n=%d）。", lat.P95, lat.Count),
			"jeb:4b 不适合同步门禁；保持后台观察或换更小模型。", nil)
	}

	// 5. 质量门可用性
	if all.QualityGate.Count == 0 {
		add("info", "quality_gate_absent", "质量门没有样本",
			"decision 流水里没有 quality_gate。", "确认 CLAUDE_GO_DECISION_QUALITY 是否被设为 0。", nil)
	} else {
		if out.QualityLastAt != "" {
			if t, ok := parseJevTime(out.QualityLastAt); ok {
				age := now.Sub(t)
				if age > 7*24*time.Hour {
					add("info", "quality_gate_stale", "质量门数据已过期",
						fmt.Sprintf("最后一条在 %s（%.0f 天前），之后没有新样本。",
							t.UTC().Format("2006-01-02 15:04"), age.Hours()/24),
						"质量门指标目前不可评估；确认它是否还在实际工作流里被调用。", nil)
				}
			}
		}
		if all.QualityGate.WithJevScore < 30 {
			add("info", "quality_gate_low_n", "质量门样本不足",
				fmt.Sprintf("拿到 Jev 真分数 %d 条，低于 30 条的评估门槛。", all.QualityGate.WithJevScore),
				"继续攒样本，或明确质量门只做抽样观察、不用于切换决策。", nil)
		}
		if all.QualityGate.WithJevScore >= 4 && out.QualityDistinct < all.QualityGate.WithJevScore/2 {
			add("info", "quality_gate_duplicate", "质量门样本不独立",
				fmt.Sprintf("有分数 %d 条，但只有 %d 组不同的 (role,length,jev) 组合。",
					all.QualityGate.WithJevScore, out.QualityDistinct),
				"重复 payload 会让均值/分歧虚高；评估时按去重后的样本数看。", nil)
		}
	}

	// 6. 双跑观察质量
	if succ := all.ByKind["recall"] - all.FellBack["recall"]; succ >= 20 && out.DualCoverage < 0.8 {
		add("warn", "dual_observer_drop", "双跑观察样本有丢失",
			fmt.Sprintf("recall 成功 %d 次，但只有 %d 条 recall_dual（覆盖 %.0f%%）。",
				succ, all.RecallDual.Count, out.DualCoverage*100),
			"后台观察槽只有 2 个，满载会丢弃观察；不影响检索，但会影响对照样本量。", nil)
	}
	if n := all.ByKind["recall"]; n > 0 {
		if er := ratio(all.Recall.EmptyCandidates, n); er > 0.05 {
			add("info", "empty_candidates", "空候选比例偏高",
				fmt.Sprintf("recall %d 次，其中空候选 %d 次（%.1f%%）。", n, all.Recall.EmptyCandidates, er*100),
				"说明经验库对该类任务覆盖不足；低置信更可能是没货，不是模型不行。",
				&JevFilter{Kind: "recall", Reason: "no_candidates", OnlyFailures: true})
		}
	}

	// 7. 模式说明（始终给出，避免把观察模式当生效模式读）
	if out.Mode == "dual" {
		add("info", "mode_dual", "当前是双跑观察模式",
			"CLAUDE_GO_DECISION_RECALL 未设为 1，Jev 只记录判断，不改变 BM25 返回；回退不影响召回主链。",
			"要用 Jev 生效，先看 Top1/Jaccard 与下游真值，再切 CLAUDE_GO_DECISION_RECALL=1。", nil)
	}

	// 8. 全绿
	hasProblem := false
	for _, f := range fs {
		if f.Severity == "bad" || f.Severity == "warn" {
			hasProblem = true
			break
		}
	}
	if !hasProblem {
		add("ok", "all_ok", "未发现需要处理的异常",
			fmt.Sprintf("全窗口 %d 条流水，近 24h recall %d 次、真实回退 %d 次。", all.Total, r24n, r24fb),
			"继续观察；历史高回退请看时间窗，不要按全窗口读数判断当前状态。", nil)
	}

	return sortFindings(fs)
}

// jevLocalZone 是本地面板「今天」的日界线：宿主 / Engine 面板都按中国本地零点
// 计算，dashboard Pod 默认 UTC，不能直接用 time.Local（否则会把今天算成 UTC 日）。
var jevLocalZone = time.FixedZone("CST", 8*60*60)

func jevTodayStart(now time.Time) time.Time {
	local := now.In(jevLocalZone)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, jevLocalZone).UTC()
}

func jevWindowLabel(key string) string {
	switch key {
	case "today":
		return "今天"
	case "24h":
		return "近 24 小时"
	case "7d":
		return "近 7 天"
	case "30d":
		return "近 30 天"
	default:
		return "全部"
	}
}

// diagnoseJevWindow 只基于所选窗口的聚合给出确定性诊断，避免把全量历史
// 存量（7 天前的一次性超时等）套到「今天」窗口的结论上。服务探测是实时
// 状态，不属于时间窗统计。
func diagnoseJevWindow(out *JevStatsResponse, key string, now time.Time) []JevFinding {
	w, ok := out.Windows[key]
	if !ok {
		return nil
	}
	var fs []JevFinding
	add := func(sev, code, title, detail, action string, filter *JevFilter) {
		fs = append(fs, JevFinding{
			Severity: sev, Code: code, Title: title,
			Detail: detail, Action: action, Filter: filter,
		})
	}
	label := jevWindowLabel(key)

	// 1. 服务与模型（实时状态）
	switch {
	case out.Service == nil:
		add("info", "service_unknown", "未探测到 Ollaya 状态",
			"dashboard 没有返回服务探测结果。", "检查 dashboard 的 CLAUDE_GO_DECISION_URL 与网络。", nil)
	case !out.Service.Reachable:
		add("bad", "service_unreachable", "Ollaya 决策服务不可达",
			fmt.Sprintf("探测 %s 失败：%s", out.Service.URL, out.Service.Error),
			"检查 ollaya.service 是否 active、宿主防火墙是否放行、以及 Pod 到 172.18.0.1 的连通性。", nil)
	case len(out.Service.MissingModels) > 0:
		add("warn", "model_missing", "决策模型未驻留",
			fmt.Sprintf("服务可达，但 /api/ps 里缺少 %s。", strings.Join(out.Service.MissingModels, ", ")),
			"触发一次对应模型的调用或检查 Ollaya 的模型加载日志；模型未驻留时首次调用会明显变慢。", nil)
	}

	all := out.Windows["all"]
	if all.Total == 0 {
		add("warn", "no_data", "没有决策流水",
			"当前 agentDB decision 日志为空，无法评估。", "确认 CLAUDE_GO_AGENTDB_URL 与 decision logger 配置。", nil)
		return sortFindings(fs)
	}
	if w.Total == 0 {
		add("info", "window_no_data", fmt.Sprintf("%s没有决策流水", label),
			fmt.Sprintf("%s窗口内没有 decision 记录；全窗口共 %d 条。", label, all.Total),
			"切到「30 天」或「全部」查看历史；如果当前仍有调用，确认 decision logger 是否在写。", nil)
		return sortFindings(fs)
	}

	// 2. 当前窗口的真实回退率（recall 主路径，不含预算/空候选跳过）
	n := w.ByKind["recall"]
	fb := w.FellBackReal["recall"]
	rate := ratio(fb, n)
	if n >= 10 && rate > 0.20 {
		add("bad", "fallback_rate_bad", fmt.Sprintf("%s召回真实回退率过高", label),
			fmt.Sprintf("recall %d 次，真实回退 %d 次（%.1f%%）。", n, fb, rate*100),
			"先看下方失败归因：超时查 Ollaya 负载/驻留，拒连查各 Pod 的 CLAUDE_GO_DECISION_URL。",
			&JevFilter{Kind: "recall", OnlyFailures: true})
	} else if n >= 10 && rate > 0.05 {
		add("warn", "fallback_rate_warn", fmt.Sprintf("%s召回真实回退率偏高", label),
			fmt.Sprintf("recall %d 次，真实回退 %d 次（%.1f%%）。", n, fb, rate*100),
			"观察是否为短时抖动；持续偏高时按失败归因排查。",
			&JevFilter{Kind: "recall", OnlyFailures: true})
	}

	// 3. 失败归因（只统计当前窗口）
	realFails := func(tax map[string]int) int {
		total := 0
		for k, v := range tax {
			if !skippedFallback(k) {
				total += v
			}
		}
		return total
	}
	rf := realFails(w.Taxonomy)
	if t := w.Taxonomy["timeout"]; t > 0 {
		if rf >= 5 && float64(t)/float64(rf) > 0.5 {
			add("warn", "timeout_dominant", "超时是主要失败原因",
				fmt.Sprintf("%s真实失败 %d 条，其中超时 %d 条（%.1f%%）。", label, rf, t, float64(t)/float64(rf)*100),
				"检查 Ollaya 是否被长任务占满、模型是否驻留；单机单模型时把观察并发降到 1，或缩短 prompt。",
				&JevFilter{Reason: "timeout", OnlyFailures: true})
		} else {
			last := w.LastTaxonomyAt["timeout"]
			if ts, ok := parseJevTime(last); ok {
				last = ts.UTC().Format("2006-01-02 15:04")
			}
			add("info", "timeout_sporadic", "存在零星超时",
				fmt.Sprintf("%s超时 %d 条（真实失败 %d 条）；最后一次在 %s。", label, t, rf, last),
				"占比不高时可观察；若继续增长，先看服务卡片的模型驻留/ctx，再把观察并发降到 1 或缩短 prompt。",
				&JevFilter{Reason: "timeout", OnlyFailures: true})
		}
	}
	if n := w.Taxonomy["connection_refused"]; n > 0 {
		add("warn", "connection_refused", fmt.Sprintf("%s出现决策地址拒连", label),
			fmt.Sprintf("%s connection refused %d 条。", label, n),
			"检查对应 Deployment 的 CLAUDE_GO_DECISION_URL；Pod 内 127.0.0.1 不是宿主。",
			&JevFilter{Reason: "connection_refused", OnlyFailures: true})
	}
	if n := w.Taxonomy["objective_over_budget"]; n > 0 {
		add("info", "objective_over_budget", "长目标主动跳过 Jev 精判",
			fmt.Sprintf("%s %d 条 recall 的 objective 在压缩后仍丢掉八成以上内容，已直接走 BM25（不计入真实失败率）。", label, n),
			"这是有意的 fail-open：snap:2b 只有 8192 上下文，压缩到 5k 后判断质量不如 BM25。",
			&JevFilter{Reason: "objective_over_budget", OnlyFailures: true})
	}
	if n := w.Taxonomy["objective_constraints_over_budget"]; n > 0 {
		add("info", "objective_constraints_over_budget", "约束行装不下，跳过 Jev 精判",
			fmt.Sprintf("%s %d 条 recall 的硬性约束行在 5k 预算内放不下，已直接走 BM25（不计入真实失败率）。", label, n),
			"缺约束的判断比 BM25 更差，所以不硬判；确实是任务描述本身超预算时，应换更大上下文的决策模型。",
			&JevFilter{Reason: "objective_constraints_over_budget", OnlyFailures: true})
	}
	if n := w.Taxonomy["context_overflow"]; n > 0 {
		add("warn", "context_overflow", fmt.Sprintf("%s出现 prompt 超上下文", label),
			fmt.Sprintf("%s上下文溢出 %d 条。", label, n),
			"在调用前按模型上下文截断 objective/候选描述；snap:2b 只有 8192。",
			&JevFilter{Reason: "context_overflow", OnlyFailures: true})
	}
	if n := w.Taxonomy["schema"]; n > 0 {
		add("warn", "schema_error", fmt.Sprintf("%s出现请求 schema 错误", label),
			fmt.Sprintf("%s schema 校验失败 %d 条。", label, n),
			"检查候选数是否 <2 或选项字典是否为空；这类应在调用前短路，不应打到模型。",
			&JevFilter{Reason: "schema", OnlyFailures: true})
	}

	// 4. 延迟余量（当前窗口）
	budgetMS := int64(15000)
	if out.Mode == "enabled" {
		budgetMS = 8000
	}
	if lat := w.LatencyOK["recall"]; lat.Count >= 10 && lat.P95 > budgetMS*6/10 {
		add("warn", "latency_near_budget", "召回决策延迟接近超时预算",
			fmt.Sprintf("%s成功调用 P95=%dms，预算 %dms。", label, lat.P95, budgetMS),
			"模型常驻/降低并发；生效模式下 8s 超时会直接回退 BM25。", nil)
	}
	if lat := w.LatencyOK["quality_gate"]; lat.Count >= 5 && lat.P95 > 45000 {
		add("info", "quality_latency_high", "质量门单次打分很慢",
			fmt.Sprintf("%s质量门成功调用 P95=%dms（n=%d）。", label, lat.P95, lat.Count),
			"jeb:4b 不适合同步门禁；保持后台观察或换更小模型。", nil)
	}

	// 5. 质量门可用性（当前窗口；窗口内无样本只说明这段时间没跑团队任务）
	if w.QualityGate.Count == 0 {
		add("info", "quality_gate_absent", fmt.Sprintf("%s没有质量门样本", label),
			fmt.Sprintf("%s窗口内没有 quality_gate；它只在团队/swarm 任务抽样写入，普通会话不会写。全窗口共 %d 条。", label, all.QualityGate.Count),
			"不是故障；需要看历史样本时切到「30 天」或「全部」。", nil)
	} else {
		if w.QualityGate.WithJevScore < 30 {
			add("info", "quality_gate_low_n", "质量门样本不足",
				fmt.Sprintf("%s拿到 Jev 真分数 %d 条，低于 30 条的评估门槛。", label, w.QualityGate.WithJevScore),
				"继续攒样本，或明确质量门只做抽样观察、不用于切换决策。", nil)
		}
		if w.QualityGate.WithJevScore >= 4 && w.QualityGate.DistinctScores < w.QualityGate.WithJevScore/2 {
			add("info", "quality_gate_duplicate", "质量门样本不独立",
				fmt.Sprintf("%s有分数 %d 条，但只有 %d 组不同的 (role,length,jev) 组合。", label,
					w.QualityGate.WithJevScore, w.QualityGate.DistinctScores),
				"重复 payload 会让均值/分歧虚高；评估时按去重后的样本数看。", nil)
		}
	}

	// 6. 双跑观察质量（当前窗口）
	if succ := w.ByKind["recall"] - w.FellBack["recall"]; succ >= 20 {
		if cov := ratio(w.RecallDual.Count, succ); cov < 0.8 {
			add("warn", "dual_observer_drop", "双跑观察样本有丢失",
				fmt.Sprintf("%s recall 成功 %d 次，但只有 %d 条 recall_dual（覆盖 %.0f%%）。", label, succ, w.RecallDual.Count, cov*100),
				"后台观察槽只有 2 个，满载会丢弃观察；不影响检索，但会影响对照样本量。", nil)
		}
	}
	if n > 0 {
		if er := ratio(w.Recall.EmptyCandidates, n); er > 0.05 {
			add("info", "empty_candidates", "空候选比例偏高",
				fmt.Sprintf("%s recall %d 次，其中空候选 %d 次（%.1f%%）。", label, n, w.Recall.EmptyCandidates, er*100),
				"说明经验库对该类任务覆盖不足；低置信更可能是没货，不是模型不行。",
				&JevFilter{Kind: "recall", Reason: "no_candidates", OnlyFailures: true})
		}
	}

	// 7. 模式说明（始终给出，避免把观察模式当生效模式读）
	if out.Mode == "dual" {
		add("info", "mode_dual", "当前是双跑观察模式",
			"CLAUDE_GO_DECISION_RECALL 未设为 1，Jev 只记录判断，不改变 BM25 返回；回退不影响召回主链。",
			"要用 Jev 生效，先看 Top1/Jaccard 与下游真值，再切 CLAUDE_GO_DECISION_RECALL=1。", nil)
	}

	// 8. 当前窗口全绿
	hasProblem := false
	for _, f := range fs {
		if f.Severity == "bad" || f.Severity == "warn" {
			hasProblem = true
			break
		}
	}
	if !hasProblem {
		add("ok", "all_ok", fmt.Sprintf("%s未发现需要处理的异常", label),
			fmt.Sprintf("%s流水 %d 条，recall %d 次、真实回退 %d 次（%.1f%%）。", label, w.Total, n, fb, rate*100),
			"继续观察；切换时间窗可分别查看今天、7 天、30 天与全部。", nil)
	}
	return sortFindings(fs)
}

func sortFindings(fs []JevFinding) []JevFinding {
	rank := map[string]int{"bad": 0, "warn": 1, "info": 2, "ok": 3}
	sort.SliceStable(fs, func(i, j int) bool {
		return rank[fs[i].Severity] < rank[fs[j].Severity]
	})
	return fs
}

// ─── 小工具 ──────────────────────────────────────────────────────────────────

func parseJevTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func latencyStats(xs []int64) JevLatencyStats {
	if len(xs) == 0 {
		return JevLatencyStats{}
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	idx := int(float64(len(xs))*0.95+0.5) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(xs) {
		idx = len(xs) - 1
	}
	return JevLatencyStats{
		Count: len(xs),
		P50:   xs[len(xs)/2],
		P95:   xs[idx],
		Max:   xs[len(xs)-1],
	}
}

func ratio(a, b int) float64 {
	if b <= 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func sumIntMap(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

func topKey(m map[string]int) string {
	best, bestN := "", 0
	for k, v := range m {
		if v > bestN || (v == bestN && k < best) {
			best, bestN = k, v
		}
	}
	return best
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
