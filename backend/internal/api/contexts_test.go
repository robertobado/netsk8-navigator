package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/robertobado/netsk8-navigator/backend/internal/kube"
)

const prodARN = "arn:aws:eks:us-east-1:123456789012:cluster/prod"

func multiContextServer(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	s.mgr.(*fakeManager).contexts = []kube.ContextInfo{ //nolint:forcetypeassert // newTestServer builds a fakeManager
		{Name: "test", Cluster: "test", Current: true},
		{Name: prodARN, Cluster: prodARN, Alias: "prod", ContextMeta: kube.ContextMeta{Provider: "eks", Account: "123456789012", Region: "us-east-1", ClusterName: "prod", ARN: prodARN}},
	}
	return s
}

// An alias works wherever a context name does, a hand-set one included, and
// list_contexts shows each with the cloud metadata.
func TestMCPContextAliases(t *testing.T) {
	s := multiContextServer(t)
	if rec := doRequest(t, s, http.MethodPut, "/api/mcp/gate", `{"enabled":true,"contextAliases":{"test":"lab"}}`); rec.Code != http.StatusOK {
		t.Fatalf("setting an alias: %d %s", rec.Code, rec.Body)
	}
	session := mcpConnect(t, s)

	text, _ := toolText(t, session, "list_contexts", nil)
	var infos []kube.ContextInfo
	if err := json.Unmarshal([]byte(text), &infos); err != nil {
		t.Fatal(err)
	}
	if infos[0].Alias != "lab" || infos[1].Alias != "prod" || infos[1].Account != "123456789012" || infos[1].ARN != prodARN {
		t.Errorf("list_contexts = %+v", infos)
	}
	for _, ctxArg := range []string{"lab", "PROD", prodARN} {
		if text, isErr := toolText(t, session, "get_overview", map[string]any{"context": ctxArg}); isErr || !strings.Contains(text, "nodes") {
			t.Errorf("get_overview context=%q: isErr=%v %s", ctxArg, isErr, text)
		}
	}
	if _, isErr := toolText(t, session, "get_overview", map[string]any{"context": "nope"}); !isErr {
		t.Error("an unknown name is still rejected")
	}

	// "" clears the hand-set alias; ambiguous ones are refused.
	for body, want := range map[string]int{
		`{"contextAliases":{"test":"` + prodARN + `"}}`:         http.StatusBadRequest, // another context's name
		`{"contextAliases":{"test":"x","` + prodARN + `":"X"}}`: http.StatusBadRequest, // shared
		`{"contextAliases":{"test":""}}`:                        http.StatusOK,
	} {
		if rec := doRequest(t, s, http.MethodPut, "/api/mcp/gate", body); rec.Code != want {
			t.Errorf("PUT %s = %d, want %d (%s)", body, rec.Code, want, rec.Body)
		}
	}
	if got := s.contextList()[0].Alias; got != "" {
		t.Errorf("cleared alias still %q", got)
	}
}

// contexts compares clusters in one call; one blocked or failing context
// fills its own slot with the error instead of failing the call.
func TestMCPMultiContextOverviewAndIssues(t *testing.T) {
	s := multiContextServer(t)
	enableMCP(s, false)
	s.mcpFlags.set(true, false, nil, map[string]bool{"test": true}, nil) // reads off for "test"
	session := mcpConnect(t, s)

	text, isErr := toolText(t, session, "get_overview", map[string]any{"contexts": []string{"test", "prod"}})
	if isErr {
		t.Fatal(text)
	}
	var got map[string]map[string]any
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	if !strings.Contains(got["test"]["error"].(string), "disabled") { //nolint:forcetypeassert // a failed assertion panics the test, which is fine
		t.Errorf("blocked context slot = %v", got["test"])
	}
	if _, ok := got[prodARN]["nodes"]; !ok {
		t.Errorf("the alias is answered under the context name: %v", got)
	}

	text, isErr = toolText(t, session, "get_issues", map[string]any{"contexts": []string{"prod"}, "filter": map[string]any{"jq": `to_entries[] | .key`, "raw": true}})
	if isErr || text != prodARN {
		t.Errorf("get_issues contexts = %q (err %v)", text, isErr)
	}
	if text, isErr := toolText(t, session, "get_issues", map[string]any{}); !isErr || !strings.Contains(text, "context is required") {
		t.Errorf("neither context nor contexts: isErr=%v %s", isErr, text)
	}
	many := make([]string, maxMultiContexts+1)
	for i := range many {
		many[i] = "prod"
	}
	if text, isErr := toolText(t, session, "get_overview", map[string]any{"contexts": many}); !isErr || !strings.Contains(text, "at most") {
		t.Errorf("too many contexts: isErr=%v %s", isErr, text)
	}
}
