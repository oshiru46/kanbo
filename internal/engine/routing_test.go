package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"kanbo/internal/store"
)

// Coding steps are routed to an execution environment when the plan is made, and steps in the same repository
// get that repository as an exclusive resource without the plan having to say so.
func TestCodingStepsAreRouted(t *testing.T) {
	coding := func(key, title, repo string) m {
		p := planPart(key, title, "")
		p["category"], p["repo"] = "coding", repo
		return p
	}
	research := planPart("r", "仕様を調べる", "")
	research["repo"] = `D:\workspace\kanbo` // not a coding step: the repository is ignored
	h := newHarness(t, triageTask("通知の改善"),
		m{"category": "coding", "plan": []m{coding("a", "通知の文面を直す", `D:\workspace\kanbo`), coding("b", "通知のテストを足す", `D:\workspace\kanbo\`),
			coding("c", "Dockerfile を直す", ""), research}},
		partReply("a", true), partReply("b", true), partReply("c", true), partReply("r", true), workOut("まとめ", "", ""))
	ctx := context.Background()
	local, err := h.st.SaveEnvironment(ctx, store.Environment{Name: "このPC", Kind: store.EnvLocal, Agent: "claude:sonnet",
		Workdirs: []string{`D:\workspace`}, MaxParallel: 1, Enabled: true, Default: true})
	if err != nil {
		t.Fatal(err)
	}
	wsl, err := h.st.SaveEnvironment(ctx, store.Environment{Name: "WSL", Kind: store.EnvWSL, Target: "Ubuntu", MaxParallel: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.SaveRule(ctx, store.Rule{Name: "Linux向け", Keywords: "docker", EnvID: wsl.ID, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	h.add("通知まわりを直してください")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 6 {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	a, b, c, r := steps[1], steps[2], steps[3], steps[4]
	if a.EnvID != local.ID || a.EnvNote != "一致するルールがないため既定の環境" || a.Repo != `D:\workspace\kanbo` {
		t.Errorf("a: %+v", a)
	}
	if a.Resource != "repo:d:/workspace/kanbo" || b.Resource != a.Resource {
		t.Errorf("same repository, same resource: %q %q", a.Resource, b.Resource)
	}
	if c.EnvID != wsl.ID || c.EnvNote != "ルール「Linux向け」に一致" || c.Resource != "" {
		t.Errorf("c: %+v", c)
	}
	if r.EnvID != "" || r.Repo != "" || r.Resource != "" {
		t.Errorf("a research step is not routed: %+v", r)
	}
	// The model was told which folders exist.
	var in struct {
		Workspaces []struct{ Path, Environment string } `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(h.llm.calls[1].Input), &in); err != nil || len(in.Workspaces) != 1 || in.Workspaces[0].Path != `D:\workspace` {
		t.Fatalf("workspaces: %+v %v", in.Workspaces, err)
	}

	// The human overrides the routing; it is recorded as a decision.
	if err := h.st.SetStepEnvironment(ctx, a.ID, wsl.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.st.SetStepEnvironment(ctx, a.ID, "env_nope"); !errors.Is(err, store.ErrBadInput) {
		t.Errorf("unknown environment: %v", err)
	}
	got, _ := h.st.GetStep(ctx, a.ID)
	if got.EnvID != wsl.ID || got.EnvNote != "人間が指定" {
		t.Errorf("after override: %+v", got)
	}
	overrides := 0
	for _, tr := range h.detail(h.onlyTask().ID).Traces {
		if tr.Kind == "human_override" {
			overrides++
		}
	}
	if overrides != 1 {
		t.Errorf("override traces: %d", overrides)
	}
}

// A coding task answered in one step is routed as well.
func TestDirectCodingAnswerIsRouted(t *testing.T) {
	out := workOut("変更案", "", "")
	out["category"], out["repo"] = "coding", `D:\workspace\kanbo`
	h := newHarness(t, triageTask("typoを直す"), out)
	env, err := h.st.SaveEnvironment(context.Background(), store.Environment{Name: "このPC", Kind: store.EnvLocal, MaxParallel: 1, Enabled: true, Default: true})
	if err != nil {
		t.Fatal(err)
	}
	h.add("READMEのtypoを直して")
	h.drain()
	if s := h.steps()[0]; s.EnvID != env.ID || s.Repo != `D:\workspace\kanbo` || s.Category != "coding" {
		t.Fatalf("step: %+v", s)
	}
}
