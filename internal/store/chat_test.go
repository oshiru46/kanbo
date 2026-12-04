package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestProjectChat(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, _ := s.SaveProject(ctx, Project{Name: "A"})
	b, _ := s.SaveProject(ctx, Project{Name: "B"})

	for i, m := range []struct{ who, text string }{{ChatHuman, "こんにちは"}, {ChatSecretary, "はい"}, {ChatHuman, "次は？"}} {
		if _, err := s.AddChatMessage(ctx, a.ID, m.who, " "+m.text+" "); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	if _, err := s.AddChatMessage(ctx, b.ID, ChatHuman, "別"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListChat(ctx, a.ID, 0)
	if err != nil || len(got) != 3 || got[0].Text != "こんにちは" || got[2].Who != ChatHuman {
		t.Fatalf("list: %+v %v", got, err)
	}
	if got, _ := s.ListChat(ctx, a.ID, 2); len(got) != 2 || got[0].Text != "はい" || got[1].Text != "次は？" {
		t.Errorf("latest two, oldest first: %+v", got)
	}
	if _, err := s.AddChatMessage(ctx, a.ID, ChatHuman, "  "); !errors.Is(err, ErrBadInput) {
		t.Errorf("empty: %v", err)
	}
	if _, err := s.AddChatMessage(ctx, a.ID, "robot", "x"); !errors.Is(err, ErrBadInput) {
		t.Errorf("speaker: %v", err)
	}
	if _, err := s.AddChatMessage(ctx, "proj_none", ChatHuman, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown project: %v", err)
	}
	if err := s.ClearChat(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListChat(ctx, a.ID, 0); len(got) != 0 {
		t.Errorf("after clear: %+v", got)
	}
	if got, _ := s.ListChat(ctx, b.ID, 0); len(got) != 1 {
		t.Errorf("other project kept: %+v", got)
	}
	if err := s.DeleteProject(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListChat(ctx, b.ID, 0); len(got) != 0 {
		t.Errorf("deleted with project: %+v", got)
	}
}
