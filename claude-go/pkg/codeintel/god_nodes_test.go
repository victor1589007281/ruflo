package codeintel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// writeGodGraphFixture 构造带数值 community 与跨语言节点的 graphify-out/graph.json。
//
// 度数设计（有向边 source->target）：
//   - TSHub（ts 测试文件）-> a0..a7：8 条出边，全仓总度数最高（8），用于验证过滤在 topN 之前生效。
//   - GoHub -> g0, g1（2 条出边），g2, g3 -> GoHub（2 条入边）：degree=4, inDegree=2, outDegree=2。
func writeGodGraphFixture(t *testing.T, repo string) {
	t.Helper()
	gfDir := filepath.Join(repo, "graphify-out")
	if err := os.MkdirAll(gfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	type node map[string]interface{}
	nodes := []node{
		{"id": "ts_hub", "label": "TSHub", "source_file": "v3/plugins/__tests__/hub.test.ts", "community": 12},
		{"id": "go_hub", "label": "GoHub", "source_file": "claude-go/pkg/engine.go", "community": 3},
	}
	links := []map[string]interface{}{}
	for i := 0; i < 8; i++ {
		id := "ts_dep" + string(rune('a'+i))
		nodes = append(nodes, node{"id": id, "label": "TSDep" + string(rune('a'+i)), "source_file": "v3/plugins/helper.ts", "community": 12})
		links = append(links, map[string]interface{}{"source": "ts_hub", "target": id, "relation": "imports"})
	}
	for _, pair := range [][2]string{
		{"go_hub", "g0"}, {"go_hub", "g1"}, {"g2", "go_hub"}, {"g3", "go_hub"},
	} {
		for _, id := range []string{pair[0], pair[1]} {
			found := false
			for _, n := range nodes {
				if n["id"] == id {
					found = true
					break
				}
			}
			if !found {
				nodes = append(nodes, node{"id": id, "label": "GoSym_" + id, "source_file": "claude-go/pkg/engine.go", "community": 3})
			}
		}
		links = append(links, map[string]interface{}{"source": pair[0], "target": pair[1], "relation": "calls"})
	}
	raw, err := json.Marshal(map[string]interface{}{"directed": true, "nodes": nodes, "links": links})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gfDir, "graph.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGodNodesRealDegreeAndScopeFilter(t *testing.T) {
	repo := t.TempDir()
	writeGodGraphFixture(t, repo)
	e := NewEngine(repo)

	// 不过滤：TS 测试 hub 度数 8 排第一，数值 community 不报错
	qr, err := e.GodNodes("main", "", 10)
	if err != nil {
		t.Fatalf("GodNodes failed: %v", err)
	}
	m := qr.Results.(map[string]interface{})
	top := m["top_nodes"].([]map[string]interface{})
	if len(top) == 0 || top[0]["label"] != "TSHub" {
		t.Fatalf("expected TSHub highest degree first, got %#v", top)
	}
	if top[0]["degree"] != 8 || top[0]["outDegree"] != 8 || top[0]["inDegree"] != 0 {
		t.Fatalf("unexpected TSHub degree fields: %#v", top[0])
	}

	// 找到 GoHub 验证 file/path/degree/inDegree/outDegree 与 community
	var goHub map[string]interface{}
	for _, n := range top {
		if n["label"] == "GoHub" {
			goHub = n
			break
		}
	}
	if goHub == nil {
		t.Fatalf("GoHub missing in top_nodes: %#v", top)
	}
	if goHub["degree"] != 4 || goHub["inDegree"] != 2 || goHub["outDegree"] != 2 {
		t.Fatalf("GoHub degree mismatch: %#v", goHub)
	}
	if goHub["file"] != "claude-go/pkg/engine.go" || goHub["path"] != "claude-go/pkg/engine.go" {
		t.Fatalf("GoHub file/path missing: %#v", goHub)
	}
	if goHub["community"] != "3" {
		t.Fatalf("numeric community should be normalized to string '3', got %#v", goHub["community"])
	}
	if s, _ := m["shardScope"].(string); s == "" || m["engine"] != "graphify_nollm" {
		t.Fatalf("shardScope/engine missing: %#v", m)
	}

	// shard 过滤：top_n=1 时也必须过滤后再截断，GoHub 胜出
	qr, err = e.GodNodes("main", "claude-go", 1)
	if err != nil {
		t.Fatalf("GodNodes shard filter failed: %v", err)
	}
	top = qr.Results.(map[string]interface{})["top_nodes"].([]map[string]interface{})
	if len(top) != 1 || top[0]["label"] != "GoHub" {
		t.Fatalf("shard filter must apply BEFORE topN cut, got %#v", top)
	}

	// language 过滤（shard 也可直接写语言关键字）
	qr, err = e.GodNodesWithScope("main", "ts", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	top = qr.Results.(map[string]interface{})["top_nodes"].([]map[string]interface{})
	if len(top) == 0 || top[0]["label"] != "TSHub" {
		t.Fatalf("shard=ts language keyword filter failed: %#v", top)
	}
}

func TestGodNodesMissingGraphReturnsClearErrorNoFallback(t *testing.T) {
	repo := t.TempDir() // 没有 graphify-out/graph.json
	e := NewEngine(repo)
	qr, err := e.GodNodes("main", "", 5)
	if err == nil || qr != nil {
		t.Fatalf("missing graph.json must return error (not NL BFS fallback), got qr=%#v err=%v", qr, err)
	}
	gf := NewGraphify(repo)
	gqr, gerr := gf.GodNodes("main", "", 5)
	if gerr == nil || gqr != nil {
		t.Fatalf("Graphify.GodNodes must also fail cleanly without graph.json, got %#v %v", gqr, gerr)
	}
}
