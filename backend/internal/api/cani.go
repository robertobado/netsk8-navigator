package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// accessCheck is one `kubectl auth can-i` question.
type accessCheck struct {
	Verb        string `json:"verb"`
	Group       string `json:"group,omitempty"`
	Resource    string `json:"resource"`
	Subresource string `json:"subresource,omitempty"`
	Namespace   string `json:"namespace,omitempty"`
	Name        string `json:"name,omitempty"`
}

type accessAnswer struct {
	accessCheck
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
	Error   string `json:"error,omitempty"`
}

const maxAccessChecks = 50

// handleCanI: POST /api/contexts/{ctx}/cani  body {"checks":[accessCheck...]}
// Answers each check with a SelfSubjectAccessReview — the cluster's own RBAC
// verdict for this context's credentials, like `kubectl auth can-i`. A
// resource given without a group gets it from discovery, so "deployments"
// asks about apps/deployments rather than a core resource that doesn't exist.
func (s *Server) handleCanI(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Checks []accessCheck `json:"checks"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err == nil {
		err = json.Unmarshal(body, &payload)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(payload.Checks) == 0 || len(payload.Checks) > maxAccessChecks {
		writeError(w, http.StatusBadRequest, fmt.Errorf("send between 1 and %d checks", maxAccessChecks))
		return
	}
	client, err := s.mgr.ClientFor(r.PathValue("ctx"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := reqCtx(r)
	defer cancel()

	out := make([]accessAnswer, 0, len(payload.Checks))
	for _, c := range payload.Checks {
		c.Verb = strings.ToLower(strings.TrimSpace(c.Verb))
		if c.Verb == "" || c.Resource == "" {
			out = append(out, accessAnswer{accessCheck: c, Error: "verb and resource are required"})
			continue
		}
		if c.Group == "" {
			if res, err := s.mgr.ResolveResource(r.PathValue("ctx"), catalogResource(c.Resource)); err == nil {
				c.Group, c.Resource = res.GVR.Group, res.GVR.Resource
			}
		}
		review, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: c.Namespace, Verb: c.Verb, Group: c.Group, Resource: c.Resource, Subresource: c.Subresource, Name: c.Name,
			}},
		}, metav1.CreateOptions{})
		if err != nil {
			out = append(out, accessAnswer{accessCheck: c, Error: err.Error()})
			continue
		}
		reason := review.Status.Reason
		if review.Status.EvaluationError != "" {
			reason = strings.TrimSpace(reason + " " + review.Status.EvaluationError)
		}
		out = append(out, accessAnswer{accessCheck: c, Allowed: review.Status.Allowed, Reason: reason})
	}
	writeJSON(w, http.StatusOK, out)
}
