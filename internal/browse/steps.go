// Package browse drives a headless Chrome or Edge over the DevTools protocol, so that the coding agent can
// click, type, wait for a page to draw and take pictures afterwards.
package browse

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Step is one thing to do in the page. Do says which; the other fields are its arguments.
//
//	goto       url                         open a page and wait until it has loaded
//	wait       selector and/or text        wait until an element (with that text) is visible
//	click      selector and/or text        click the middle of the element
//	type       selector, value [, append]  put the text in an input (replacing its content unless append)
//	key        key                         press Enter, Tab, Escape, Backspace or an arrow key
//	text       [selector]                  print the visible text of the element (default: the page)
//	html       [selector]                  print the HTML of the element (default: the page)
//	eval       value                       run a JavaScript expression and print its result
//	sleep      ms                          wait a fixed time
//	screenshot name                        save NAME.png of the page
type Step struct {
	Do        string `json:"do"`
	URL       string `json:"url,omitempty"`
	Selector  string `json:"selector,omitempty"`
	Text      string `json:"text,omitempty"`
	Value     string `json:"value,omitempty"`
	Append    bool   `json:"append,omitempty"`
	Key       string `json:"key,omitempty"`
	Name      string `json:"name,omitempty"`
	Ms        int    `json:"ms,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"` // how long to wait for the element; default DefaultTimeoutMs
}

// Script is what the agent hands over: the steps, and optionally the size of the window.
type Script struct {
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Steps  []Step `json:"steps"`
}

const (
	DefaultTimeoutMs = 8000
	maxSteps         = 200
	maxSleepMs       = 30000
)

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Parse reads a script: either {"steps":[...]} or a bare array of steps. Unknown fields are errors, since
// a mistyped argument would otherwise silently do nothing.
func Parse(data []byte) (Script, error) {
	var s Script
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return s, fmt.Errorf("手順が空です")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if data[0] == '[' {
		if err := dec.Decode(&s.Steps); err != nil {
			return s, fmt.Errorf("手順を読めません: %w", err)
		}
	} else if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("手順を読めません: %w", err)
	}
	if len(s.Steps) == 0 {
		return s, fmt.Errorf("steps が空です")
	}
	if len(s.Steps) > maxSteps {
		return s, fmt.Errorf("steps は %d 個までです", maxSteps)
	}
	if s.Width < 0 || s.Height < 0 || s.Width > 4000 || s.Height > 4000 {
		return s, fmt.Errorf("width/height が範囲外です")
	}
	for i := range s.Steps {
		if err := s.Steps[i].validate(); err != nil {
			return s, fmt.Errorf("手順 %d (%s): %w", i+1, s.Steps[i].Do, err)
		}
	}
	return s, nil
}

func (s Step) validate() error {
	need := func(ok bool, what string) error {
		if !ok {
			return fmt.Errorf("%s が要ります", what)
		}
		return nil
	}
	if s.TimeoutMs < 0 || s.TimeoutMs > 120000 {
		return fmt.Errorf("timeout_ms は 0〜120000 です")
	}
	switch s.Do {
	case "goto":
		return need(s.URL != "", "url")
	case "wait", "click":
		return need(s.Selector != "" || s.Text != "", "selector か text")
	case "type":
		return need(s.Selector != "", "selector")
	case "key":
		if _, ok := keys[s.Key]; !ok {
			return fmt.Errorf("key は %s のどれかです", strings.Join(keyNames, ", "))
		}
	case "text", "html":
	case "eval":
		return need(s.Value != "", "value")
	case "sleep":
		if s.Ms <= 0 || s.Ms > maxSleepMs {
			return fmt.Errorf("ms は 1〜%d です", maxSleepMs)
		}
	case "screenshot":
		if !nameRe.MatchString(s.Name) {
			return fmt.Errorf("name は英数字と . _ - だけです")
		}
	case "":
		return fmt.Errorf("do がありません")
	default:
		return fmt.Errorf("do が分かりません")
	}
	return nil
}

type keyDef struct {
	key, code string
	vk        int
	text      string
}

var keyNames = []string{"Enter", "Tab", "Escape", "Backspace", "ArrowUp", "ArrowDown", "ArrowLeft", "ArrowRight"}

var keys = map[string]keyDef{
	"Enter":      {"Enter", "Enter", 13, "\r"},
	"Tab":        {"Tab", "Tab", 9, ""},
	"Escape":     {"Escape", "Escape", 27, ""},
	"Backspace":  {"Backspace", "Backspace", 8, ""},
	"ArrowUp":    {"ArrowUp", "ArrowUp", 38, ""},
	"ArrowDown":  {"ArrowDown", "ArrowDown", 40, ""},
	"ArrowLeft":  {"ArrowLeft", "ArrowLeft", 37, ""},
	"ArrowRight": {"ArrowRight", "ArrowRight", 39, ""},
}
