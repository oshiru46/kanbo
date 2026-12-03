package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kanbo/internal/store"
)

// started sets up a coding step in an environment that runs without asking, and runs it as far as it goes.
func started(t *testing.T, env store.Environment, setup func(h *harness, coder *fakeCoder, repo string)) (*harness, *fakeCoder, string) {
	t.Helper()
	repo := newRepo(t)
	env.Workdirs, env.AutoRun = []string{filepath.Dir(repo)}, true
	h, coder, _ := codingHarness(t, repo, env, workOut("メモを足しました", "", ""))
	h.eng.ShotsDir = filepath.Join(t.TempDir(), "shots")
	if setup != nil {
		setup(h, coder, repo)
	}
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()
	return h, coder, repo
}

// A step that cannot decide something stops with a question, and goes on with the human's answer.
func TestStepStopsWithAQuestion(t *testing.T) {
	ctx := context.Background()
	var notified []string
	h, coder, repo := started(t, store.Environment{}, func(h *harness, coder *fakeCoder, _ string) {
		coder.extra = []m{{"question": "メモは日本語と英語のどちらで書きますか。", "question_options": []string{"日本語", "英語", " "}}}
		coder.later = map[string]string{"LATER.md": "later\n"}
		h.eng.Notify = func(title, body string) { notified = append(notified, title+"｜"+body) }
	})
	st := h.steps()[1]
	waiting, err := h.st.ListWaitingSteps(ctx)
	if err != nil || st.State != store.StepApproval || len(waiting) != 1 || waiting[0].Question == nil {
		t.Fatalf("the step must wait with its question: %s, waiting: %+v %v", stepSummary(h.steps()), waiting, err)
	}
	if q := waiting[0].Question; q.Question != "メモは日本語と英語のどちらで書きますか。" || len(q.Options) != 2 || q.Answered {
		t.Errorf("question: %+v", q)
	}
	if len(notified) != 1 || !strings.Contains(notified[0], "質問があります") || !strings.Contains(notified[0], "どちらで書きますか") {
		t.Errorf("the human must be told: %q", notified)
	}
	if in := coder.calls[0].Input; !strings.Contains(in, `"answers":[]`) || !strings.Contains(in, `"may_ask":true`) || !strings.Contains(in, `"interrupted":false`) {
		t.Errorf("first input: %s", in)
	}
	// A question is answered, not allowed or refused.
	if err := h.st.DecideStep(ctx, st.ID, true); !errors.Is(err, store.ErrBadState) {
		t.Errorf("deciding a question: %v", err)
	}
	if err := h.st.AnswerStep(ctx, st.ID, " 日本語 "); err != nil {
		t.Fatal(err)
	}
	if err := h.st.AnswerStep(ctx, st.ID, "英語"); !errors.Is(err, store.ErrBadState) {
		t.Errorf("answering twice: %v", err)
	}
	h.drainAll()

	st = h.steps()[1]
	if st.State != store.StepDone || len(coder.calls) != 2 {
		t.Fatalf("step: %s, calls %d", stepSummary(h.steps()), len(coder.calls))
	}
	if in := coder.calls[1].Input; !strings.Contains(in, `"answers":[{"answer":"日本語","question":"メモは日本語と英語のどちらで書きますか。"}]`) || !strings.Contains(in, `"progress_so_far":"NOTES.md`) {
		t.Errorf("the agent must be given the answer and what it did before: %s", in)
	}
	if !strings.Contains(st.Diff, "NOTES.md") || !strings.Contains(st.Diff, "LATER.md") {
		t.Errorf("the diff must cover the whole step: %s", st.Diff)
	}
	if st.Landed != store.LandMerged || mustGit(t, repo, "status", "--porcelain") != "" {
		t.Errorf("landed %q (%s)", st.Landed, st.LandNote)
	}
}

// Going on without an answer is an answer too, and questions do not go on for ever.
func TestQuestionAllowance(t *testing.T) {
	ctx := context.Background()
	ask := m{"question": "どうしますか。", "question_options": []string{}}
	h, coder, _ := started(t, store.Environment{}, func(_ *harness, coder *fakeCoder, _ string) {
		coder.extra = []m{ask, ask, ask, ask}
	})
	for i := 0; i < maxStepQuestions; i++ {
		st := h.steps()[1]
		if st.State != store.StepApproval {
			t.Fatalf("round %d: %s", i, stepSummary(h.steps()))
		}
		if err := h.st.AnswerStep(ctx, st.ID, ""); err != nil {
			t.Fatal(err)
		}
		h.drainAll()
	}
	if st := h.steps()[1]; st.State != store.StepDone || len(coder.calls) != maxStepQuestions+1 {
		t.Fatalf("after its allowance the step must end: %s, calls %d", stepSummary(h.steps()), len(coder.calls))
	}
	if in := coder.calls[maxStepQuestions].Input; !strings.Contains(in, `"may_ask":false`) || !strings.Contains(in, "回答なし") {
		t.Errorf("last input: %s", in)
	}
}

// A step that runs out of time keeps what it changed and is started again from there.
func TestStepOutOfTimeGoesOn(t *testing.T) {
	h, coder, repo := started(t, store.Environment{}, func(h *harness, coder *fakeCoder, _ string) {
		h.eng.CodeTimeout = 300 * time.Millisecond
		coder.hang = map[int]bool{0: true}
		coder.later = map[string]string{"LATER.md": "later\n"}
	})
	st := h.steps()[1]
	if st.State != store.StepDone || len(coder.calls) != 2 {
		t.Fatalf("step: %s (%s), calls %d", stepSummary(h.steps()), st.Error, len(coder.calls))
	}
	if in := coder.calls[1].Input; !strings.Contains(in, `"interrupted":true`) || !strings.Contains(in, "制限時間") || !strings.Contains(in, "NOTES.md") {
		t.Errorf("the agent must be told that it was cut short and what is there: %s", in)
	}
	if !strings.Contains(st.Diff, "NOTES.md") || !strings.Contains(st.Diff, "LATER.md") {
		t.Errorf("the diff must cover both runs: %s", st.Diff)
	}
	if st.Landed != store.LandMerged {
		t.Errorf("landed %q (%s)", st.Landed, st.LandNote)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "NOTES.md")); err != nil || string(got) != "memo\n" {
		t.Errorf("what the first run wrote must not be lost: %q %v", got, err)
	}
}

func TestStepOutOfTimeForGood(t *testing.T) {
	h, coder, _ := started(t, store.Environment{}, func(h *harness, coder *fakeCoder, _ string) {
		h.eng.CodeTimeout = 300 * time.Millisecond
		coder.hang = map[int]bool{0: true, 1: true, 2: true, 3: true}
	})
	st := h.steps()[1]
	if st.State != store.StepFailed || len(coder.calls) != maxStepResumes+1 || !strings.Contains(st.Error, "制限時間") {
		t.Fatalf("step: %s (%s), calls %d", stepSummary(h.steps()), st.Error, len(coder.calls))
	}
	if !strings.Contains(st.Diff, "NOTES.md") {
		t.Errorf("what was changed must be kept on the branch: %q", st.Diff)
	}
}

// The time allowed is the environment's own when it has one.
func TestStepLimit(t *testing.T) {
	e := &Engine{CodeTimeout: 20 * time.Minute}
	if got := e.stepLimit(store.Environment{}); got != 20*time.Minute {
		t.Errorf("default: %v", got)
	}
	if got := e.stepLimit(store.Environment{StepMinutes: 90}); got != 90*time.Minute {
		t.Errorf("own: %v", got)
	}
}

// What a step notes is handed to the task's other steps.
func TestStepNotes(t *testing.T) {
	h, coder, _ := started(t, store.Environment{}, func(_ *harness, coder *fakeCoder, _ string) {
		coder.extra = []m{{"notes": " テストは go test ./... で回す "}}
	})
	steps := h.steps()
	if in := coder.calls[0].Input; !strings.Contains(in, `"task_notes":[]`) {
		t.Errorf("input: %s", in)
	}
	notes, err := h.st.TaskNotes(context.Background(), steps[2])
	if err != nil || len(notes) != 1 || notes[0].Notes != "テストは go test ./... で回す" || notes[0].Title != steps[1].Title {
		t.Errorf("notes: %+v %v", notes, err)
	}
	if own, _ := h.st.TaskNotes(context.Background(), steps[1]); len(own) != 0 {
		t.Errorf("a step is not handed its own notes: %+v", own)
	}
}

// The repository's rules reach the agent only where the environment says they are the user's own.
func TestRepositoryGuide(t *testing.T) {
	withGuide := func(h *harness, _ *fakeCoder, repo string) {
		for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
			if err := os.WriteFile(filepath.Join(repo, name), []byte("コメントは英語で書く ("+name+")\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "-c", "commit.gpgsign=false", "commit", "-q", "--no-verify", "-m", "rules")
	}
	_, coder, _ := started(t, store.Environment{}, withGuide)
	if in := coder.calls[0].Input; !strings.Contains(in, `"repository_guide":null`) {
		t.Errorf("without the setting the rules must not be handed on: %s", in)
	}
	_, coder, _ = started(t, store.Environment{}, func(h *harness, c *fakeCoder, repo string) {
		withGuide(h, c, repo)
		env := h.env()
		env.GuideRepos = []string{repo}
		if _, err := h.st.SaveEnvironment(context.Background(), env); err != nil {
			t.Fatal(err)
		}
	})
	if in := coder.calls[0].Input; !strings.Contains(in, `"repository_guide":{"file":"AGENTS.md","text":"コメントは英語で書く (AGENTS.md)"}`) {
		t.Errorf("the rules must be handed on: %s", in)
	}
}

// The web and the browser are offered as the environment allows, and the pictures the agent took are kept
// for the human without being committed.
func TestWebBrowserAndPictures(t *testing.T) {
	old := findBrowser
	findBrowser = func(context.Context, host) string { return "browser.exe" }
	t.Cleanup(func() { findBrowser = old })

	_, coder, _ := started(t, store.Environment{}, nil)
	if call := coder.calls[0]; call.AllowWeb || !strings.Contains(call.Input, `"can_use_web":false`) || !strings.Contains(call.Input, `"browser":null`) {
		t.Errorf("nothing is offered by default: web %v, %s", call.AllowWeb, call.Input)
	}

	h, coder, repo := started(t, store.Environment{AllowShell: true, AllowWeb: true}, func(_ *harness, coder *fakeCoder, _ string) {
		coder.files = map[string]string{"NOTES.md": "memo\n", scratchDir + "/top page.png": "PNG", scratchDir + "/notes.txt": "x", scratchDir + "/browser/Local State": "{}"}
	})
	call, st := coder.calls[0], h.steps()[1]
	if !call.AllowWeb || !strings.Contains(call.Input, `"can_use_web":true`) || !strings.Contains(call.Input, `"browser":{"arguments":["--headless=new"`) ||
		!strings.Contains(call.Input, `"program":"browser.exe"`) || !strings.Contains(call.Input, `"scratch_dir":`) {
		t.Errorf("call: web %v, %s", call.AllowWeb, call.Input)
	}
	if st.State != store.StepDone || st.Landed != store.LandMerged {
		t.Fatalf("step: %s (%s)", stepSummary(h.steps()), st.Error)
	}
	shots, err := os.ReadDir(filepath.Join(h.eng.ShotsDir, st.ID))
	if err != nil || len(shots) != 1 || shots[0].Name() != "1-top-page.png" {
		t.Errorf("pictures kept: %v %v", shots, err)
	}
	if !strings.Contains(st.Result, "画像を 1 枚") {
		t.Errorf("result: %s", st.Result)
	}
	if strings.Contains(st.Diff, scratchDir) || strings.Contains(st.Diff, "top page") {
		t.Errorf("the scratch folder must not be committed: %s", st.Diff)
	}
	if _, err := os.Stat(filepath.Join(repo, scratchDir)); !os.IsNotExist(err) {
		t.Errorf("the scratch folder must not reach the checkout: %v", err)
	}
}
