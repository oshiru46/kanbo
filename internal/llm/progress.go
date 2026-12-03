package llm

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
)

// lineWriter hands every complete line written to it to fn.
type lineWriter struct {
	buf bytes.Buffer
	fn  func(line []byte)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	for {
		i := bytes.IndexByte(w.buf.Bytes(), '\n')
		if i < 0 {
			return len(p), nil
		}
		line := append([]byte(nil), w.buf.Next(i + 1)[:i]...)
		if len(bytes.TrimSpace(line)) > 0 {
			w.fn(line)
		}
	}
}

// flush hands over a last line that did not end in a newline.
func (w *lineWriter) flush() {
	if rest := bytes.TrimSpace(w.buf.Bytes()); len(rest) > 0 {
		w.fn(append([]byte(nil), rest...))
	}
	w.buf.Reset()
}

const maxProgressLine = 300

// progressLines turns one line of the CLI's stream-json output into short lines for a human following the
// run: what the agent said and which tool it used on what. Paths inside dir are shown relative to it.
// Everything else in the stream (tool results, bookkeeping) is left out.
func progressLines(line []byte, dir string) []string {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Type  string `json:"type"`
				Text  string `json:"text"`
				Name  string `json:"name"`
				Input struct {
					FilePath string `json:"file_path"`
					Path     string `json:"path"`
					Pattern  string `json:"pattern"`
					Command  string `json:"command"`
				} `json:"input"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Type != "assistant" {
		return nil
	}
	var out []string
	for _, c := range ev.Message.Content {
		text := ""
		switch c.Type {
		case "text":
			text = strings.TrimSpace(c.Text)
		case "tool_use":
			if c.Name == "StructuredOutput" {
				continue // the agent handing in its answer, not work on the files
			}
			arg := c.Input.Command
			if arg == "" {
				arg = c.Input.Pattern
			}
			if p := c.Input.FilePath + c.Input.Path; arg == "" && p != "" {
				arg = p
				if rest, ok := strings.CutPrefix(p, strings.TrimRight(dir, "/")+"/"); ok && strings.HasPrefix(dir, "/") {
					arg = rest // a Linux path, in a WSL distribution
				} else if rel, err := filepath.Rel(dir, p); err == nil && !strings.HasPrefix(rel, "..") {
					arg = filepath.ToSlash(rel)
				}
			}
			text = strings.TrimSpace(c.Name + " " + arg)
		}
		if text == "" {
			continue
		}
		text = strings.Join(strings.Fields(text), " ")
		if r := []rune(text); len(r) > maxProgressLine {
			text = string(r[:maxProgressLine]) + "…"
		}
		out = append(out, text)
	}
	return out
}
