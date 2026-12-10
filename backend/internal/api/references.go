package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// referenceHit is one workload whose pod template uses the Secret/ConfigMap,
// with every place it does.
type referenceHit struct {
	Kind string   `json:"kind"`
	Name string   `json:"name"`
	Via  []string `json:"via"`
}

// handleReferences: GET /api/contexts/{ctx}/references/{kind}/{namespace}/{name}
// Which workloads mount or read a Secret / ConfigMap — what to restart after
// rotating it. Answers with the top-level owner (a Deployment, not its pods).
// Only the object's own namespace is searched: that's all Kubernetes allows a
// pod to reference.
func (s *Server) handleReferences(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	if kind != "secret" && kind != "configmap" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("kind must be secret or configmap, got %q", r.PathValue("kind")))
		return
	}
	client, err := s.mgr.ClientFor(r.PathValue("ctx"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := reqCtx(r)
	defer cancel()

	hits, unchecked := findReferences(ctx, client, r.PathValue("namespace"), kind, r.PathValue("name"))
	writeJSON(w, http.StatusOK, map[string]any{"references": hits, "unchecked": unchecked})
}

// podTemplate is one pod spec to inspect, attributed to whoever should be
// restarted for it.
type podTemplate struct {
	kind, name string
	owner      *metav1.OwnerReference
	spec       *corev1.PodSpec
}

// walkedOwners are the kinds findReferences inspects itself: a template whose
// controller is one of these is covered by that owner's own template.
var walkedOwners = map[string]bool{
	"Deployment": true, "StatefulSet": true, "DaemonSet": true, "CronJob": true,
	"ReplicaSet": true, "Job": true,
}

func findReferences(ctx context.Context, client kubernetes.Interface, ns, kind, name string) (hits []referenceHit, unchecked []string) {
	hits = []referenceHit{}
	templates, unchecked := podTemplates(ctx, client, ns)

	byKey := map[string]*referenceHit{}
	var order []string
	for _, t := range templates {
		hitKind, hitName := t.kind, t.name
		if t.owner != nil {
			if walkedOwners[t.owner.Kind] {
				continue
			}
			// Owned by something we don't walk (an Argo Rollout, an
			// operator's CRD): that owner is what gets restarted.
			hitKind, hitName = t.owner.Kind, t.owner.Name
		}
		via := refsInPodSpec(t.spec, kind, name)
		if len(via) == 0 {
			continue
		}
		key := hitKind + "/" + hitName
		h, ok := byKey[key]
		if !ok {
			h = &referenceHit{Kind: hitKind, Name: hitName}
			byKey[key] = h
			order = append(order, key)
		}
		for _, v := range via {
			h.Via = appendUnique(h.Via, v)
		}
	}
	sort.Strings(order)
	for _, k := range order {
		hits = append(hits, *byKey[k])
	}
	return hits, unchecked
}

// podTemplates lists every pod-spec carrier in ns. A kind this context can't
// list (RBAC) is named in unchecked rather than failing the whole answer.
func podTemplates(ctx context.Context, client kubernetes.Interface, ns string) (out []podTemplate, unchecked []string) {
	unchecked = []string{}
	opts := metav1.ListOptions{}
	fail := func(what string, err error) { unchecked = append(unchecked, what+": "+err.Error()) }

	if l, err := client.AppsV1().Deployments(ns).List(ctx, opts); err != nil {
		fail("deployments", err)
	} else {
		for i := range l.Items {
			o := &l.Items[i]
			out = append(out, podTemplate{"Deployment", o.Name, metav1.GetControllerOf(o), &o.Spec.Template.Spec})
		}
	}
	if l, err := client.AppsV1().StatefulSets(ns).List(ctx, opts); err != nil {
		fail("statefulsets", err)
	} else {
		for i := range l.Items {
			o := &l.Items[i]
			out = append(out, podTemplate{"StatefulSet", o.Name, metav1.GetControllerOf(o), &o.Spec.Template.Spec})
		}
	}
	if l, err := client.AppsV1().DaemonSets(ns).List(ctx, opts); err != nil {
		fail("daemonsets", err)
	} else {
		for i := range l.Items {
			o := &l.Items[i]
			out = append(out, podTemplate{"DaemonSet", o.Name, metav1.GetControllerOf(o), &o.Spec.Template.Spec})
		}
	}
	if l, err := client.BatchV1().CronJobs(ns).List(ctx, opts); err != nil {
		fail("cronjobs", err)
	} else {
		for i := range l.Items {
			o := &l.Items[i]
			out = append(out, podTemplate{"CronJob", o.Name, metav1.GetControllerOf(o), &o.Spec.JobTemplate.Spec.Template.Spec})
		}
	}
	if l, err := client.AppsV1().ReplicaSets(ns).List(ctx, opts); err != nil {
		fail("replicasets", err)
	} else {
		for i := range l.Items {
			o := &l.Items[i]
			out = append(out, podTemplate{"ReplicaSet", o.Name, metav1.GetControllerOf(o), &o.Spec.Template.Spec})
		}
	}
	if l, err := client.BatchV1().Jobs(ns).List(ctx, opts); err != nil {
		fail("jobs", err)
	} else {
		for i := range l.Items {
			o := &l.Items[i]
			out = append(out, podTemplate{"Job", o.Name, metav1.GetControllerOf(o), &o.Spec.Template.Spec})
		}
	}
	if l, err := client.CoreV1().Pods(ns).List(ctx, opts); err != nil {
		fail("pods", err)
	} else {
		for i := range l.Items {
			o := &l.Items[i]
			out = append(out, podTemplate{"Pod", o.Name, metav1.GetControllerOf(o), &o.Spec})
		}
	}
	return out, unchecked
}

// refsInPodSpec names every place spec uses the Secret/ConfigMap called name.
func refsInPodSpec(spec *corev1.PodSpec, kind, name string) []string {
	var via []string
	containers := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
	for _, c := range containers {
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			if ref := e.ValueFrom.SecretKeyRef; kind == "secret" && ref != nil && ref.Name == name {
				via = append(via, fmt.Sprintf("env %s (container %s, key %s)", e.Name, c.Name, ref.Key))
			}
			if ref := e.ValueFrom.ConfigMapKeyRef; kind == "configmap" && ref != nil && ref.Name == name {
				via = append(via, fmt.Sprintf("env %s (container %s, key %s)", e.Name, c.Name, ref.Key))
			}
		}
		for _, ef := range c.EnvFrom {
			if (kind == "secret" && ef.SecretRef != nil && ef.SecretRef.Name == name) ||
				(kind == "configmap" && ef.ConfigMapRef != nil && ef.ConfigMapRef.Name == name) {
				via = append(via, "envFrom (container "+c.Name+")")
			}
		}
	}
	for _, v := range spec.Volumes {
		if (kind == "secret" && v.Secret != nil && v.Secret.SecretName == name) ||
			(kind == "configmap" && v.ConfigMap != nil && v.ConfigMap.Name == name) {
			via = append(via, "volume "+v.Name)
		}
		if v.Projected == nil {
			continue
		}
		for _, src := range v.Projected.Sources {
			if (kind == "secret" && src.Secret != nil && src.Secret.Name == name) ||
				(kind == "configmap" && src.ConfigMap != nil && src.ConfigMap.Name == name) {
				via = append(via, "projected volume "+v.Name)
			}
		}
	}
	if kind == "secret" {
		for _, ps := range spec.ImagePullSecrets {
			if ps.Name == name {
				via = append(via, "imagePullSecrets")
			}
		}
	}
	return via
}
