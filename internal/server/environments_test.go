package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"kanbo/internal/store"
)

func TestEnvironmentAndRuleEndpoints(t *testing.T) {
	_, h := newTestServer(t)
	call := func(method, path, body string, out any) int {
		t.Helper()
		w := do(h, method, path, body, jsonCT)
		if out != nil && w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatalf("%s %s: %v: %s", method, path, err, w.Body.String())
			}
		}
		return w.Code
	}
	var env struct {
		Environment store.Environment `json:"environment"`
	}
	if got := call("POST", "/api/environments", `{"name":"このPC","kind":"local","max_parallel":1,"enabled":true,"default":true,"workdirs":["D:\\workspace"]}`, &env); got != http.StatusOK {
		t.Fatalf("create environment: %d", got)
	}
	id := env.Environment.ID
	if id == "" || !env.Environment.Default || len(env.Environment.Workdirs) != 1 {
		t.Fatalf("created: %+v", env.Environment)
	}
	for name, body := range map[string]string{
		"no name":             `{"kind":"local","max_parallel":1}`,
		"unknown kind":        `{"name":"x","kind":"cloud","max_parallel":1}`,
		"agent not installed": `{"name":"x","kind":"local","max_parallel":1,"agent":"codex"}`,
	} {
		if got := call("POST", "/api/environments", body, nil); got != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, got)
		}
	}
	if got := call("PUT", "/api/environments/"+id, `{"name":"このPC（改）","kind":"local","max_parallel":2,"enabled":true,"default":true,"agent":"claude:sonnet"}`, &env); got != http.StatusOK ||
		env.Environment.Name != "このPC（改）" || env.Environment.MaxParallel != 2 {
		t.Fatalf("update: %d %+v", got, env.Environment)
	}
	if got := call("PUT", "/api/environments/env_nope", `{"name":"x","kind":"local","max_parallel":1}`, nil); got != http.StatusNotFound {
		t.Errorf("update unknown: %d, want 404", got)
	}

	var rule struct {
		Rule store.Rule `json:"rule"`
	}
	if got := call("POST", "/api/rules", `{"name":"x","environment_id":"env_nope","enabled":true}`, nil); got != http.StatusBadRequest {
		t.Errorf("rule for unknown environment: %d, want 400", got)
	}
	if got := call("POST", "/api/rules", `{"name":"Docker","keywords":"docker","environment_id":"`+id+`","enabled":true}`, &rule); got != http.StatusOK || rule.Rule.Position != 1 {
		t.Fatalf("create rule: %d %+v", got, rule.Rule)
	}
	first := rule.Rule.ID
	if got := call("POST", "/api/rules", `{"name":"二つ目","environment_id":"`+id+`","enabled":true}`, &rule); got != http.StatusOK || rule.Rule.Position != 2 {
		t.Fatalf("second rule: %d %+v", got, rule.Rule)
	}
	if got := call("POST", "/api/rules/"+rule.Rule.ID+"/move", `{"up":true}`, nil); got != http.StatusOK {
		t.Fatalf("move: %d", got)
	}
	var list struct {
		Environments []store.Environment `json:"environments"`
		Rules        []store.Rule        `json:"rules"`
	}
	if got := call("GET", "/api/environments", "", &list); got != http.StatusOK || len(list.Environments) != 1 || len(list.Rules) != 2 || list.Rules[0].ID != rule.Rule.ID {
		t.Fatalf("list: %d %+v", got, list)
	}

	var route store.Route
	if got := call("GET", "/api/route?text="+url.QueryEscape("何かを直す")+"&repo=", "", &route); got != http.StatusOK || route.EnvID != id || !strings.Contains(route.Note, "二つ目") {
		t.Fatalf("route: %d %+v", got, route)
	}

	if got := call("DELETE", "/api/environments/"+id, `{}`, nil); got != http.StatusConflict {
		t.Errorf("delete an environment that rules use: %d, want 409", got)
	}
	for _, rid := range []string{first, rule.Rule.ID} {
		if got := call("DELETE", "/api/rules/"+rid, `{}`, nil); got != http.StatusOK {
			t.Errorf("delete rule: %d", got)
		}
	}
	if got := call("DELETE", "/api/rules/"+first, `{}`, nil); got != http.StatusNotFound {
		t.Errorf("delete rule twice: %d, want 404", got)
	}
	if got := call("DELETE", "/api/environments/"+id, `{}`, nil); got != http.StatusOK {
		t.Errorf("delete environment: %d", got)
	}
	if got := call("POST", "/api/steps/step_nope/decision", `{"allow":true}`, nil); got != http.StatusNotFound {
		t.Errorf("decision on unknown step: %d, want 404", got)
	}
	if got := call("PUT", "/api/steps/step_nope/environment", `{"environment_id":""}`, nil); got != http.StatusNotFound {
		t.Errorf("override on unknown step: %d, want 404", got)
	}
}
