package memsync

// memd 记录 DTO（memory-experience-system-design.md §6.2 / §10.3）。
// 字段名与 memd HTTP 契约保持一致；不引入第三方依赖。

// Scope 是一个作用域轴，如 {"kind":"system","id":"LogDB"}。
type Scope struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// UnknownScope 是推不出作用域时的占位值（§11：不硬塞，仍可全局检索）。
var UnknownScope = Scope{Kind: "unknown", ID: "unknown"}

// Provenance 记录来源。
type Provenance struct {
	Source    string `json:"source"`
	Ref       string `json:"ref,omitempty"`
	Actor     string `json:"actor,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// Cue 是召回线索。
type Cue struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// Record 是 memd write 的 record 字段。
type Record struct {
	Content         string     `json:"content"`
	Kind            string     `json:"kind"`
	Layer           string     `json:"layer"`
	Scope           []Scope    `json:"scope"`
	ScopeConfidence float64    `json:"scope_confidence"`
	Trust           string     `json:"trust"`
	Provenance      Provenance `json:"provenance"`
	Anchors         []any      `json:"anchors"`
	Cues            []Cue      `json:"cues"`
	AntiCues        []any      `json:"anti_cues"`
}

// WriteRequest 是 POST /v1/mem/write 的请求体。
type WriteRequest struct {
	WriteID string `json:"write_id"`
	Lane    string `json:"lane"`
	Actor   string `json:"actor"`
	OwnerID string `json:"owner_id"`
	Record  Record `json:"record"`
	// ConfirmedScope 是用户显式确认的作用域；nil = 未确认，由 memd 按
	// record.scope 推断或返回 422 候选。服务端 DTO 是数组，不能发布尔值。
	ConfirmedScope    []Scope `json:"confirmed_scope,omitempty"`
	AllowUnknownScope bool    `json:"allow_unknown_scope,omitempty"`
	// AutoSupersede 为 true 时，memd 对高置信近重复/冲突候选自动建立 supersedes 链接。
	AutoSupersede bool `json:"auto_supersede,omitempty"`
}

// SearchRequest 是 POST /v1/mem/search 的请求体，字段对齐 §10.3。
// 服务端的 scope 是**单个对象**（include_scopes 才是数组）。
type SearchRequest struct {
	QueryText string `json:"query_text"`
	Scope     *Scope `json:"scope,omitempty"`
	TrustMin  string `json:"trust_min,omitempty"`
	TopK      int    `json:"top_k,omitempty"`
}

// Trust thresholds，按 §6.1 的等级排列。
const (
	TrustAuthoritative = "authoritative"
	TrustVerified      = "verified"
	TrustObserved      = "observed"
	TrustInferred      = "inferred"
	TrustImported      = "imported"
	TrustQuarantined   = "quarantined"
)

// IsAgentWritableTrust 判断 agent（writer 角色）能否直接写该 trust。
// §15.5：普通 agent 最高 writer，只能写 observed/inferred；verified 需 verifier
// 证据，authoritative 需 scope_authority。同步器与 MCP 写入都受此约束。
func IsAgentWritableTrust(trust string) bool {
	switch trust {
	case TrustObserved, TrustInferred, TrustImported:
		return true
	default:
		return false
	}
}
