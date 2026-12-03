package engine

import (
	"context"
	_ "embed"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// Work in an environment that is not about a repository. The secretary cannot run anything itself, but it
// can ask Kanbo for two things by naming an environment: to look whether the environment is fit to run
// steps (the same checks as the "テスト" button), and to have an agent run commands there (installing a
// tool, looking at how the machine is set up). The second is an option of the environment, off by default,
// and waits for the human like a coding run does.

//go:embed prompts/host.md
var hostPrompt string

// envIn is an execution environment as the secretary is shown it.
type envIn struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// CanRunCommands says that a step may run commands there without a repository.
	CanRunCommands bool `json:"can_run_commands"`
	// Settings are the settings the secretary may propose to change.
	Settings envSettings `json:"settings"`
}

func (e *Engine) hostWorks(env store.Environment) bool {
	return e.Coder != nil && env.Enabled && env.Kind != store.EnvRemote && env.HostWork
}

// environmentsIn lists the enabled environments for the secretary.
func (e *Engine) environmentsIn(envs []store.Environment) []envIn {
	out := []envIn{}
	for _, env := range envs {
		if env.Enabled {
			out = append(out, envIn{env.Name, env.Kind, e.hostWorks(env), settingsOf(env)})
		}
	}
	return out
}

// envAction reads what the secretary asked for in an environment; anything unknown is nothing.
func envAction(asked string) string {
	switch strings.TrimSpace(asked) {
	case "check":
		return store.ActionCheck
	case "run":
		return store.ActionHost
	case "configure":
		return store.ActionConfig
	}
	return ""
}

// envRoute finds the enabled environment the secretary named. Without a name it is the default one. When
// there is none, the route has no environment and its note says why.
func envRoute(envs []store.Environment, name string) store.Route {
	name = strings.TrimSpace(name)
	for _, env := range envs {
		switch {
		case !env.Enabled:
		case name != "" && strings.EqualFold(env.Name, name):
			return store.Route{EnvID: env.ID, Note: "依頼の内容から秘書が選んだ環境"}
		case name == "" && env.Default:
			return store.Route{EnvID: env.ID, Note: "環境の指定がないため既定の環境"}
		}
	}
	if name == "" {
		return store.Route{Note: "どの実行環境のことか分かりません"}
	}
	return store.Route{Note: "実行環境「" + name + "」が見つかりません"}
}

// routeAction sends a part that works in an environment to the environment named for it.
func routeAction(part *store.PlanPart, envs []store.Environment, name string) {
	part.Route = envRoute(envs, name)
	// Two steps changing the same machine at once get in each other's way (a package manager's lock, say).
	if part.Action == store.ActionHost && part.Resource == "" && part.Route.EnvID != "" {
		part.Resource = "env:" + part.Route.EnvID
	}
	if part.Action == store.ActionConfig {
		// What the human reads before allowing it: each setting as it is and as it would be.
		for _, env := range envs {
			if env.ID == part.Route.EnvID {
				part.Instructions = describeChange(env, part.Change)
			}
		}
	}
}

// envPart turns a task that was answered without a plan into a plan of one part, when the secretary asked
// for work in an environment that Kanbo can really do: what it wrote becomes the part's brief.
func (e *Engine) envPart(envs []store.Environment, out workAnswer) (store.PlanPart, bool) {
	action := envAction(out.EnvAction)
	if action == "" || strings.TrimSpace(out.Question) != "" {
		return store.PlanPart{}, false
	}
	part := store.PlanPart{Key: "env", Title: truncate(strings.TrimSpace(out.Title), 60), Category: category(out.Category), Action: action,
		Instructions: strings.TrimSpace(out.Summary + "\n\n" + out.Research)}
	if action == store.ActionConfig {
		if part.Change = settingsChange(out.Settings); part.Change == "" {
			return store.PlanPart{}, false
		}
	}
	routeAction(&part, envs, out.Environment)
	if part.Route.EnvID == "" {
		return store.PlanPart{}, false // the answer stands as it is, in writing
	}
	if action == store.ActionHost {
		// Where commands may not be run, a step would only repeat in writing what the answer already says.
		for _, env := range envs {
			if env.ID == part.Route.EnvID && !e.hostWorks(env) {
				return store.PlanPart{}, false
			}
		}
	}
	return part, true
}

// logger returns how a step's run is told to the human following it.
func (e *Engine) logger(stepID string) func(string) {
	return func(line string) {
		if err := e.Store.AppendStepLog(context.Background(), stepID, line); err != nil {
			slog.Warn("step log", "err", err)
		}
		e.OnChange()
	}
}

var checkMarks = map[string]string{checkOK: "OK", checkWarn: "注意", checkFail: "NG", checkSkip: "未実施"}

// checkStep looks whether the step's environment is fit to run steps, the way the "テスト" button does,
// and makes what it found the step's result. Nothing is changed there, so it does not wait for the human.
func (e *Engine) checkStep(ctx context.Context, st store.Step) error {
	bg := context.WithoutCancel(ctx)
	env, err := e.Store.GetEnvironment(ctx, st.EnvID)
	if err != nil {
		why := st.EnvNote
		if st.EnvID != "" || why == "" {
			why = "確かめる実行環境が見つかりません"
		}
		_, err := e.Store.FinishStep(bg, st.ID, store.StepFailed, "", why)
		return err
	}
	// The last check starts the agent once, which can take minutes.
	if err := e.Store.ExtendStepJob(ctx, st.ID, e.Now().Add(6*time.Minute)); err != nil {
		return err
	}
	say := e.logger(st.ID)
	say("実行環境「" + env.Name + "」を確かめます")
	var agents []llm.Status
	if e.Agents != nil {
		agents = e.Agents(ctx)
	}
	checks := e.TestEnvironment(ctx, env, agents)
	if ctx.Err() != nil {
		return ctx.Err() // shutting down: the checks were cut short and are made again next time
	}
	failed := false
	lines := []string{"Kanbo が実行環境「" + env.Name + "」を実際に確かめた結果です。"}
	for _, c := range checks {
		line := "- [" + checkMarks[c.Status] + "] " + c.Name + "：" + c.Detail
		say(line)
		lines, failed = append(lines, line), failed || c.Status == checkFail
	}
	state, reason := store.StepDone, ""
	if failed {
		state, reason = store.StepFailed, "実行環境「"+env.Name+"」に、直すところが見つかりました"
		lines = append(lines, "NG の項目を直すまで、この環境ではコーディングのステップを実行できません。")
	} else {
		lines = append(lines, "この環境でコーディングのステップを実行できます。")
	}
	_, err = e.Store.FinishStep(bg, st.ID, state, strings.Join(lines, "\n"), reason)
	return err
}

// hostTarget decides whether a step may really run commands in its environment. When it may not, why says
// what is missing and the step is answered in writing instead.
func (e *Engine) hostTarget(ctx context.Context, st store.Step) (t runTarget, why string) {
	switch {
	case e.Coder == nil:
		return t, "この Kanbo では実行が有効になっていません"
	case st.EnvID == "":
		if st.EnvNote != "" {
			return t, st.EnvNote
		}
		return t, "実行環境が決まっていません"
	}
	env, err := e.Store.GetEnvironment(ctx, st.EnvID)
	switch {
	case err != nil:
		return t, "実行環境が見つかりません"
	case !env.Enabled:
		return t, "実行環境「" + env.Name + "」は無効になっています"
	case env.Kind == store.EnvRemote:
		return t, "実行環境「" + env.Name + "」（リモート）での実行にはまだ対応していません"
	case !env.HostWork:
		return t, "実行環境「" + env.Name + "」は、リポジトリのない作業を実行する設定になっていません（実行環境の設定でオンにできます）"
	}
	agent := st.Agent
	if agent == "" {
		agent = env.Agent
	}
	if agent == "" {
		agent = e.agent(ctx, store.SettingWorkAgent, e.WorkModel)
	}
	if !e.Coder.CanCode(agent) {
		return t, "エージェント「" + agent + "」はコマンドの実行にまだ対応していません（対応しているのは Claude です）"
	}
	return runTarget{env: env, h: hostOf(env), agent: agent}, ""
}

// runHost lets the agent do the step by running commands in the environment, from an empty folder that is
// removed afterwards, and records the outcome on the step. Only a failed agent call is returned as an
// error, so that the job is retried.
func (e *Engine) runHost(ctx context.Context, st store.Step, t runTarget, input any) error {
	bg := context.WithoutCancel(ctx)
	if err := e.Store.ExtendStepJob(ctx, st.ID, e.Now().Add(e.CodeTimeout+2*time.Minute)); err != nil {
		return err
	}
	b, err := json.Marshal(input)
	if err != nil {
		return err
	}
	in := map[string]any{}
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	in["environment"] = map[string]string{"name": t.env.Name, "kind": t.env.Kind, "command_shell": t.h.agentShell()}
	delete(in, "can_search")
	delete(in, "can_run_commands")

	say := e.logger(st.ID)
	say("実行環境「" + t.env.Name + "」で作業を始めます")
	dir, remove, err := t.h.tempDir(ctx, "kanbo-work-")
	if err != nil {
		_, err := e.Store.FinishStep(bg, st.ID, store.StepFailed, "", "作業用のフォルダを用意できませんでした（"+err.Error()+"）")
		return err
	}
	defer remove()
	var out struct {
		Result        string `json:"result"`
		Succeeded     bool   `json:"succeeded"`
		FailureReason string `json:"failure_reason"`
	}
	err = e.traced(ctx, "host", "", st.TaskID, t.agent, in, &out, e.CodeTimeout, func(ctx context.Context, in string) (llm.Response, error) {
		return e.Coder.Code(ctx, llm.CodeRequest{Request: llm.Request{System: hostPrompt, Input: in, Schema: partSchema, Model: t.agent},
			Dir: dir, Distro: t.h.distro, AllowShell: true, Progress: say})
	})
	if err != nil {
		return err
	}
	say("エージェントの作業が終わりました")
	state, reason := store.StepDone, ""
	if !out.Succeeded {
		state, reason = store.StepFailed, strings.TrimSpace(out.FailureReason)
		if reason == "" {
			reason = "このステップは目的を達成できませんでした"
		}
	}
	_, err = e.Store.FinishStep(bg, st.ID, state, strings.TrimSpace(out.Result)+"\n\n（実行環境「"+t.env.Name+"」でコマンドを実際に実行した結果です。）", reason)
	return err
}
