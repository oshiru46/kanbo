package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAddEventWithImage(t *testing.T) {
	_, h := newTestServer(t)
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89"
	enc := base64.StdEncoding.EncodeToString([]byte(png))
	rec := do(h, "POST", "/api/events", `{"text":"ここがおかしい","images":["data:image/png;base64,`+enc+`"]}`, jsonCT)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Event struct{ Images []string }
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Event.Images) != 1 {
		t.Fatalf("images: %s", rec.Body)
	}
	got := do(h, "GET", "/api/images/"+out.Event.Images[0], "", nil)
	if got.Code != 200 || got.Header().Get("Content-Type") != "image/png" || got.Body.String() != png {
		t.Fatalf("serve: %d %s", got.Code, got.Header().Get("Content-Type"))
	}
	bad := base64.StdEncoding.EncodeToString([]byte("<script>alert(1)</script>"))
	if c := do(h, "POST", "/api/events", `{"text":"x","images":["`+bad+`"]}`, jsonCT).Code; c != http.StatusBadRequest {
		t.Errorf("non-image accepted: %d", c)
	}
	if c := do(h, "POST", "/api/events", `{"text":"x","images":["`+strings.Repeat("A", 8)+`"]}`, jsonCT).Code; c != http.StatusBadRequest {
		t.Errorf("garbage accepted: %d", c)
	}
}
