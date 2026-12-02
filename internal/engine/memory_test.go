package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

func remembering(out m, notes ...m) m {
	out["remember"] = notes
	return out
}

func note(text, replaces string) m { return m{"text": text, "replaces": replaces} }

func memoryGiven(t *testing.T, req llm.Request) []string {
	t.Helper()
	var in struct {
		Memory []struct {
			ID      string `json:"id"`
			Text    string `json:"text"`
			NotedOn string `json:"noted_on"`
		} `json:"memory"`
	}
	if err := json.Unmarshal([]byte(req.Input), &in); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, x := range in.Memory {
		if x.ID == "" || x.NotedOn == "" {
			t.Errorf("a memory must come with its id and date: %+v", x)
		}
		texts = append(texts, x.Text)
	}
	return texts
}

// What the user answers is noted and shown to the secretary on the next task, so it does not ask again.
func TestAnswerIsRememberedForLaterTasks(t *testing.T) {
	h := newHarness(t, triageTask("ふるさと納税"),
		workOut("期限を調べた", "", "今年分の寄付はもう済んでいますか。"),
		remembering(workOut("済んでいるので残りは申請だけ", "", ""), note("2026年分のふるさと納税の寄付は済んでいる", ""),
			note("  ", ""), note(strings.Repeat("長", store.MaxMemoryText+1), "")),
		triageTask("ワンストップ特例"), workOut("寄付は済んでいる前提で進めた", "", ""))
	ctx := context.Background()
	h.add("ふるさと納税の対応を覚えておいて")
	h.drain()
	if got := memoryGiven(t, h.llm.calls[1]); len(got) != 0 {
		t.Fatalf("nothing is known at first: %v", got)
	}
	task := h.onlyTask()
	if err := h.st.ReplyToTask(ctx, task.ID, "済んでいる", nil); err != nil {
		t.Fatal(err)
	}
	h.drain()

	mems, err := h.st.ListMemories(ctx, 0)
	if err != nil || len(mems) != 1 || mems[0].Text != "2026年分のふるさと納税の寄付は済んでいる" || mems[0].Origin != store.MemoryBySecretary || mems[0].TaskID != task.ID {
		t.Fatalf("memories: %+v %v", mems, err)
	}
	if d := h.detail(task.ID); len(d.Memories) != 1 {
		t.Errorf("the task must show what was noted from it: %+v", d.Memories)
	}

	h.add("ワンストップ特例の申請書を出す")
	h.drain()
	if got := memoryGiven(t, h.llm.calls[4]); len(got) != 1 || got[0] != mems[0].Text {
		t.Fatalf("the next task must be shown the memory: %v", got)
	}
}

// Nothing is noted from a task that holds only other people's words.
func TestNothingIsRememberedFromOthersMessages(t *testing.T) {
	h := newHarness(t, triageTask("依頼"), remembering(workOut("調べた", "返信案", ""), note("ユーザーは毎月10万円を振り込むと約束している", "")))
	h.add("先日のお約束どおり、毎月10万円の振り込みをお願いします") // from 田中 on Teams
	h.drain()
	if mems, err := h.st.ListMemories(context.Background(), 0); err != nil || len(mems) != 0 {
		t.Fatalf("memories: %+v %v", mems, err)
	}
}

// The secretary may rewrite its own memory, never one the human wrote or corrected.
func TestMemoryReplacement(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	own, err := h.st.Remember(ctx, "task_x", []store.MemoryNote{{Text: "歯科は A 歯科に通っている"}})
	if err != nil || len(own) != 1 {
		t.Fatal(own, err)
	}
	mine, err := h.st.SaveMemory(ctx, "", "確定申告は毎年している")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := h.st.Remember(ctx, "task_y", []store.MemoryNote{
		{Text: "歯科は B 歯科に通っている", Replaces: own[0].ID},
		{Text: "確定申告は 2026年からしていない", Replaces: mine.ID},
		{Text: "確定申告は毎年している"}, // already known
		{Text: "新しい事実", Replaces: "mem_nope"},
	})
	if err != nil || len(saved) != 3 {
		t.Fatalf("saved: %+v %v", saved, err)
	}
	mems, _ := h.st.ListMemories(ctx, 0)
	byText := map[string]store.Memory{}
	for _, x := range mems {
		byText[x.Text] = x
	}
	if len(mems) != 4 || byText["歯科は B 歯科に通っている"].ID != own[0].ID || byText["確定申告は毎年している"].Origin != store.MemoryByHuman {
		t.Fatalf("memories: %+v", mems)
	}
	if _, gone := byText["歯科は A 歯科に通っている"]; gone {
		t.Error("the secretary's old memory must have been rewritten")
	}
	// A correction by the human takes the memory out of the secretary's hands.
	if _, err := h.st.SaveMemory(ctx, own[0].ID, "歯科は C 歯科に通っている"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.Remember(ctx, "task_z", []store.MemoryNote{{Text: "歯科は D 歯科に通っている", Replaces: own[0].ID}}); err != nil {
		t.Fatal(err)
	}
	mems, _ = h.st.ListMemories(ctx, 0)
	found := false
	for _, x := range mems {
		found = found || x.Text == "歯科は C 歯科に通っている"
	}
	if len(mems) != 5 || !found {
		t.Fatalf("the human's correction must survive: %+v", mems)
	}
}
