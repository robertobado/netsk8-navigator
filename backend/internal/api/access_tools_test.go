package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func controlledBy(kind, name string) []metav1.OwnerReference {
	yes := true
	return []metav1.OwnerReference{{Kind: kind, Name: name, Controller: &yes}}
}

func TestHandleReferences_AnswersWithTheOwnerToRestart(t *testing.T) {
	envRef := func(secret string) []corev1.Container {
		return []corev1.Container{{Name: "app", Env: []corev1.EnvVar{{
			Name: "DB_PASS", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "password",
			}},
		}}}}
	}
	webSpec := corev1.PodSpec{
		Containers: envRef("db-creds"),
		Volumes:    []corev1.Volume{{Name: "creds", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "db-creds"}}}},
	}
	s := newTestServer(t,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "prod"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: webSpec}}},
		// The Deployment's own ReplicaSet and pod are covered by it.
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "web-abc", Namespace: "prod", OwnerReferences: controlledBy("Deployment", "web")},
			Spec: appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: webSpec}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-abc-1", Namespace: "prod", OwnerReferences: controlledBy("ReplicaSet", "web-abc")}, Spec: webSpec},
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "backup", Namespace: "prod"},
			Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "dump", EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"}}}}}},
			}}}}}},
		// An Argo Rollout's ReplicaSet: the Rollout is what gets restarted.
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "canary-xyz", Namespace: "prod", OwnerReferences: controlledBy("Rollout", "canary")},
			Spec: appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{{Name: "all", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
					{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"}}},
				}}}}},
			}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "debug", Namespace: "prod"},
			Spec: corev1.PodSpec{ImagePullSecrets: []corev1.LocalObjectReference{{Name: "db-creds"}}}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "prod"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: envRef("api-key")}}}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "staging"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: webSpec}}},
	)

	rec := doRequest(t, s, "GET", "/api/contexts/test/references/secret/prod/db-creds", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		References []referenceHit `json:"references"`
		Unchecked  []string       `json:"unchecked"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range out.References {
		got = append(got, h.Kind+"/"+h.Name+": "+strings.Join(h.Via, "; "))
	}
	want := []string{
		"CronJob/backup: envFrom (container dump)",
		"Deployment/web: env DB_PASS (container app, key password); volume creds",
		"Pod/debug: imagePullSecrets",
		"Rollout/canary: projected volume all",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("references =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(out.Unchecked) != 0 {
		t.Errorf("unchecked = %v", out.Unchecked)
	}

	if rec := doRequest(t, s, "GET", "/api/contexts/test/references/deployment/prod/web", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("only secret/configmap are searchable, got %d", rec.Code)
	}
}

func TestMCPCanI_RBACVerdictPlusTheAppsWriteGate(t *testing.T) {
	s := newTestServer(t)
	var asked []authorizationv1.ResourceAttributes
	client := s.mgr.(*fakeManager).client.(*kubernetesfake.Clientset) //nolint:forcetypeassert // newTestServer always builds a fake clientset
	client.PrependReactor("create", "selfsubjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		review := a.(ktesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview) //nolint:forcetypeassert // the reactor is registered for exactly this
		attrs := *review.Spec.ResourceAttributes
		asked = append(asked, attrs)
		review.Status.Allowed = attrs.Resource != "secrets" && (attrs.Verb == "get" || attrs.Verb == "list" || attrs.Verb == "delete")
		if !review.Status.Allowed {
			review.Status.Reason = "no RBAC policy matched"
		}
		return true, review, nil
	})
	enableMCP(s, false)
	session := mcpConnect(t, s)

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "can_i", Arguments: map[string]any{
		"context": "test",
		"checks": []map[string]any{
			{"verb": "list", "resource": "deployments", "namespace": "prod"},
			{"verb": "get", "resource": "secrets", "namespace": "prod"},
			{"verb": "delete", "resource": "pods", "namespace": "prod"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %+v", res.Content[0])
	}
	var answers []map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &answers); err != nil { //nolint:forcetypeassert // text result
		t.Fatal(err)
	}
	if len(answers) != 3 {
		t.Fatalf("answers = %v", answers)
	}
	if asked[0].Group != "apps" {
		t.Errorf("deployments asked with group %q, want apps resolved from discovery", asked[0].Group)
	}
	if answers[0]["allowed"] != true || answers[1]["allowed"] != false || answers[1]["reason"] != "no RBAC policy matched" {
		t.Errorf("RBAC verdicts wrong: %v", answers)
	}
	if _, ok := answers[0]["netsk8"]; ok {
		t.Error("a read verb needs no write-gate note")
	}
	if gate, _ := answers[2]["netsk8"].(string); !strings.Contains(gate, "'Allow write' is off") {
		t.Errorf("delete allowed by RBAC should still say the app's write gate is closed, got %q", gate)
	}
}
