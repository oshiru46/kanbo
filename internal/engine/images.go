package engine

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// writeFile puts a file on the host, making the folder it is in first.
func (h host) writeFile(ctx context.Context, name string, data []byte) error {
	if h.local() {
		if err := os.MkdirAll(h.dir(name), 0o755); err != nil {
			return err
		}
		return os.WriteFile(name, data, 0o644)
	}
	cmd := h.command(ctx, "", nil, "sh", "-c", `mkdir -p -- "$(dirname -- "$1")" && cat > "$1"`, "sh", name)
	cmd.Stdin = strings.NewReader(string(data))
	return cmd.Run()
}

// dir is the folder a path on the host is in.
func (h host) dir(name string) string {
	i := strings.LastIndexAny(name, `/\`)
	if i < 0 {
		return "."
	}
	return name[:i]
}

// attachImages writes the pictures attached to the task's messages into the step's scratch folder (which is
// never committed and is removed when the step ends), and returns what the agent is told about them.
func (e *Engine) attachImages(ctx context.Context, h host, scratch, taskID string) ([]map[string]any, error) {
	d, err := e.Store.GetTaskDetail(ctx, taskID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(d.Sources))
	for _, s := range d.Sources {
		ids = append(ids, s.ID)
	}
	pics, err := e.Store.EventImages(ctx, ids...)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for n, s := range d.Sources {
		for i, p := range pics[s.ID] {
			path := h.join(scratch, "images", fmt.Sprintf("message%d-image%d%s", n+1, i+1, p.Ext()))
			if err := h.writeFile(ctx, path, p.Data); err != nil {
				return nil, err
			}
			out = append(out, map[string]any{"message": n + 1, "path": path, "mime": p.Mime})
		}
	}
	return out, nil
}
