package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestProjectsAndCandidates(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	p, err := s.SaveProject(ctx, Project{Name: " Kanbo ", Repo: `D:\workspace\kanbo`})
	if err != nil || p.ID == "" || p.Name != "Kanbo" {
		t.Fatalf("project: %+v %v", p, err)
	}
	if _, err := s.SaveProject(ctx, Project{Name: "kanbo"}); !errors.Is(err, ErrBadInput) {
		t.Errorf("a second project of the same name: %v", err)
	}
	if _, err := s.SaveProject(ctx, Project{Name: "x", EnvID: "env_none"}); !errors.Is(err, ErrBadInput) {
		t.Errorf("an unknown environment: %v", err)
	}
	if _, err := s.SaveProject(ctx, Project{ID: p.ID, Name: "Kanbo", Description: "秘書"}); err != nil {
		t.Errorf("saving a project under its own name: %v", err)
	}

	var ids []string
	for _, title := range []string{"取り込む前の検査", "ステップを止める", "変更を取り消す"} {
		c, added, err := s.AddCandidate(ctx, p.ID, title, "内容")
		if err != nil || !added || c.State != CandidateOpen {
			t.Fatalf("candidate: %+v %v %v", c, added, err)
		}
		ids = append(ids, c.ID)
	}
	if c, added, err := s.AddCandidate(ctx, p.ID, " ステップを止める ", "別の内容"); err != nil || added || c.ID != ids[1] || c.Body != "内容" {
		t.Errorf("asking twice must not list it twice: %+v %v %v", c, added, err)
	}
	if _, _, err := s.AddCandidate(ctx, "proj_none", "x", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown project: %v", err)
	}
	if _, _, err := s.AddCandidate(ctx, p.ID, " ", ""); !errors.Is(err, ErrBadInput) {
		t.Errorf("no title: %v", err)
	}

	titles := func() string {
		got, err := s.GetProject(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, c := range got.Candidates {
			out += c.Title + "(" + c.State + ") "
		}
		return out
	}
	if err := s.MoveCandidate(ctx, ids[2], true); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveCandidate(ctx, ids[0], true); err != nil { // already first: stays
		t.Fatal(err)
	}
	if got := titles(); got != "取り込む前の検査(open) 変更を取り消す(open) ステップを止める(open) " {
		t.Errorf("order: %s", got)
	}
	if c, err := s.UpdateCandidate(ctx, ids[2], "変更を取り消す", "git revert", CandidateDropped); err != nil || c.State != CandidateDropped || c.Body != "git revert" {
		t.Errorf("dropped: %+v %v", c, err)
	}
	if c, err := s.UpdateCandidate(ctx, ids[2], "変更を取り消す", "git revert", ""); err != nil || c.State != CandidateDropped {
		t.Errorf("an edit must leave the state: %+v %v", c, err)
	}

	// Started through a request: started while the request waits and while its task is open, done with it.
	ev, _, err := s.AddEvent(ctx, "", ChannelManual, SenderSelf, "候補を実装して", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StartCandidate(ctx, ids[0], ev.ID, ""); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetCandidate(ctx, ids[0]); c.State != CandidateStarted || c.TaskID != "" {
		t.Errorf("waiting request: %+v", c)
	}
	if err := s.StartCandidate(ctx, ids[0], "ev_other", ""); !errors.Is(err, ErrBadState) {
		t.Errorf("starting twice: %v", err)
	}
	// A request that came to nothing leaves the candidate open again.
	if err := s.ResolveEventNoTask(ctx, ev.ID, "依頼ではない"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetCandidate(ctx, ids[0]); c.State != CandidateOpen {
		t.Errorf("after a request that became no task: %+v", c)
	}

	// The state of the task shows through: a task waiting for the human's check is not "working".
	ev2, _, err := s.AddEvent(ctx, "", ChannelManual, SenderSelf, "別の候補を実装して", "")
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := s.CreateTaskFromEvent(ctx, ev2.ID, "別の候補", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StartCandidate(ctx, ids[0], "", task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, TaskAwaitingApproval, task.ID); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetCandidate(ctx, ids[0]); c.State != CandidateStarted || c.TaskState != TaskAwaitingApproval {
		t.Errorf("task state: %+v", c)
	}

	if err := s.DeleteCandidate(ctx, ids[1]); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCandidate(ctx, ids[0]); !errors.Is(err, ErrNotFound) {
		t.Errorf("a project takes its candidates with it: %v", err)
	}
}
