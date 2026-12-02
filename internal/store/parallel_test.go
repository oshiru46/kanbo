package store

import (
	"context"
	"testing"
	"time"
)

// An environment runs no more steps at once than it allows; steps routed elsewhere are not held up, and a
// waiting step takes the place of a finished one.
func TestEnvironmentLimitsParallelSteps(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()
	env := func(name string, max int) Environment {
		t.Helper()
		e, err := st.SaveEnvironment(ctx, Environment{Name: name, Kind: EnvLocal, MaxParallel: max, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	narrow, wide := env("一度に1つ", 1), env("一度に2つ", 2)

	ev, _, err := st.AddEvent(ctx, "", ChannelManual, SenderSelf, "いろいろ直して", "")
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "いろいろ直す", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE jobs SET state='done' WHERE kind<>?`, JobStep); err != nil {
		t.Fatal(err)
	}
	if err := st.StartTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	root, err := st.BeginRound(ctx, task.ID, []string{ev.ID})
	if err != nil {
		t.Fatal(err)
	}
	part := func(key string, e Environment) PlanPart {
		return PlanPart{Key: key, Title: key, Category: CategoryCoding, Route: Route{EnvID: e.ID}}
	}
	if err := st.CreatePlan(ctx, root.ID, CategoryCoding, []PlanPart{part("n1", narrow), part("n2", narrow),
		part("w1", wide), part("w2", wide), part("w3", wide), {Key: "free", Title: "free"}}); err != nil {
		t.Fatal(err)
	}
	steps, err := st.ListSteps(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	title := map[string]string{}
	for _, s := range steps {
		title[s.ID] = s.Title
	}
	claimAll := func() []string {
		t.Helper()
		var got []string
		for {
			j, err := st.ClaimJob(ctx, time.Now().Add(time.Second), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if j == nil {
				return got
			}
			got = append(got, title[j.Ref])
		}
	}
	same := func(got []string, want ...string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}
	if got := claimAll(); !same(got, "n1", "w1", "w2", "free") {
		t.Fatalf("first claims: %v", got)
	}
	// Finishing one step of each environment lets exactly one more in.
	for _, s := range steps {
		if s.Title == "n1" || s.Title == "w1" {
			if _, err := st.FinishStep(ctx, s.ID, StepDone, "ok", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := claimAll(); !same(got, "n2", "w3") {
		t.Fatalf("after finishing: %v", got)
	}
}
