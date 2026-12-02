package store

import (
	"context"
	"testing"
	"time"
)

// Steps naming the same resource never run at the same time, even across tasks; other steps are not held up.
func TestResourceIsMutex(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()
	lease := time.Minute
	now := func() time.Time { return time.Now().Add(time.Second) }
	claim := func() *Job {
		t.Helper()
		j, err := st.ClaimJob(ctx, now(), lease)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	plan := func(body string, parts ...PlanPart) []Step {
		t.Helper()
		ev, _, err := st.AddEvent(ctx, "", "手動", "自分", body, "")
		if err != nil {
			t.Fatal(err)
		}
		task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, body, false, "依頼")
		if err != nil {
			t.Fatal(err)
		}
		// The triage and work jobs of this task are not what is being tested.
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
		if again, err := st.BeginRound(ctx, task.ID, []string{ev.ID}); err != nil || again.ID != root.ID {
			t.Fatalf("a retried job must get the same root: %v %v", again.ID, err)
		}
		if err := st.CreatePlan(ctx, root.ID, "coding", parts); err != nil {
			t.Fatal(err)
		}
		steps, err := st.ListSteps(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return steps
	}
	one := plan("一つ目", PlanPart{Key: "a", Title: "repoを使う1", Resource: "repo:kanbo"}, PlanPart{Key: "b", Title: "repoを使う2", Resource: "repo:kanbo"},
		PlanPart{Key: "c", Title: "資源なし"})
	two := plan("二つ目", PlanPart{Key: "a", Title: "別タスクでrepoを使う", Resource: "repo:kanbo"}, PlanPart{Key: "b", Title: "別の資源", Resource: "mailbox"})
	state := func(id string) string {
		t.Helper()
		s, err := st.GetStep(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return s.State
	}

	// All five parts are queued, but only one of the three repo users can be claimed.
	var claimed []string
	jobs := map[string]int64{}
	for {
		j := claim()
		if j == nil {
			break
		}
		claimed = append(claimed, j.Ref)
		jobs[j.Ref] = j.ID
	}
	want := []string{one[1].ID, one[3].ID, two[2].ID} // first repo user, the step without a resource, the mailbox user
	if len(claimed) != 3 || claimed[0] != want[0] || claimed[1] != want[1] || claimed[2] != want[2] {
		t.Fatalf("claimed %v, want %v", claimed, want)
	}
	if state(one[1].ID) != StepRunning || state(one[2].ID) != StepQueued || state(two[1].ID) != StepQueued {
		t.Fatalf("states: %s %s %s", state(one[1].ID), state(one[2].ID), state(two[1].ID))
	}

	// Releasing the resource lets exactly one of the waiting steps go, oldest first.
	finish := func(id string) {
		t.Helper()
		if ok, err := st.FinishStep(ctx, id, StepDone, "ok", ""); err != nil || !ok {
			t.Fatalf("finish: %v %v", ok, err)
		}
		if err := st.CompleteJob(ctx, jobs[id]); err != nil {
			t.Fatal(err)
		}
	}
	finish(one[1].ID)
	j := claim()
	if j == nil || j.Ref != one[2].ID {
		t.Fatalf("next repo user: %+v, want %s", j, one[2].ID)
	}
	jobs[j.Ref] = j.ID
	if claim() != nil {
		t.Fatal("the other task's repo step was claimed while the resource is held")
	}
	finish(one[2].ID)
	if j := claim(); j == nil || j.Ref != two[1].ID {
		t.Fatalf("the other task's repo step: %+v", j)
	}

	// A worker that died while holding the resource does not block itself: its job is reclaimed after the lease.
	finish(one[3].ID)
	finish(two[2].ID)
	later := time.Now().Add(2 * lease)
	if j, err := st.ClaimJob(ctx, later, lease); err != nil || j == nil || j.Ref != two[1].ID || j.Attempts != 2 {
		t.Fatalf("reclaim after lease: %+v %v", j, err)
	}
}
