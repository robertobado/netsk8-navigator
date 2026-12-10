package api

import (
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #104: a column the summary row doesn't carry comes back in the same list
// call — not one get_manifest per item.
func TestMCPListFields(t *testing.T) {
	priority := int32(7)
	s := newTestServer(t,
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "prod"}, Data: map[string]string{"mode": "blue"}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "prod"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app:1"}, {Name: "proxy", Image: "envoy:2"}}, Priority: &priority},
		},
	)
	enableMCP(s, false)
	session := mcpConnect(t, s)
	rows := func(tool string, args map[string]any) []map[string]any {
		t.Helper()
		text, isErr := toolText(t, session, tool, args)
		if isErr {
			t.Fatalf("%s: %s", tool, text)
		}
		var out []map[string]any
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, text)
		}
		return out
	}

	cms := rows("list_resources", map[string]any{"context": "test", "resource": "configmaps", "fields": []string{".data.mode", ".data.missing"}})
	f, _ := cms[0]["fields"].(map[string]any)
	if len(cms) != 1 || cms[0]["name"] != "app" || f[".data.mode"] != "blue" || f[".data.missing"] != nil {
		t.Errorf("configmap rows = %v", cms)
	}
	if _, has := f[".data.missing"]; !has {
		t.Error("a path with no value should still be listed, as null")
	}

	pods := rows("list_pods", map[string]any{"context": "test", "compact": true, "fields": []string{".spec.containers[].image", ".spec.priority"}})
	f, _ = pods[0]["fields"].(map[string]any)
	images, _ := f[".spec.containers[].image"].([]any)
	if len(images) != 2 || images[1] != "envoy:2" || f[".spec.priority"] != float64(7) {
		t.Errorf("compact pod rows keep the picked fields: %v", pods)
	}
	if _, has := pods[0]["containers"]; has {
		t.Error("compact still drops the per-container detail")
	}

	// Without fields the rows are what they always were.
	if plain := rows("list_resources", map[string]any{"context": "test", "resource": "configmaps"}); plain[0]["fields"] != nil {
		t.Errorf("no fields asked, got %v", plain[0])
	}
	if text, isErr := toolText(t, session, "list_pods", map[string]any{"context": "test", "fields": []string{".spec.["}}); !isErr || !strings.Contains(text, "not a jq path") {
		t.Errorf("a bad path is a 400 naming it, got isErr=%v %s", isErr, text)
	}
}

func TestMCPListFields_CRD(t *testing.T) {
	crd := apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "secretproviderclasses.secrets-store.csi.x-k8s.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "secrets-store.csi.x-k8s.io", Scope: apiextensionsv1.NamespaceScoped,
			Names:    apiextensionsv1.CustomResourceDefinitionNames{Kind: "SecretProviderClass", Plural: "secretproviderclasses"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true}},
		},
	}
	instance := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "secrets-store.csi.x-k8s.io/v1", "kind": "SecretProviderClass",
		"metadata": map[string]any{"name": "azure-kv", "namespace": "prod"},
		"spec":     map[string]any{"provider": "azure", "replicas": int64(2)},
	}}
	s := newTestServerWithCRDs(t, []apiextensionsv1.CustomResourceDefinition{crd}, instance)
	enableMCP(s, false)
	session := mcpConnect(t, s)
	text, isErr := toolText(t, session, "list_crd_resources", map[string]any{
		"context": "test", "group": "secrets-store.csi.x-k8s.io", "version": "v1", "resource": "secretproviderclasses",
		"fields": []string{".spec.provider", ".spec.replicas"},
		"filter": map[string]any{"jq": `.[] | .fields | [.[".spec.provider"], .[".spec.replicas"]]`},
	})
	if isErr || text != `["azure",2]` {
		t.Errorf("CRD fields = %q (err %v)", text, isErr)
	}
}
