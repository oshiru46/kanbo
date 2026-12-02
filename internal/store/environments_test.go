package store

import (
	"context"
	"errors"
	"testing"
)

func TestEnvironmentsAndRules(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()

	// The default environment is registered once; removing it later is respected.
	if created, err := st.EnsureDefaultEnvironment(ctx, "このPC", "claude:sonnet"); err != nil || !created {
		t.Fatalf("first start: %v %v", created, err)
	}
	if created, err := st.EnsureDefaultEnvironment(ctx, "このPC", "claude:sonnet"); err != nil || created {
		t.Fatalf("second start must not register again: %v %v", created, err)
	}
	envs, _, _ := st.Routing(ctx)
	if len(envs) != 1 || !envs[0].Default || !envs[0].Auto || !envs[0].Enabled || envs[0].Kind != EnvLocal {
		t.Fatalf("default environment: %+v", envs)
	}
	local := envs[0]

	for name, bad := range map[string]Environment{
		"no name":       {Kind: EnvLocal, MaxParallel: 1},
		"unknown kind":  {Name: "x", Kind: "cloud", MaxParallel: 1},
		"wsl no distro": {Name: "x", Kind: EnvWSL, MaxParallel: 1},
		"no parallel":   {Name: "x", Kind: EnvLocal},
	} {
		if _, err := st.SaveEnvironment(ctx, bad); !errors.Is(err, ErrBadInput) {
			t.Errorf("%s: %v, want ErrBadInput", name, err)
		}
	}
	wsl, err := st.SaveEnvironment(ctx, Environment{Name: " WSL Ubuntu ", Kind: EnvWSL, Target: "Ubuntu", Agent: "codex",
		Workdirs: []string{" /home/me/src ", ""}, MaxParallel: 2, Enabled: true, Default: true})
	if err != nil {
		t.Fatal(err)
	}
	if wsl.Name != "WSL Ubuntu" || len(wsl.Workdirs) != 1 || wsl.Workdirs[0] != "/home/me/src" || !wsl.Default {
		t.Fatalf("saved: %+v", wsl)
	}
	// Only one default at a time.
	envs, _, _ = st.Routing(ctx)
	if envs[0].Default || !envs[1].Default {
		t.Fatalf("defaults: %+v", envs)
	}

	if _, err := st.SaveRule(ctx, Rule{Name: "x", EnvID: "env_nope", Enabled: true}); !errors.Is(err, ErrBadInput) {
		t.Errorf("rule for an unknown environment: %v", err)
	}
	mk := func(r Rule) Rule {
		t.Helper()
		r.Enabled = true
		out, err := st.SaveRule(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	byPath := mk(Rule{Name: "Windowsのリポジトリ", PathPrefix: `D:\workspace`, EnvID: local.ID})
	byWord := mk(Rule{Name: "Linux向け", Keywords: "docker, systemd", EnvID: wsl.ID, Agent: "claude:opus"})
	_, rules, _ := st.Routing(ctx)
	if len(rules) != 2 || rules[0].ID != byPath.ID || rules[1].Position != 2 {
		t.Fatalf("rules: %+v", rules)
	}

	route := func(text, repo string) Route {
		t.Helper()
		envs, rules, err := st.Routing(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return PickRoute(envs, rules, text, repo)
	}
	// Path match: case and slash direction do not matter, but a folder that merely shares a prefix does not match.
	if r := route("バグを直す", "d:/Workspace/kanbo/"); r.EnvID != local.ID || r.Agent != "claude:sonnet" || r.Note != "ルール「Windowsのリポジトリ」に一致" {
		t.Errorf("by path: %+v", r)
	}
	if r := route("バグを直す", `D:\workspace2\other`); r.EnvID != wsl.ID || r.Note != "一致するルールがないため既定の環境" {
		t.Errorf("sibling folder must fall to the default: %+v", r)
	}
	// Keyword match, with the rule's agent override.
	if r := route("Dockerfile を直す", ""); r.EnvID != wsl.ID || r.Agent != "claude:opus" {
		t.Errorf("by keyword: %+v", r)
	}
	// The first matching rule wins; moving a rule changes the outcome.
	if r := route("docker の設定", `D:\workspace\kanbo`); r.EnvID != local.ID {
		t.Errorf("first rule wins: %+v", r)
	}
	if err := st.MoveRule(ctx, byWord.ID, true); err != nil {
		t.Fatal(err)
	}
	if r := route("docker の設定", `D:\workspace\kanbo`); r.EnvID != wsl.ID {
		t.Errorf("after moving the keyword rule up: %+v", r)
	}
	// A disabled environment is skipped, by rules and as the default.
	wsl.Enabled = false
	if _, err := st.SaveEnvironment(ctx, wsl); err != nil {
		t.Fatal(err)
	}
	if r := route("docker の設定", `D:\workspace\kanbo`); r.EnvID != local.ID {
		t.Errorf("disabled environment chosen: %+v", r)
	}
	if r := route("何か", ""); r.EnvID != "" || r.Note != "一致するルールも既定の環境もありません" {
		t.Errorf("nothing fits: %+v", r)
	}

	// An environment that rules point to cannot be removed; without rules it can, and the default does not come back.
	if err := st.DeleteEnvironment(ctx, local.ID); !errors.Is(err, ErrBadState) {
		t.Errorf("delete while in use: %v", err)
	}
	if err := st.DeleteRule(ctx, byPath.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteEnvironment(ctx, local.ID); err != nil {
		t.Fatal(err)
	}
	if created, _ := st.EnsureDefaultEnvironment(ctx, "このPC", "claude:sonnet"); created {
		t.Error("the removed default environment came back")
	}
	if err := st.DeleteEnvironment(ctx, "env_nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete unknown: %v", err)
	}
}
