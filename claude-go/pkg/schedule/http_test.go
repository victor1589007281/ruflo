package schedule

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func doReq(t *testing.T, method, url, body string) (int, map[string]any, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s %s returned non-JSON (status %d): %s", method, url, resp.StatusCode, raw)
	}
	return resp.StatusCode, m, string(raw)
}

func assertKeysAndNoSnake(t *testing.T, obj map[string]any, wantKeys []string, label string) {
	t.Helper()
	for _, k := range wantKeys {
		if _, ok := obj[k]; !ok {
			t.Errorf("%s missing required contract key %q (got keys %v)", label, k, mapKeys(obj))
		}
	}
	walkNoSnake(t, obj, label)
}

func walkNoSnake(t *testing.T, v any, path string) {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if strings.Contains(k, "_") {
				t.Errorf("snake_case key %q found in %s (strict camelCase required)", k, path)
			}
			walkNoSnake(t, val, path+"."+k)
		}
	case []any:
		for i, item := range x {
			walkNoSnake(t, item, fmt.Sprintf("%s[%d]", path, i))
		}
	}
}

func mapKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

func assertTaskDTOShape(t *testing.T, v any) map[string]any {
	t.Helper()
	obj, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("task must be JSON object, got %T", v)
	}
	assertKeysAndNoSnake(t, obj, []string{
		"id", "externalId", "name", "enabled", "status", "cron", "timezone", "once",
		"runAt", "nextRunAt", "nextRunAtLocal", "lastRunKey", "lastRunAt", "lastStatus",
		"lastError", "target", "policy", "createdAt", "updatedAt",
	}, "TaskDTO")
	// String typed fields
	for _, k := range []string{"id", "externalId", "name", "status", "cron", "timezone", "nextRunAt", "nextRunAtLocal", "lastRunKey", "lastRunAt", "lastStatus", "lastError", "createdAt", "updatedAt"} {
		if _, ok := obj[k].(string); !ok {
			t.Errorf("TaskDTO.%s expected string, got %T (%v)", k, obj[k], obj[k])
		}
	}
	for _, k := range []string{"enabled", "once"} {
		if _, ok := obj[k].(bool); !ok {
			t.Errorf("TaskDTO.%s expected bool, got %T", k, obj[k])
		}
	}
	tgt, ok := obj["target"].(map[string]any)
	if !ok {
		t.Fatalf("task.target must be object, got %T", obj["target"])
	}
	assertKeysAndNoSnake(t, tgt, []string{
		"kind", "subjectKey", "roleName", "prompt", "syncSource", "command", "digestGroup", "reportMode",
	}, "Target")
	if _, ok := tgt["digestGroup"].([]any); !ok {
		t.Errorf("target.digestGroup must be array (not null), got %T (%v)", tgt["digestGroup"], tgt["digestGroup"])
	}
	pol, ok := obj["policy"].(map[string]any)
	if !ok {
		t.Fatalf("task.policy must be object, got %T", obj["policy"])
	}
	assertKeysAndNoSnake(t, pol, []string{
		"executorType", "agentName", "modelAlias", "maxTurns", "maxTokens", "timeoutSec", "sessionPolicy", "oneShot",
	}, "Policy")
	if _, ok := pol["executorType"].(string); !ok {
		t.Errorf("policy.executorType must be string, got %T", pol["executorType"])
	}
	return obj
}

func assertRunDTOShape(t *testing.T, v any) map[string]any {
	t.Helper()
	obj, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("run must be JSON object, got %T", v)
	}
	assertKeysAndNoSnake(t, obj, []string{
		"id", "taskId", "taskName", "runKey", "scheduledFor", "startedAt", "finishedAt",
		"status", "runId", "subjectKey", "sessionId", "verdict", "summary",
		"reportMarkdown", "inputTokens", "outputTokens", "error",
	}, "RunDTO")
	for _, k := range []string{"id", "taskId", "taskName", "status", "runId", "reportMarkdown"} {
		if _, ok := obj[k].(string); !ok {
			t.Errorf("RunDTO.%s expected string, got %T", k, obj[k])
		}
	}
	for _, k := range []string{"inputTokens", "outputTokens"} {
		if _, ok := obj[k].(float64); !ok {
			t.Errorf("RunDTO.%s expected number, got %T", k, obj[k])
		}
	}
	return obj
}

func TestHTTPFullContract(t *testing.T) {
	ex := &mockExecutor{}
	ex.fn = func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
		// Verify schedule passes task/run metadata through untouched.
		return RunOutcome{
			Accepted:       true,
			ExternalRunID:  "sbrun_http_001",
			SubjectKey:     task.Target.SubjectKey,
			SessionID:      "sess-http",
			Verdict:        "ready",
			Summary:        "摘要",
			ReportMarkdown: "# 完整报告\n正文内容",
			InputTokens:    1234,
			OutputTokens:   567,
		}, nil
	}
	legacyPath := filepath.Join(t.TempDir(), "cron_jobs.json")
	legacyJSON := `{"jobs":[
		{"id":"leg-1","name":"IMA 笔记同步","schedule":"0 6 * * *","jobType":"sync","payload":"ima","enabled":true},
		{"id":"leg-2","name":"微信读书","schedule":"30 6 * * *","jobType":"sync","payload":"weread","enabled":true},
		{"id":"leg-3","name":"非同步","schedule":"0 6 * * *","jobType":"command","payload":"echo","enabled":true}
	]}`
	if err := os.WriteFile(legacyPath, []byte(legacyJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := newTestService(t, Config{Executor: ex, LegacyCronPath: legacyPath})
	ts := httptest.NewServer(NewHTTPHandler(svc))
	defer ts.Close()
	base := ts.URL + "/api/schedules"

	// 1. GET /api/schedules (initially empty array, not null)
	st, m, raw := doReq(t, "GET", base, "")
	if st != 200 || m["ok"] != true {
		t.Fatalf("GET list: status=%d body=%s", st, raw)
	}
	if arr, ok := m["tasks"].([]any); !ok || len(arr) != 0 {
		t.Fatalf("expected tasks:[] initially, got %s", raw)
	}

	// 2. POST /api/schedules -> 201
	createBody := `{
		"name":"AI 运行质量日报",
		"preset":"daily",
		"time":"08:30",
		"timezone":"Asia/Shanghai",
		"target":{"kind":"bot_dispatch","subjectKey":"subj_xxx","roleName":"AI 运行质量官","prompt":"生成今日 AI 运行质量日报","reportMode":"role_only"}
	}`
	st, m, raw = doReq(t, "POST", base, createBody)
	if st != 201 || m["ok"] != true {
		t.Fatalf("POST create expected 201, got %d body=%s", st, raw)
	}
	taskObj := assertTaskDTOShape(t, m["task"])
	id := taskObj["id"].(string)
	if !strings.HasPrefix(id, "sch_") {
		t.Fatalf("expected sch_ id prefix, got %q", id)
	}
	if taskObj["cron"] != "30 8 * * *" || taskObj["enabled"] != true || taskObj["status"] != "active" {
		t.Fatalf("unexpected task fields: cron=%v enabled=%v status=%v", taskObj["cron"], taskObj["enabled"], taskObj["status"])
	}
	if taskObj["runAt"] != nil {
		t.Fatalf("expected runAt:null when unset, got %v", taskObj["runAt"])
	}
	if !strings.Contains(taskObj["nextRunAtLocal"].(string), "08:30 (Asia/Shanghai)") {
		t.Fatalf("nextRunAtLocal mismatch: %v", taskObj["nextRunAtLocal"])
	}
	nextUTC, _ := time.Parse(time.RFC3339, taskObj["nextRunAt"].(string))
	if nextUTC.Hour() != 0 || nextUTC.Minute() != 30 {
		t.Fatalf("08:30 Asia/Shanghai should be 00:30 UTC, got %v", taskObj["nextRunAt"])
	}

	// Invalid cron -> 400
	st, m, _ = doReq(t, "POST", base, `{"name":"bad","cron":"99 * * * *"}`)
	if st != 400 || m["ok"] != false {
		t.Fatalf("invalid cron expected 400, got %d", st)
	}
	// everyMinutes > 60 -> 400 with clear message
	st, m, _ = doReq(t, "POST", base, `{"name":"em","everyMinutes":90}`)
	if st != 400 || m["ok"] != false || !strings.Contains(fmt.Sprint(m["error"]), "everyMinutes") {
		t.Fatalf("everyMinutes=90 expected 400, got %d body=%v", st, m)
	}

	// Weekly preset explicit dayOfWeek:0 (Sunday) must override default 1
	st, _, raw = doReq(t, "POST", base, `{"name":"sun weekly","preset":"weekly","time":"09:15","dayOfWeek":0}`)
	if st != 201 {
		t.Fatalf("weekly create failed: %s", raw)
	}
	st, m, _ = doReq(t, "GET", base, "")
	sunTask := findTaskInList(t, m, "sun weekly")
	if sunTask["cron"] != "15 9 * * 0" {
		t.Fatalf("weekly dayOfWeek:0 cron = %v, want 15 9 * * 0", sunTask["cron"])
	}
	sunID := sunTask["id"].(string)
	st, _, _ = doReq(t, "DELETE", base+"/"+sunID, "")
	if st != 200 {
		t.Fatalf("cleanup sun task failed")
	}

	// 3. GET /{id} and 404
	st, m, raw = doReq(t, "GET", base+"/"+id, "")
	if st != 200 || m["ok"] != true {
		t.Fatalf("GET by id failed: %d %s", st, raw)
	}
	assertTaskDTOShape(t, m["task"])
	st, m, _ = doReq(t, "GET", base+"/sch_missing", "")
	if st != 404 || m["ok"] != false || m["error"] == nil {
		t.Fatalf("expected 404 envelope for missing task, got %d %v", st, m)
	}

	// 4. PATCH /{id} partial updates: name + enabled toggle + policy merge + cron change
	st, m, raw = doReq(t, "PATCH", base+"/"+id, `{"name":"新名字","enabled":false}`)
	if st != 200 {
		t.Fatalf("PATCH failed: %d %s", st, raw)
	}
	pt := assertTaskDTOShape(t, m["task"])
	if pt["name"] != "新名字" || pt["enabled"] != false || pt["status"] != "paused" {
		t.Fatalf("PATCH enabled/name mismatch: %+v", pt)
	}
	if pt["cron"] != "30 8 * * *" {
		t.Fatalf("PATCH name should not alter cron, got %v", pt["cron"])
	}

	st, _, raw = doReq(t, "PATCH", base+"/"+id, `{"enabled":true,"cron":"0 6 * * *","policy":{"timeoutSec":900}}`)
	if st != 200 {
		t.Fatalf("PATCH 2 failed: %s", raw)
	}
	st, m, _ = doReq(t, "GET", base+"/"+id, "")
	pt = assertTaskDTOShape(t, m["task"])
	if pt["cron"] != "0 6 * * *" || pt["enabled"] != true || pt["status"] != "active" {
		t.Fatalf("PATCH cron/enabled mismatch: cron=%v", pt["cron"])
	}
	pol := pt["policy"].(map[string]any)
	if pol["timeoutSec"].(float64) != 900 || pol["executorType"] != "claude_native" {
		t.Fatalf("PATCH policy merge lost executorType or timeoutSec: %+v", pol)
	}
	nextUTC, _ = time.Parse(time.RFC3339, pt["nextRunAt"].(string))
	if nextUTC.Hour() != 22 || nextUTC.Minute() != 0 {
		t.Fatalf("after cron patch nextRunAt should be 22:00 UTC, got %v", pt["nextRunAt"])
	}

	// PATCH invalid cron -> 400 and does not corrupt task
	st, m, _ = doReq(t, "PATCH", base+"/"+id, `{"cron":"not a cron"}`)
	if st != 400 || m["ok"] != false {
		t.Fatalf("PATCH bad cron expected 400, got %d", st)
	}
	st, m, _ = doReq(t, "GET", base+"/"+id, "")
	if m["task"].(map[string]any)["cron"] != "0 6 * * *" {
		t.Fatal("failed PATCH mutated cron")
	}

	// 5. POST /{id}/run -> 202 with runId = trun_... then GET /runs/{runId}
	st, m, raw = doReq(t, "POST", base+"/"+id+"/run", `{}`)
	if st != 202 || m["ok"] != true || m["accepted"] != true {
		t.Fatalf("POST run expected 202, got %d body=%s", st, raw)
	}
	runID := m["runId"].(string)
	if !strings.HasPrefix(runID, "trun_") {
		t.Fatalf("expected runId to be trun_... task_run PK, got %q", runID)
	}
	// Empty body also accepted
	st, mEmpty, raw := doReq(t, "POST", base+"/"+id+"/run", "")
	if st != 202 || mEmpty["runId"] == nil {
		t.Fatalf("POST run with empty body expected 202, got %d %s", st, raw)
	}
	runID2 := mEmpty["runId"].(string)

	var finalRun map[string]any
	waitFor(t, 3*time.Second, func() bool {
		st, mm, _ := doReq(t, "GET", base+"/runs/"+runID, "")
		if st != 200 {
			return false
		}
		r := assertRunDTOShape(t, mm["run"])
		if r["status"] != "running" {
			finalRun = r
			return true
		}
		return false
	}, "run to complete via HTTP polling")
	if finalRun["id"] != runID {
		t.Fatalf("run.id (%v) should equal task_run id (%s)", finalRun["id"], runID)
	}
	if finalRun["runId"] != "sbrun_http_001" {
		t.Fatalf("run.runId JSON key should carry ExternalRunID (sbrun_http_001), got %v", finalRun["runId"])
	}
	if finalRun["reportMarkdown"] != "# 完整报告\n正文内容" || finalRun["inputTokens"].(float64) != 1234 || finalRun["outputTokens"].(float64) != 567 {
		t.Fatalf("RunDTO report/tokens mismatch: %+v", finalRun)
	}
	if finalRun["finishedAt"] == "" || finalRun["finishedAt"] == nil {
		t.Fatalf("finished run must have non-empty finishedAt, got %v", finalRun["finishedAt"])
	}
	// Drain runID2 too
	waitFor(t, 3*time.Second, func() bool {
		_, mm, _ := doReq(t, "GET", base+"/runs/"+runID2, "")
		return mm["run"].(map[string]any)["status"] != "running"
	}, "run2 terminal")

	// GET /{id}/runs?limit=1
	st, m, raw = doReq(t, "GET", base+"/"+id+"/runs?limit=1", "")
	if st != 200 {
		t.Fatalf("GET runs failed: %s", raw)
	}
	runsArr := m["runs"].([]any)
	if len(runsArr) != 1 {
		t.Fatalf("limit=1 expected 1 run, got %d", len(runsArr))
	}
	assertRunDTOShape(t, runsArr[0])

	// GET /runs/{missing} -> 404 (not misrouted as task id)
	st, m, _ = doReq(t, "GET", base+"/runs/trun_does_not_exist", "")
	if st != 404 || m["ok"] != false {
		t.Fatalf("expected 404 for missing runId, got %d", st)
	}

	// 6. POST /import (idempotency, dryRun, atomic invalid cron)
	importBody := `{"tasks":[
		{"externalId":"webapp:1","name":"导入1","preset":"daily","time":"07:00","target":{"kind":"bot_dispatch","subjectKey":"subj_a","prompt":"p1"}},
		{"externalId":"webapp:2","name":"导入2","cron":"0 7 * * *","target":{"kind":"super_bot","prompt":"汇总","reportMode":"super_bot_digest"}}
	],"dryRun":false}`
	st, m, raw = doReq(t, "POST", base+"/import", importBody)
	if st != 200 || m["imported"].(float64) != 2 || m["skipped"].(float64) != 0 || m["dryRun"] != false {
		t.Fatalf("import first run unexpected: %s", raw)
	}
	st, m, raw = doReq(t, "POST", base+"/import", importBody)
	if st != 200 || m["imported"].(float64) != 0 || m["skipped"].(float64) != 2 {
		t.Fatalf("import second run should skip both: %s", raw)
	}
	// dryRun with 1 new + 1 existing
	dryBody := `{"dryRun":true,"tasks":[
		{"externalId":"webapp:new","name":"new","cron":"0 7 * * *"},
		{"externalId":"webapp:1","name":"dup","cron":"0 7 * * *"}
	]}`
	st, m, raw = doReq(t, "POST", base+"/import", dryBody)
	if st != 200 || m["imported"].(float64) != 1 || m["skipped"].(float64) != 1 || m["dryRun"] != true {
		t.Fatalf("import dryRun unexpected: %s", raw)
	}
	st, _, _ = doReq(t, "POST", base+"/import", `{"tasks":[{"externalId":"bad:1","cron":"0 1 * * *"},{"externalId":"bad:2","cron":"xx"}]}`)
	if st != 400 {
		t.Fatalf("import with invalid cron expected 400, got %d", st)
	}

	// 7. POST /migrate (imports legacy sync jobs -> builtin_sync, idempotent)
	st, m, raw = doReq(t, "POST", base+"/migrate", `{}`)
	if st != 200 || m["ok"] != true || m["imported"].(float64) != 2 || m["skipped"].(float64) != 0 {
		t.Fatalf("migrate first: %d %s", st, raw)
	}
	st, m, raw = doReq(t, "POST", base+"/migrate", `{}`)
	if st != 200 || m["imported"].(float64) != 0 || m["skipped"].(float64) != 2 {
		t.Fatalf("migrate second (idempotent): %s", raw)
	}
	// Verify imported builtin_sync exists with Asia/Shanghai + timeoutSec=600 via GET list
	_, m, _ = doReq(t, "GET", base+"?includeArchived=1", "")
	foundIMA := false
	for _, item := range m["tasks"].([]any) {
		tk := item.(map[string]any)
		if tk["externalId"] == "cronjob:leg-1" {
			foundIMA = true
			if tk["timezone"] != "Asia/Shanghai" || tk["target"].(map[string]any)["kind"] != "builtin_sync" || tk["policy"].(map[string]any)["timeoutSec"].(float64) != 600 {
				t.Fatalf("migrated legacy task fields wrong: %+v", tk)
			}
		}
	}
	if !foundIMA {
		t.Fatal("migrated cronjob:leg-1 not found in list")
	}

	// 8. DELETE soft-archive -> hidden from default list, visible with includeArchived=1
	st, m, raw = doReq(t, "DELETE", base+"/"+id, "")
	if st != 200 || m["ok"] != true || m["deleted"] != true {
		t.Fatalf("DELETE expected {ok:true,deleted:true}, got %d %s", st, raw)
	}
	_, mDef, _ := doReq(t, "GET", base, "")
	for _, item := range mDef["tasks"].([]any) {
		if item.(map[string]any)["id"] == id {
			t.Fatal("archived task still present in default list")
		}
	}
	_, mArch, _ := doReq(t, "GET", base+"?includeArchived=1", "")
	foundArchived := false
	for _, item := range mArch["tasks"].([]any) {
		tk := item.(map[string]any)
		if tk["id"] == id {
			foundArchived = true
			if tk["status"] != "archived" || tk["enabled"] != false {
				t.Fatalf("archived task should have status=archived enabled=false, got %v %v", tk["status"], tk["enabled"])
			}
		}
	}
	if !foundArchived {
		t.Fatal("includeArchived=1 should include archived task")
	}

	// Method not allowed on wrong verbs
	st, m, _ = doReq(t, "DELETE", base, "")
	if st != 405 || m["ok"] != false {
		t.Fatalf("expected 405 for DELETE /api/schedules, got %d", st)
	}
	st, _, _ = doReq(t, "GET", base+"/import", "")
	if st != 405 {
		t.Fatalf("expected 405 for GET /import, got %d", st)
	}
}

func findTaskInList(t *testing.T, m map[string]any, name string) map[string]any {
	t.Helper()
	for _, it := range m["tasks"].([]any) {
		tk := it.(map[string]any)
		if tk["name"] == name {
			return tk
		}
	}
	t.Fatalf("task named %q not found in %v", name, m)
	return nil
}

func TestHTTPSuperBotDigestPassthrough(t *testing.T) {
	var gotTask Task
	ex := &mockExecutor{}
	ex.fn = func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
		gotTask = task
		return RunOutcome{Accepted: true, ExternalRunID: "sbrun_sb_digest", Summary: "digest sent"}, nil
	}
	svc := newTestService(t, Config{Executor: ex})
	ts := httptest.NewServer(NewHTTPHandler(svc))
	defer ts.Close()
	base := ts.URL + "/api/schedules"

	body := `{"name":"SuperBot日报","preset":"everyMinutes","everyMinutes":30,"target":{"kind":"super_bot","prompt":"汇总今日进展","reportMode":"super_bot_digest","digestGroup":["g1","g2"]},"policy":{"executorType":"claude_native","maxTurns":4}}`
	st, m, raw := doReq(t, "POST", base, body)
	if st != 201 {
		t.Fatalf("create super_bot task: %d %s", st, raw)
	}
	tid := m["task"].(map[string]any)["id"].(string)
	st, m, _ = doReq(t, "POST", base+"/"+tid+"/run", `{}`)
	if st != 202 {
		t.Fatalf("run super_bot task expected 202: %s", m)
	}
	rid := m["runId"].(string)
	waitFor(t, 3*time.Second, func() bool {
		_, mm, _ := doReq(t, "GET", base+"/runs/"+rid, "")
		r := mm["run"].(map[string]any)
		return r["status"] != "running"
	}, "super_bot run done")
	if gotTask.Target.Kind != "super_bot" || gotTask.Target.ReportMode != "super_bot_digest" || len(gotTask.Target.DigestGroup) != 2 || gotTask.Policy.MaxTurns != 4 {
		t.Fatalf("Executor did not receive full target/policy passthrough: %+v", gotTask)
	}

	// Verify PATCH target.reportMode merge via raw JSON (non-overlapping fields preserved)
	st, _, raw = doReq(t, "PATCH", base+"/"+tid, `{"target":{"reportMode":"role_only"}}`)
	if st != 200 {
		t.Fatalf("PATCH target failed: %s", raw)
	}
	st, m, _ = doReq(t, "GET", base+"/"+tid, "")
	tgt := m["task"].(map[string]any)["target"].(map[string]any)
	if tgt["reportMode"] != "role_only" || tgt["prompt"] != "汇总今日进展" || len(tgt["digestGroup"].([]any)) != 2 {
		t.Fatalf("PATCH partial target merge failed: %+v", tgt)
	}
}
