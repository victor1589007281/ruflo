package search

// gate.go —— 检索质量门。
//
// 质量门回答的是"这批结果够不够支撑一次调研", 不负责排序, 也不改写结果:
// 指标由 EvaluateQuality 在**融合前**的原始结果上计算, 这样多源重叠、重复
// URL 与域名集中度才是真实值; 融合后重复已被 RRF 去掉, 再算就恒为 0。
//
// 门禁失败不会让 Search 报错, 只把 passed/reason 放进响应, 由调用方决定
// 是否降级或继续检索。
import (
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// Quality 是搜索结果的质量指标, 对应设计文档 §5.4。
//
// 指标只用于判断"够不够用", 不参与排序; 排序由 RRF 负责。
type Quality struct {
	Domains         int       // 独立域名数
	DomainScoped    bool      // 调用方显式限定 allowed_domains，域名多样性门不适用
	HasSnippet      bool      // 是否至少有一条片段
	FreshRatio      float64   // 已发布时间落在时效窗口内的比例 (分母是有日期的条数)
	DatedResults    int       // 带发布时间的结果条数; FreshRatio 的分母
	FreshResults    int       // 有日期且落在时效窗口内的条数; freshGateHint 的分子
	NewestPublished time.Time // 有日期结果中最新的一篇; 零值表示没有任何日期
	LangMatch       float64   // 语言与请求匹配的比例
	// AcademicLang 是"请求中文、命中英文论文"的豁免条数 (见 academicLanguageMatch)。
	//
	// 它计入 LangMatch 的分子, 但单独留一份计数: 面板/日志看到 lang 通过率高时,
	// 需要能区分"结果真是中文"与"中文 query 命中英文一手论文被豁免"。
	AcademicLang   int
	Consensus      float64 // 被两个以上 provider 同时命中的 URL 比例
	DuplicateRatio float64 // 重复 canonical URL 的比例
	// AuthoritativeRatio 结果中来自官方/一手域名的比例。
	//
	// 只用于域名多样性那一条的例外: 官方文档/监管/统计站点本身就只有一两个
	// 域名, 要求 >=3 个独立域名会把"8 条全部来自 opentelemetry.io"判成不达标。
	// 它不降低片段/语言/重复/时效的门槛 —— 那几项与"来源是否权威"无关。
	AuthoritativeRatio float64
	// PlatformRatio 结果中来自大型 UGC/社区平台 (Reddit/知乎/小红书/掘金...) 的比例。
	//
	// 也只用于域名多样性那一条, 但与 AuthoritativeRatio 分开: 社区内容不是
	// "官方一手", 不能混进权威比例; 而同一平台内部作者成千上万, 全部来自
	// reddit.com 并不等于回声室。用户点名站点的查询 (「Reddit 上怎么评价」
	// 「微信读书上的书评」) 天然只命中一个域名, 2026-11-28 这类查询占域名门
	// 失败的绝大多数。
	PlatformRatio float64
}

// Pass 判断质量是否达标。
//
// 阈值来自设计文档 §5.4: 域名 >= 3、有片段、语言匹配 >= 0.6、
// 重复率 <= 0.5, 需要时效时新鲜比例 >= 0.3。金融链路不走这个门。
//
// 域名例外: 官方/一手来源占 >=80% 时, 单域名也视为达标。判据不是"域名少就放行"
// —— 3 条来自同一个博客仍然失败 (见 IsAuthoritativeDomain)。
//
// 时效例外: 无日期的结果**无法证明过期**, 不等于不新鲜。FreshRatio 的分母只算
// 有日期的条数; 有日期的结果不足 minDatedForFreshGate 条时, 时效门直接不适用
// (判不了就不判)。此前无日期一律计为不新鲜, 而 MCP 系 provider (parallel/exa)
// 经常不返回 published —— freshness=week 的学术查询 2026-11 月有 ~2/3 因此
// 挂在 fresh 上, 结果本身却有 10 条可用, 红灯全是口径误报。
func (q Quality) Pass(freshnessRequired bool) bool {
	freshOK := !freshnessRequired ||
		q.DatedResults < minDatedForFreshGate ||
		q.FreshRatio >= 0.3
	return (q.DomainScoped || q.Domains >= 3 || q.AuthoritativeRatio >= 0.8 || q.PlatformRatio >= 0.8) &&
		q.HasSnippet &&
		q.LangMatch >= 0.6 &&
		q.DuplicateRatio <= 0.5 &&
		freshOK
}

// minDatedForFreshGate 是时效门生效所需的最少有日期条数。低于它时样本太小,
// "新鲜比例"没有统计意义, 门不判 (而不是判不过)。
const minDatedForFreshGate = 3

// EvaluateQuality 按请求计算质量指标。
//
// results 是融合前的原始结果, 这样 DuplicateRatio 才能反映多源重叠;
// 若传融合后的结果, 重复已被 RRF 去掉, 该指标会恒为 0。
func EvaluateQuality(results []Result, req SearchRequest) Quality {
	return evaluateQualityAt(results, req, time.Now())
}

// evaluateQualityAt 是可注入 now 的实现, 便于测试时效指标。
func evaluateQualityAt(results []Result, req SearchRequest, now time.Time) Quality {
	q := Quality{LangMatch: 1, DomainScoped: len(req.AllowedDomains) > 0}
	if len(results) == 0 {
		q.LangMatch = 0
		return q
	}

	domains := make(map[string]struct{})
	canonicalCount := make(map[string]int)
	providerURLs := make(map[string]map[string]struct{})
	window := freshnessWindow(req.Freshness)
	var fresh int
	var langMatch int
	var authoritative int
	var platform int

	for _, r := range results {
		host := canonicalHost(r.URL)
		if host != "" {
			domains[host] = struct{}{}
			if IsAuthoritativeDomain(host) {
				authoritative++
			}
			if IsPlatformDomain(host) {
				platform++
			}
		}
		canon := CanonicalURL(r.URL)
		canonicalCount[canon]++
		if r.Provider != "" {
			set := providerURLs[canon]
			if set == nil {
				set = make(map[string]struct{})
				providerURLs[canon] = set
			}
			set[r.Provider] = struct{}{}
		}

		if strings.TrimSpace(r.Snippet) != "" {
			q.HasSnippet = true
		}
		if !r.Published.IsZero() {
			q.DatedResults++
			if r.Published.After(q.NewestPublished) {
				q.NewestPublished = r.Published
			}
			if !r.Published.Before(now.Add(-window)) {
				fresh++
			}
		}
		if languageMatches(r, req.Language) {
			langMatch++
		} else if academicLanguageMatch(r, req.Language) {
			// 中文 query → 英文论文: 这是**正确召回**, 不是语言不匹配。
			langMatch++
			q.AcademicLang++
		}
	}

	q.Domains = len(domains)
	q.FreshResults = fresh
	// AuthoritativeRatio/LangMatch/DuplicateRatio 以"原始结果条数"为分母;
	// DuplicateRatio 等价于 1 - 唯一 canonical URL 数/总条数, 0.5 表示一半是重复。
	// FreshRatio 例外: 分母只算有日期的条数 —— 无日期是"无法判断", 不是"过期"。
	q.AuthoritativeRatio = float64(authoritative) / float64(len(results))
	q.PlatformRatio = float64(platform) / float64(len(results))
	if q.DatedResults > 0 {
		q.FreshRatio = float64(fresh) / float64(q.DatedResults)
	}
	q.LangMatch = float64(langMatch) / float64(len(results))
	q.DuplicateRatio = float64(len(results)-len(canonicalCount)) / float64(len(results))

	// Consensus 以**唯一 URL 数**为分母 (不是总条数): 它衡量"有多少比例的资源
	// 被两个以上源同时命中", 重复条目不应该让共识看起来更高。
	var consensus int
	for _, providers := range providerURLs {
		if len(providers) >= 2 {
			consensus++
		}
	}
	q.Consensus = float64(consensus) / float64(len(canonicalCount))
	return q
}

// freshnessRequired 判断本次请求是否必须满足时效比例。
func freshnessRequired(freshness string) bool {
	switch strings.ToLower(strings.TrimSpace(freshness)) {
	case "day", "week":
		return true
	default:
		return false
	}
}

// freshnessWindow 返回"新鲜"的判定窗口。
func freshnessWindow(freshness string) time.Duration {
	switch strings.ToLower(strings.TrimSpace(freshness)) {
	case "day":
		return 24 * time.Hour
	case "week":
		return 7 * 24 * time.Hour
	case "month":
		return 30 * 24 * time.Hour
	case "year":
		return 365 * 24 * time.Hour
	default:
		return 30 * 24 * time.Hour
	}
}

// canonicalHost 返回 URL 的规范化 host (去 www. 前缀, 小写)。
func canonicalHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	return host
}

// authoritativeSuffixes 官方/监管/标准类域名后缀。按 label 边界匹配:
// "sec.gov" 命中 ".gov", "fakegov" 不命中。
var authoritativeSuffixes = []string{
	".gov", ".gov.cn", ".gov.uk", ".gov.au", ".go.jp", ".gob.es", ".gouv.fr",
	".govt.nz", ".gc.ca", ".admin.ch", ".europa.eu", ".int",
}

// authoritativeHosts 没有官方后缀、但本身就是一手来源的站点。
//
// 这张表只服务于"域名多样性例外": 漏掉一个站点最多是退回旧的 >=3 域名判据
// (行为不变), 误加一个非权威站点才会真正放低门槛。因此只收标准组织、统计/
// 监管机构、官方文档站与交易所披露平台。
var authoritativeHosts = map[string]struct{}{
	"opentelemetry.io": {},
	"w3.org":           {},
	"ietf.org":         {},
	"rfc-editor.org":   {},
	"iana.org":         {},
	"unicode.org":      {},
	"doi.org":          {},
	"crossref.org":     {},
	"imf.org":          {},
	"worldbank.org":    {},
	"oecd.org":         {},
	"bis.org":          {},
	"un.org":           {},
	"wto.org":          {},
	"iea.org":          {},
	"unctad.org":       {},
	// 交易所/上市公司披露平台: 财报与公告的一手来源。
	"sse.com.cn":    {},
	"szse.cn":       {},
	"hkex.com.hk":   {},
	"cninfo.com.cn": {},
	// 中国政府网: 国务院政策文件库的一手域名。必须显式列出来 —— 它去掉 www.
	// 之后就是 apex "gov.cn", 而 ".gov.cn" 后缀判据要求点号在前 (子域如
	// pbc.gov.cn 命中, apex 本身不命中), 漏了会被判成非权威, 政策查询只有
	// 一两条时整轮 gate=domains 不过。
	"gov.cn": {},
	// 开放获取的会议/期刊与论文库: proceedings、摘要页就是原文或唯一落地页。
	// 数据库/AI 学术查询常只命中一两个会议域名, 不列入会把正确结果判成
	// domains 不达标。
	"usenix.org":            {},
	"vldb.org":              {},
	"sigmod.org":            {},
	"cidrdb.org":            {},
	"openproceedings.org":   {},
	"dagstuhl.de":           {},
	"dl.acm.org":            {},
	"ieeexplore.ieee.org":   {},
	"jmlr.org":              {},
	"proceedings.mlr.press": {},
	"openreview.net":        {},
	"neurips.cc":            {},
	"iclr.cc":               {},
	"icml.cc":               {},
	"aclweb.org":            {},
	"aaai.org":              {},
	"ijcai.org":             {},
	"thecvf.com":            {},
	"arxiv.org":             {},
	"jos.org.cn":            {},
	"ccf.org.cn":            {},
	// 数据库产品官方文档/发布说明: 功能矩阵、版本变更的一手来源。
	"postgresql.org":    {},
	"mysql.com":         {},
	"mariadb.com":       {},
	"duckdb.org":        {},
	"mongodb.com":       {},
	"redis.io":          {},
	"elastic.co":        {},
	"clickhouse.com":    {},
	"snowflake.com":     {},
	"databricks.com":    {},
	"pingcap.com":       {},
	"oceanbase.com":     {},
	"opengauss.org":     {},
	"starrocks.io":      {},
	"milvus.io":         {},
	"qdrant.tech":       {},
	"weaviate.io":       {},
	"neo4j.com":         {},
	"cockroachlabs.com": {},
	"yugabyte.com":      {},
	"couchbase.com":     {},
	"scylladb.com":      {},
	"questdb.io":        {},
	"timescale.com":     {},
	"influxdata.com":    {},
	"arangodb.com":      {},
	"singlestore.com":   {},
	"transwarp.io":      {},
	"kingbase.com.cn":   {},
	"dameng.com":        {},
	"aliyun.com":        {},
	"huawei.com":        {},
	"aws.amazon.com":    {},
	"cloudflare.com":    {},
	// 中间件/消息队列与数据湖仓的官方文档站。2026-12 的数据库日报里
	// RabbitMQ/Kafka/DuckDB 的版本与变更都只在这些站上有一手页面, 漏列会让
	// "8 条全来自 rabbitmq.com" 被域名门判成不达标。
	"rabbitmq.com":     {},
	"kafka.apache.org": {},
	// apache.org 是全部 Apache 项目的官方落地域 (kafka/spark/flink/arrow...),
	// 父域判据按 label 边界归并, 一并不会把非官方站放进来。
	"apache.org":        {},
	"github.blog":       {},
	"huggingface.co":    {},
	"strandsagents.com": {},
	// AI 厂商官方模型目录/文档/定价页。
	"openrouter.ai":   {},
	"mistral.ai":      {},
	"cohere.com":      {},
	"nvidia.com":      {},
	"deepseek.com":    {},
	"moonshot.cn":     {},
	"bigmodel.cn":     {},
	"volcengine.com":  {},
	"qwen.ai":         {},
	"minimax.io":      {},
	"together.ai":     {},
	"fireworks.ai":    {},
	"groq.com":        {},
	"cerebras.ai":     {},
	"perplexity.ai":   {},
	"blog.google":     {},
	"anthropic.com":   {},
	"openai.com":      {},
	"deepmind.google": {},
	"ai.meta.com":     {},
}

// IsAuthoritativeDomain 判断 host 是否属于官方/一手来源。
//
// host 先经 canonicalHost 的同一套归一 (小写、去 www.); 传入原始 URL 也可以。
// 公司投资者关系子域 (investor./ir.) 视为一手来源 —— 财报原文就在那里, 域名
// 列表无法穷举所有公司。
func IsAuthoritativeDomain(host string) bool {
	host = normalizeDomainHost(host)
	if host == "" {
		return false
	}
	if _, ok := authoritativeHosts[host]; ok {
		return true
	}
	// 子域视为同源: proceedings.iclr.cc / docs.clickhouse.com 与主域同属
	// 会议或厂商官方，不能因为多了一层子域就退回非权威。按 label 边界逐级
	// 去掉前缀，避免 "notexample.com" 这类拼接域名误命中。
	for h := host; strings.Contains(h, "."); {
		i := strings.IndexByte(h, '.')
		h = h[i+1:]
		if _, ok := authoritativeHosts[h]; ok {
			return true
		}
	}
	if strings.HasPrefix(host, "investor.") || strings.HasPrefix(host, "ir.") ||
		strings.Contains(host, ".investor.") || strings.Contains(host, ".ir.") {
		return true
	}
	for _, suffix := range authoritativeSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// normalizeDomainHost 把小写/去空白/去 www./必要时从 URL 取 host 的口径统一,
// 供权威域名与平台域名两张表共用。
func normalizeDomainHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if strings.Contains(host, "://") {
		host = canonicalHost(host)
	}
	return strings.TrimPrefix(host, "www.")
}

// platformHosts 是"同域不等于同源"的大型 UGC/社区平台。
//
// 这些站点的内容由大量独立作者产生, 全部结果来自一个域名不代表回声室, 因此
// 域名多样性门对它放行 (见 Quality.PlatformRatio)。它们**不是**权威一手来源,
// 不能进 authoritativeHosts —— 否则会把社区传言当成官方口径。
var platformHosts = map[string]struct{}{
	// 综合社区 / UGC
	"reddit.com":           {},
	"zhihu.com":            {},
	"xiaohongshu.com":      {},
	"douban.com":           {},
	"weibo.com":            {},
	"tieba.baidu.com":      {},
	"v2ex.com":             {},
	"news.ycombinator.com": {},
	"smzdm.com":            {},
	"bilibili.com":         {},
	"youtube.com":          {},
	"twitter.com":          {},
	"x.com":                {},
	// 技术社区 / 多人博客平台
	"juejin.cn":         {},
	"segmentfault.com":  {},
	"stackoverflow.com": {},
	"stackexchange.com": {},
	"github.com":        {},
	"medium.com":        {},
	"dev.to":            {},
	"substack.com":      {},
	// 阅读 / 书评
	"weread.qq.com": {},
	"goodreads.com": {},
}

// IsPlatformDomain 判断 host 是否属于大型 UGC/社区平台。子域视为同平台
// (old.reddit.com / gist.github.com), 按 label 边界逐级去掉前缀, 与
// IsAuthoritativeDomain 同一套写法, 避免 "notreddit.com" 这类拼接域名误命中。
func IsPlatformDomain(host string) bool {
	host = normalizeDomainHost(host)
	if host == "" {
		return false
	}
	if _, ok := platformHosts[host]; ok {
		return true
	}
	for h := host; strings.Contains(h, "."); {
		i := strings.IndexByte(h, '.')
		h = h[i+1:]
		if _, ok := platformHosts[h]; ok {
			return true
		}
	}
	return false
}

// academicHosts 是论文/会议/期刊的落地域名 (只收"页面本身就是论文或摘要页"的站)。
//
// 它只服务语言门的一条豁免, 不参与权威比例 (那张表另有 authoritativeHosts)。
// 为什么不合并: 权威表还包含厂商文档、交易所、政府站 —— 那些站的中文缺失不是
// 常态, 不该因为"权威"就放过语言不匹配。
var academicHosts = map[string]struct{}{
	"arxiv.org":               {},
	"doi.org":                 {},
	"dl.acm.org":              {},
	"ieeexplore.ieee.org":     {},
	"jmlr.org":                {},
	"proceedings.mlr.press":   {},
	"papers.nips.cc":          {},
	"openreview.net":          {},
	"neurips.cc":              {},
	"iclr.cc":                 {},
	"icml.cc":                 {},
	"aclweb.org":              {},
	"aaai.org":                {},
	"ijcai.org":               {},
	"thecvf.com":              {},
	"usenix.org":              {},
	"vldb.org":                {},
	"sigmod.org":              {},
	"cidrdb.org":              {},
	"openproceedings.org":     {},
	"dagstuhl.de":             {},
	"springer.com":            {},
	"sciencedirect.com":       {},
	"nature.com":              {},
	"science.org":             {},
	"acm.org":                 {},
	"ieee.org":                {},
	"biorxiv.org":             {},
	"medrxiv.org":             {},
	"ssrn.com":                {},
	"ncbi.nlm.nih.gov":        {},
	"pubmed.ncbi.nlm.nih.gov": {},
}

// isAcademicHost 判断 host 是否属于论文/会议/期刊站 (子域按 label 边界归并)。
func isAcademicHost(host string) bool {
	host = normalizeDomainHost(host)
	if host == "" {
		return false
	}
	if _, ok := academicHosts[host]; ok {
		return true
	}
	for h := host; strings.Contains(h, "."); {
		i := strings.IndexByte(h, '.')
		h = h[i+1:]
		if _, ok := academicHosts[h]; ok {
			return true
		}
	}
	return false
}

// academicLanguageMatch 判断一条语言不匹配的结果是否属于学术一手来源。
//
// 背景: 中文技术 query (「数据库内核 查询优化 分布式事务 论文」) 的正确召回
// 几乎全是英文论文 —— 这个领域没有中文一手文献。旧口径 want=zh 只接受 zh,
// 2026-12-07 因此把两条本来正确的学术检索判成 lang 失败, 日报只能在「数据缺口」
// 里解释"中文 query 触发 lang gate 失败"。豁免只对 en 生效、只对学术站生效:
// 中文 query 命中英文博客/新闻仍然算不匹配 (那本来就有中文来源可选)。
func academicLanguageMatch(r Result, want string) bool {
	if normalizeLang(want) != "zh" {
		return false
	}
	if !isAcademicHost(canonicalHost(r.URL)) {
		return false
	}
	got := normalizeLang(r.Lang)
	if got == "" {
		got = detectLanguage(r.Title + " " + r.Snippet)
	}
	return got == "en"
}

// languageMatches 判断结果是否匹配请求语言。
//
// 优先信任 Result.Lang; 为空时从标题与片段里推断: 汉字比例高视为 zh,
// 否则视为 en。请求语言为空时一律视为匹配。
//
// 口径是二分的: 请求 zh 只接受 zh, 其余语言 (含 en/other) 只排除 zh。
// 这意味着 en 请求会接受法语等非中文结果 —— 宁可放宽也不要把跨语言的一手
// 资料误判为不匹配; 真正需要严格语言匹配时应由 provider 侧的语言参数保证。
func languageMatches(r Result, want string) bool {
	want = normalizeLang(want)
	if want == "" {
		return true
	}
	got := normalizeLang(r.Lang)
	if got == "" {
		got = detectLanguage(r.Title + " " + r.Snippet)
	}
	if want == "zh" {
		return got == "zh"
	}
	return got != "zh"
}

// normalizeLang 把语言标签归一为 zh/en, 其它原样小写。
func normalizeLang(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "zh") {
		return "zh"
	}
	if strings.HasPrefix(s, "en") {
		return "en"
	}
	return s
}

// detectLanguage 用汉字占比做最小语言判定。
func detectLanguage(s string) string {
	var han, letters int
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
			letters++
		case unicode.IsLetter(r), unicode.IsDigit(r):
			letters++
		}
	}
	if letters == 0 {
		return ""
	}
	if float64(han)/float64(letters) >= 0.2 {
		return "zh"
	}
	return "en"
}

// gateReason 返回质量门失败原因, 通过时返回 "pass"。
//
// "fresh" 只在有日期样本足够 (>= minDatedForFreshGate) 且其中新鲜比例不足时
// 给出 —— 它现在的语义是"可验证的结果确实过期", 不再是"无法验证新鲜"。
func (q Quality) gateReason(freshness bool) string {
	switch {
	case !q.DomainScoped && q.Domains < 3 && q.AuthoritativeRatio < 0.8 && q.PlatformRatio < 0.8:
		return "domains"
	case !q.HasSnippet:
		return "snippet"
	case q.LangMatch < 0.6:
		return "lang"
	case q.DuplicateRatio > 0.5:
		return "duplicate"
	case freshness && q.DatedResults >= minDatedForFreshGate && q.FreshRatio < 0.3:
		return "fresh"
	default:
		return "pass"
	}
}

// freshGateHint 在时效门失败时生成给模型的下一步指令, 随响应的 gate_hint 字段
// 返回。
//
// 为什么放在响应里而不是工具描述: "fresh → 放宽一档重试" 的静态规则写进
// WebSearch description 与 agent 定义后, 2026-11-26 两轮实测跟进次数为 0 ——
// 静态文案没人看, 但错误发生当下的提示模型几乎必执行 (与 WebFetch 404 臆造
// 提示同一模式)。提示给两个互斥动作, 让模型按查询意图二选一, 而不是无条件
// 重试浪费配额。
func freshGateHint(q Quality, freshness string, now time.Time) string {
	f := strings.ToLower(strings.TrimSpace(freshness))
	windowLabel := "7 天"
	widenTo := "month"
	if f == "day" {
		windowLabel = "24 小时"
		widenTo = "week"
	}
	ageDays := 0
	if !q.NewestPublished.IsZero() {
		ageDays = int(now.Sub(q.NewestPublished).Hours() / 24)
	}
	return fmt.Sprintf("时效门未过: %d 条有日期结果中仅 %d 条发布于最近 %s 内 (最新一篇约 %d 天前), 未达 30%% 新鲜线。下一步二选一: ① 若查的是论文/版本发布等低频材料, 用相同 query、freshness=%s 重新调用 WebSearch 一次; ② 若确实只要最近 %s 的动态, 「窗口内无新增」本身就是有效结论, 写入数据缺口即可, 不要原样重搜。",
		q.DatedResults, q.FreshResults, windowLabel, ageDays, widenTo, windowLabel)
}
