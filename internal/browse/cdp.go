package browse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Browser is a running headless browser with one page, spoken to over the DevTools protocol.
type Browser struct {
	cmd     *exec.Cmd
	profile string
	ws      *wsConn

	mu      sync.Mutex
	next    int
	pending map[int]chan cdpReply
	dead    error
}

type cdpReply struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Launch starts the browser with a throwaway profile in profileDir and connects to its first page.
func Launch(ctx context.Context, program, profileDir string, width, height int) (*Browser, error) {
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	cmd := exec.Command(program, "--headless=new", "--disable-gpu", "--hide-scrollbars", "--no-first-run",
		"--remote-debugging-port=0", "--user-data-dir="+profileDir, fmt.Sprintf("--window-size=%d,%d", width, height), "about:blank")
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("ブラウザを起動できません: %w", err)
	}
	b := &Browser{cmd: cmd, profile: profileDir, pending: map[int]chan cdpReply{}}
	wsURL, err := b.pageURL(ctx)
	if err == nil {
		b.ws, err = wsDial(wsURL)
	}
	if err != nil {
		b.Close()
		return nil, err
	}
	go b.readLoop()
	return b, nil
}

// pageURL waits for the browser to say where it listens, and returns the DevTools URL of its first page.
func (b *Browser) pageURL(ctx context.Context) (string, error) {
	deadline := time.Now().Add(20 * time.Second)
	port := ""
	for port == "" {
		if data, err := os.ReadFile(filepath.Join(b.profile, "DevToolsActivePort")); err == nil {
			if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) > 0 {
				port = strings.TrimSpace(lines[0])
			}
		}
		if port != "" {
			break
		}
		if time.Now().After(deadline) {
			return "", errors.New("ブラウザが DevTools のポートを開きませんでした")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	base := "http://127.0.0.1:" + port
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/json/list")
		if err == nil {
			var list []struct {
				Type string `json:"type"`
				WS   string `json:"webSocketDebuggerUrl"`
			}
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if json.Unmarshal(data, &list) == nil {
				for _, t := range list {
					if t.Type == "page" && t.WS != "" {
						return t.WS, nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "", errors.New("ブラウザのページに接続できませんでした")
}

func (b *Browser) readLoop() {
	for {
		msg, err := b.ws.ReadMessage()
		if err != nil {
			b.mu.Lock()
			b.dead = fmt.Errorf("ブラウザとの接続が切れました: %w", err)
			for id, ch := range b.pending {
				close(ch)
				delete(b.pending, id)
			}
			b.mu.Unlock()
			return
		}
		var m struct {
			ID int `json:"id"`
			cdpReply
		}
		if json.Unmarshal(msg, &m) != nil || m.ID == 0 {
			continue // an event; steps poll instead of listening
		}
		b.mu.Lock()
		if ch, ok := b.pending[m.ID]; ok {
			ch <- m.cdpReply
			delete(b.pending, m.ID)
		}
		b.mu.Unlock()
	}
}

// Call sends one DevTools command and returns its result.
func (b *Browser) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ch := make(chan cdpReply, 1)
	b.mu.Lock()
	if b.dead != nil {
		err := b.dead
		b.mu.Unlock()
		return nil, err
	}
	b.next++
	id := b.next
	b.pending[id] = ch
	b.mu.Unlock()
	req, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err := b.ws.WriteText(req); err != nil {
		return nil, err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			b.mu.Lock()
			defer b.mu.Unlock()
			return nil, b.dead
		}
		if r.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, r.Error.Message)
		}
		return r.Result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close stops the browser and removes its profile.
func (b *Browser) Close() {
	if b.ws != nil {
		b.ws.Close()
	}
	if b.cmd.Process != nil {
		b.cmd.Process.Kill()
		b.cmd.Wait()
	}
	// The browser may hold files for a moment after it is gone.
	for i := 0; i < 10; i++ {
		if os.RemoveAll(b.profile) == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}
