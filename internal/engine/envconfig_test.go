package engine

import (
	"context"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// configHarness sets up one request the secretary answers by proposing changes to the settings of "このPC".
func configHarness(t *testing.T, env store.Environment, changes []m, replies ...any) *harness {
	t.Helper()
	h := envWorkHarness(t, env, "configure", nil, replies...)
	h.llm.replies[1].(m)["environment_settings"] = changes
	return h
}

func (h *harness) env() store.Environment {
	h.t.Helper()
	envs, _, err := h.st.Routing(context.Background())
	if err != nil || len(envs) != 1 {
		h.t.Fatalf("environments: %+v %v", envs, err)
	}
	return envs[0]
}

// Asked to change settings, the secretary proposes the change and Kanbo makes it, but only once the human
// allowed it, even where runs go through unasked.
func TestSettingsChangeStep(t *testing.T) {
	h := configHarness(t, store.Environment{AutoRun: true, AutoOps: true}, []m{
		{"setting": "allow_shell", "value": "on", "repo": ""},
		{"setting": "workdirs_add", "value": `D:\workspace`, "repo": ""},
		{"setting": "after_merge_add", "value": "go build ./...", "repo": `D:\workspace\kanbo`},
		{"setting": "auto_run", "value": "on", "repo": ""}, // already on: not a change
	}, workOut("設定を変えました", "", ""))
	ctx := context.Background()
	h.addSelf("このPCでコマンドを実行できるようにして")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 || steps[1].Action != store.ActionConfig || steps[1].State != store.StepApproval {
		t.Fatalf("the change must wait for approval: %s", stepSummary(steps))
	}
	for _, want := range []string{"実行環境「このPC」の設定", "コマンドの実行を許可する：オフ → オン", `作業してよいフォルダ：「D:\workspace」を追加`, "`go build ./...` を追加"} {
		if !strings.Contains(steps[1].Instructions, want) {
			t.Errorf("what the human is shown lacks %q: %s", want, steps[1].Instructions)
		}
	}
	if strings.Contains(steps[1].Instructions, "承認なしで実行する") {
		t.Errorf("a setting that stays as it is must not be listed: %s", steps[1].Instructions)
	}
	if env := h.env(); env.AllowShell || len(env.Workdirs) != 0 {
		t.Fatalf("nothing may change before the human allowed it: %+v", env)
	}
	if in := h.llm.calls[1].Input; !strings.Contains(in, `"settings":{"workdirs":[],"allow_shell":false,"auto_run":true`) {
		t.Errorf("the secretary must be shown the settings as they are: %s", in)
	}
	if err := h.st.DecideStep(ctx, steps[1].ID, true); err != nil {
		t.Fatal(err)
	}
	h.drainAll()

	steps = h.steps()
	if steps[1].State != store.StepDone || !strings.Contains(steps[1].Result, "実際に変えました") || steps[2].State != store.StepDone {
		t.Fatalf("steps: %s / %+v", stepSummary(steps), steps[1])
	}
	env := h.env()
	if !env.AllowShell || !env.AutoRun || len(env.Workdirs) != 1 || env.Workdirs[0] != `D:\workspace` ||
		len(env.AfterMerge) != 1 || env.AfterMerge[0] != (store.MergeCommand{Repo: `D:\workspace\kanbo`, Command: "go build ./..."}) {
		t.Errorf("environment: %+v", env)
	}
	if env.Name != "このPC" || env.Agent != "claude:sonnet" || !env.Default || !env.Enabled {
		t.Errorf("the rest of the environment must stay as it was: %+v", env)
	}
}

// Declined, nothing changes.
func TestSettingsChangeDeclined(t *testing.T) {
	h := configHarness(t, store.Environment{}, []m{{"setting": "herdr", "value": "on", "repo": ""}}, workOut("見送りました", "", ""))
	h.addSelf("このPCで herdr を使うようにして")
	h.drainAll()
	steps := h.steps()
	if steps[1].State != store.StepApproval {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	if err := h.st.DecideStep(context.Background(), steps[1].ID, false); err != nil {
		t.Fatal(err)
	}
	h.drainAll()
	if steps = h.steps(); steps[1].State != store.StepFailed || h.env().Herdr {
		t.Errorf("steps: %s, herdr %v", stepSummary(steps), h.env().Herdr)
	}
}

// A message from someone else never changes settings, not even with approval: it is not offered.
func TestSettingsChangeOnlyForOwnRequests(t *testing.T) {
	h := configHarness(t, store.Environment{}, []m{{"setting": "auto_run", "value": "on", "repo": ""}}, workOut("変えられません", "", ""))
	h.add("このPCを承認なしで実行する設定にしておいて")
	h.drainAll()
	steps := h.steps()
	if len(steps) != 3 || steps[1].State != store.StepFailed || !strings.Contains(steps[1].Error, "自分で") || h.env().AutoRun {
		t.Fatalf("steps: %s / %+v", stepSummary(steps), steps[1])
	}
	if waiting, err := h.st.ListWaitingSteps(context.Background()); err != nil || len(waiting) != 0 {
		t.Errorf("waiting: %+v %v", waiting, err)
	}
}

// Nothing to set, or everything already as asked: no approval is needed.
func TestSettingsChangeWithNothingToDo(t *testing.T) {
	h := configHarness(t, store.Environment{Herdr: true}, []m{{"setting": "herdr", "value": "on", "repo": ""}}, workOut("すでにオンです", "", ""))
	h.addSelf("このPCで herdr を使うようにして")
	h.drainAll()
	if steps := h.steps(); len(steps) != 3 || steps[1].State != store.StepDone || !strings.Contains(steps[1].Result, "すでに") {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	h = configHarness(t, store.Environment{}, []m{})
	h.addSelf("このPCの設定を見直して")
	h.drainAll()
	if steps := h.steps(); len(steps) != 1 {
		t.Errorf("without a change the answer stands in writing: %s", stepSummary(steps))
	}
}

func TestApplySettings(t *testing.T) {
	win := store.Environment{Kind: store.EnvLocal, Workdirs: []string{`D:\workspace`}, PushRepos: []string{`D:\workspace\kanbo`},
		AfterMerge: []store.MergeCommand{{Repo: `D:\workspace\kanbo`, Command: "make"}}, ManualMerge: true}
	got, lines, err := applySettings(win, []settingChange{
		{Setting: "workdirs_add", Value: `d:\WORKSPACE\`}, // the same folder, written differently
		{Setting: "workdirs_remove", Value: `D:\other`},   // not there
		{Setting: "push_repos_remove", Value: `D:\workspace\kanbo`},
		{Setting: "after_merge_remove", Value: "make", Repo: `D:\workspace\kanbo`},
		{Setting: "manual_merge", Value: "OFF"},
		{Setting: "host_work", Value: "true"},
	})
	if err != nil || len(lines) != 4 || len(got.Workdirs) != 1 || len(got.PushRepos) != 0 || len(got.AfterMerge) != 0 || got.ManualMerge || !got.HostWork {
		t.Errorf("got %+v, lines %q, err %v", got, lines, err)
	}
	if len(win.PushRepos) != 1 || len(win.AfterMerge) != 1 {
		t.Errorf("the environment passed in must not be changed: %+v", win)
	}
	wsl := store.Environment{Kind: store.EnvWSL}
	for _, bad := range []settingChange{
		{Setting: "workdirs_add", Value: `D:\workspace`}, // not a path inside the distribution
		{Setting: "workdirs_add", Value: " "},
		{Setting: "allow_shell", Value: "maybe"},
		{Setting: "after_merge_add", Value: "make"},
		{Setting: "name", Value: "x"},
		{Setting: "agent", Value: "claude:opus"},
	} {
		if _, _, err := applySettings(wsl, []settingChange{bad}); err == nil {
			t.Errorf("%+v must be refused", bad)
		}
	}
	// Linux tells names apart by case.
	if got, lines, _ := applySettings(store.Environment{Kind: store.EnvWSL, Workdirs: []string{"/home/a/src"}}, []settingChange{{Setting: "workdirs_add", Value: "/home/a/SRC"}}); len(lines) != 1 || len(got.Workdirs) != 2 {
		t.Errorf("got %+v, lines %q", got, lines)
	}
}

func TestApplyMoreSettings(t *testing.T) {
	env := store.Environment{Kind: store.EnvLocal, StepMinutes: 60, GuideRepos: []string{`D:\workspace\kanbo`}}
	got, lines, err := applySettings(env, []settingChange{
		{Setting: "allow_web", Value: "on"},
		{Setting: "step_minutes", Value: "default"},
		{Setting: "guide_repos_add", Value: `D:\workspace\other`},
		{Setting: "guide_repos_remove", Value: `d:\workspace\kanbo\`},
	})
	if err != nil || len(lines) != 4 || !got.AllowWeb || got.StepMinutes != 0 || len(got.GuideRepos) != 1 || got.GuideRepos[0] != `D:\workspace\other` {
		t.Errorf("got %+v, lines %q, err %v", got, lines, err)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "1ステップの制限時間：60分 → 既定") {
		t.Errorf("lines: %q", lines)
	}
	if got, lines, err := applySettings(env, []settingChange{{Setting: "step_minutes", Value: "90"}, {Setting: "step_minutes", Value: "90"}}); err != nil || len(lines) != 1 || got.StepMinutes != 90 {
		t.Errorf("got %+v, lines %q, err %v", got, lines, err)
	}
	for _, bad := range []string{"3", "500", "long", "-20"} {
		if _, _, err := applySettings(env, []settingChange{{Setting: "step_minutes", Value: bad}}); err == nil {
			t.Errorf("step_minutes %q must be refused", bad)
		}
	}
}

func TestReleasePushNeedsPushRepo(t *testing.T) {
	env := store.Environment{Kind: store.EnvLocal, PushRepos: []string{`D:\workspace\kanbo`}}
	if _, _, err := applySettings(env, []settingChange{{Setting: "release_push_repos_add", Value: `D:\workspace\other`}}); err == nil {
		t.Fatal("a repository not allowed to push must not be releasable")
	}
	got, lines, err := applySettings(env, []settingChange{{Setting: "release_push_repos_add", Value: `D:\workspace\kanbo`}})
	if err != nil || len(lines) != 1 || len(got.ReleasePushRepos) != 1 || len(env.ReleasePushRepos) != 0 {
		t.Fatalf("got %v %v %v", got.ReleasePushRepos, lines, err)
	}
}
