package runaway

import "testing"

func TestObserveToolsRepeatedStreak(t *testing.T) {
	g := New(Config{MinStreak: 3})
	for i := 0; i < 2; i++ {
		if r := g.ObserveTools(i+1, []string{"Read:a", "Bash:ls"}, true); r != nil {
			t.Fatalf("unexpected reminder at round %d", i+1)
		}
	}
	r := g.ObserveTools(3, []string{"Bash:ls", "Read:a"}, true)
	if r == nil || r.Kind != KindRepeatedTools {
		t.Fatalf("expected reminder at threshold: %+v", r)
	}
	// Once per streak.
	if r2 := g.ObserveTools(4, []string{"Read:a", "Bash:ls"}, true); r2 != nil {
		t.Fatalf("should not repeat reminder within same streak: %+v", r2)
	}
	// New signature resets.
	if r3 := g.ObserveTools(5, []string{"Bash:cat b"}, true); r3 != nil {
		t.Fatalf("new signature should reset: %+v", r3)
	}
	st := g.Stats()
	if st.ToolRounds != 5 || st.RepeatedToolStreaks != 1 || st.Reminders != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestObserveToolsNoProgress(t *testing.T) {
	g := New(Config{})
	for i := 0; i < 3; i++ {
		sig := []string{"Bash:cmd" + string(rune('a'+i))}
		r := g.ObserveTools(i+1, sig, false)
		if i < 2 && r != nil {
			t.Fatalf("unexpected early reminder: %+v", r)
		}
		if i == 2 && (r == nil || r.Kind != KindNoProgress) {
			t.Fatalf("expected no-progress reminder: %+v", r)
		}
	}
	// Success resets streak and re-arms.
	if r := g.ObserveTools(4, []string{"Read:x"}, true); r != nil {
		t.Fatalf("success should reset: %+v", r)
	}
	for i := 0; i < 3; i++ {
		r := g.ObserveTools(5+i, []string{"Bash:bad" + string(rune('a'+i))}, false)
		if i == 2 && r == nil {
			t.Fatalf("expected second no-progress reminder")
		}
	}
	if st := g.Stats(); st.NoProgressStreaks != 2 || st.Reminders != 2 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestObserveFinalRepeatedAndRefusal(t *testing.T) {
	g := New(Config{})
	for i := 0; i < 2; i++ {
		if r := g.ObserveFinal(i+1, "Done: all pages audited."); r != nil {
			t.Fatalf("unexpected early final reminder")
		}
	}
	r := g.ObserveFinal(3, "Done: all pages audited.")
	if r == nil || r.Kind != KindRepeatedFinal {
		t.Fatalf("expected repeated-final reminder: %+v", r)
	}
	if r2 := g.ObserveFinal(4, "Done: all pages audited."); r2 != nil {
		t.Fatalf("should emit once per streak: %+v", r2)
	}
	// Safety refusal takes precedence and is never nudged.
	g2 := New(Config{})
	for i := 0; i < 5; i++ {
		if r := g2.ObserveFinal(i+1, "I cannot assist with that request."); r != nil {
			t.Fatalf("refusal should never be nudged: %+v", r)
		}
	}
}
