package codeintel

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// gnStatus126IdentityJSON 模拟 GitNexus 1.6.12 status 在人类可读状态文本前输出的身份 JSON。
const gnStatus126IdentityJSON = `{"repo_path":"/home/victor/base/git/gitee/agentDB","branch":"master","commit":"df0684c284aee48e4602bc4911ae4a798361328f","indexed_at":"2026-12-26T18:07:00.974Z"}`

func TestGitNexusIndexedFromCombinedStatusOutputs(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "1.6.12 identity json + chinese up to date",
			raw: gnStatus126IdentityJSON + `
仓库: /home/victor/base/git/gitee/agentDB
分支: master
索引时间: 2026/12/27 02:07:00
索引提交: df0684c
当前提交: df0684c
索引内容：与覆盖的全部 701 个文件一致
状态: ✅ 已是最新
`,
			want: true,
		},
		{
			name: "1.6.12 identity json + english up to date",
			raw: gnStatus126IdentityJSON + `
Repository: /home/victor/base/git/gitee/agentDB
Branch: master
Indexed commit: df0684c
Current commit: df0684c
Status: ✅ up-to-date
`,
			want: true,
		},
		{
			name: "real 1.6.12 human output with embedded runner identity json",
			raw: `
  GitNexus Status (1.6.12)
仓库: /home/victor/base/git/gitee/agentDB
分支: master
索引时间: 2026/12/27 02:07:00
索引提交: df0684c
当前提交: df0684c
索引记录的分析器运行身份: {"schemaVersion":4,"cliVersion":"1.6.12"}
当前分析器运行身份: {"schemaVersion":4,"cliVersion":"1.6.12"}
索引内容：与覆盖的全部 701 个文件一致
状态: ✅ 已是最新
`,
			want: true,
		},
		{
			name: "identity json + chinese not indexed",
			raw: gnStatus126IdentityJSON + `
仓库: /home/victor/base/git/gitee/agentDB
仓库尚未索引。
运行： gitnexus analyze
`,
			want: false,
		},
		{
			name: "identity json + english not indexed",
			raw: gnStatus126IdentityJSON + `
Repository: /home/victor/base/git/gitee/agentDB
Repository not indexed.
Run: gitnexus analyze
`,
			want: false,
		},
		{
			name: "identity json + hyphenated not-indexed status",
			raw: gnStatus126IdentityJSON + `
Status: not-indexed
`,
			want: false,
		},
		{
			name: "identity json + chinese stale text",
			raw: gnStatus126IdentityJSON + `
索引提交: df0684c
当前提交: abc1234
状态: ⚠️ 已过期（重新运行 gitnexus analyze）
`,
			want: false,
		},
		{
			name: "identity json + english stale text",
			raw: gnStatus126IdentityJSON + `
Indexed commit: df0684c
Current commit: abc1234
Status: ⚠️ stale (re-run gitnexus analyze)
`,
			want: false,
		},
		{
			name: "identity json status stale field",
			raw:  `{"repo_path":"/tmp/repo","branch":"main","status":"stale"}`,
			want: false,
		},
		{
			name: "identity json with stale string in repo path stays indexed",
			raw: `{"repo_path":"/tmp/stale-repo","branch":"main"}
索引提交: df0684c
状态: ✅ 已是最新
`,
			want: true,
		},
		{
			name: "legacy plain chinese up to date",
			raw: `仓库: /tmp/repo
索引提交: abc1234
状态: ✅ 已是最新
`,
			want: true,
		},
		{
			name: "legacy plain english up to date",
			raw: `Repository: /tmp/repo
Indexed commit: abc1234
Status: ✅ up-to-date
`,
			want: true,
		},
		{
			name: "legacy plain needs update remains indexed",
			raw: `仓库: /tmp/repo
索引提交: abc1234
状态: ⚠️ 需要更新
`,
			want: true,
		},
		{
			name: "plain chinese not indexed",
			raw: `仓库尚未索引。
运行： gitnexus analyze
`,
			want: false,
		},
		{
			name: "plain english not indexed",
			raw: `Repository not indexed.
Run: gitnexus analyze
`,
			want: false,
		},
		{
			name: "plain chinese stale without commit line",
			raw: `状态: ⚠️ 已过期
`,
			want: false,
		},
		{
			name: "plain english stale without commit line",
			raw: `Status: stale
`,
			want: false,
		},
		{
			name: "legacy pure json with output chinese up to date",
			raw:  `{"output":"仓库: /tmp/repo\n索引提交: abc1234\n状态: ✅ 已是最新"}`,
			want: true,
		},
		{
			name: "legacy pure json with output english up to date",
			raw:  `{"output":"Indexed commit: abc1234\nStatus: ✅ up-to-date"}`,
			want: true,
		},
		{
			name: "legacy pure json with output not indexed",
			raw:  `{"output":"Repository not indexed."}`,
			want: false,
		},
		{
			name: "legacy pure json with empty output",
			raw:  `{"output":""}`,
			want: false,
		},
		{
			name: "json object without status text",
			raw:  `{"repo_path":"/tmp/repo","branch":"main","commit":"df0684c"}`,
			want: false,
		},
		{
			name: "json object with up-to-date status field",
			raw:  `{"repo_path":"/tmp/repo","status":"up-to-date"}`,
			want: true,
		},
		{
			name: "empty output",
			raw:  "",
			want: false,
		},
		{
			name: "whitespace output",
			raw:  "\n",
			want: false,
		},
		{
			name: "invalid json output",
			raw:  "{not json",
			want: false,
		},
		{
			name: "empty json object",
			raw:  "{}",
			want: false,
		},
		{
			name: "json array output",
			raw:  "[]",
			want: false,
		},
		{
			name: "json null output",
			raw:  "null",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			qr := wrapGitNexusStatusResult([]byte(tc.raw), time.Now())
			if got := gitnexusIndexedFrom(qr, nil); got != tc.want {
				t.Fatalf("gitnexusIndexedFrom() = %v, want %v (results=%#v)", got, tc.want, qr.Results)
			}
		})
	}
}

func TestGitNexusIndexedFromErrorAndNilResults(t *testing.T) {
	positive := "状态: ✅ 已是最新\n索引提交: df0684c\n"

	if gitnexusIndexedFrom(nil, nil) {
		t.Fatal("nil result must not be indexed")
	}
	if gitnexusIndexedFrom(nil, errors.New("status failed")) {
		t.Fatal("error result must not be indexed")
	}
	okQR := wrapGitNexusStatusResult([]byte(positive), time.Now())
	if gitnexusIndexedFrom(okQR, errors.New("status failed")) {
		t.Fatal("non-nil err must override positive output")
	}
	errQR := wrapError("gitnexus_status", []byte(positive), errors.New("gitnexus exec error"), time.Now())
	if gitnexusIndexedFrom(errQR, nil) {
		t.Fatal("wrapError result must not be indexed even with positive raw output")
	}
	if gitnexusIndexedFrom(&QueryResult{Results: "状态: ✅ 已是最新"}, nil) {
		t.Fatal("non-map result must not be indexed")
	}

	// 身份 JSON 里显式 error:null 不应被当成 CLI 报错。
	nullErrRaw := `{"repo_path":"/tmp/repo","error":null,"output":"` + `状态: ✅ 已是最新\n索引提交: df0684c"` + `}`
	nullErrQR := wrapGitNexusStatusResult([]byte(nullErrRaw), time.Now())
	if !gitnexusIndexedFrom(nullErrQR, nil) {
		t.Fatalf("null error field should not force false: %#v", nullErrQR.Results)
	}
}

// writeGitNexusStatusStub 写一个只回放固定 stdout/stderr/退出码的 node 替身，不依赖真实
// gitnexus 二进制。cmd 形如 node <gnPath> status，替身忽略参数直接按环境变量输出。
func writeGitNexusStatusStub(t *testing.T, stdout, stderr string, exitCode int) (nodePath, gnPath string) {
	t.Helper()
	dir := t.TempDir()
	nodePath = filepath.Join(dir, "fake-node.sh")
	gnPath = filepath.Join(dir, "gitnexus.js")
	if err := os.WriteFile(gnPath, []byte("// fake gitnexus entry\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
printf '%s' "$FAKE_GN_STATUS_STDERR" >&2
printf '%s' "$FAKE_GN_STATUS_STDOUT"
exit "${FAKE_GN_STATUS_EXIT:-0}"
`
	if err := os.WriteFile(nodePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_GN_STATUS_STDOUT", stdout)
	t.Setenv("FAKE_GN_STATUS_STDERR", stderr)
	t.Setenv("FAKE_GN_STATUS_EXIT", strconv.Itoa(exitCode))
	return nodePath, gnPath
}

func newGitNexusStatusStub(t *testing.T, stdout, stderr string, exitCode int) *GitNexus {
	t.Helper()
	nodePath, gnPath := writeGitNexusStatusStub(t, stdout, stderr, exitCode)
	g := NewGitNexus(t.TempDir())
	g.paths = &ToolPaths{NodePath: nodePath, GitNexusPath: gnPath}
	return g
}

func TestGitNexusStatusPreservesIdentityMetadataAndOutput(t *testing.T) {
	stdout := gnStatus126IdentityJSON + `
仓库: /home/victor/base/git/gitee/agentDB
分支: master
索引时间: 2026/12/27 02:07:00
索引提交: df0684c
当前提交: df0684c
索引内容：与覆盖的全部 701 个文件一致
状态: ✅ 已是最新
`
	stderr := "\n  GitNexus Status (1.6.12)\n"

	g := newGitNexusStatusStub(t, stdout, stderr, 0)
	qr, err := g.Status()
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results type = %T, want map[string]interface{}", qr.Results)
	}

	// 原 JSON 身份元数据保留在顶层字段。
	for key, want := range map[string]string{
		"repo_path":  "/home/victor/base/git/gitee/agentDB",
		"branch":     "master",
		"commit":     "df0684c284aee48e4602bc4911ae4a798361328f",
		"indexed_at": "2026-12-26T18:07:00.974Z",
	} {
		if got := m[key]; got != want {
			t.Fatalf("metadata %q = %#v, want %q", key, got, want)
		}
	}

	// 完整原始输出（stderr + "\n" + stdout）保留在 output，供状态判定读取。
	wantOutput := stderr + "\n" + stdout
	if got, _ := m["output"].(string); got != wantOutput {
		t.Fatalf("output does not preserve raw combined status:\n got: %q\nwant: %q", got, wantOutput)
	}
	if !strings.Contains(m["output"].(string), "状态: ✅ 已是最新") || !strings.Contains(m["output"].(string), "索引提交: df0684c") {
		t.Fatalf("output lost human status text: %q", m["output"])
	}
	if !gitnexusIndexedFrom(qr, nil) {
		t.Fatalf("gitnexusIndexedFrom(Status()) = false, want true; results=%#v", qr.Results)
	}
	if !g.IsIndexed() {
		t.Fatal("IsIndexed() = false, want true")
	}
}

func TestGitNexusStatus126EmbeddedRunnerIdentityJSON(t *testing.T) {
	stdout := `仓库: /home/victor/base/git/gitee/agentDB
分支: master
索引时间: 2026/12/27 02:07:00
索引提交: df0684c
当前提交: df0684c
索引记录的分析器运行身份: {"schemaVersion":4,"cliVersion":"1.6.12"}
当前分析器运行身份: {"schemaVersion":4,"cliVersion":"1.6.12"}
索引内容：与覆盖的全部 701 个文件一致
状态: ✅ 已是最新
`
	stderr := "\n  GitNexus Status (1.6.12)\n"

	g := newGitNexusStatusStub(t, stdout, stderr, 0)
	qr, err := g.Status()
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results type = %T, want map[string]interface{}", qr.Results)
	}
	if m["cliVersion"] != "1.6.12" {
		t.Fatalf("embedded runner identity metadata missing: %#v", m)
	}
	if sv, ok := m["schemaVersion"].(float64); !ok || sv != 4 {
		t.Fatalf("schemaVersion = %#v, want 4", m["schemaVersion"])
	}
	if got, _ := m["output"].(string); got != stderr+"\n"+stdout {
		t.Fatalf("output does not preserve raw combined status:\n got: %q\nwant: %q", got, stderr+"\n"+stdout)
	}
	if !gitnexusIndexedFrom(qr, nil) {
		t.Fatalf("1.6.12 human output should report indexed: %#v", qr.Results)
	}
}

func TestGitNexusStatusNotIndexedStructure(t *testing.T) {
	stdout := gnStatus126IdentityJSON + `
仓库尚未索引。
运行： gitnexus analyze
`
	g := newGitNexusStatusStub(t, stdout, "", 0)
	qr, err := g.Status()
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results type = %T", qr.Results)
	}
	if m["repo_path"] != "/home/victor/base/git/gitee/agentDB" {
		t.Fatalf("metadata lost on not-indexed output: %#v", m)
	}
	out, _ := m["output"].(string)
	if !strings.Contains(out, "仓库尚未索引") {
		t.Fatalf("output missing not-indexed text: %q", out)
	}
	if gitnexusIndexedFrom(qr, nil) {
		t.Fatalf("not-indexed output must return false: %#v", qr.Results)
	}
	if g.IsIndexed() {
		t.Fatal("IsIndexed() = true for not-indexed output")
	}
}

func TestGitNexusStatusLegacyPureJSONOutputPreserved(t *testing.T) {
	wantOutput := "仓库: /tmp/repo\n索引提交: abc1234\n状态: ✅ 已是最新"
	stdout := `{"output":"仓库: /tmp/repo\n索引提交: abc1234\n状态: ✅ 已是最新"}`

	g := newGitNexusStatusStub(t, stdout, "", 0)
	qr, err := g.Status()
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results type = %T", qr.Results)
	}
	if got, _ := m["output"].(string); got != wantOutput {
		t.Fatalf("legacy output = %q, want %q", got, wantOutput)
	}
	if len(m) != 1 {
		t.Fatalf("legacy pure JSON output should not gain extra fields: %#v", m)
	}
	if !gitnexusIndexedFrom(qr, nil) {
		t.Fatalf("legacy pure JSON output should report indexed: %#v", qr.Results)
	}
}

func TestGitNexusStatusPlainTextOutputPreserved(t *testing.T) {
	stdout := "仓库: /tmp/repo\n索引提交: abc1234\n状态: ✅ 已是最新\n"
	g := newGitNexusStatusStub(t, stdout, "", 0)
	qr, err := g.Status()
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results type = %T", qr.Results)
	}
	if got, _ := m["output"].(string); got != "\n"+stdout {
		t.Fatalf("plain output = %q, want %q", got, "\n"+stdout)
	}
	if !gitnexusIndexedFrom(qr, nil) {
		t.Fatalf("plain text up-to-date output should report indexed: %#v", qr.Results)
	}
}

func TestGitNexusStatusEmptyOutput(t *testing.T) {
	g := newGitNexusStatusStub(t, "", "", 0)
	qr, err := g.Status()
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results type = %T", qr.Results)
	}
	if got, _ := m["output"].(string); got != "\n" {
		t.Fatalf("empty output = %q, want %q", got, "\n")
	}
	if gitnexusIndexedFrom(qr, nil) {
		t.Fatalf("empty output must return false: %#v", qr.Results)
	}
}

func TestGitNexusStatusCLIErrorNotIndexed(t *testing.T) {
	stdout := "状态: ✅ 已是最新\n索引提交: df0684c\n"
	g := newGitNexusStatusStub(t, stdout, "fatal: boom", 1)
	qr, err := g.Status()
	if err != nil {
		t.Fatalf("Status() returned hard error: %v", err)
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results type = %T", qr.Results)
	}
	if m["error"] == nil {
		t.Fatalf("CLI error result missing error field: %#v", m)
	}
	if gitnexusIndexedFrom(qr, nil) {
		t.Fatalf("CLI error result must not be indexed: %#v", qr.Results)
	}
}

func TestEngineStatusReportsGitNexusIndexedFromCombinedOutput(t *testing.T) {
	repo := t.TempDir()
	stdout := gnStatus126IdentityJSON + `
仓库: /home/victor/base/git/gitee/agentDB
分支: master
索引提交: df0684c
状态: ✅ 已是最新
`
	stderr := "\n  GitNexus Status (1.6.12)\n"
	nodePath, gnPath := writeGitNexusStatusStub(t, stdout, stderr, 0)

	e := NewEngine(repo)
	e.GitNexus.paths = &ToolPaths{NodePath: nodePath, GitNexusPath: gnPath}
	qr, err := e.Status("main")
	if err != nil {
		t.Fatalf("Engine.Status() error: %v", err)
	}
	res, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Engine.Status Results type = %T", qr.Results)
	}
	if res["gitnexus_indexed"] != true {
		t.Fatalf("gitnexus_indexed = %#v, want true; results=%#v", res["gitnexus_indexed"], res)
	}
	st, ok := res["state"].(*RepoState)
	if !ok || !st.GitNexusIndexed {
		t.Fatalf("state.GitNexusIndexed not updated: %#v", res["state"])
	}
	gnStatus, ok := res["gitnexus_status"].(map[string]interface{})
	if !ok {
		t.Fatalf("gitnexus_status type = %T", res["gitnexus_status"])
	}
	if gnStatus["repo_path"] != "/home/victor/base/git/gitee/agentDB" {
		t.Fatalf("gitnexus_status metadata lost: %#v", gnStatus)
	}
	if out, _ := gnStatus["output"].(string); !strings.Contains(out, "状态: ✅ 已是最新") {
		t.Fatalf("gitnexus_status output lost status text: %q", out)
	}
}
