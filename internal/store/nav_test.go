package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestProjectKind(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()
	p, err := st.SaveProject(ctx, Project{Name: "A"})
	if err != nil || p.Kind != KindOther {
		t.Fatalf("default kind: %+v %v", p, err)
	}
	if _, err := st.SaveProject(ctx, Project{Name: "B", Kind: "nope"}); !errors.Is(err, ErrBadInput) {
		t.Errorf("unknown kind: %v", err)
	}
	if p, err = st.SaveProject(ctx, Project{ID: p.ID, Name: "A", Kind: KindCoord}); err != nil || p.Kind != KindCoord {
		t.Fatalf("set kind: %+v %v", p, err)
	}
	// An update that names no kind keeps it.
	if p, err = st.SaveProject(ctx, Project{ID: p.ID, Name: "A", Description: "d"}); err != nil || p.Kind != KindCoord {
		t.Fatalf("keep kind: %+v %v", p, err)
	}
	if got, _ := st.GetProject(ctx, p.ID); got.Kind != KindCoord {
		t.Errorf("stored kind: %+v", got)
	}
}

func TestNavOrder(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()
	a, _ := st.SaveProject(ctx, Project{Name: "A"})
	b, _ := st.SaveProject(ctx, Project{Name: "B"})
	ids := func() []string {
		t.Helper()
		items, err := st.NavOrder(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, it := range items {
			out = append(out, it.ID)
		}
		return out
	}
	if got, want := ids(), []string{NavTasks, NavProcess, NavProject + a.ID, NavProject + b.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("default: %v", got)
	}
	if _, err := st.SaveNavOrder(ctx, []string{NavProject + b.ID, NavTasks, "p:nothing"}); !errors.Is(err, ErrBadInput) {
		t.Errorf("unknown item: %v", err)
	}
	if _, err := st.SaveNavOrder(ctx, []string{NavProject + b.ID, NavProcess, NavProject + b.ID}); err != nil {
		t.Fatal(err)
	}
	if got, want := ids(), []string{NavProject + b.ID, NavProcess, NavTasks, NavProject + a.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("saved: %v", got)
	}
	// A new project comes last; a deleted one is gone.
	c, _ := st.SaveProject(ctx, Project{Name: "C"})
	if got := ids(); got[len(got)-1] != NavProject+c.ID {
		t.Errorf("new project: %v", got)
	}
	if err := st.DeleteProject(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if got, want := ids(), []string{NavProcess, NavTasks, NavProject + a.ID, NavProject + c.ID}; !reflect.DeepEqual(got, want) {
		t.Errorf("after delete: %v", got)
	}
	// An order saved when the inbox and what needs the user had icons of their own: the tasks stand where
	// the first of the three stood, once.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM nav_order`); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"g:attention", NavProject + a.ID, "g:inbox", NavProcess, NavTasks} {
		if _, err := st.db.ExecContext(ctx, `INSERT INTO nav_order(item,position) VALUES(?,?)`, id, i+1); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := ids(), []string{NavTasks, NavProject + a.ID, NavProcess, NavProject + c.ID}; !reflect.DeepEqual(got, want) {
		t.Errorf("old order: %v", got)
	}
	// A page loaded before then still sends the old ids.
	if _, err := st.SaveNavOrder(ctx, []string{NavProcess, "g:inbox", "g:attention", NavTasks}); err != nil {
		t.Fatal(err)
	}
	if got, want := ids(), []string{NavProcess, NavTasks, NavProject + a.ID, NavProject + c.ID}; !reflect.DeepEqual(got, want) {
		t.Errorf("old ids saved: %v", got)
	}
}

func TestProjectActivity(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()
	p, _ := st.SaveProject(ctx, Project{Name: "A"})
	other, _ := st.SaveProject(ctx, Project{Name: "B"})
	if _, err := st.ProjectActivity(ctx, "proj_none"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown project: %v", err)
	}
	if a, err := st.ProjectActivity(ctx, p.ID); err != nil || len(a.Tasks) != 0 || a.Counts["active"] != 0 {
		t.Fatalf("empty: %+v %v", a, err)
	}
	ev, _, err := st.AddEvent(ctx, "", "手動", "自分", "実装して", "")
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := st.AddCandidate(ctx, p.ID, "実装", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StartCandidate(ctx, c.ID, ev.ID, ""); err != nil {
		t.Fatal(err)
	}
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "実装", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StartTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	root, err := st.BeginRound(ctx, task.ID, []string{ev.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePlan(ctx, root.ID, "coding", []PlanPart{{Key: "a", Title: "書く"}, {Key: "b", Title: "試す"}}); err != nil {
		t.Fatal(err)
	}
	a, err := st.ProjectActivity(ctx, p.ID)
	if err != nil || len(a.Tasks) != 1 || a.Tasks[0].ID != task.ID || len(a.Tasks[0].Steps) == 0 {
		t.Fatalf("activity: %+v %v", a, err)
	}
	total := 0
	for k, n := range a.Counts {
		if k != "active" {
			total += n
		}
	}
	if total != len(a.Tasks[0].Steps) {
		t.Errorf("counts %v for %d steps", a.Counts, len(a.Tasks[0].Steps))
	}
	if b, err := st.ProjectActivity(ctx, other.ID); err != nil || len(b.Tasks) != 0 {
		t.Errorf("another project sees it: %+v %v", b, err)
	}

	// The step graph of one project: its tasks only, and the limit counts those, not the newer tasks of others.
	ev2, _, _ := st.AddEvent(ctx, "", "手動", "自分", "別の用事", "")
	newer, _, err := st.CreateTaskFromEvent(ctx, ev2.ID, "別の用事", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StartTask(ctx, newer.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginRound(ctx, newer.ID, []string{ev2.ID}); err != nil {
		t.Fatal(err)
	}
	if g, err := st.ListGraph(ctx, false, "", 100); err != nil || len(g) != 2 {
		t.Fatalf("graph of all: %+v %v", g, err)
	}
	if g, err := st.ListGraph(ctx, false, p.ID, 1); err != nil || len(g) != 1 || g[0].ID != task.ID || len(g[0].Steps) == 0 {
		t.Fatalf("graph of the project: %+v %v", g, err)
	}
	if g, err := st.ListGraph(ctx, true, other.ID, 100); err != nil || len(g) != 0 {
		t.Errorf("graph of another project: %+v %v", g, err)
	}
}
