package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestWriteError_NarrowsBadGatewayToTheAPIServersStatus(t *testing.T) {
	gr := schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "httproutes"}
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"RBAC denial is a 403", apierrors.NewForbidden(gr, "", errors.New("cannot list")), http.StatusForbidden},
		{"missing object is a 404", apierrors.NewNotFound(gr, "web"), http.StatusNotFound},
		{"conflict is a 409", apierrors.NewConflict(gr, "web", errors.New("stale")), http.StatusConflict},
		{"wrapped status still maps", fmt.Errorf("listing: %w", apierrors.NewForbidden(gr, "", errors.New("no"))), http.StatusForbidden},
		{"expired credentials stay 502", apierrors.NewUnauthorized("token expired"), http.StatusBadGateway},
		{"apiserver 500 stays 502", apierrors.NewInternalError(errors.New("etcd")), http.StatusBadGateway},
		{"plain network error stays 502", errors.New("dial tcp: i/o timeout"), http.StatusBadGateway},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeError(rec, http.StatusBadGateway, c.err)
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d", rec.Code, c.want)
			}
		})
	}

	rec := httptest.NewRecorder()
	writeError(rec, http.StatusBadRequest, apierrors.NewNotFound(gr, "web"))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("an explicit non-502 status must be kept, got %d", rec.Code)
	}
}

func TestWithGVRHint(t *testing.T) {
	gr := schema.GroupResource{Group: "argoproj.io", Resource: "applicationz"}

	// The apiserver's answer for a resource path that doesn't exist: a 404
	// with no object name in its details.
	noSuchResource := apierrors.NewGenericServerResponse(http.StatusNotFound, "get", gr, "", "", 0, false)
	got := withGVRHint(noSuchResource)
	if !strings.Contains(got.Error(), "list_crd_kinds") {
		t.Errorf("missing GVR should point at list_crd_kinds, got %q", got)
	}
	if !apierrors.IsNotFound(got) {
		t.Error("the hint must keep the NotFound status reachable for writeError")
	}

	missingObject := apierrors.NewNotFound(gr, "web")
	if withGVRHint(missingObject) != missingObject {
		t.Error("a missing named object already says what's missing; it should be left alone")
	}
	forbidden := apierrors.NewForbidden(gr, "", errors.New("no"))
	if withGVRHint(forbidden) != forbidden {
		t.Error("only NotFound gets the hint")
	}
}

func TestOutputFilter_GrepActsPerItemOnAJSONList(t *testing.T) {
	// The REST views are single-line JSON — before, a grep matched that one
	// line and returned the whole list.
	body := []byte(`[{"name":"otel-collector-0","status":"Running"},{"name":"web-1","status":"Running"},{"name":"otel-agent-x","status":"Pending"}]`)

	got, err := (outputFilter{Grep: "otel"}).apply(body, false)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"name":"otel-collector-0","status":"Running"}` + "\n" + `{"name":"otel-agent-x","status":"Pending"}` + "\n"
	if string(got) != want {
		t.Errorf("grep otel =>\n%s\nwant\n%s", got, want)
	}

	got, err = (outputFilter{GrepV: "otel", Count: true}).apply(body, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "1" {
		t.Errorf("grepV+count = %q, want 1 item", got)
	}

	wrapped := []byte(`{"items":[{"name":"a"},{"name":"b"}],"total":5,"returned":2}`)
	got, err = (outputFilter{Head: 1}).apply(wrapped, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"name":"a"}`+"\n" {
		t.Errorf("head on an {items} result = %q, want its first item", got)
	}

	single := []byte(`{"name":"a","labels":{"x":"y"}}`)
	got, err = (outputFilter{Grep: "name"}).apply(single, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(single) {
		t.Errorf("a single object isn't a list and must not be split, got %q", got)
	}
}

func TestOutputFilter_JqItemsOnABareArray(t *testing.T) {
	body := []byte(`[{"name":"a","status":"Running"},{"name":"b","status":"Pending"}]`)
	cases := map[string]string{
		".items[] | .name": "\"a\"\n\"b\"",
		"(.items // .)[] | select(.status==\"Pending\") | .name": `"b"`,
		".items | length": "2",
		".[0].name":       `"a"`,
	}
	for program, want := range cases {
		got, err := (outputFilter{Jq: program}).apply(body, false)
		if err != nil {
			t.Errorf("jq %q: %v", program, err)
			continue
		}
		if string(got) != want {
			t.Errorf("jq %q => %q, want %q", program, got, want)
		}
	}
}

func TestOutputFilter_JqRuntimeErrorNamesTheInputShape(t *testing.T) {
	body := []byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Application","spec":{}}`)
	_, err := (outputFilter{Jq: ".status.resources | keys"}).apply(body, false)
	if err == nil {
		t.Fatal("keys over null should fail")
	}
	if !strings.Contains(err.Error(), "[apiVersion, kind, spec]") {
		t.Errorf("error should list the input's top-level keys, got %q", err)
	}
}

func TestOutputFilter_RawEmitsStringsUnquoted(t *testing.T) {
	body := []byte(`[{"name":"a","ns":"x"},{"name":"b","ns":"y"}]`)
	got, err := (outputFilter{Jq: ".[] | [.name, .ns] | @tsv", Raw: true}).apply(body, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "a\tx\nb\ty" {
		t.Errorf("raw @tsv = %q", got)
	}
	got, err = (outputFilter{Jq: ".[] | [.name, .ns] | @tsv"}).apply(body, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), `"a\tx"`) {
		t.Errorf("without raw the output stays JSON, got %q", got)
	}
}

func TestOutputFilter_DefaultCap(t *testing.T) {
	body := []byte(strings.Repeat("x", defaultMaxBytes+5000))
	got, err := (outputFilter{}).apply(body, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > defaultMaxBytes+200 || !strings.Contains(string(got), "truncated") {
		t.Errorf("an uncapped %d-byte result came back at %d bytes", len(body), len(got))
	}
	got, err = (outputFilter{MaxBytes: defaultMaxBytes * 2}).apply(body, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(body) {
		t.Error("an explicit maxBytes overrides the default")
	}
}

func TestCRDDetail_ArgoApplicationAndGenericStatus(t *testing.T) {
	app := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": "web", "namespace": "argocd"},
		"status": map[string]any{
			"sync":           map[string]any{"status": "OutOfSync", "revision": "0123456789abcdef0123456789abcdef01234567"},
			"health":         map[string]any{"status": "Degraded", "message": "deployment web exceeded its progress deadline"},
			"operationState": map[string]any{"phase": "Failed"},
		},
	}}
	d := crdDetail(app)
	got := map[string]string{}
	for _, c := range d.Status {
		got[c.Label] = c.Value + "/" + c.Tone
	}
	for label, want := range map[string]string{"Sync": "OutOfSync/warn", "Health": "Degraded/err", "Revision": "0123456/muted", "Last operation": "Failed/err"} {
		if got[label] != want {
			t.Errorf("%s chip = %q, want %q", label, got[label], want)
		}
	}

	worker := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "spark.example.com/v1", "kind": "CloudflareWorker",
		"metadata": map[string]any{"name": "w"},
		"status":   map[string]any{"phase": "Failed", "message": "script upload rejected"},
	}}
	d = crdDetail(worker)
	if len(d.Status) == 0 || d.Status[0].Label != "Phase" || d.Status[0].Tone != "err" {
		t.Errorf("generic status.phase chip missing: %+v", d.Status)
	}
	var msg string
	for _, s := range d.Sections {
		if s.Title == "Status" {
			msg = s.Items[0].Value
		}
	}
	if msg != "script upload rejected" {
		t.Errorf("status.message section = %q", msg)
	}
}

func TestListNamespace_AllMeansEveryNamespace(t *testing.T) {
	for in, want := range map[string]string{"all": "", "ALL": "", "*": "", "": "", "argocd": "argocd"} {
		if got := listNamespace(in); got != want {
			t.Errorf("listNamespace(%q) = %q, want %q", in, got, want)
		}
	}
	if got := withListQuery("/x", "all", "", "", nil); got != "/x" {
		t.Errorf("namespace all should drop the filter, got %q", got)
	}
}

func TestCRDRowStatus(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		want string
	}{
		{"argo application", map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
			"status": map[string]any{"sync": map[string]any{"status": "Synced"}, "health": map[string]any{"status": "Healthy"}}}, "Synced/Healthy"},
		{"phase", map[string]any{"apiVersion": "x.io/v1", "kind": "Worker", "status": map[string]any{"phase": "Failed"}}, "Failed"},
		{"ready condition", map[string]any{"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "DoesNotExist"}}}}, "NotReady: DoesNotExist"},
		{"no status", map[string]any{"apiVersion": "x.io/v1", "kind": "Thing"}, ""},
		{"status.status string", map[string]any{"kind": "Worker", "status": map[string]any{"status": "Deployed"}}, "Deployed"},
		{"ready bool", map[string]any{"kind": "Worker", "status": map[string]any{"ready": false}}, "NotReady"},
		{"available condition, no ready", map[string]any{"kind": "Worker", "status": map[string]any{"conditions": []any{
			map[string]any{"type": "Progressing", "status": "True"},
			map[string]any{"type": "Available", "status": "False", "reason": "MinimumReplicasUnavailable"}}}}, "NotAvailable: MinimumReplicasUnavailable"},
		{"crossplane ready wins over synced", map[string]any{"kind": "Bucket", "status": map[string]any{"conditions": []any{
			map[string]any{"type": "Synced", "status": "True"},
			map[string]any{"type": "Ready", "status": "True"}}}}, "Ready"},
		{"unknown types: latest transition", map[string]any{"kind": "Worker", "status": map[string]any{"conditions": []any{
			map[string]any{"type": "RouteBound", "status": "True", "lastTransitionTime": "2026-12-01T00:00:00Z"},
			map[string]any{"type": "ScriptUploaded", "status": "False", "reason": "AuthError", "lastTransitionTime": "2026-12-09T00:00:00Z"}}}}, "NotScriptUploaded: AuthError"},
		{"ready unknown", map[string]any{"kind": "Worker", "status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": "Unknown"}}}}, "ReadyUnknown"},
	}
	for _, c := range cases {
		if got := crdRowStatus(&unstructured.Unstructured{Object: c.obj}); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestHandleNodes_CloudPlacementFields(t *testing.T) {
	s := newTestServer(t, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "ip-10-0-1-5", Labels: map[string]string{
			"node.kubernetes.io/instance-type": "m6i.large",
			"topology.kubernetes.io/zone":      "us-east-1a",
			"eks.amazonaws.com/nodegroup":      "general",
			"eks.amazonaws.com/capacityType":   "SPOT",
		}},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OSImage: "Bottlerocket OS 1.20"}},
	})
	rec := doRequest(t, s, "GET", "/api/contexts/test/nodes", "")
	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("rows = %s (%v)", rec.Body.String(), err)
	}
	for k, want := range map[string]string{"instanceType": "m6i.large", "zone": "us-east-1a", "nodePool": "general", "capacityType": "SPOT", "osImage": "Bottlerocket OS 1.20"} {
		if rows[0][k] != want {
			t.Errorf("%s = %v, want %q", k, rows[0][k], want)
		}
	}
	if _, ok := rows[0]["imageId"]; ok {
		t.Error("absent labels should be omitted, not empty")
	}
}

func TestMCP_ResourceAndKindAreInterchangeable(t *testing.T) {
	s := newTestServer(t,
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cfg-a", Namespace: "prod"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "otel-cfg", Namespace: "prod"}},
	)
	enableMCP(s, false)
	session := mcpConnect(t, s)
	call := func(name string, args map[string]any) string {
		t.Helper()
		args["context"] = "test"
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError {
			t.Fatalf("%s %v: tool error %+v", name, args, res.Content[0])
		}
		return strings.TrimSpace(res.Content[0].(*mcp.TextContent).Text) //nolint:forcetypeassert // text result
	}

	if got := call("list_resources", map[string]any{"kind": "ConfigMap", "namespace": "all", "filter": map[string]any{"jq": ".items | length"}}); got != "2" {
		t.Errorf("list_resources kind=ConfigMap ns=all .items|length => %q, want 2", got)
	}
	if got := call("list_resources", map[string]any{"resource": "cm", "filter": map[string]any{"grep": "otel"}}); strings.Count(got, "\n") != 0 || !strings.Contains(got, "otel-cfg") {
		t.Errorf("grep should keep just the matching row, got %q", got)
	}
	if got := call("get_manifest", map[string]any{"resource": "configmaps", "namespace": "prod", "name": "cfg-a", "filter": map[string]any{"jq": ".metadata.name"}}); !strings.Contains(got, "cfg-a") {
		t.Errorf("get_manifest resource=configmaps => %q", got)
	}
}
