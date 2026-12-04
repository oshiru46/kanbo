package browse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// findJS finds the first visible element matching a selector (any element when empty) whose own text
// contains text (the innermost such element).
const findJS = `function(sel,text){var l=Array.from(document.querySelectorAll(sel||'*'));` +
	`if(text){l=l.filter(function(e){var t=function(x){return (x.innerText||x.value||'')};` +
	`return t(e).indexOf(text)>=0&&!Array.from(e.children).some(function(c){return t(c).indexOf(text)>=0})})}` +
	`return l.filter(function(e){var r=e.getBoundingClientRect();var s=getComputedStyle(e);` +
	`return r.width>0&&r.height>0&&s.visibility!=='hidden'&&s.display!=='none'})[0]||null}`

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

func findExpr(s Step) string {
	return "(" + findJS + ")(" + js(s.Selector) + "," + js(s.Text) + ")"
}

func (s Step) describe() string {
	var p []string
	if s.Selector != "" {
		p = append(p, "selector="+s.Selector)
	}
	if s.Text != "" {
		p = append(p, "text="+s.Text)
	}
	return strings.Join(p, " ")
}

// Runner runs steps in a browser, printing what they report to Out and saving pictures in OutDir.
type Runner struct {
	B      *Browser
	Out    io.Writer
	OutDir string
}

// eval runs an expression in the page and returns its value as JSON.
func (r *Runner) eval(ctx context.Context, expr string) (json.RawMessage, error) {
	res, err := r.B.Call(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true})
	if err != nil {
		return nil, err
	}
	var out struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		Exception *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	if out.Exception != nil {
		d := out.Exception.Exception.Description
		if d == "" {
			d = out.Exception.Text
		}
		return nil, errors.New(d)
	}
	return out.Result.Value, nil
}

// poll evaluates expr until it gives something other than null/false, or the time is up.
func (r *Runner) poll(ctx context.Context, expr string, ms int) (json.RawMessage, error) {
	if ms == 0 {
		ms = DefaultTimeoutMs
	}
	deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
	var last error
	for {
		v, err := r.eval(ctx, expr)
		last = err
		if err == nil {
			if s := strings.TrimSpace(string(v)); s != "" && s != "null" && s != "false" {
				return v, nil
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			if last != nil {
				return nil, fmt.Errorf("%dms 待ちましたが成功しませんでした（最後のエラー: %v）", ms, last)
			}
			return nil, fmt.Errorf("%dms 待ちましたが見つかりませんでした", ms)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Run does the steps in order and stops at the first that fails; the error says which.
func (r *Runner) Run(ctx context.Context, steps []Step) error {
	for i, s := range steps {
		if err := r.do(ctx, s); err != nil {
			return fmt.Errorf("手順 %d (%s %s): %w", i+1, s.Do, s.describe(), err)
		}
	}
	return nil
}

func (r *Runner) say(format string, a ...any) { fmt.Fprintf(r.Out, format+"\n", a...) }

func (r *Runner) do(ctx context.Context, s Step) error {
	switch s.Do {
	case "goto":
		r.eval(ctx, "window.__kanboMark=1") // gone once a new document has loaded
		res, err := r.B.Call(ctx, "Page.navigate", map[string]any{"url": s.URL})
		if err != nil {
			return err
		}
		var nav struct {
			LoaderID  string `json:"loaderId"`
			ErrorText string `json:"errorText"`
		}
		json.Unmarshal(res, &nav)
		if nav.ErrorText != "" {
			return errors.New(nav.ErrorText)
		}
		cond := "document.readyState==='complete'"
		if nav.LoaderID != "" { // a new document; a change of # alone keeps the old one
			cond = "!window.__kanboMark&&" + cond
		}
		if _, err := r.poll(ctx, cond, s.TimeoutMs); err != nil {
			return err
		}
		r.say("goto: %s", s.URL)
	case "wait":
		if _, err := r.poll(ctx, findExpr(s)+"!==null", s.TimeoutMs); err != nil {
			return err
		}
		r.say("wait: %s", s.describe())
	case "click":
		v, err := r.poll(ctx, "(function(){var e="+findExpr(s)+";if(!e)return null;e.scrollIntoView({block:'center',inline:'center'});"+
			"var r=e.getBoundingClientRect();return {x:r.left+r.width/2,y:r.top+r.height/2}})()", s.TimeoutMs)
		if err != nil {
			return err
		}
		var p struct{ X, Y float64 }
		json.Unmarshal(v, &p)
		for _, ev := range []map[string]any{{"type": "mouseMoved"}, {"type": "mousePressed", "button": "left", "clickCount": 1}, {"type": "mouseReleased", "button": "left", "clickCount": 1}} {
			ev["x"], ev["y"] = p.X, p.Y
			if _, err := r.B.Call(ctx, "Input.dispatchMouseEvent", ev); err != nil {
				return err
			}
		}
		r.say("click: %s", s.describe())
	case "type":
		sel := "e.focus();" + map[bool]string{false: "if(e.select)e.select();", true: "if(e.setSelectionRange&&e.value!==undefined)e.setSelectionRange(e.value.length,e.value.length);"}[s.Append]
		if _, err := r.poll(ctx, "(function(){var e="+findExpr(s)+";if(!e)return null;"+sel+"return true})()", s.TimeoutMs); err != nil {
			return err
		}
		if _, err := r.B.Call(ctx, "Input.insertText", map[string]any{"text": s.Value}); err != nil {
			return err
		}
		r.say("type: %s", s.describe())
	case "key":
		k := keys[s.Key]
		for _, t := range []string{"keyDown", "keyUp"} {
			ev := map[string]any{"type": t, "key": k.key, "code": k.code, "windowsVirtualKeyCode": k.vk}
			if t == "keyDown" && k.text != "" {
				ev["text"] = k.text
			}
			if _, err := r.B.Call(ctx, "Input.dispatchKeyEvent", ev); err != nil {
				return err
			}
		}
		r.say("key: %s", s.Key)
	case "text", "html":
		prop := map[string]string{"text": "innerText", "html": "outerHTML"}[s.Do]
		target := "document.documentElement"
		if s.Do == "text" {
			target = "document.body"
		}
		if s.Selector != "" || s.Text != "" {
			target = findExpr(s)
		}
		v, err := r.poll(ctx, "(function(){var e="+target+";return e?e."+prop+":null})()", s.TimeoutMs)
		if err != nil {
			return err
		}
		var str string
		json.Unmarshal(v, &str)
		r.say("%s: %s", s.Do, truncate(str, 6000))
	case "eval":
		v, err := r.eval(ctx, s.Value)
		if err != nil {
			return err
		}
		r.say("eval: %s", truncate(string(v), 6000))
	case "sleep":
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(s.Ms) * time.Millisecond):
		}
	case "screenshot":
		p, err := r.Shot(ctx, s.Name)
		if err != nil {
			return err
		}
		r.say("screenshot: %s", p)
	}
	return nil
}

// Shot saves the page as NAME.png in the output folder and returns its path.
func (r *Runner) Shot(ctx context.Context, name string) (string, error) {
	res, err := r.B.Call(ctx, "Page.captureScreenshot", map[string]any{"format": "png"})
	if err != nil {
		return "", err
	}
	var out struct{ Data string }
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(r.OutDir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(r.OutDir, name+".png")
	return p, os.WriteFile(p, data, 0o644)
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
