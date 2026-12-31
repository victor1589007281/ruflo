package goal

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"time"
)

type actorMsg struct {
	ev   *Event
	resp chan actorResult
	stop bool
}

type actorResult struct {
	state GoalState
	has   bool
	err   error
}

// actor is the single-goroutine mailbox serializer for one session goal.
// Timers, evaluator goroutines and adapters only post messages to the
// mailbox; they never mutate GoalState directly.
type actor struct {
	mgr      *Manager
	sid      string
	mailbox  chan actorMsg
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once

	mu         sync.Mutex // guards timer/evalCancel/state reads outside actor goroutine
	timers     map[string]*time.Timer
	evalCancel context.CancelFunc

	state GoalState
	has   bool
}

func newActor(mgr *Manager, sid string, st GoalState, has bool) *actor {
	if st.SessionID == "" {
		st.SessionID = sid
	}
	return &actor{
		mgr:     mgr,
		sid:     sid,
		mailbox: make(chan actorMsg, 256),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
		state:   st,
		has:     has,
		timers:  map[string]*time.Timer{},
	}
}

func (a *actor) start() { go a.loop() }

func (a *actor) stop() {
	a.stopOnce.Do(func() { close(a.stopCh) })
	select {
	case <-a.doneCh:
	case <-time.After(3 * time.Second):
	}
}

func (a *actor) loop() {
	defer close(a.doneCh)
	defer a.cleanup()
	for {
		select {
		case <-a.stopCh:
			return
		case msg := <-a.mailbox:
			if msg.stop {
				return
			}
			res := a.handle(msg.ev)
			if msg.resp != nil {
				msg.resp <- res
			}
		}
	}
}

func (a *actor) cleanup() {
	a.mu.Lock()
	for k, t := range a.timers {
		if t != nil {
			t.Stop()
		}
		delete(a.timers, k)
	}
	if a.evalCancel != nil {
		a.evalCancel()
		a.evalCancel = nil
	}
	a.mu.Unlock()
}

func (a *actor) send(ev Event) {
	select {
	case a.mailbox <- actorMsg{ev: &ev}:
	case <-a.doneCh:
	}
}

func (a *actor) call(ctx context.Context, ev Event) (GoalState, error) {
	resp := make(chan actorResult, 1)
	select {
	case a.mailbox <- actorMsg{ev: &ev, resp: resp}:
	case <-a.doneCh:
		return GoalState{}, errors.New("goal actor stopped")
	case <-ctx.Done():
		return GoalState{}, ctx.Err()
	}
	select {
	case res := <-resp:
		return res.state, res.err
	case <-a.doneCh:
		return GoalState{}, errors.New("goal actor stopped")
	case <-ctx.Done():
		return GoalState{}, ctx.Err()
	}
}

func (a *actor) snapshot() (GoalState, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state, a.has
}

func (a *actor) handle(ev *Event) actorResult {
	if ev.Now.IsZero() {
		ev.Now = a.mgr.now()
	}
	evCopy := *ev
	ev = &evCopy

	// Pre-dispatch inspection (T5 guard): only submit when the session is idle.
	if ev.Type == EventDispatch {
		snap, err := a.inspect(ev)
		if err == nil {
			if snap.UserInterrupted {
				// D4: keep active/idle_ready, wait for the user's next message.
				st, _ := a.snapshot()
				a.setTimer("dispatch", a.mgr.now().Add(15*time.Second), st.Epoch)
				return actorResult{state: st, has: st.GoalID != ""}
			}
			if snap.TurnRunning {
				st, _ := a.snapshot()
				a.setTimer("dispatch", a.mgr.now().Add(5*time.Second), st.Epoch)
				return actorResult{state: st, has: st.GoalID != ""}
			}
			if strings.EqualFold(strings.TrimSpace(snap.PermMode), "plan") {
				ev.Type = EventPolicyBlocked
				ev.Reason = "Plan mode is active; /goal paused until leaving plan mode"
			} else if snap.BackgroundTasks > 0 {
				ev.Type = EventBackgroundCheck
				ev.BackgroundTasks = snap.BackgroundTasks
			}
		}
	}
	if ev.Type == EventTimer && ev.TimerKind == "bg_checkin" {
		if snap, err := a.inspect(ev); err == nil {
			ev.BackgroundTasks = snap.BackgroundTasks
		}
	}
	if ev.Type == EventBackgroundCheck && ev.BackgroundTasks == 0 {
		if snap, err := a.inspect(ev); err == nil {
			ev.BackgroundTasks = snap.BackgroundTasks
		}
	}
	if ev.Type == EventTurnSettled && ev.BackgroundTasks == 0 &&
		(ev.Outcome == OutcomeCompleted || ev.Outcome == OutcomeBudgetExhausted) {
		if snap, err := a.inspect(ev); err == nil {
			if strings.EqualFold(strings.TrimSpace(snap.PermMode), "plan") {
				ev.Type = EventPolicyBlocked
				ev.Reason = "Plan mode is active; /goal paused until leaving plan mode"
			} else {
				ev.BackgroundTasks = snap.BackgroundTasks
			}
		}
	}

	// Persist-before-side-effect with up to 3 CAS retries (E5).
	var (
		next    GoalState
		effects []Effect
	)
	for attempt := 0; attempt < 3; attempt++ {
		next, effects = Step(a.state, *ev, a.mgr.Config())
		if len(effects) == 0 && reflect.DeepEqual(next, a.state) {
			st, has := a.snapshot()
			return actorResult{state: st, has: has}
		}
		expected := a.state.Version
		if !a.has {
			expected = 0
		}
		next.Version = expected + 1
		if next.SessionID == "" {
			next.SessionID = a.sid
		}
		if next.CreatedAt.IsZero() {
			next.CreatedAt = ev.Now
		}
		next.UpdatedAt = ev.Now
		err := a.mgr.store.CompareAndSwap(next, expected)
		if err == nil {
			a.mu.Lock()
			a.state = next
			a.has = true
			a.mu.Unlock()
			var saved GoalState
			if sst, sok, _ := a.mgr.store.Load(a.sid); sok {
				saved = sst
				a.mu.Lock()
				a.state = saved
				a.mu.Unlock()
			}
			break
		}
		if errors.Is(err, ErrVersionConflict) {
			if lerr := a.reload(); lerr == nil && attempt < 2 {
				continue
			}
		}
		a.mgr.logf("goal: persist failed sid=%s err=%v", a.sid, err)
		st, has := a.snapshot()
		return actorResult{state: st, has: has, err: err}
	}

	a.executeEffects(effects)
	st, has := a.snapshot()
	return actorResult{state: st, has: has}
}

func (a *actor) reload() error {
	st, ok, err := a.mgr.store.Load(a.sid)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.state = st
	a.has = ok
	a.mu.Unlock()
	return nil
}

func (a *actor) inspect(ev *Event) (SessionSnapshot, error) {
	if a.mgr.adapter == nil {
		return SessionSnapshot{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return a.mgr.adapter.Inspect(ctx, a.sid)
}

func (a *actor) executeEffects(effects []Effect) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, e := range effects {
		switch e.Type {
		case EffectEmitStatus:
			rec := e.StatusRecord
			if rec == nil {
				st, _ := a.snapshot()
				r := StatusFromState(st, a.mgr.now())
				rec = &r
			}
			if a.mgr.adapter != nil {
				if err := a.mgr.adapter.EmitStatus(ctx, a.sid, *rec); err != nil {
					a.mgr.logf("goal: emit status failed sid=%s err=%v", a.sid, err)
				}
			}
			a.mgr.publish(*rec)
			if rec.State == string(StatusMet) || rec.State == string(StatusFailed) || rec.State == string(StatusCleared) {
				a.stopAllTimers()
			}
		case EffectWriteTranscript:
			rec := e.StatusRecord
			if rec == nil {
				st, _ := a.snapshot()
				r := StatusFromState(st, a.mgr.now())
				rec = &r
			}
			if a.mgr.adapter != nil {
				_ = a.mgr.adapter.EmitStatus(ctx, a.sid, *rec)
			}
		case EffectCancelTimer:
			a.stopTimer()
		case EffectScheduleTimer:
			epoch := e.Epoch
			if epoch == 0 && e.TimerKind != "proposal" {
				st, _ := a.snapshot()
				epoch = st.Epoch
			}
			a.setTimer(e.TimerKind, e.At, epoch)
		case EffectCancelTurn:
			if a.mgr.adapter != nil {
				id := firstNonEmpty(e.TurnID, e.TurnKey)
				cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
				var err error
				if sc, ok := a.mgr.adapter.(SessionTurnCanceler); ok {
					err = sc.CancelGoalTurnForSession(cctx, a.sid, id, e.CancelReason)
				} else {
					err = a.mgr.adapter.CancelGoalTurn(cctx, id, e.CancelReason)
				}
				ccancel()
				if err != nil {
					a.mgr.logf("goal: cancel turn failed sid=%s err=%v", a.sid, err)
				}
			}
		case EffectSubmitTurn:
			a.submitTurn(e)
		case EffectCallEvaluator:
			st, _ := a.snapshot()
			a.launchEvaluator(st, e.Epoch)
		case EffectDispatchNow:
			a.send(Event{Type: EventDispatch, Now: a.mgr.now()})
		case EffectNotice:
			if n, ok := a.mgr.adapter.(UserNotifier); ok {
				_ = n.EmitNotice(ctx, a.sid, e.Notice)
			}
		case EffectCompact:
			if c, ok := a.mgr.adapter.(Compacter); ok {
				go func() {
					cctx, ccancel := context.WithTimeout(context.Background(), 60*time.Second)
					defer ccancel()
					if err := c.Compact(cctx, a.sid); err != nil {
						a.mgr.logf("goal: compact failed sid=%s err=%v", a.sid, err)
					}
				}()
			}
		case EffectHandoffMigrate:
			go a.mgr.runHandoffMigrate(a, e.ToPlane, e.Epoch)
		}
	}
}

func (a *actor) submitTurn(e Effect) {
	if a.mgr.adapter == nil {
		a.send(Event{Type: EventTurnRejected, TurnKey: e.TurnKey, Epoch: e.Epoch, Reason: "no adapter", Now: a.mgr.now()})
		return
	}
	st, _ := a.snapshot()
	req := SubmitTurnRequest{
		SessionID: a.sid,
		GoalID:    st.GoalID,
		Plane:     st.Plane,
		WorkerID:  st.BindingWorkerID,
		TurnKey:   e.TurnKey,
		Epoch:     e.Epoch,
		Content:   e.Content,
		Budget:    st.SliceBudget,
		Source:    "goal",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	turnID, err := a.mgr.adapter.SubmitGoalTurn(ctx, req)
	cancel()
	if err == nil {
		if binder, ok := a.mgr.adapter.(interface{ BoundWorker(string) string }); ok {
			if wid := binder.BoundWorker(a.sid); wid != "" && st.BindingWorkerID != wid {
				a.send(Event{Type: EventBindWorker, WorkerID: wid, Now: a.mgr.now()})
			}
		}
		if turnID != "" {
			a.send(Event{Type: EventBindTurn, TurnID: turnID, TurnKey: e.TurnKey, Epoch: e.Epoch, Now: a.mgr.now()})
		}
		return
	}
	ev := Event{Type: EventTurnRejected, TurnKey: e.TurnKey, Epoch: e.Epoch, Reason: err.Error(), Now: a.mgr.now()}
	switch {
	case errors.Is(err, ErrUserInterrupted):
		ev.Reason = "user_interrupt"
	case errors.Is(err, errWorkersActive):
		ev.Failure = &UpstreamFailure{Kind: FailureKind("workers_active"), Message: err.Error()}
	default:
		var uf *UpstreamFailure
		if errors.As(err, &uf) {
			ev.Failure = uf
		} else {
			ev.Failure = ClassifyTurnFailure(0, nil, "", err)
		}
	}
	a.send(ev)
}

func (a *actor) launchEvaluator(st GoalState, epoch int64) {
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	if a.evalCancel != nil {
		a.evalCancel()
	}
	a.evalCancel = cancel
	a.mu.Unlock()

	go func() {
		defer cancel()
		client := a.mgr.EvalClient()
		if client == nil {
			a.send(Event{Type: EventEvalResult, Epoch: epoch, EvalErr: "goal evaluator not configured", Now: a.mgr.now()})
			return
		}
		snap, _ := a.inspect(nil)
		var msgs []Message
		if a.mgr.adapter != nil {
			tctx, tcancel := context.WithTimeout(ctx, 5*time.Second)
			m, terr := a.mgr.adapter.Transcript(tctx, a.sid, TranscriptOpts{MaxChars: 180000})
			tcancel()
			if terr != nil {
				// E6: transcript gone/unreadable — never keep blind-driving on a
				// context we can no longer evaluate; pause for the user instead.
				a.send(Event{Type: EventPause, PauseKind: PauseTranscriptLost,
					Reason: "transcript unavailable: " + terr.Error(), Now: a.mgr.now()})
				return
			}
			msgs = m
		}
		lastAssistant := ""
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Content) != "" {
				lastAssistant = msgs[i].Content
				break
			}
		}
		transcriptPath := "claude-go://session/" + a.sid + "#transcript"
		cfgNow := a.mgr.Config()
		req := PrepareEvalRequestFromState(st, msgs, snap.Model, a.sid, snap.Cwd, snap.PermMode, transcriptPath, lastAssistant)
		if req.Effort == "" {
			req.Effort = cfgNow.EvalEffort
		}
		if req.ContextWindow <= 0 {
			req.ContextWindow = cfgNow.EvalContextWindow
		}
		timeout := time.Duration(cfgNow.EvalTimeoutSec) * time.Second
		v, res, err := EvalWithCorrection(ctx, client, req, timeout)
		ev := Event{Type: EventEvalResult, Epoch: epoch, Now: a.mgr.now()}
		switch {
		case ctx.Err() != nil:
			return // cancelled by clear/pause/replace; epoch fencing also guards
		case err != nil:
			ev.EvalErr = err.Error()
			ev.EvalRetryAfterSec = res.RetryAfterSec
		case res.TimedOut:
			ev.TimedOut = true
		default:
			ev.Verdict = &v
		}
		a.send(ev)
	}()
}

func (a *actor) setTimer(kind string, at time.Time, epoch int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if old := a.timers[kind]; old != nil {
		old.Stop()
	}
	now := a.mgr.now()
	d := at.Sub(now)
	if d < 0 {
		d = 0
	}
	a.timers[kind] = time.AfterFunc(d, func() {
		a.send(Event{Type: EventTimer, TimerKind: kind, Epoch: epoch, Now: a.mgr.now()})
	})
}

func (a *actor) stopTimer() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for kind, t := range a.timers {
		if kind == "proposal" {
			continue
		}
		if t != nil {
			t.Stop()
		}
		delete(a.timers, kind)
	}
}

func (a *actor) stopAllTimers() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for kind, t := range a.timers {
		if t != nil {
			t.Stop()
		}
		delete(a.timers, kind)
	}
}

// startTimerIfDue arms a timer for a persisted RetryAt/QuotaResetAt or fires
// immediately when the deadline has passed (restart reconciliation, E2).
func (a *actor) startTimerIfDue(kind string, at time.Time, epoch int64, state GoalState) {
	now := a.mgr.now()
	if !at.After(now) {
		a.send(Event{Type: EventTimer, TimerKind: kind, Epoch: epoch, Now: now})
		return
	}
	a.setTimer(kind, at, epoch)
}
