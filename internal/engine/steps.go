package engine

import (
	"context"
	_ "embed"
	"errors"
	"slices"
	"strings"
	"time"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

//go:embed prompts/part.md
var partPrompt string

const partSchema = `{"type":"object","properties":{"result":{"type":"string"},"succeeded":{"type":"boolean"},"failure_reason":{"type":"string"}},"required":["result","succeeded","failure_reason"],"additionalProperties":false}`

// Categories of work, used to filter the step graph. The model must pick one of these keys.
var Categories = []struct{ Key, Label string }{
	{"coding", "コーディング"},
	{"research", "調査"},
	{"writing", "文書・連絡"},
	{"admin", "事務手続き"},
	{"schedule", "日程"},
	{"other", "その他"},
}

func category(key string) string {
	for _, c := range Categories {
		if c.Key == key {
			return key
		}
	}
	return "other"
}

// How far a plan may go: beyond this the extra parts are dropped.
const maxPlanParts = 6

// workAnswer is the model's answer to the work prompt: either a direct result or a plan.
type workAnswer struct {
	Category    string          `json:"category"`
	Repo        string          `json:"repo"`
	Environment string          `json:"environment"`
	EnvAction   string          `json:"environment_action"`
	Settings    []settingChange `json:"environment_settings"`
	// Project names the project the answer's candidates belong to.
	Project        string         `json:"project"`
	CandidatesAdd  []candidateOut `json:"candidates_add"`
	CandidateStart string         `json:"candidate_start"`
	Plan           []planOut      `json:"plan"`
	DueDate        string         `json:"due_date"`
	Deadline       string         `json:"deadline"`
	DueReason      string         `json:"due_reason"`
	UserAction     bool           `json:"user_action"`
	ActionKind     string         `json:"action_kind"`
	ActionButtons  []string       `json:"action_buttons"`
	Title          string         `json:"title"`
	Summary        string         `json:"summary"`
	Research       string         `json:"research"`
	DraftReply     string         `json:"draft_reply"`
	Question       string         `json:"question"`
	Options        []string       `json:"question_options"`
	Remember       []struct {
		Text     string `json:"text"`
		Replaces string `json:"replaces"`
	} `json:"remember"`
}

type planOut struct {
	Key          string          `json:"key"`
	Title        string          `json:"title"`
	Category     string          `json:"category"`
	Instructions string          `json:"instructions"`
	Resource     string          `json:"resource"`
	Repo         string          `json:"repo"`
	Environment  string          `json:"environment"`
	EnvAction    string          `json:"environment_action"`
	Settings     []settingChange `json:"environment_settings"`
	DependsOn    []struct {
		Key  string `json:"key"`
		Need string `json:"need"`
	} `json:"depends_on"`
}

// planParts turns the model's plan into parts the store can take. The model only proposes: parts without a
// title are dropped, the count is capped, dependencies on unknown parts are dropped, and if the dependencies
// form a cycle (nothing could ever start) all of them are dropped so the parts simply run side by side.
func planParts(plan []planOut) []store.PlanPart {
	var parts []store.PlanPart
	keys := map[string]bool{}
	for _, p := range plan {
		title, key := strings.TrimSpace(p.Title), strings.TrimSpace(p.Key)
		if title == "" || key == "" || keys[key] || len(parts) >= maxPlanParts {
			continue
		}
		keys[key] = true
		part := store.PlanPart{Key: key, Title: truncate(title, 60), Category: category(p.Category),
			Instructions: strings.TrimSpace(p.Instructions), Resource: truncate(strings.ToLower(strings.TrimSpace(p.Resource)), 40), Action: envAction(p.EnvAction)}
		if part.Action == store.ActionConfig {
			// Without anything to set it is an ordinary part, answered in writing.
			if part.Change = settingsChange(p.Settings); part.Change == "" {
				part.Action = ""
			}
		}
		if part.Category == store.CategoryCoding {
			part.Repo = strings.TrimSpace(p.Repo)
			// Steps working in the same repository must not run at once, whether or not the plan said so.
			if part.Repo != "" && part.Resource == "" {
				part.Resource = store.RepoResource(part.Repo)
			}
		}
		for _, d := range p.DependsOn {
			need := store.NeedSuccess
			if d.Need == store.NeedFinished {
				need = store.NeedFinished
			}
			part.Deps = append(part.Deps, store.PlanDep{Key: strings.TrimSpace(d.Key), Need: need})
		}
		parts = append(parts, part)
	}
	for i := range parts {
		var deps []store.PlanDep
		for _, d := range parts[i].Deps {
			if keys[d.Key] && d.Key != parts[i].Key {
				deps = append(deps, d)
			}
		}
		parts[i].Deps = deps
	}
	if hasCycle(parts) {
		for i := range parts {
			parts[i].Deps = nil
		}
	}
	return parts
}

func hasCycle(parts []store.PlanPart) bool {
	done := map[string]bool{}
	for range parts {
		for _, p := range parts {
			if done[p.Key] {
				continue
			}
			ready := true
			for _, d := range p.Deps {
				ready = ready && done[d.Key]
			}
			if ready {
				done[p.Key] = true
			}
		}
	}
	return len(done) != len(parts)
}

// workspace is a folder the model may name as the place a coding step works in.
type workspace struct {
	Path        string `json:"path"`
	Environment string `json:"environment"`
	// Runs says that a coding step in this folder really reads and changes the files there.
	Runs bool `json:"runs"`
}

// stepResult is what a later step is told about an earlier one.
type stepResult struct {
	Title  string `json:"title"`
	State  string `json:"state"`
	Result string `json:"result"`
	Error  string `json:"error"`
}

func sourceIDs(sources []store.Event) []string {
	ids := []string{}
	for _, s := range sources {
		ids = append(ids, s.ID)
	}
	return ids
}

// workAgent returns the agent for a task's AI work and whether it may search the web.
// The human's choice for the task wins over the default. Search is granted only when the user wrote every
// source message themselves: text that arrived from someone else could steer the searches.
func (e *Engine) workAgent(ctx context.Context, d store.TaskDetail) (agent string, canSearch bool) {
	agent = d.Task.Agent
	if agent == "" {
		agent = e.agent(ctx, store.SettingWorkAgent, e.WorkModel)
	}
	s, _ := e.LLM.(llm.Searcher)
	return agent, selfEntered(d.Sources) && s != nil && s.CanSearch(agent)
}

func (e *Engine) today() string {
	return e.Now().Format(time.DateOnly) + "（" + weekdays[e.Now().Weekday()] + "）"
}

// work starts a round of AI work on a task. The root step either answers directly or splits the task into
// parts; in the latter case the parts and the final step run as jobs of their own (see step).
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
	basedOn := sourceIDs(d.Sources)
	root, err := e.Store.BeginRound(ctx, taskID, basedOn)
	if err != nil {
		return err
	}
	e.OnChange()

	out, err := e.answer(ctx, d, nil)
	if err != nil {
		return err
	}
	// What the answer says about a project's candidates holds whatever becomes of the rest of it.
	e.applyProject(ctx, d, out)
	// A plan is only taken when it really splits the work and nothing has to be asked first.
	envs, rules, err := e.Store.Routing(ctx)
	if err != nil {
		return err
	}
	if parts := planParts(out.Plan); len(parts) >= 2 && strings.TrimSpace(out.Question) == "" {
		named := map[string]string{} // the environment each part names, for the parts that work in one
		for _, p := range out.Plan {
			if key := strings.TrimSpace(p.Key); named[key] == "" {
				named[key] = p.Environment
			}
		}
		for i, p := range parts {
			if p.Action != "" {
				routeAction(&parts[i], envs, named[p.Key])
			} else if p.Category == store.CategoryCoding {
				parts[i].Route = e.pickRoute(ctx, envs, rules, p.Title+"\n"+p.Instructions, p.Repo)
			}
		}
		return e.Store.CreatePlan(ctx, root.ID, category(out.Category), parts)
	}
	if part, ok := e.envPart(envs, out); ok {
		return e.Store.CreatePlan(ctx, root.ID, category(out.Category), []store.PlanPart{part})
	}
	if part, ok := e.runPart(ctx, envs, rules, out); ok {
		return e.Store.CreatePlan(ctx, root.ID, store.CategoryCoding, []store.PlanPart{part})
	}
	if err := e.saveAnswer(ctx, taskID, root.ID, out, basedOn, mayRemember(d)); err != nil {
		return err
	}
	if category(out.Category) != store.CategoryCoding {
		return nil
	}
	// A coding task answered in one step is routed too, so the graph shows where it would run.
	return e.Store.RouteStep(ctx, root.ID, strings.TrimSpace(out.Repo), e.routeWhole(ctx, envs, rules, out))
}

func (e *Engine) routeWhole(ctx context.Context, envs []store.Environment, rules []store.Rule, out workAnswer) store.Route {
	return e.pickRoute(ctx, envs, rules, out.Title+"\n"+out.Summary, strings.TrimSpace(out.Repo))
}

// runPart turns a coding task that was answered without a plan into a plan of one part, when that part can
// really run in an environment: what the secretary wrote without seeing the code becomes the part's brief.
func (e *Engine) runPart(ctx context.Context, envs []store.Environment, rules []store.Rule, out workAnswer) (store.PlanPart, bool) {
	repo := strings.TrimSpace(out.Repo)
	if category(out.Category) != store.CategoryCoding || repo == "" || strings.TrimSpace(out.Question) != "" {
		return store.PlanPart{}, false
	}
	route := e.routeWhole(ctx, envs, rules, out)
	if _, why := e.target(ctx, repo, route.EnvID, route.Agent); why != "" {
		return store.PlanPart{}, false
	}
	brief := strings.TrimSpace(out.Summary + "\n\n" + out.Research)
	return store.PlanPart{Key: "run", Title: truncate(strings.TrimSpace(out.Title), 60), Category: store.CategoryCoding,
		Instructions: "依頼の内容をこのリポジトリで行ってください。以下は、コードを見ずに書いた事前の見立てです。\n\n" + brief,
		Resource:     store.RepoResource(repo), Repo: repo, Route: route}, true
}

// step runs one part or the final step of a plan. The job is only claimed once the step's dependencies are
// over and its resource is free, so all that is left to check here is that its round is still the current one.
func (e *Engine) step(ctx context.Context, stepID string) error {
	st, err := e.Store.GetStep(ctx, stepID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.State != store.StepRunning {
		return nil // cancelled: the task is being worked on again in a new round
	}
	d, err := e.Store.GetTaskDetail(ctx, st.TaskID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if d.Task.PlanRev != st.Rev || d.Task.State != store.TaskRunning {
		_, err := e.Store.FinishStep(ctx, st.ID, store.StepFailed, "", "タスクの状態が変わったため中止しました")
		return err
	}
	steps, err := e.Store.ListSteps(ctx, st.TaskID)
	if err != nil {
		return err
	}
	byID := map[string]store.Step{}
	for _, s := range steps {
		byID[s.ID] = s
	}
	inputs := []stepResult{}
	for _, dep := range st.Depends {
		if s, ok := byID[dep.Step]; ok {
			inputs = append(inputs, stepResult{s.Title, s.State, s.Result, s.Error})
		}
	}

	if st.Kind == store.StepFinal {
		// Every part is over: take the finished work in, so that the human does not have to. A command run
		// after the merge (a build, say) takes its time, and this step must not be picked up twice meanwhile.
		if err := e.Store.ExtendStepJob(ctx, st.ID, e.Now().Add(opTimeout+5*time.Minute)); err != nil {
			return err
		}
		landed, checkFail, err := e.landFinished(ctx, st.TaskID, steps)
		if err != nil {
			return err
		}
		if landed != "" {
			// Work that failed its check before merging is to be set right and done again, like a failed part.
			state, why := store.StepDone, ""
			if checkFail {
				state, why = store.StepFailed, checkFailed
			}
			inputs = append(inputs, stepResult{"変更のマージ（Kanbo が行った結果）", state, landed, why})
		}
		out, err := e.answer(ctx, d, inputs)
		if err != nil {
			return err
		}
		// A part that failed (a commit refused, say) is something to set right and do again, whatever the
		// secretary called it: the human must not be left with only a button that closes the task.
		if partFailed(inputs) {
			out.ActionKind = store.ActionRetry
		}
		basedOn, err := e.Store.RoundSources(ctx, st.TaskID)
		if err != nil {
			return err
		}
		return e.saveAnswer(ctx, st.TaskID, st.ID, out, basedOn, mayRemember(d))
	}

	type msg struct {
		Who  string `json:"who"`
		Text string `json:"text"`
	}
	in := struct {
		Today          string        `json:"today"`
		CanSearch      bool          `json:"can_search"`
		CanRunCommands bool          `json:"can_run_commands"`
		TaskTitle      string        `json:"task_title"`
		Sources        []sourceInput `json:"sources"`
		Conversation   []msg         `json:"conversation"`
		Step           struct {
			Title        string `json:"title"`
			Instructions string `json:"instructions"`
		} `json:"step"`
		Inputs []stepResult `json:"inputs"`
	}{Today: e.today(), TaskTitle: d.Task.Title, Sources: []sourceInput{}, Conversation: []msg{}, Inputs: inputs}
	in.Step.Title, in.Step.Instructions = st.Title, st.Instructions
	for _, s := range d.Sources {
		in.Sources = append(in.Sources, sourceInput{s.Channel, s.Sender, s.Body, len(s.Images)})
	}
	for _, m := range d.Messages {
		in.Conversation = append(in.Conversation, msg{m.Who, m.Text})
	}
	// A coding step that can really run does so in its environment, once the human allowed it (or the
	// environment is set to run without asking). Otherwise it is answered in writing, saying why.
	notRun := ""
	// A step that works in an environment without a repository: Kanbo looks at the environment itself, or
	// the agent runs commands there once the human allowed it. Where it may not, it is answered in writing.
	switch st.Action {
	case store.ActionCheck:
		return e.checkStep(ctx, st)
	case store.ActionConfig:
		return e.configStep(ctx, st, d.Sources)
	case store.ActionHost:
		t, why := e.hostTarget(ctx, st)
		if why == "" {
			if needsApproval(t.env, st, d.Sources) {
				return e.Store.HoldStep(ctx, st.ID)
			}
			return e.runHost(ctx, st, t, in)
		}
		notRun = "\n\n（コマンドは実行していません。文章での案です。理由：" + why + "）"
	}
	if (st.Action == "" || st.Action == store.ActionResolve) && st.Category == store.CategoryCoding && st.Repo != "" {
		t, why := e.target(ctx, st.Repo, st.EnvID, st.Agent)
		if why == "" {
			// Settling a conflict is something the human asked for on the screen: it does not wait again.
			if st.Action != store.ActionResolve && needsApproval(t.env, st, d.Sources) {
				return e.Store.HoldStep(ctx, st.ID)
			}
			in.CanRunCommands = t.env.AllowShell
			// Like a run without asking, commands go through unasked only for the user's own requests.
			return e.run(ctx, st, t, in, t.env.AutoOps && selfEntered(d.Sources))
		}
		notRun = "\n\n（ファイルは変更していません。文章での案です。理由：" + why + "）"
	}
	agent, canSearch := e.workAgent(ctx, d)
	in.CanSearch = canSearch
	var out struct {
		Result        string `json:"result"`
		Succeeded     bool   `json:"succeeded"`
		FailureReason string `json:"failure_reason"`
	}
	if err := e.call(ctx, "step", "", st.TaskID, agent, partPrompt, partSchema, in, &out, canSearch); err != nil {
		return err
	}
	out.Result = strings.TrimSpace(out.Result) + notRun
	state, reason := store.StepDone, ""
	if !out.Succeeded {
		state, reason = store.StepFailed, strings.TrimSpace(out.FailureReason)
		if reason == "" {
			reason = "このステップは目的を達成できませんでした"
		}
	}
	_, err = e.Store.FinishStep(ctx, st.ID, state, strings.TrimSpace(out.Result), reason)
	return err
}

// answer asks the model for the task's result. results are the outcomes of the plan's parts when this is the
// final step; nil means this is the root step, which may answer directly or return a plan instead.
func (e *Engine) answer(ctx context.Context, d store.TaskDetail, results []stepResult) (workAnswer, error) {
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
		MayPlan          bool          `json:"may_plan"`
		Due              string        `json:"due"`
		DueSetBy         string        `json:"due_set_by"`
		Title            string        `json:"title"`
		NeedsReply       bool          `json:"needs_reply"`
		Sources          []sourceInput `json:"sources"`
		Conversation     []msg         `json:"conversation"`
		PreviousResearch string        `json:"previous_research"`
		PreviousDraft    string        `json:"previous_draft"`
		PastTasks        []pastTask    `json:"past_tasks"`
		StepResults      []stepResult  `json:"step_results"`
		Workspaces       []workspace   `json:"workspaces"`
		Environments     []envIn       `json:"environments"`
		Projects         []projectIn   `json:"projects"`
		Memory           []memoryIn    `json:"memory"`
	}{Today: e.today(), MayPlan: results == nil, Due: d.Task.Due, DueSetBy: dueSetBy(d.Task),
		Title: d.Task.Title, NeedsReply: d.Task.NeedsReply, Sources: []sourceInput{}, Conversation: []msg{},
		PreviousResearch: d.Task.Research, PreviousDraft: d.Task.Draft, PastTasks: []pastTask{}, StepResults: []stepResult{}}
	if results != nil {
		in.StepResults = results
	}
	// The folders of the registered execution environments: how the model learns where repositories are.
	envs, _, err := e.Store.Routing(ctx)
	if err != nil {
		return workAnswer{}, err
	}
	in.Environments = e.environmentsIn(envs)
	projects, err := e.Store.ListProjects(ctx)
	if err != nil {
		return workAnswer{}, err
	}
	in.Projects = projectsIn(projects, envs)
	in.Workspaces = []workspace{}
	for _, env := range envs {
		for _, dir := range env.Workdirs {
			if env.Enabled {
				runs := e.Coder != nil && e.WorkRoot != ""
				in.Workspaces = append(in.Workspaces, workspace{dir, env.Name, runs})
			}
		}
	}
	var out workAnswer
	memories, err := e.Store.ListMemories(ctx, maxMemories)
	if err != nil {
		return out, err
	}
	in.Memory = []memoryIn{}
	for _, m := range memories {
		in.Memory = append(in.Memory, memoryIn{m.ID, m.Text, time.UnixMilli(m.UpdatedAt).Format(time.DateOnly)})
	}
	past, err := e.Store.RelatedDoneTasks(ctx, d.Task.ID, maxPastTasks)
	if err != nil {
		return out, err
	}
	for _, p := range past[:min(len(past), maxPastTasks)] {
		pt := pastTask{Title: p.Title, Messages: []sourceInput{}, Research: truncate(p.Research, maxPastText),
			ApprovedReply: truncate(p.Reply, maxPastText), FinishedOn: time.UnixMilli(p.DoneAt).Format(time.DateOnly)}
		for _, s := range p.Sources[:min(len(p.Sources), maxRelatedSources)] {
			pt.Messages = append(pt.Messages, sourceInput{s.Channel, s.Sender, truncate(s.Body, maxRelatedText), len(s.Images)})
		}
		in.PastTasks = append(in.PastTasks, pt)
	}
	for _, s := range d.Sources {
		in.Sources = append(in.Sources, sourceInput{s.Channel, s.Sender, s.Body, len(s.Images)})
	}
	for _, m := range d.Messages {
		in.Conversation = append(in.Conversation, msg{m.Who, m.Text})
	}
	agent, canSearch := e.workAgent(ctx, d)
	in.CanSearch = canSearch
	return out, e.call(ctx, "work", "", d.Task.ID, agent, workPrompt, workSchema, in, &out, canSearch)
}

// actionOf reads what the secretary says the human is asked to do: a known kind (anything else counts as
// not said), and its own buttons, trimmed, without repeats, and capped.
func actionOf(out workAnswer) (kind string, buttons []string) {
	switch k := strings.TrimSpace(out.ActionKind); k {
	case store.ActionRetry, store.ActionDo, store.ActionChoose, store.ActionAck:
		kind = k
	}
	for _, b := range out.ActionButtons {
		b = truncate(strings.TrimSpace(b), maxButtonRunes)
		if b != "" && !slices.Contains(buttons, b) && len(buttons) < maxActionButtons {
			buttons = append(buttons, b)
		}
	}
	return kind, buttons
}

// settleAction makes what the secretary said the human is asked to do agree with the rest of its answer,
// so that the screen never ends up without a button that fits:
//   - retry: work of the human's own remains (setting things right), and there is no reply to approve: the
//     work did not get through, and approving would close the task with it undone. What the draft said is
//     kept in the research when there is nothing else there.
//   - do: work of the human's own remains.
//   - ack: nothing remains, so no buttons either.
//   - choose without a question: the secretary's own buttons are the choices; with none, nothing was said.
func settleAction(res *store.WorkResult) {
	switch res.ActionKind {
	case store.ActionRetry:
		if res.Research == "" {
			res.Research = res.Draft
		}
		res.UserAction, res.Draft = true, ""
	case store.ActionDo:
		res.UserAction = true
	case store.ActionAck:
		res.UserAction, res.ActionButtons = false, nil
	case store.ActionChoose:
		if res.Question == "" && len(res.ActionButtons) == 0 {
			res.ActionKind = ""
		}
	}
}

// partFailed reports whether a part of the plan failed or was not run because one it needed failed.
func partFailed(results []stepResult) bool {
	for _, r := range results {
		if r.State == store.StepFailed || r.State == store.StepSkipped {
			return true
		}
	}
	return false
}

// memoryIn is a remembered fact as the model is shown it.
type memoryIn struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	NotedOn string `json:"noted_on"`
}

// mayRemember reports whether facts may be noted from this task: only when the user's own words are in it,
// as the request itself or as an answer. What only other people wrote is never turned into a memory.
func mayRemember(d store.TaskDetail) bool {
	if selfEntered(d.Sources) {
		return true
	}
	for _, m := range d.Messages {
		if m.Who == "human" {
			return true
		}
	}
	return false
}

// saveAnswer stores the model's result on the task and closes the step that produced it.
func (e *Engine) saveAnswer(ctx context.Context, taskID, stepID string, out workAnswer, basedOn []string, remember bool) error {
	res := store.WorkResult{Category: category(out.Category), Title: truncate(strings.TrimSpace(out.Title), 80),
		Summary: truncate(strings.TrimSpace(out.Summary), 200), Research: strings.TrimSpace(out.Research),
		Draft: strings.TrimSpace(out.DraftReply), Question: strings.TrimSpace(out.Question), UserAction: out.UserAction}
	for _, o := range out.Options {
		if o = strings.TrimSpace(o); o != "" && len(res.Options) < maxQuestionOptions {
			res.Options = append(res.Options, truncate(o, maxOptionRunes))
		}
	}
	res.ActionKind, res.ActionButtons = actionOf(out)
	settleAction(&res)
	// The model names dates; the margin before a hard deadline is arithmetic, so it is done here.
	// Anything that is not a real date is dropped rather than stored.
	reason := strings.TrimSpace(out.DueReason)
	if dl, err := time.Parse(time.DateOnly, strings.TrimSpace(out.Deadline)); err == nil {
		due, note := planDue(e.Now(), dl)
		res.Due, res.Deadline, res.DueReason = due.Format(time.DateOnly), dl.Format(time.DateOnly), strings.TrimSpace(reason+" "+note)
	} else if due := strings.TrimSpace(out.DueDate); validDate(due) {
		res.Due, res.DueReason = due, reason
	}
	note := res.Summary
	if res.Question != "" {
		note = "質問：" + res.Question
	}
	// The result is saved before the step is closed: if saving fails the job is retried, and the retry must
	// still find the step running.
	err := e.Store.SaveWorkResult(ctx, taskID, res, basedOn)
	if errors.Is(err, store.ErrNotFound) {
		return nil // merged into another task while this was running; that task is worked on again
	}
	if err != nil {
		return err
	}
	// What the secretary learned for later. A retry writes nothing twice: a known fact is skipped.
	if remember {
		var notes []store.MemoryNote
		for _, r := range out.Remember[:min(len(out.Remember), maxNewMemory)] {
			notes = append(notes, store.MemoryNote{Text: r.Text, Replaces: strings.TrimSpace(r.Replaces)})
		}
		if _, err := e.Store.Remember(ctx, taskID, notes); err != nil {
			return err
		}
	}
	_, err = e.Store.FinishStep(ctx, stepID, store.StepDone, note, "")
	return err
}
