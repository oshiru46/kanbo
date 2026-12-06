// Package engine is the Secretary Engine: it drains the job queue and turns events into tasks
// and tasks into results a human can approve. The model proposes; the store decides what is allowed.
package engine

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

//go:embed prompts/triage.md
var triagePrompt string

//go:embed prompts/work.md
var workPrompt string

const triageSchema = `{"type":"object","properties":{"decision":{"type":"string","enum":["task","existing_task","no_task"]},"task_id":{"type":"string"},"needs_reply":{"type":"boolean"},"title":{"type":"string"},"reason":{"type":"string"}},"required":["decision","task_id","needs_reply","title","reason"],"additionalProperties":false}`

// How many unfinished tasks triage is shown as possible homes for a new message, and how much of each.
const (
	maxRelatedTasks   = 5
	maxRelatedSources = 3
	maxRelatedText    = 300
)

// How many finished tasks the work is shown as reference, and how much of each result.
const (
	maxPastTasks = 3
	maxPastText  = 800
)

const workSchema = `{"type":"object","properties":{"category":{"type":"string","enum":["coding","research","writing","admin","schedule","other"]},"plan":{"type":"array","items":{"type":"object","properties":{"key":{"type":"string"},"title":{"type":"string"},"category":{"type":"string","enum":["coding","research","writing","admin","schedule","other"]},"instructions":{"type":"string"},"resource":{"type":"string"},"repo":{"type":"string"},"environment":{"type":"string"},"environment_action":{"type":"string","enum":["","check","run","configure"]},"environment_settings":` + settingsSchema + `,"depends_on":{"type":"array","items":{"type":"object","properties":{"key":{"type":"string"},"need":{"type":"string","enum":["success","finished"]}},"required":["key","need"],"additionalProperties":false}}},"required":["key","title","category","instructions","resource","repo","environment","environment_action","environment_settings","depends_on"],"additionalProperties":false}},"due_date":{"type":"string"},"deadline":{"type":"string"},"due_reason":{"type":"string"},"user_action":{"type":"boolean"},"action_kind":{"type":"string","enum":["","retry","do","choose","ack"]},"action_buttons":{"type":"array","items":{"type":"string"}},"repo":{"type":"string"},"environment":{"type":"string"},"environment_action":{"type":"string","enum":["","check","run","configure"]},"environment_settings":` + settingsSchema + `,"project":{"type":"string"},"candidates_add":` + candidatesSchema + `,"candidate_start":{"type":"string"},"title":{"type":"string"},"summary":{"type":"string"},"research":{"type":"string"},"draft_reply":{"type":"string"},"question":{"type":"string"},"question_options":{"type":"array","items":{"type":"string"}},"remember":{"type":"array","items":{"type":"object","properties":{"text":{"type":"string"},"replaces":{"type":"string"}},"required":["text","replaces"],"additionalProperties":false}}},"required":["remember","category","plan","repo","environment","environment_action","environment_settings","project","candidates_add","candidate_start","title","summary","research","draft_reply","question","question_options","due_date","deadline","due_reason","user_action","action_kind","action_buttons"],"additionalProperties":false}`

type Engine struct {
	Store *store.Store
	LLM   llm.Provider
	// Default agent specs ("provider" or "provider:model"), used until the user saves a setting.
	TriageModel string
	WorkModel   string
	// Workers is how many jobs run at the same time: the upper bound on parallel AI calls.
	Workers     int
	CallTimeout time.Duration
	Lease       time.Duration
	Now         func() time.Time
	OnChange    func()
	// Coder and WorkRoot switch on really running coding steps: the agent that changes files, and the folder
	// the git worktrees are created in. Without them coding steps are answered in writing only.
	Coder       llm.Coder
	WorkRoot    string
	CodeTimeout time.Duration
	// Agents reports the login state of the installed agent CLIs, for steps that check an environment.
	Agents func(ctx context.Context) []llm.Status
	// HerdrStatus says whether herdr is installed and up where steps run (distro: the WSL distribution, or
	// empty for this machine). Nil means asking herdr itself.
	HerdrStatus func(ctx context.Context, distro string) (installed, running bool, version string)
	// ShotsDir is where the pictures of pages that coding steps took are kept, one folder per step.
	ShotsDir string
	// Notify, when set, shows the human a desktop notification.
	Notify func(title, body string)
	// BaseURL is where this Kanbo is reached; commands run after a merge get it as KANBO_URL.
	BaseURL string
	// Signer, when set, signs the commits Kanbo makes on this machine with a key of Kanbo's own.
	Signer CommitSigner

	wake chan struct{}
	// draining: no new job is started (those running go on), so that a restart waiting for idleness gets
	// there. Without it, jobs that keep coming keep the restart (and with it the redeploy) waiting for ever.
	draining atomic.Bool
	// stops holds the steps being run by this process, by id, so that the human can stop one (see stop.go).
	stops sync.Map
}

func New(s *store.Store, p llm.Provider, triageModel, workModel string) *Engine {
	return &Engine{
		Store: s, LLM: p, TriageModel: triageModel, WorkModel: workModel,
		Workers: 3, CallTimeout: 3 * time.Minute, Lease: 5 * time.Minute, CodeTimeout: 20 * time.Minute,
		Now: time.Now, OnChange: func() {}, wake: make(chan struct{}, 16),
	}
}

// Wake tells the workers that jobs may be ready. Safe to call from any goroutine.
func (e *Engine) Wake() {
	for range e.Workers {
		select {
		case e.wake <- struct{}{}:
		default:
			return
		}
	}
}

// Run processes jobs until ctx is cancelled, with Workers jobs in flight at most.
// The model is only invoked when a job exists.
func (e *Engine) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range max(e.Workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.worker(ctx)
		}()
	}
	wg.Wait()
}

func (e *Engine) worker(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second) // picks up retries that became due
	defer tick.Stop()
	for {
		for {
			did, err := e.ProcessOne(ctx)
			if err != nil {
				slog.Error("engine", "err", err)
			}
			if !did || ctx.Err() != nil {
				break
			}
			// A finished job can free a resource or satisfy a dependency: let idle workers look again.
			e.Wake()
		}
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-tick.C:
		}
	}
}

// Drain stops new jobs from being started; with false they are started again.
func (e *Engine) Drain(on bool) {
	e.draining.Store(on)
	if !on {
		e.Wake()
	}
}

// ProcessOne claims and handles a single job. It reports whether a job was found.
func (e *Engine) ProcessOne(ctx context.Context) (bool, error) {
	if e.draining.Load() {
		return false, nil
	}
	job, err := e.Store.ClaimJob(ctx, e.Now(), e.Lease)
	if err != nil || job == nil {
		return false, err
	}
	defer e.OnChange()

	var herr error
	if job.Attempts > job.MaxAttempts {
		herr = errors.New("job lease expired too many times")
	} else {
		switch job.Kind {
		case store.JobTriage:
			herr = e.triage(ctx, job.Ref)
		case store.JobWork:
			herr = e.work(ctx, job.Ref)
		case store.JobStep:
			herr = e.step(ctx, job.Ref)
		default:
			herr = fmt.Errorf("unknown job kind %q", job.Kind)
		}
	}
	if herr == nil {
		return true, e.Store.CompleteJob(ctx, job.ID)
	}
	if ctx.Err() != nil {
		// Shutting down: give the job back without counting the attempt.
		return true, e.Store.ReleaseJob(context.WithoutCancel(ctx), job.ID)
	}
	slog.Warn("job failed", "job", job.ID, "kind", job.Kind, "ref", job.Ref, "attempt", job.Attempts, "err", herr)
	final, err := e.Store.FailJob(ctx, job.ID, herr.Error(), e.Now())
	if err != nil {
		return true, err
	}
	if final {
		switch job.Kind {
		case store.JobTriage:
			err = e.Store.MarkEventError(ctx, job.Ref, "分類に失敗しました："+herr.Error())
		case store.JobWork:
			if err = e.Store.FailRoot(ctx, job.Ref, herr.Error()); err == nil {
				err = e.Store.MarkTaskFailed(ctx, job.Ref, herr.Error())
			}
			if store.IsGone(err) {
				err = nil
			}
		case store.JobStep:
			err = e.failStep(ctx, job.Ref, herr.Error())
		}
	}
	return true, err
}

// failStep records that a step's job gave up. A failed part only fails that part: the steps depending on it
// are skipped or go on, as the plan says. A failed final step leaves the task without a result, so the task fails.
func (e *Engine) failStep(ctx context.Context, stepID, msg string) error {
	st, err := e.Store.GetStep(ctx, stepID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	finished, err := e.Store.FinishStep(ctx, stepID, store.StepFailed, "", msg)
	if err != nil || !finished || st.Kind != store.StepFinal {
		return err
	}
	if err := e.Store.MarkTaskFailed(ctx, st.TaskID, "まとめのステップが失敗しました："+msg); !store.IsGone(err) {
		return err
	}
	return nil
}

// agent returns the agent spec saved in settings, or the startup default when none is saved.
func (e *Engine) agent(ctx context.Context, key, fallback string) string {
	v, err := e.Store.GetSetting(ctx, key)
	if err != nil || v == "" {
		return fallback
	}
	return v
}

// call invokes the model and always records a decision trace, including failures.
func (e *Engine) call(ctx context.Context, kind, eventID, taskID, model, system, schema string, input any, out any, webSearch bool) error {
	return e.traced(ctx, kind, eventID, taskID, model, input, out, e.CallTimeout, func(ctx context.Context, in string) (llm.Response, error) {
		return e.LLM.Structured(ctx, llm.Request{System: system, Input: in, Schema: schema, Model: model, WebSearch: webSearch})
	})
}

// traced runs one model invocation with a time limit, decodes its answer into out and records the trace.
func (e *Engine) traced(ctx context.Context, kind, eventID, taskID, model string, input any, out any, limit time.Duration,
	invoke func(ctx context.Context, in string) (llm.Response, error)) error {
	in, err := json.Marshal(input)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	resp, callErr := invoke(cctx, string(in))
	if callErr == nil {
		if err := json.Unmarshal(resp.JSON, out); err != nil {
			callErr = fmt.Errorf("model output does not match the schema: %w", err)
		}
	}
	tr := store.Trace{Kind: kind, EventID: eventID, TaskID: taskID, Model: model, Input: string(in),
		Output: string(resp.JSON), CostUSD: resp.CostUSD, DurationMS: time.Since(start).Milliseconds()}
	if callErr != nil {
		tr.Error = callErr.Error()
	}
	if err := e.Store.AddTrace(context.WithoutCancel(ctx), tr); err != nil {
		slog.Error("save trace", "err", err)
	}
	return callErr
}

type sourceInput struct {
	Channel string `json:"channel"`
	From    string `json:"from"`
	Text    string `json:"text"`
	// Images is how many pictures came with the message. Their content is not given here: only a coding
	// step is shown them.
	Images int `json:"images,omitempty"`
}

func (e *Engine) triage(ctx context.Context, eventID string) error {
	ev, err := e.Store.GetEvent(ctx, eventID)
	if err != nil {
		return err
	}
	if ev.State != store.EventReceived {
		return nil // already triaged (retry after a crash, or a human got there first)
	}
	related, err := e.Store.RelatedOpenTasks(ctx, ev, maxRelatedTasks)
	if err != nil {
		return err
	}
	type openTask struct {
		ID       string        `json:"id"`
		Title    string        `json:"title"`
		Messages []sourceInput `json:"messages"`
	}
	in := struct {
		sourceInput
		OpenTasks []openTask `json:"open_tasks"`
	}{sourceInput{ev.Channel, ev.Sender, ev.Body, len(ev.Images)}, []openTask{}}
	offered := map[string]bool{}
	for _, r := range related {
		ot := openTask{ID: r.ID, Title: r.Title, Messages: []sourceInput{}}
		for _, s := range r.Sources[:min(len(r.Sources), maxRelatedSources)] {
			ot.Messages = append(ot.Messages, sourceInput{s.Channel, s.Sender, truncate(s.Body, maxRelatedText), len(s.Images)})
		}
		in.OpenTasks = append(in.OpenTasks, ot)
		offered[r.ID] = true
	}

	var out struct {
		Decision   string `json:"decision"`
		TaskID     string `json:"task_id"`
		NeedsReply bool   `json:"needs_reply"`
		Title      string `json:"title"`
		Reason     string `json:"reason"`
	}
	if err := e.call(ctx, "triage", ev.ID, "", e.agent(ctx, store.SettingTriageAgent, e.TriageModel), triagePrompt, triageSchema, in, &out, false); err != nil {
		return err
	}
	newTask := func(reason string) error {
		title := strings.TrimSpace(out.Title)
		if title == "" {
			title = store.TitleFrom(ev.Body)
		}
		_, _, err := e.Store.CreateTaskFromEvent(ctx, ev.ID, title, out.NeedsReply, reason)
		return err
	}
	switch out.Decision {
	case "task":
		return newTask(out.Reason)
	case "existing_task":
		// The model only proposes: the task must be one it was offered and must still be open.
		// Otherwise the message becomes a task of its own, so nothing is lost.
		if !offered[out.TaskID] {
			return newTask(out.Reason + "（秘書が挙げた追加先は候補にないため、新しいタスクにした）")
		}
		_, err := e.Store.AttachEventToTask(ctx, ev.ID, out.TaskID, out.Reason)
		if store.IsGone(err) {
			return newTask(out.Reason + "（追加先のタスクが完了または統合済みのため、新しいタスクにした）")
		}
		return err
	case "no_task":
		return e.Store.ResolveEventNoTask(ctx, ev.ID, out.Reason)
	default:
		return fmt.Errorf("unexpected triage decision %q", out.Decision)
	}
}

func truncate(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

var weekdays = [...]string{"日", "月", "火", "水", "木", "金", "土"}

func validDate(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}

// How many memories the secretary is shown, and how many it may note from one answer.
const (
	maxMemories  = 60
	maxNewMemory = 3
)

// How many one-click answers a question may offer, and how long each may be: room enough for picking one of
// several proposals by name.
const (
	maxQuestionOptions = 6
	maxOptionRunes     = 60
)

// How many buttons of its own the secretary may put beside a to-do, and how long each may be.
const (
	maxActionButtons = 3
	maxButtonRunes   = 40
)

// How long before a hard deadline the task should be done, and the shortest notice worth giving.
const (
	dueMargin    = 7
	dueMinNotice = 3
)

// planDue picks the date to aim for given a hard deadline: a week ahead of it. When that is already past or
// only days away, it aims for a few days from now instead, but never later than the day before the deadline
// and never before today.
func planDue(now, deadline time.Time) (due time.Time, note string) {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	due, note = deadline.AddDate(0, 0, -dueMargin), "本来の期限の1週間前に設定しました。"
	if soonest := today.AddDate(0, 0, dueMinNotice); due.Before(soonest) {
		due, note = soonest, "本来の期限が近いため、余裕を1週間取れません。"
		if last := deadline.AddDate(0, 0, -1); last.Before(due) {
			due = last
		}
	}
	if due.Before(today) {
		due = today
		if deadline.Before(today) {
			note = "本来の期限を過ぎています。"
		}
	}
	return due, note
}

// dueSetBy tells the model whose date the current one is: it may revise its own proposal, not the human's.
func dueSetBy(t store.Task) string {
	switch {
	case t.Due == "":
		return ""
	case t.DueTentative:
		return "secretary"
	}
	return "human"
}

// selfEntered reports whether every source message was typed in by the user as their own request.
func selfEntered(sources []store.Event) bool {
	for _, s := range sources {
		if !s.SelfEntered() {
			return false
		}
	}
	return len(sources) > 0
}

func (e *Engine) herdrStatus(ctx context.Context, distro string) (installed, running bool, version string) {
	if e.HerdrStatus != nil {
		return e.HerdrStatus(ctx, distro)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return llm.HerdrStatus(ctx, distro)
}

func (e *Engine) notify(title, body string) {
	if e.Notify != nil {
		e.Notify(title, body)
	}
}
