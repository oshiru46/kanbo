package llm

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestProgressLines(t *testing.T) {
	dir := filepath.Join("C:", "work", "wt")
	inside := strings.ReplaceAll(filepath.Join(dir, "pkg", "a.go"), `\`, `\\`)
	cases := []struct {
		line string
		want []string
	}{
		{`{"type":"assistant","message":{"content":[{"type":"text","text":"まず\nファイルを読みます"},{"type":"tool_use","name":"Read","input":{"file_path":"` + inside + `"}}]}}`,
			[]string{"まず ファイルを読みます", "Read pkg/a.go"}},
		{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`, []string{"Bash go test ./..."}},
		{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Grep","input":{"pattern":"func Hello","path":"."}}]}}`, []string{"Grep func Hello"}},
		// Tool results, bookkeeping and the closing line are not for the human following along.
		{`{"type":"user","message":{"content":[{"type":"tool_result","content":"{\"type\":\"result\"}"}]}}`, nil},
		{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"StructuredOutput","input":{}}]}}`, nil},
		{`{"type":"system","subtype":"init"}`, nil},
		{`not json`, nil},
	}
	for _, c := range cases {
		if got := progressLines([]byte(c.line), dir); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s\n got %q\nwant %q", c.line, got, c.want)
		}
	}
	long := progressLines([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"`+strings.Repeat("あ", 500)+`"}]}}`), dir)
	if len(long) != 1 || len([]rune(long[0])) != maxProgressLine+1 {
		t.Errorf("long text must be cut: %d runes", len([]rune(long[0])))
	}
}

func TestLineWriter(t *testing.T) {
	var got []string
	w := &lineWriter{fn: func(line []byte) { got = append(got, string(line)) }}
	for _, chunk := range []string{"one\ntw", "o\n\nthr", "ee"} {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatal(n, err)
		}
	}
	w.flush()
	if want := []string{"one", "two", "three"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
