package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type findReferencesArgs struct {
	Context   string       `json:"context" jsonschema:"kubeconfig context name, from list_contexts"`
	Kind      string       `json:"kind" jsonschema:"secret or configmap"`
	Namespace string       `json:"namespace" jsonschema:"namespace of the Secret / ConfigMap — the only one searched, since a pod can't reference across namespaces"`
	Name      string       `json:"name" jsonschema:"name of the Secret / ConfigMap"`
	Filter    outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

type canICheckArg struct {
	Verb        string `json:"verb" jsonschema:"get, list, watch, create, update, patch, delete, deletecollection — or a custom verb"`
	Resource    string `json:"resource" jsonschema:"resource, e.g. pods, deployments, secrets, httproutes; a kind like Deployment works for built-ins"`
	Group       string `json:"group,omitempty" jsonschema:"API group, e.g. apps or gateway.networking.k8s.io; omit to resolve it from discovery"`
	Subresource string `json:"subresource,omitempty" jsonschema:"optional subresource, e.g. log, exec, scale, status"`
	Namespace   string `json:"namespace,omitempty" jsonschema:"namespace to ask about; omit for cluster-wide (every namespace, or a cluster-scoped resource)"`
	Name        string `json:"name,omitempty" jsonschema:"optional single object name"`
}

type canIArgs struct {
	Context string         `json:"context" jsonschema:"kubeconfig context name, from list_contexts"`
	Checks  []canICheckArg `json:"checks" jsonschema:"one or more access questions, answered together (up to 50)"`
	Filter  outputFilter   `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

func registerAccessTools(srv *mcp.Server, s *Server, contexts []string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "find_references",
		Description: "Which workloads use a Secret or ConfigMap — through env (secretKeyRef / configMapKeyRef), envFrom, volumes (projected too) or imagePullSecrets — so you know what to restart after rotating it. " +
			"Answers with the owner to restart (a Deployment, StatefulSet, DaemonSet, CronJob, or e.g. an Argo Rollout), not its pods, each with every place it references the object; feed them to restart_rollout. " +
			"Kinds this context isn't allowed to list are named under unchecked.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[findReferencesArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args findReferencesArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		kind := normalizeKindSlug(args.Kind)
		suffix := fmt.Sprintf("references/%s/%s/%s", url.PathEscape(kind), url.PathEscape(args.Namespace), url.PathEscape(args.Name))
		status, body := s.callREST(ctx, "GET", contextPath(args.Context, suffix), nil)
		return finishRead(status, body, args.Filter, false)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "can_i",
		Description: "Ask the cluster whether this context's credentials may do something, like `kubectl auth can-i` — several questions in one call. " +
			"Check before acting instead of reading a 403 after. Each answer has allowed and the RBAC reason; for a write verb it also says (netsk8) whether this app's own MCP write gate would let a write tool through.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[canIArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args canIArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		reqBody, err := json.Marshal(map[string]any{"checks": args.Checks})
		if err != nil {
			return nil, nil, err
		}
		status, body := s.callREST(ctx, "POST", contextPath(args.Context, "cani"), reqBody)
		if status < 200 || status >= 300 {
			return toolResult(status, body)
		}
		return finishRead(status, s.withWriteGate(args.Context, body), args.Filter, false)
	})
}

var mutatingVerbs = map[string]bool{"create": true, "update": true, "patch": true, "delete": true, "deletecollection": true}

// withWriteGate adds, to each write-verb answer, whether netsk8's own MCP
// write gate would block it — RBAC saying yes isn't the whole story when the
// app's "Allow write" is off or the context is pinned read-only.
func (s *Server) withWriteGate(contextName string, body []byte) []byte {
	var answers []map[string]any
	if err := json.Unmarshal(body, &answers); err != nil {
		return body
	}
	gate := "write tools allowed"
	switch {
	case s.mcpFlags.WriteAllowedFor(contextName):
	case s.mcpFlags.AllowWrite():
		gate = "write tools blocked: this context is pinned read-only in netsk8's MCP panel"
	default:
		gate = "write tools blocked: 'Allow write' is off in netsk8's MCP panel"
	}
	for _, a := range answers {
		if verb, _ := a["verb"].(string); mutatingVerbs[strings.ToLower(verb)] {
			a["netsk8"] = gate
		}
	}
	out, err := json.Marshal(answers)
	if err != nil {
		return body
	}
	return out
}
