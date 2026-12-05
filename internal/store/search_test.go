package store

import (
	"context"
	"path/filepath"
	"testing"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func TestIndexText(t *testing.T) {
	cases := map[string]string{
		"認証の設計":       "認証 証の の設 設計 計",
		"Kanbo の PR":  "kanbo の pr",
		"ＰＲレビュー、お願い！": "pr レビ ビュ ュー ー お願 願い い",
		"":            "",
	}
	for in, want := range cases {
		if got := indexText(in); got != want {
			t.Errorf("indexText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSearch(t *testing.T) {
	st, path := openTest(t)
	ctx := context.Background()
	add := func(sender, body string) Event {
		t.Helper()
		ev, _, err := st.AddEvent(ctx, "", "Teams", sender, body, "")
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	auth := add("田中", "ログイン認証の設計について、来週レビューをお願いします")
	tax := add("経理", "今月分の消費税の計算を確認してください")
	add("佐藤", "Kanbo の PR を見ました。ありがとうございます")
	task, _, err := st.CreateTaskFromEvent(ctx, auth.ID, "認証設計のレビュー", true, "依頼")
	if err != nil {
		t.Fatal(err)
	}

	find := func(q string) []SearchHit {
		t.Helper()
		hits, err := st.Search(ctx, q, 10)
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		return hits
	}
	// A two-character word, which FTS5's trigram tokenizer cannot find. The event and its task are one hit.
	if hits := find("認証"); len(hits) != 1 || hits[0].TaskID != task.ID {
		t.Fatalf("認証: %+v", hits)
	}
	// One character at the end of a word; the message never became a task, so it is reported as an event.
	if hits := find("税"); len(hits) != 1 || hits[0].EventID != tax.ID || hits[0].TaskID != "" {
		t.Fatalf("税: %+v", hits)
	}
	for q, want := range map[string]int{
		"kan":      1, // prefix of a Latin word, case-insensitive
		"ＰＲ":       1, // full-width letters
		"設計 レビュー":  1, // every term must match
		"設計 消費税":   0,
		"田中":       1, // sender
		"存在しない言葉":  0,
		`" OR (*`:  0, // query syntax characters are not interpreted
		"   ":      0,
		"お願いします":   1,
		"レビューをお願い": 1,
	} {
		if hits := find(q); len(hits) != want {
			t.Errorf("search %q: %d hits, want %d: %+v", q, len(hits), want, hits)
		}
	}
	if s := find("消費税")[0].Snippet; s != "経理 今月分の消費税の計算を確認してください" {
		t.Errorf("snippet: %q", s)
	}

	// An index built by another tokenizer version is rebuilt when the database is opened.
	if err := st.SetSetting(ctx, settingSearchVersion, "old"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM search`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if hits, err := st2.Search(ctx, "認証", 10); err != nil || len(hits) != 1 {
		t.Fatalf("after rebuild: %+v %v", hits, err)
	}
}

func TestRelatedOpenTasks(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()
	mk := func(sender, body, title string) Task {
		t.Helper()
		ev, _, err := st.AddEvent(ctx, "", "Teams", sender, body, "")
		if err != nil {
			t.Fatal(err)
		}
		task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, title, true, "依頼")
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	review := mk("田中", "認証設計のレビューを金曜までにお願いします", "認証設計のレビュー")
	invoice := mk("経理", "請求書の支払い期日を確認してください", "請求書の確認")
	other := mk("鈴木", "忘年会の出欠を教えてください", "忘年会の出欠")

	ids := func(sender, body string) []string {
		t.Helper()
		ev, _, err := st.AddEvent(ctx, "", "Teams", sender, body, "")
		if err != nil {
			t.Fatal(err)
		}
		rel, err := st.RelatedOpenTasks(ctx, ev, 5)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rel {
			if len(r.Sources) == 0 {
				t.Errorf("candidate %s has no sources", r.ID)
			}
			out = append(out, r.ID)
		}
		return out
	}
	// Shared vocabulary, from a different sender.
	if got := ids("山田", "認証設計のレビュー、私からもお願いします"); len(got) != 1 || got[0] != review.ID {
		t.Errorf("by vocabulary: %v, want [%s]", got, review.ID)
	}
	// No shared vocabulary, but the same sender has an open task.
	if got := ids("経理", "さっきの件、明日まででも大丈夫です"); len(got) != 1 || got[0] != invoice.ID {
		t.Errorf("by sender: %v, want [%s]", got, invoice.ID)
	}
	if got := ids("高橋", "来月の出張について"); len(got) != 0 {
		t.Errorf("unrelated: %v, want none", got)
	}
	// Finished tasks are not offered.
	if err := st.StartTask(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	src, _ := st.GetTaskDetail(ctx, other.ID)
	if err := st.SaveWorkResult(ctx, other.ID, WorkResult{Draft: "出席します。"}, []string{src.Sources[0].ID}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApproveTask(ctx, other.ID, "出席します。"); err != nil {
		t.Fatal(err)
	}
	if got := ids("鈴木", "忘年会の出欠、変更できますか"); len(got) != 0 {
		t.Errorf("done task offered: %v", got)
	}
}
