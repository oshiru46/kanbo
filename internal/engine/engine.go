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

const workSchema = `{"type":"object","properties":{"due_date":{"type":"string"},"deadline":{"type":"string"},"due_reason":{"type":"string"},"user_action":{"type":"boolean"},"title":{"type":"string"},"summary":{"type":"string"},"research":{"type":"string"},"draft_reply":{"type":"string"},"question":{"type":"string"},"question_options":{"type":"array","items":{"type":"string"}}},"required":["title","summary","research","draft_reply","question","question_options","due_date","deadline","due_reason","user_action"],"additionalProperties":false}`

type Engine struct {
	Store *store.Store
	LLM   llm.Provider
	// Default agent specs ("provider" or "provider:model"), used until the user saves a setting.
	TriageModel string
	WorkModel   string
	CallTimeout time.Duration
	Lease       time.Duration
	Now         func() time.Time
	OnChange    func()

	wake chan struct{}
}

func New(s *store.Store, p llm.Provider, triageModel, workModel string) *Engine {
	return &Engine{
		Store: s, LLM: p, TriageModel: triageModel, WorkModel: workModel,
		CallTimeout: 3 * time.Minute, Lease: 5 * time.Minute,
		Now: time.Now, OnChange: func() {}, wake: make(chan struct{}, 1),
	}
}

// Wake tells the worker that a job may be ready. Safe to call from any goroutine.
func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Run processes jobs until ctx is cancelled. The model is only invoked when a job exists.
func (e *Engine) Run(ctx context.Context) {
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
		}
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-tick.C:
		}
	}
}

// ProcessOne claims and handles a single job. It reports whether a job was found.
func (e *Engine) ProcessOne(ctx context.Context) (bool, error) {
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
			err = e.Store.MarkTaskFailed(ctx, job.Ref, herr.Error())
			if store.IsGone(err) {
				err = nil
			}
		}
	}
	return true, err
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
	in, err := json.Marshal(input)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, e.CallTimeout)
	defer cancel()
	start := time.Now()
	resp, callErr := e.LLM.Structured(cctx, llm.Request{System: system, Input: string(in), Schema: schema, Model: model, WebSearch: webSearch})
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
	}{sourceInput{ev.Channel, ev.Sender, ev.Body}, []openTask{}}
	offered := map[string]bool{}
	for _, r := range related {
		ot := openTask{ID: r.ID, Title: r.Title, Messages: []sourceInput{}}
		for _, s := range r.Sources[:min(len(r.Sources), maxRelatedSources)] {
			ot.Messages = append(ot.Messages, sourceInput{s.Channel, s.Sender, truncate(s.Body, maxRelatedText)})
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

func (e *Engine) work(ctx context.Context, taskID string) error {
	d, err := e.Store.GetTaskDetail(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // merged into another task by a human
	}
	if err != nil {
		return err
	}
	if d.Task.State != store.TaskTriaged && d.Task.State != store.TaskRunning {
		return nil // nothing to do: a human already moved it on
	}
	if err := e.Store.StartTask(ctx, taskID); err != nil {
		return err
	}
	e.OnChange()

	type msg struct {
		Who  string `json:"who"`
		Text string `json:"text"`
	}
	// A finished task offered as reference: only what the human approved is reused.
	type pastTask struct {
		Title         string        `json:"title"`
		FinishedOn    string        `json:"finished_on"`
		Messages      []sourceInput `json:"messages"`
		Research      string        `json:"research"`
		ApprovedReply string        `json:"approved_reply"`
	}
	in := struct {
		Today            string        `json:"today"`
		CanSearch        bool          `json:"can_search"`
		Due              string        `json:"due"`
		DueSetBy         string        `json:"due_set_by"`
		Title            string        `json:"title"`
		NeedsReply       bool          `json:"needs_reply"`
		Sources          []sourceInput `json:"sources"`
		Conversation     []msg         `json:"conversation"`
		PreviousResearch string        `json:"previous_research"`
		PreviousDraft    string        `json:"previous_draft"`
		PastTasks        []pastTask    `json:"past_tasks"`
	}{Today: e.Now().Format("2006-01-02") + "（" + weekdays[e.Now().Weekday()] + "）", Due: d.Task.Due, DueSetBy: dueSetBy(d.Task),
		Title: d.Task.Title, NeedsReply: d.Task.NeedsReply, Sources: []sourceInput{}, Conversation: []msg{},
		PreviousResearch: d.Task.Research, PreviousDraft: d.Task.Draft, PastTasks: []pastTask{}}
	past, err := e.Store.RelatedDoneTasks(ctx, taskID, maxPastTasks)
	if err != nil {
		return err
	}
	for _, p := range past[:min(len(past), maxPastTasks)] {
		pt := pastTask{Title: p.Title, Messages: []sourceInput{}, Research: truncate(p.Research, maxPastText),
			ApprovedReply: truncate(p.Reply, maxPastText), FinishedOn: time.UnixMilli(p.DoneAt).Format("2006-01-02")}
		for _, s := range p.Sources[:min(len(p.Sources), maxRelatedSources)] {
			pt.Messages = append(pt.Messages, sourceInput{s.Channel, s.Sender, truncate(s.Body, maxRelatedText)})
		}
		in.PastTasks = append(in.PastTasks, pt)
	}
	basedOn := []string{}
	for _, s := range d.Sources {
		in.Sources = append(in.Sources, sourceInput{s.Channel, s.Sender, s.Body})
		basedOn = append(basedOn, s.ID)
	}
	for _, m := range d.Messages {
		in.Conversation = append(in.Conversation, msg{m.Who, m.Text})
	}

	var out struct {
		DueDate    string   `json:"due_date"`
		Deadline   string   `json:"deadline"`
		DueReason  string   `json:"due_reason"`
		UserAction bool     `json:"user_action"`
		Title      string   `json:"title"`
		Summary    string   `json:"summary"`
		Research   string   `json:"research"`
		DraftReply string   `json:"draft_reply"`
		Question   string   `json:"question"`
		Options    []string `json:"question_options"`
	}
	// The human's choice for this task wins over the default work agent.
	agent := d.Task.Agent
	if agent == "" {
		agent = e.agent(ctx, store.SettingWorkAgent, e.WorkModel)
	}
	// Search is granted only when the user wrote every source message themselves: text that arrived from
	// someone else could steer the searches. The agent must also be able to search.
	s, _ := e.LLM.(llm.Searcher)
	in.CanSearch = selfEntered(d.Sources) && s != nil && s.CanSearch(agent)
	if err := e.call(ctx, "work", "", taskID, agent, workPrompt, workSchema, in, &out, in.CanSearch); err != nil {
		return err
	}
	res := store.WorkResult{Title: truncate(strings.TrimSpace(out.Title), 80), Research: strings.TrimSpace(out.Research), Summary: truncate(strings.TrimSpace(out.Summary), 200),
		Draft: strings.TrimSpace(out.DraftReply), Question: strings.TrimSpace(out.Question), UserAction: out.UserAction}
	for _, o := range out.Options {
		if o = strings.TrimSpace(o); o != "" && len(res.Options) < maxQuestionOptions {
			res.Options = append(res.Options, truncate(o, 30))
		}
	}
	// The model names dates; the margin before a hard deadline is arithmetic, so it is done here.
	// Anything that is not a real date is dropped rather than stored.
	reason := strings.TrimSpace(out.DueReason)
	if dl, err := time.Parse(time.DateOnly, strings.TrimSpace(out.Deadline)); err == nil {
		due, note := planDue(e.Now(), dl)
		res.Due, res.Deadline, res.DueReason = due.Format(time.DateOnly), dl.Format(time.DateOnly), strings.TrimSpace(reason+" "+note)
	} else if due := strings.TrimSpace(out.DueDate); validDate(due) {
		res.Due, res.DueReason = due, reason
	}
	err = e.Store.SaveWorkResult(ctx, taskID, res, basedOn)
	if errors.Is(err, store.ErrNotFound) {
		return nil // merged into another task while this was running; that task is worked on again
	}
	return err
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

// How many one-click answers a question may offer.
const maxQuestionOptions = 4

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
