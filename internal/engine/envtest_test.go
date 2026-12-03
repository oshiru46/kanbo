package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// probeCoder plays the agent in an environment test: it reads the file it is pointed at and, unless it is
// told to misbehave, writes the reply file.
type probeCoder struct {
	err      error
	noWrite  bool
	cannot   bool
	lastSpec string
}

func (p *probeCoder) CanCode(string) bool { return !p.cannot }

func (p *probeCoder) Code(_ context.Context, req llm.CodeRequest) (llm.Response, error) {
	p.lastSpec = req.Model
	if p.err != nil {
		return llm.Response{}, p.err
	}
	b, err := os.ReadFile(filepath.Join(req.Dir, "kanbo-test.txt"))
	if err != nil {
		return llm.Response{}, err
	}
	token := strings.TrimSpace(string(b))
	if !p.noWrite {
		if err := os.WriteFile(filepath.Join(req.Dir, "kanbo-reply.txt"), []byte(token), 0o644); err != nil {
			return llm.Response{}, err
		}
	}
	out, _ := json.Marshal(map[string]string{"token": token})
	return llm.Response{JSON: out}, nil
}

func checkOf(t *testing.T, checks []store.EnvCheck, prefix string) store.EnvCheck {
	t.Helper()
	for _, c := range checks {
		if strings.HasPrefix(c.Name, prefix) {
			return c
		}
	}
	t.Fatalf("no check %q in %+v", prefix, checks)
	return store.EnvCheck{}
}

func TestEnvironmentTest(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	loggedIn := []llm.Status{{ID: "claude", Installed: true, LoggedIn: true, Detail: "claude.ai", LoginCommand: "claude auth login"}}
	env := store.Environment{Kind: store.EnvLocal, Agent: "claude:sonnet", Workdirs: []string{filepath.Dir(repo)}}
	engine := func(c *probeCoder) *Engine {
		h := newHarness(t)
		h.eng.Coder, h.eng.WorkRoot = c, t.TempDir()
		return h.eng
	}

	t.Run("everything in place", func(t *testing.T) {
		coder := &probeCoder{}
		checks := engine(coder).TestEnvironment(ctx, env, loggedIn)
		for _, c := range checks {
			if c.Status != checkOK {
				t.Errorf("%s: %s %s", c.Name, c.Status, c.Detail)
			}
		}
		if coder.lastSpec != "claude:sonnet" {
			t.Errorf("agent was started as %q", coder.lastSpec)
		}
	})
	t.Run("not logged in: the agent is not started", func(t *testing.T) {
		coder := &probeCoder{}
		checks := engine(coder).TestEnvironment(ctx, env, []llm.Status{{ID: "claude", Installed: true, LoginCommand: "claude auth login"}})
		if c := checkOf(t, checks, "エージェント"); c.Status != checkFail || !strings.Contains(c.Detail, "claude auth login") {
			t.Errorf("agent check: %+v", c)
		}
		if c := checkOf(t, checks, "エージェントを動かす"); c.Status != checkSkip || coder.lastSpec != "" {
			t.Errorf("trial: %+v, started as %q", c, coder.lastSpec)
		}
	})
	t.Run("agent that cannot change files", func(t *testing.T) {
		checks := engine(&probeCoder{cannot: true}).TestEnvironment(ctx, env, loggedIn)
		if c := checkOf(t, checks, "エージェント"); c.Status != checkFail {
			t.Errorf("agent check: %+v", c)
		}
	})
	t.Run("folders", func(t *testing.T) {
		empty, gone := t.TempDir(), filepath.Join(t.TempDir(), "missing")
		e := env
		e.Workdirs = []string{gone, empty, " "}
		checks := engine(&probeCoder{}).TestEnvironment(ctx, e, loggedIn)
		if c := checkOf(t, checks, "作業してよいフォルダ "+gone); c.Status != checkFail {
			t.Errorf("missing folder: %+v", c)
		}
		if c := checkOf(t, checks, "作業してよいフォルダ "+empty); c.Status != checkWarn {
			t.Errorf("folder without repositories: %+v", c)
		}
		e.Workdirs = nil
		if c := checkOf(t, engine(&probeCoder{}).TestEnvironment(ctx, e, loggedIn), "作業してよいフォルダ"); c.Status != checkFail {
			t.Errorf("no folders: %+v", c)
		}
	})
	t.Run("the agent fails or does not write", func(t *testing.T) {
		checks := engine(&probeCoder{err: errors.New("model unavailable")}).TestEnvironment(ctx, env, loggedIn)
		if c := checkOf(t, checks, "エージェントを動かす"); c.Status != checkFail || !strings.Contains(c.Detail, "model unavailable") {
			t.Errorf("failed call: %+v", c)
		}
		checks = engine(&probeCoder{noWrite: true}).TestEnvironment(ctx, env, loggedIn)
		if c := checkOf(t, checks, "エージェントを動かす"); c.Status != checkFail || !strings.Contains(c.Detail, "書けていません") {
			t.Errorf("no file written: %+v", c)
		}
	})
	t.Run("remote is said to be unsupported, without starting the agent", func(t *testing.T) {
		coder := &probeCoder{}
		checks := engine(coder).TestEnvironment(ctx, store.Environment{Kind: store.EnvRemote, Target: "host"}, loggedIn)
		if len(checks) != 1 || checks[0].Status != checkFail || coder.lastSpec != "" {
			t.Errorf("remote: %+v, started as %q", checks, coder.lastSpec)
		}
	})
}

func TestHasDistro(t *testing.T) {
	found, all := hasDistro("Ubuntu-24.04\r\n\r\ndocker-desktop\r\n", "ubuntu-24.04")
	if !found || len(all) != 2 {
		t.Errorf("found=%v all=%q", found, all)
	}
	if found, _ := hasDistro("Ubuntu-24.04\r\n", "Debian"); found {
		t.Error("Debian is not installed")
	}
}
