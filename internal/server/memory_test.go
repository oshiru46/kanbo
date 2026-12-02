package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"kanbo/internal/store"
)

func TestMemoryEndpoints(t *testing.T) {
	_, h := newTestServer(t)
	var one struct {
		Memory store.Memory `json:"memory"`
	}
	w := do(h, "POST", "/api/memories", `{"text":"  確定申告は\n毎年している "}`, jsonCT)
	if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil || w.Code != http.StatusOK || one.Memory.Text != "確定申告は 毎年している" || one.Memory.Origin != store.MemoryByHuman {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	id := one.Memory.ID
	for name, body := range map[string]string{"empty": `{"text":" "}`, "too long": `{"text":"` + strings.Repeat("あ", store.MaxMemoryText+1) + `"}`} {
		if w := do(h, "POST", "/api/memories", body, jsonCT); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}
	if w := do(h, "PUT", "/api/memories/"+id, `{"text":"確定申告は2025年分からしている"}`, jsonCT); w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "PUT", "/api/memories/mem_nope", `{"text":"x"}`, jsonCT); w.Code != http.StatusNotFound {
		t.Errorf("update unknown: %d, want 404", w.Code)
	}
	var list struct {
		Memories []store.Memory `json:"memories"`
	}
	w = do(h, "GET", "/api/memories", "", jsonCT)
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Memories) != 1 || list.Memories[0].Text != "確定申告は2025年分からしている" {
		t.Fatalf("list: %s", w.Body.String())
	}
	if w := do(h, "DELETE", "/api/memories/"+id, `{}`, jsonCT); w.Code != http.StatusOK {
		t.Errorf("delete: %d", w.Code)
	}
	if w := do(h, "DELETE", "/api/memories/"+id, `{}`, jsonCT); w.Code != http.StatusNotFound {
		t.Errorf("delete twice: %d, want 404", w.Code)
	}
}
