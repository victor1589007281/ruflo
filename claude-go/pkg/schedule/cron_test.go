package schedule

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustParseUTC(t *testing.T, s string) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("bad test time %q: %v", s, err)
	}
	return tm
}

func TestCronShanghaiUnderUTCLocalTZ(t *testing.T) {
	if os.Getenv("SCHED_TZ_SUBPROCESS") != "1" {
		// Re-exec this test binary with TZ=UTC so time.Local is genuinely UTC
		// from process start (no global pointer writes -> race-detector clean).
		cmd := exec.Command(os.Args[0], "-test.run=^TestCronShanghaiUnderUTCLocalTZ$", "-test.v")
		cmd.Env = append(os.Environ(), "SCHED_TZ_SUBPROCESS=1", "TZ=UTC")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("subprocess with TZ=UTC failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "PASS") {
			t.Fatalf("subprocess output missing PASS:\n%s", out)
		}
		return
	}

	if time.Local.String() != "UTC" {
		t.Fatalf("child process time.Local = %q, want UTC", time.Local.String())
	}
	expr, err := ParseCron("0 6 * * *")
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ after, want string }{
		{"2026-12-25T10:00:00Z", "2026-12-25T22:00:00Z"}, // 18:00 Beijing -> next 06:00 Beijing is 22:00Z same UTC date
		{"2026-12-25T21:00:00Z", "2026-12-25T22:00:00Z"}, // 05:00 Beijing -> 06:00 Beijing = 22:00Z
		{"2026-12-25T22:00:00Z", "2026-12-26T22:00:00Z"}, // exactly 06:00 Beijing -> strictly next day
		{"2026-12-25T23:30:00Z", "2026-12-26T22:00:00Z"}, // 07:30 Beijing -> tomorrow 06:00 Beijing
	}
	for _, tc := range cases {
		after := mustParseUTC(t, tc.after)
		got, err := expr.Next(after, loc)
		if err != nil {
			t.Fatalf("Next(%s): %v", tc.after, err)
		}
		if got.Format(time.RFC3339) != tc.want {
			t.Errorf("Next(%s) = %s, want %s (UTC 22:00 for 06:00 Shanghai)", tc.after, got.Format(time.RFC3339), tc.want)
		}
		if got.Location() != time.UTC {
			t.Errorf("Next must return UTC time, got location %v", got.Location())
		}
	}

	// Also verify end-to-end Service Create stores UTC 22:00 next_run_at and Shanghai local label.
	svc, err := NewService(Config{DBPath: filepath.Join(t.TempDir(), "tz.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	task, err := svc.Create(context.Background(), TaskInput{Cron: "0 6 * * *", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatal(err)
	}
	nextT, err := time.Parse(time.RFC3339, task.NextRunAt)
	if err != nil {
		t.Fatal(err)
	}
	if nextT.UTC().Hour() != 22 || nextT.UTC().Minute() != 0 || nextT.UTC().Second() != 0 {
		t.Fatalf("expected next_run_at at 22:00 UTC under TZ=UTC, got %s", task.NextRunAt)
	}
	if !strings.Contains(task.NextRunAtLocal, "06:00 (Asia/Shanghai)") {
		t.Fatalf("expected nextRunAtLocal 06:00 Asia/Shanghai, got %q", task.NextRunAtLocal)
	}
}

func TestCronFieldsAndSunday(t *testing.T) {
	loc := time.UTC

	// */15
	e, err := ParseCron("*/15 * * * *")
	if err != nil {
		t.Fatal(err)
	}
	after := mustParseUTC(t, "2026-12-25T00:00:00Z")
	var mins []int
	cur := after
	for i := 0; i < 4; i++ {
		cur, err = e.Next(cur, loc)
		if err != nil {
			t.Fatal(err)
		}
		mins = append(mins, cur.Minute())
	}
	if mins[0] != 15 || mins[1] != 30 || mins[2] != 45 || mins[3] != 0 {
		t.Fatalf("*/15 minutes got %v, want [15 30 45 0]", mins)
	}

	// 1-5 in hour field and a-b/n (1-10/2 -> 1,3,5,7,9)
	e2, err := ParseCron("0 1-5 * * *")
	if err != nil {
		t.Fatal(err)
	}
	n, err := e2.Next(mustParseUTC(t, "2026-12-25T00:00:00Z"), loc)
	if err != nil {
		t.Fatal(err)
	}
	if n.Format(time.RFC3339) != "2026-12-25T01:00:00Z" {
		t.Fatalf("0 1-5 next got %s, want 2026-12-25T01:00:00Z", n)
	}
	e2b, err := ParseCron("0 1-10/2 * * *")
	if err != nil {
		t.Fatal(err)
	}
	// Hours selected: 1,3,5,7,9; after 02:00 -> next is 03:00.
	n2b, err := e2b.Next(mustParseUTC(t, "2026-12-25T02:00:00Z"), loc)
	if err != nil || n2b.Hour() != 3 {
		t.Fatalf("1-10/2 after 02:00 got %s (err=%v), want hour 3", n2b, err)
	}
	// Minute range 1-5
	e2c, _ := ParseCron("1-5 * * * *")
	n2c, _ := e2c.Next(mustParseUTC(t, "2026-12-25T00:00:00Z"), loc)
	if n2c.Minute() != 1 {
		t.Fatalf("1-5 minute next got %s", n2c)
	}

	// Sunday 0 vs 7 equivalence
	for _, dow := range []string{"0", "7"} {
		se, err := ParseCron("30 8 * * " + dow)
		if err != nil {
			t.Fatalf("dow %s: %v", dow, err)
		}
		base := mustParseUTC(t, "2026-12-25T00:00:00Z") // Friday (verified below)
		if base.Weekday() != time.Friday {
			t.Fatalf("test anchor 2026-12-25 expected Friday, got %v", base.Weekday())
		}
		nx, err := se.Next(base, loc)
		if err != nil {
			t.Fatal(err)
		}
		want := mustParseUTC(t, "2026-12-27T08:30:00Z")
		if !nx.Equal(want) || nx.Weekday() != time.Sunday {
			t.Fatalf("dow=%s next = %s (%v), want %s Sunday", dow, nx, nx.Weekday(), want)
		}
	}

	// Range 5-7 includes Friday, Saturday, Sunday
	re, err := ParseCron("0 9 * * 5-7")
	if err != nil {
		t.Fatal(err)
	}
	cur = mustParseUTC(t, "2026-12-25T10:00:00Z") // after Fri 09:00
	wantDays := []time.Weekday{time.Saturday, time.Sunday, time.Friday}
	for i, wd := range wantDays {
		cur, err = re.Next(cur, loc)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Weekday() != wd {
			t.Fatalf("5-7 next #%d weekday = %v, want %v (%s)", i, cur.Weekday(), wd, cur)
		}
	}
}

func TestCronDOMDOWORSemantics(t *testing.T) {
	// 30 4 1,15 * 5 -> 1st and 15th of month PLUS every Friday.
	e, err := ParseCron("30 4 1,15 * 5")
	if err != nil {
		t.Fatal(err)
	}
	cur := mustParseUTC(t, "2026-12-02T00:00:00Z")
	want := []string{
		"2026-12-04T04:30:00Z", // Friday Dec 4
		"2026-12-11T04:30:00Z", // Friday Dec 11
		"2026-12-15T04:30:00Z", // 15th (Tuesday)
		"2026-12-18T04:30:00Z", // Friday Dec 18
		"2026-12-25T04:30:00Z", // Friday Dec 25
		"2027-01-01T04:30:00Z", // 1st (Friday too)
		"2027-01-08T04:30:00Z", // Friday Jan 8
		"2027-01-15T04:30:00Z", // Friday Jan 15 (also 15th)
	}
	for i, ws := range want {
		cur, err = e.Next(cur, time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Format(time.RFC3339) != ws {
			t.Fatalf("OR #%d got %s, want %s", i, cur.Format(time.RFC3339), ws)
		}
	}

	// domStar -> only DOW
	onlyDOW, _ := ParseCron("30 4 * * 5")
	n1, _ := onlyDOW.Next(mustParseUTC(t, "2026-12-01T00:00:00Z"), time.UTC)
	if n1.Format(time.RFC3339) != "2026-12-04T04:30:00Z" {
		t.Fatalf("domStar got %s", n1)
	}
	// dowStar -> only DOM
	onlyDOM, _ := ParseCron("30 4 15 * *")
	n2, _ := onlyDOM.Next(mustParseUTC(t, "2026-12-16T00:00:00Z"), time.UTC)
	if n2.Format(time.RFC3339) != "2027-01-15T04:30:00Z" {
		t.Fatalf("dowStar got %s", n2)
	}
}

func TestCronInvalidExpressions(t *testing.T) {
	bad := []string{
		"60 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * * 13 *",
		"* * * * 8",
		"* * * * -1",
		"*/0 * * * *",
		"0 6 * *",
		"0 6 * * * *",
		"10-5 * * * *",
		"1,,2 * * * *",
		"1, * * * *",
		"abc * * * *",
		"* * L * *",
		"0 0 ? * *",
		"",
	}
	for _, s := range bad {
		if _, err := ParseCron(s); err == nil {
			t.Errorf("expected ParseCron error for %q, got nil", s)
		}
	}

	// Syntactically valid but never fires (Feb 31) -> Next must fail within 5y cap.
	feb31, err := ParseCron("0 0 31 2 *")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := feb31.Next(time.Now(), time.UTC); err == nil {
		t.Fatal("expected Feb 31 Next to fail")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("5-year cap search took too long: %v", time.Since(start))
	}

	// Leap day Feb 29 must succeed within 5 years (2028).
	leap, err := ParseCron("0 0 29 2 *")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := leap.Next(mustParseUTC(t, "2026-01-01T00:00:00Z"), time.UTC)
	if err != nil || ln.Format("2006-01-02") != "2028-02-29" {
		t.Fatalf("leap day got %s err=%v, want 2028-02-29", ln, err)
	}

	// Performance: normal daily calc should be sub-millisecond-ish (well under 50ms).
	daily, _ := ParseCron("0 6 * * *")
	loc, _ := time.LoadLocation("Asia/Shanghai")
	p0 := time.Now()
	for i := 0; i < 1000; i++ {
		if _, err := daily.Next(time.Now(), loc); err != nil {
			t.Fatal(err)
		}
	}
	avg := time.Since(p0) / 1000
	if avg > 5*time.Millisecond {
		t.Fatalf("avg Next latency too high: %v", avg)
	}
}

func TestCronAmericaNewYorkDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("zoneinfo for America/New_York unavailable:", err)
	}

	// Spring forward 2026-03-08: 06:00 local is EST(UTC-5) on Mar 7 and EDT(UTC-4) on Mar 8.
	daily6, _ := ParseCron("0 6 * * *")
	n1, err := daily6.Next(mustParseUTC(t, "2026-03-07T12:00:00Z"), loc)
	if err != nil {
		t.Fatal(err)
	}
	// Mar 7 06:00 EST = 11:00Z already passed (12:00Z after), so next is Mar 8 06:00 EDT = 10:00Z.
	if n1.Format(time.RFC3339) != "2026-03-08T10:00:00Z" {
		t.Fatalf("NY spring daily6 got %s, want 2026-03-08T10:00:00Z", n1)
	}

	// Nonexistent 02:30 local on spring-forward day must be skipped to Mar 9 02:30 EDT (06:30Z).
	half230, _ := ParseCron("30 2 * * *")
	n2, err := half230.Next(mustParseUTC(t, "2026-03-07T12:00:00Z"), loc)
	if err != nil {
		t.Fatal(err)
	}
	if n2.Format(time.RFC3339) != "2026-03-09T06:30:00Z" {
		t.Fatalf("NY spring 02:30 got %s, want 2026-03-09T06:30:00Z (skip nonexistent local minute)", n2)
	}

	// Fall back 2026-11-01: 06:00 local goes from EDT(10:00Z) to EST(11:00Z).
	n3, err := daily6.Next(mustParseUTC(t, "2026-10-31T10:00:00Z"), loc)
	if err != nil {
		t.Fatal(err)
	}
	if n3.Format(time.RFC3339) != "2026-11-01T11:00:00Z" {
		t.Fatalf("NY fall daily6 got %s, want 2026-11-01T11:00:00Z", n3)
	}
}
