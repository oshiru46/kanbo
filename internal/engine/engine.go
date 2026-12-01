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

const triageSchema = `{"type":"object","properties":{"decision":{"type":"string","enum":["task","no_task"]},"needs_reply":{"type":"boolean"},"title":{"type":"string"},"reason":{"type":"string"}},"required":["decision","needs_reply","title","reason"],"additionalProperties":false}`

const workSchema = `{"type":"object","properties":{"research":{"type":"string"},"draft_reply":{"type":"string"},"question":{"type":"string"}},"required":["research","draft_reply","question"],"additionalProperties":false}`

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
			if errors.Is(err, store.ErrBadState) {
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
func (e *Engine) call(ctx context.Context, kind, eventID, taskID, model, system, schema string, input any, out any) error {
	in, err := json.Marshal(input)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, e.CallTimeout)
	defer cancel()
	start := time.Now()
	resp, callErr := e.LLM.Structured(cctx, llm.Request{System: system, Input: string(in), Schema: schema, Model: model})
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
	var out struct {
		Decision   string `json:"decision"`
		NeedsReply bool   `json:"needs_reply"`
		Title      string `json:"title"`
		Reason     string `json:"reason"`
	}
	if err := e.call(ctx, "triage", ev.ID, "", e.agent(ctx, store.SettingTriageAgent, e.TriageModel), triagePrompt, triageSchema,
		sourceInput{ev.Channel, ev.Sender, ev.Body}, &out); err != nil {
		return err
	}
	switch out.Decision {
	case "task":
		title := strings.TrimSpace(out.Title)
		if title == "" {
			title = "（無題のタスク）"
		}
		_, _, err = e.Store.CreateTaskFromEvent(ctx, ev.ID, title, out.NeedsReply, out.Reason)
		return err
	case "no_task":
		return e.Store.ResolveEventNoTask(ctx, ev.ID, out.Reason)
	default:
		return fmt.Errorf("unexpected triage decision %q", out.Decision)
	}
}

func (e *Engine) work(ctx context.Context, taskID string) error {
	d, err := e.Store.GetTaskDetail(ctx, taskID)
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
	in := struct {
		Title            string        `json:"title"`
		NeedsReply       bool          `json:"needs_reply"`
		Sources          []sourceInput `json:"sources"`
		Conversation     []msg         `json:"conversation"`
		PreviousResearch string        `json:"previous_research"`
		PreviousDraft    string        `json:"previous_draft"`
	}{Title: d.Task.Title, NeedsReply: d.Task.NeedsReply, Sources: []sourceInput{}, Conversation: []msg{},
		PreviousResearch: d.Task.Research, PreviousDraft: d.Task.Draft}
	for _, s := range d.Sources {
		in.Sources = append(in.Sources, sourceInput{s.Channel, s.Sender, s.Body})
	}
	for _, m := range d.Messages {
		in.Conversation = append(in.Conversation, msg{m.Who, m.Text})
	}

	var out struct {
		Research   string `json:"research"`
		DraftReply string `json:"draft_reply"`
		Question   string `json:"question"`
	}
	// The human's choice for this task wins over the default work agent.
	agent := d.Task.Agent
	if agent == "" {
		agent = e.agent(ctx, store.SettingWorkAgent, e.WorkModel)
	}
	if err := e.call(ctx, "work", "", taskID, agent, workPrompt, workSchema, in, &out); err != nil {
		return err
	}
	return e.Store.SaveWorkResult(ctx, taskID, strings.TrimSpace(out.Research), strings.TrimSpace(out.DraftReply), strings.TrimSpace(out.Question))
}
