package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// registerReadTools wires up every read-only MCP tool. Each one replays a
// request against the matching REST route via callREST — see mcp.go.
// contexts feeds contextInputSchema so every tool's "context" argument is
// constrained to the kubeconfig's actual context names.

// Every read tool takes an optional "filter" argument (outputFilter): the
// jsonschema blurb below is repeated on each because struct-tag values must
// be literals. The individual knobs are documented on outputFilter's fields.

type ctxArgs struct {
	Context string       `json:"context" jsonschema:"kubeconfig context name, from list_contexts"`
	Filter  outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

type namespaceScopedListArgs struct {
	Context       string       `json:"context" jsonschema:"kubeconfig context name, from list_contexts"`
	Namespace     string       `json:"namespace,omitempty" jsonschema:"optional namespace filter; omit (or pass \"all\") for all namespaces"`
	LabelSelector string       `json:"labelSelector,omitempty" jsonschema:"optional Kubernetes label selector, e.g. app=nginx,tier!=frontend; matched server-side"`
	FieldSelector string       `json:"fieldSelector,omitempty" jsonschema:"optional Kubernetes field selector, e.g. status.phase=Running or spec.nodeName=node-1; matched server-side"`
	Compact       bool         `json:"compact,omitempty" jsonschema:"when true, return only name/namespace/status/ready/restarts/node/age/reason per pod — drops containers, IP, owner refs and finalizers to keep a large list within the token budget"`
	Limit         int          `json:"limit,omitempty" jsonschema:"optional cap on the number of items returned; omit for no limit"`
	Since         string       `json:"since,omitempty" jsonschema:"optional RFC3339 timestamp; only items created/changed at or after this are returned"`
	Fields        []string     `json:"fields,omitempty" jsonschema:"jq paths read from each full object and added to its row under fields, e.g. [\".spec.csi.volumeHandle\", \".spec.claimRef.name\"] — what the summary row lacks, without a get_manifest per item (up to 20; a path with several outputs gives an array)"`
	Filter        outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

// resourceGetArgs addresses a resource by its fixed manifest-kind slug, plus
// the output filter every read tool advertises. The mutating tools that
// address resources the same way (delete_resource, restart_rollout,
// scale_resource) each have their own args struct in mcp_tools_write.go,
// since they don't apply a result filter and each has its own extra knobs.
type resourceGetArgs struct {
	Context   string       `json:"context" jsonschema:"kubeconfig context name"`
	Kind      string       `json:"kind,omitempty" jsonschema:"kind, e.g. pod, deployment, service, configmap, node, namespace, secret — singular, plural (as list_resources takes it) or kubectl short name all work"`
	Resource  string       `json:"resource,omitempty" jsonschema:"alias for kind, matching list_resources' argument name"`
	Namespace string       `json:"namespace,omitempty" jsonschema:"resource namespace; omit for cluster-scoped kinds like node or namespace"`
	Name      string       `json:"name" jsonschema:"resource name"`
	Filter    outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

// crdListArgs/crdGetArgs address a CRD instance by its GVR straight from
// list_crd_kinds, instead of the fixed manifest-kind slug resourceGetArgs
// uses — that slug catalog only covers built-in kinds, never CRDs.
type crdListArgs struct {
	Context       string       `json:"context" jsonschema:"kubeconfig context name"`
	Group         string       `json:"group" jsonschema:"CRD API group, e.g. secrets-store.csi.x-k8s.io — from list_crd_kinds"`
	Version       string       `json:"version" jsonschema:"CRD API version, e.g. v1 — from list_crd_kinds"`
	Resource      string       `json:"resource" jsonschema:"CRD plural resource name, e.g. secretproviderclasses — from list_crd_kinds"`
	Namespace     string       `json:"namespace,omitempty" jsonschema:"optional namespace filter; omit (or pass \"all\") for all namespaces"`
	LabelSelector string       `json:"labelSelector,omitempty" jsonschema:"optional Kubernetes label selector, e.g. app=nginx; matched server-side"`
	FieldSelector string       `json:"fieldSelector,omitempty" jsonschema:"optional Kubernetes field selector; matched server-side"`
	Limit         int          `json:"limit,omitempty" jsonschema:"optional cap on the number of items returned; omit for no limit"`
	Fields        []string     `json:"fields,omitempty" jsonschema:"jq paths read from each full object and added to its row under fields, e.g. [\".spec.csi.volumeHandle\", \".spec.claimRef.name\"] — what the summary row lacks, without a get_manifest per item (up to 20; a path with several outputs gives an array)"`
	Filter        outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

type crdGetArgs struct {
	Context   string       `json:"context" jsonschema:"kubeconfig context name"`
	Group     string       `json:"group" jsonschema:"CRD API group, e.g. secrets-store.csi.x-k8s.io — from list_crd_kinds"`
	Version   string       `json:"version" jsonschema:"CRD API version, e.g. v1 — from list_crd_kinds"`
	Resource  string       `json:"resource" jsonschema:"CRD plural resource name, e.g. secretproviderclasses — from list_crd_kinds"`
	Namespace string       `json:"namespace,omitempty" jsonschema:"resource namespace; omit for a cluster-scoped kind"`
	Name      string       `json:"name" jsonschema:"resource name"`
	Filter    outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

// readBlockedFor is the error every context-targeted read tool returns when
// this specific context has been disabled for MCP reads (independent of the
// global /mcp enabled toggle — see MCPFlags.ReadAllowedFor). Mirrors
// writeBlockedFor's role in mcp_tools_write.go.
func (s *Server) readBlockedFor(contextName string) error {
	if s.mcpFlags.ReadAllowedFor(contextName) {
		return nil
	}
	return fmt.Errorf("read operations are disabled for context %q (disabled in netsk8-navigator's kubeconfig manager)", contextName)
}

// readOnly always sets IdempotentHint true alongside ReadOnlyHint: a read
// is idempotent by definition (repeating it can't change anything), so
// leaving IdempotentHint at its Go zero value (false) would read as a
// contradiction to a client — "read-only, but not idempotent."
func readOnly() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}
}

// contextPath builds a path-escaped /api/contexts/{context}/{suffix} route —
// the shape every MCP read tool's REST call replays against.
func contextPath(context, suffix string) string {
	return "/api/contexts/" + url.PathEscape(context) + "/" + suffix
}

// withListQuery appends the optional ?namespace=/?labelSelector=/?fieldSelector=
// filters and ?field= picks that list_pods, list_resources, and list_crd_resources all share.
// Empty values are dropped; with none set the path is returned unchanged.
func withListQuery(path, namespace, labelSelector, fieldSelector string, fields []string) string {
	q := url.Values{}
	for _, f := range fields {
		q.Add("field", f)
	}
	if ns := listNamespace(namespace); ns != "" {
		q.Set("namespace", ns)
	}
	if labelSelector != "" {
		q.Set("labelSelector", labelSelector)
	}
	if fieldSelector != "" {
		q.Set("fieldSelector", fieldSelector)
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// catalogResource maps what an agent types for list_resources — "deployments",
// "Deployment", "deploy" — onto the plural catalog key the REST route wants.
// Unrecognized names pass through for the route's own "unknown resource" error.
func catalogResource(name string) string {
	if _, ok := resourceCatalog[name]; ok {
		return name
	}
	if plural, ok := manifestSlugToResource[normalizeKindSlug(name)]; ok {
		if _, ok := resourceCatalog[plural]; ok {
			return plural
		}
	}
	return strings.ToLower(strings.TrimSpace(name))
}

// listNamespace maps "all" / "*" (what an agent reaches for after kubectl's
// -A) to "", the REST routes' all-namespaces; anything else passes through.
func listNamespace(ns string) string {
	switch strings.ToLower(strings.TrimSpace(ns)) {
	case "all", "*", "-a", "--all-namespaces":
		return ""
	}
	return ns
}

// registerSimpleGetTool registers a read-only tool whose handler is nothing
// but a GET to a fixed sub-path under /api/contexts/{context}/ — the shape
// list_namespaces, list_nodes, and get_overview all share exactly.
func registerSimpleGetTool(srv *mcp.Server, s *Server, contexts []string, name, description, subpath string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        name,
		Description: description,
		Annotations: readOnly(),
		InputSchema: contextInputSchema[ctxArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args ctxArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		status, body := s.callREST(ctx, "GET", contextPath(args.Context, subpath), nil)
		return finishRead(status, body, args.Filter, false)
	})
}

// registerResourceGetTool registers a read-only tool whose handler is a GET
// to /api/contexts/{context}/{urlSegment}/{kind}/{namespace}/{name} — the
// shape get_resource_detail and get_manifest both share.
func registerResourceGetTool(srv *mcp.Server, s *Server, contexts []string, name, description, urlSegment string) {
	yamlResult := urlSegment == "manifest"
	mcp.AddTool(srv, &mcp.Tool{
		Name:        name,
		Description: description,
		Annotations: readOnly(),
		InputSchema: contextInputSchema[resourceGetArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args resourceGetArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		kind := firstNonEmpty(args.Kind, args.Resource)
		if kind == "" {
			return nil, nil, fmt.Errorf("kind is required, e.g. deployment")
		}
		suffix := fmt.Sprintf("%s/%s/%s/%s", urlSegment, url.PathEscape(normalizeKindSlug(kind)), url.PathEscape(pathNamespace(args.Namespace)), url.PathEscape(args.Name))
		status, body := s.callREST(ctx, "GET", contextPath(args.Context, suffix), nil)
		return finishRead(status, body, args.Filter, yamlResult)
	})
}

// registerCRDGetTool registers a read-only tool whose handler is a GET to
// /api/contexts/{context}/crd/{group}/{version}/{resource}/{namespace}/{name}/{urlSuffix}
// — the CRD-addressed counterpart to registerResourceGetTool, for kinds
// list_resources/get_resource_detail/get_manifest can't reach (any CRD, since
// those three only know the fixed built-in catalog/manifest-slug map).
func registerCRDGetTool(srv *mcp.Server, s *Server, contexts []string, name, description, urlSuffix string) {
	yamlResult := urlSuffix == "manifest"
	mcp.AddTool(srv, &mcp.Tool{
		Name:        name,
		Description: description,
		Annotations: readOnly(),
		InputSchema: contextInputSchema[crdGetArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args crdGetArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		suffix := fmt.Sprintf("crd/%s/%s/%s/%s/%s/%s",
			url.PathEscape(args.Group), url.PathEscape(args.Version), url.PathEscape(args.Resource),
			url.PathEscape(pathNamespace(args.Namespace)), url.PathEscape(args.Name), urlSuffix)
		status, body := s.callREST(ctx, "GET", contextPath(args.Context, suffix), nil)
		return finishRead(status, body, args.Filter, yamlResult)
	})
}

type listResourcesArgs struct {
	Context       string       `json:"context" jsonschema:"kubeconfig context name"`
	Resource      string       `json:"resource,omitempty" jsonschema:"plural resource name, e.g. deployments, services, configmaps, jobs, secrets, ingresses — a kind (Deployment) or kubectl short name (deploy) works too"`
	Kind          string       `json:"kind,omitempty" jsonschema:"alias for resource, matching get_manifest / get_resource_detail's argument name"`
	Namespace     string       `json:"namespace,omitempty" jsonschema:"optional namespace filter; omit (or pass \"all\") for all namespaces"`
	LabelSelector string       `json:"labelSelector,omitempty" jsonschema:"optional Kubernetes label selector, e.g. app=nginx,tier!=frontend; matched server-side"`
	FieldSelector string       `json:"fieldSelector,omitempty" jsonschema:"optional Kubernetes field selector, e.g. metadata.name=my-cm; matched server-side"`
	Limit         int          `json:"limit,omitempty" jsonschema:"optional cap on the number of items returned; omit for no limit"`
	Fields        []string     `json:"fields,omitempty" jsonschema:"jq paths read from each full object and added to its row under fields, e.g. [\".spec.csi.volumeHandle\", \".spec.claimRef.name\"] — what the summary row lacks, without a get_manifest per item (up to 20; a path with several outputs gives an array)"`
	Filter        outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

type getLogsArgs struct {
	Context        string       `json:"context" jsonschema:"kubeconfig context name"`
	Namespace      string       `json:"namespace" jsonschema:"namespace of the pod or workload"`
	Name           string       `json:"name" jsonschema:"pod name — or, when kind is set, the workload's name"`
	Kind           string       `json:"kind,omitempty" jsonschema:"omit (or pod) to read one pod; or deployment, statefulset, daemonset, replicaset, job or service to read every pod behind it in one call, like kubectl logs deploy/NAME — lines are merged by time and prefixed [pod/container]"`
	Container      string       `json:"container,omitempty" jsonschema:"container name; omit to read every container of each pod"`
	TailLines      int64        `json:"tailLines,omitempty" jsonschema:"most recent lines to read per container (default 200, max 2000; 2000 when since is set and this isn't)"`
	Since          string       `json:"since,omitempty" jsonschema:"only lines newer than this: a duration like 30m, 2h or 1d (like kubectl --since) or an RFC3339 timestamp"`
	HideTimestamps bool         `json:"hideTimestamps,omitempty" jsonschema:"drop the timestamp the API prepends to every line (about 30 characters each) — lines are still ordered by it, like kubectl logs without --timestamps"`
	Previous       bool         `json:"previous,omitempty" jsonschema:"read the previous, terminated instance of the container, like kubectl logs -p — what a crash-looping pod said before it died"`
	CountPerPod    bool         `json:"countPerPod,omitempty" jsonschema:"instead of the lines, return how many match filter.grep / grepV in each pod/container (zeros included, busiest first) plus the total — grep sees only the message, never the timestamp or pod name. Reads up to 2000 lines per container unless tailLines is set; linesRead shows the window each count covers"`
	Filter         outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters over the log text, to save context-window tokens: grep / grepV (RE2 line filters; ignoreCase, context for grep -C), count, head, tail, maxLineLength (like cut -c1-N), maxBytes (jq does not apply to plain-text logs)"`
}

type getIssuesArgs struct {
	Context  string       `json:"context,omitempty" jsonschema:"kubeconfig context name or alias"`
	Contexts []string     `json:"contexts,omitempty" jsonschema:"instead of context: up to 10 contexts (names or aliases) to compare in one call; the result is then {contextName: result}. List them explicitly — there's no 'all', since each one may start an SSO login"`
	Limit    int          `json:"limit,omitempty" jsonschema:"optional cap on the number of items returned per section; omit for no limit"`
	Since    string       `json:"since,omitempty" jsonschema:"optional RFC3339 timestamp; only items since this are returned"`
	WithLogs bool         `json:"withLogs,omitempty" jsonschema:"also attach, to the first 10 failed pods, the last 3 log lines of the container that exited non-zero (its previous instance when it has restarted) — one log read per pod, so it costs a few seconds"`
	Filter   outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

// registerListPodsTool, registerListResourcesTool, registerListCRDResourcesTool,
// registerGetLogsTool, and registerGetIssuesTool are each pulled out of
// registerReadTools (rather than inlined like list_contexts/list_crd_kinds)
// specifically because they post-process the REST response — the extra
// branching pushed registerReadTools itself over the cognitive-complexity
// limit when it was all inlined.

func registerListPodsTool(srv *mcp.Server, s *Server, contexts []string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_pods",
		Description: "List pods in a cluster context. Narrow the response — essential on a busy cluster, where an unfiltered list can exceed the token budget — with namespace, labelSelector and/or fieldSelector (matched server-side; e.g. status.phase=Running, spec.nodeName=NODE), compact (drops per-pod detail), and limit/since.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[namespaceScopedListArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args namespaceScopedListArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		path := withListQuery(contextPath(args.Context, "pods"), args.Namespace, args.LabelSelector, args.FieldSelector, args.Fields)
		status, body := s.callREST(ctx, "GET", path, nil)
		if status < 200 || status >= 300 {
			return toolResult(status, body)
		}
		if args.Compact {
			body = compactPods(body)
		}
		return finishRead(status, shapeItemList(body, args.Limit, args.Since, "age"), args.Filter, false)
	})
}

func registerListResourcesTool(srv *mcp.Server, s *Server, contexts []string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_resources",
		Description: "List resources of a given built-in kind (e.g. deployments, services, configmaps, jobs, secrets, ingresses) in a cluster context. Narrow the response with namespace, labelSelector and/or fieldSelector (matched server-side), and limit. This only knows a fixed set of built-in Kubernetes kinds — for a CustomResourceDefinition (CRD), e.g. SecretProviderClass, use list_crd_kinds then list_crd_resources instead.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[listResourcesArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args listResourcesArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		resource := firstNonEmpty(args.Resource, args.Kind)
		if resource == "" {
			return nil, nil, fmt.Errorf("resource is required, e.g. deployments")
		}
		path := withListQuery(contextPath(args.Context, "resources/"+url.PathEscape(catalogResource(resource))), args.Namespace, args.LabelSelector, args.FieldSelector, args.Fields)
		status, body := s.callREST(ctx, "GET", path, nil)
		if status < 200 || status >= 300 {
			return toolResult(status, body)
		}
		return finishRead(status, shapeItemList(body, args.Limit, "", ""), args.Filter, false)
	})
}

func registerListCRDResourcesTool(srv *mcp.Server, s *Server, contexts []string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_crd_resources",
		Description: "List instances of a CRD kind (group/version/resource from list_crd_kinds) — like kubectl get, for CRDs. Each row is {name, namespace, age, hosts, refs, status}, where status condenses the object's own status (Argo CD sync/health, status.phase/state, the Ready or another condition). Narrow the response with namespace (\"all\" or omitted for every namespace), labelSelector and/or fieldSelector (matched server-side), and limit; add fields to pull extra jq paths from each full object, and filter (jq/grep, raw for jq -r) to shape the result.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[crdListArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args crdListArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		suffix := fmt.Sprintf("crd/%s/%s/%s", url.PathEscape(args.Group), url.PathEscape(args.Version), url.PathEscape(args.Resource))
		path := withListQuery(contextPath(args.Context, suffix), args.Namespace, args.LabelSelector, args.FieldSelector, args.Fields)
		status, body := s.callREST(ctx, "GET", path, nil)
		if status < 200 || status >= 300 {
			return toolResult(status, body)
		}
		return finishRead(status, shapeItemList(body, args.Limit, "", ""), args.Filter, false)
	})
}

func registerGetLogsTool(srv *mcp.Server, s *Server, contexts []string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_logs",
		Description: "Get recent log lines (bounded, non-streaming — not a live tail) from one pod, or with kind from every pod behind a deployment/statefulset/daemonset/replicaset/job/service in one call (like kubectl logs deploy/NAME), merged by time. " +
			"Use since (e.g. 30m) for a time window and previous for a crashed container; then cut the result down with filter: grep (with ignoreCase / context), grepV, count, tail, maxLineLength — the equivalent of `| grep -i … | tail -20 | cut -c1-260`. " +
			"countPerPod with filter.grep answers \"which replica is throwing these\" in one call; use \\b for a whole word, e.g. grep \\b401\\b.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[getLogsArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args getLogsArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		q := logQuery{
			Context: args.Context, Namespace: args.Namespace, Kind: args.Kind, Name: args.Name,
			Container: args.Container, Since: args.Since, TailLines: args.TailLines, Previous: args.Previous, HideTimestamps: args.HideTimestamps,
		}
		if args.CountPerPod {
			counts, err := s.countLogMatches(ctx, q, args.Filter)
			if err != nil {
				return nil, nil, err
			}
			body, err := json.Marshal(counts)
			if err != nil {
				return nil, nil, err
			}
			// grep / grepV were spent on the count; jq and maxBytes still shape it.
			return finishRead(http.StatusOK, body, outputFilter{Jq: args.Filter.Jq, Raw: args.Filter.Raw, MaxBytes: args.Filter.MaxBytes}, false)
		}
		logs, err := s.fetchBoundedLogs(ctx, q)
		if err != nil {
			return nil, nil, err
		}
		out, err := args.Filter.apply([]byte(logs), false)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil, nil
	})
}

func registerGetIssuesTool(srv *mcp.Server, s *Server, contexts []string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_issues",
		Description: "Get the same unhealthy-resource feed the app's overview page shows: pending pods, failed/crash-looping pods, not-ready nodes, and volumes nobody will clean up (PVs Released for over 7 days, Failed, or whose CSI driver is gone), each with a reason and message, plus a summary grouped by cause. The best starting point for triaging what's wrong in a cluster. limit/since keep the response small on a busy cluster; the summary always reflects the true total even when the lists are capped. withLogs adds the last log lines of each failed pod's crashed container, saving a get_logs call per pod. With contexts, compares several clusters in one call.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[getIssuesArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args getIssuesArgs) (*mcp.CallToolResult, any, error) {
		return s.perContext(ctx, args.Context, args.Contexts, args.Filter, func(ctx context.Context, name string) (int, []byte) {
			status, body := s.callREST(ctx, "GET", contextPath(name, "issues"), nil)
			if status < 200 || status >= 300 {
				return status, body
			}
			var attachLogs func([]issueItemShape)
			if args.WithLogs {
				attachLogs = func(failed []issueItemShape) { s.attachFailedPodLogs(ctx, name, failed) }
			}
			return status, shapeIssues(body, args.Limit, args.Since, attachLogs)
		})
	})
}

func registerReadTools(srv *mcp.Server, s *Server, contexts []string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_contexts",
		Description: "List the kubeconfig contexts (clusters) this app can connect to, with what the kubeconfig says about each cloud cluster — provider (eks/gke/aks), account (AWS account or GCP project), region, clusterName, arn, profile — and a short alias that every tool accepts in place of the context name.",
		Annotations: readOnly(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		return toolResult(s.callREST(ctx, "GET", "/api/contexts", nil))
	})

	registerSimpleGetTool(srv, s, contexts, "list_namespaces", "List namespaces in a cluster context.", "namespaces")
	registerSimpleGetTool(srv, s, contexts, "list_nodes", "List nodes in a cluster context, with readiness, roles, version, and capacity.", "nodes")
	registerListPodsTool(srv, s, contexts)
	registerListResourcesTool(srv, s, contexts)

	registerResourceGetTool(srv, s, contexts, "get_resource_detail", "Get a display-oriented summary of a single built-in resource by kind/namespace/name: a status list of {label, value, tone}, conditions, images, and related resources. It is NOT the full object — it omits resource limits/requests, env, volumes/mounts, probes and hostNetwork; for those use get_manifest with a jq filter, e.g. `.spec.template.spec.containers[] | {name, resources}`. For a CRD instance, use get_crd_detail instead.", "detail")
	registerResourceGetTool(srv, s, contexts, "get_manifest", "Get a built-in resource's current manifest as YAML text — read this before apply_manifest to edit the live version rather than guessing its shape, or to pull just the fields you need with the jq filter (e.g. `.spec.template.spec.containers[].resources`) instead of the whole ~6 KB document; head/tail/grep work per line. For a CRD instance, use get_crd_manifest instead.", "manifest")

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_crd_kinds",
		Description: "List every CustomResourceDefinition (CRD) this cluster has registered — group, version, plural resource name, kind, and whether it's namespaced. Call this first to find a CRD's exact group/version/resource before list_crd_resources, get_crd_detail, or get_crd_manifest — list_resources/get_resource_detail/get_manifest only know built-in Kubernetes kinds, never CRDs.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[ctxArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args ctxArgs) (*mcp.CallToolResult, any, error) {
		if err := s.readBlockedFor(args.Context); err != nil {
			return nil, nil, err
		}
		status, body := s.callREST(ctx, "GET", contextPath(args.Context, "crdkinds"), nil)
		return finishRead(status, body, args.Filter, false)
	})
	registerListCRDResourcesTool(srv, s, contexts)
	registerCRDGetTool(srv, s, contexts, "get_crd_detail", "Get a display-oriented summary of a single CRD instance by group/version/resource/namespace/name (from list_crd_kinds); for the full object use get_crd_manifest, optionally with a jq filter.", "detail")
	registerCRDGetTool(srv, s, contexts, "get_crd_manifest", "Get a CRD instance's current manifest as YAML text, by group/version/resource/namespace/name (from list_crd_kinds); the jq filter runs over the parsed document.", "manifest")

	registerGetLogsTool(srv, s, contexts)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_overview",
		Description: "Get cluster-wide counts: node/pod/namespace totals, ready nodes, and pods by phase (running/pending/failed). With contexts, compares several clusters in one call.",
		Annotations: readOnly(),
		InputSchema: contextInputSchema[multiContextArgs](contexts),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args multiContextArgs) (*mcp.CallToolResult, any, error) {
		return s.perContext(ctx, args.Context, args.Contexts, args.Filter, func(ctx context.Context, name string) (int, []byte) {
			return s.callREST(ctx, "GET", contextPath(name, "overview"), nil)
		})
	})
	registerGetIssuesTool(srv, s, contexts)
}

// shapeItemList post-processes a bare-array (or {"items":[...]}) REST
// response for an MCP list tool: applies since (filtering on a top-level
// RFC3339 field named by sinceField, when set) and limit, and — only when
// either was actually provided — wraps the result as
// {"items":[...],"total":N,"returned":M} so the agent can tell it's a
// partial view. Omitting both leaves the response byte-identical to what
// the REST handler already returns, so this is purely additive.
func shapeItemList(body []byte, limit int, since string, sinceField string) []byte {
	if limit <= 0 && since == "" {
		return body
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		return body // not a bare array — leave it alone rather than guess
	}
	if since != "" && sinceField != "" {
		items = filterSince(items, sinceField, since)
	}
	total := len(items)
	if limit > 0 && limit < len(items) {
		items = items[:limit]
	}
	out, err := json.Marshal(map[string]any{"items": items, "total": total, "returned": len(items)})
	if err != nil {
		return body
	}
	return out
}

// filterSince keeps only items whose top-level field is an RFC3339
// timestamp at or after cutoff. Items missing the field, or where it
// doesn't parse, are kept — filtering conservatively (never silently
// dropping something we can't confidently classify) beats a false negative.
func filterSince(items []json.RawMessage, field, since string) []json.RawMessage {
	cutoff, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return items
	}
	out := items[:0]
	for _, item := range items {
		var obj map[string]any
		if err := json.Unmarshal(item, &obj); err != nil {
			out = append(out, item)
			continue
		}
		ts, ok := obj[field].(string)
		if !ok {
			out = append(out, item)
			continue
		}
		t, err := time.Parse(time.RFC3339, ts)
		if err != nil || !t.Before(cutoff) {
			out = append(out, item)
		}
	}
	return out
}

// compactPodFields are the pod-row fields compactPods keeps — enough to
// triage (who, where, health, how old, why) without the bulk of a full
// PodView (containers, IP, owner refs, finalizers, deletedAt).
var compactPodFields = []string{"name", "namespace", "status", "ready", "total", "restarts", "node", "age", "reason", "fields"}

// compactPods trims each pod in a list response down to compactPodFields. An
// all-namespaces pod list is the MCP response most likely to blow an agent's
// token budget; dropping the per-container detail roughly halves it. Returns
// body unchanged if it isn't the bare array the REST handler produces (an
// error object, or an already-shaped {"items":...} wrapper).
func compactPods(body []byte) []byte {
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		return body
	}
	trimmed := make([]map[string]json.RawMessage, len(items))
	for i, item := range items {
		t := make(map[string]json.RawMessage, len(compactPodFields))
		for _, k := range compactPodFields {
			if v, ok := item[k]; ok {
				t[k] = v
			}
		}
		trimmed[i] = t
	}
	out, err := json.Marshal(trimmed)
	if err != nil {
		return body
	}
	return out
}

// issueItemShape mirrors issues.go's issueItem — duplicated narrowly here
// (only the fields this post-processing needs) rather than exported from
// issues.go, so the REST response shape stays exactly what it is today and
// this stays purely a consumer of it, like every other MCP tool.
type issueItemShape struct {
	Kind      string      `json:"kind"`
	Namespace string      `json:"namespace,omitempty"`
	Name      string      `json:"name"`
	Since     string      `json:"since"`
	Reason    string      `json:"reason"`
	Message   string      `json:"message"`
	LastLogs  *podLogTail `json:"lastLogs,omitempty"`
}

// shapeIssues post-processes GET .../issues's {"pending":[...],"failed":[...],"nodesNotReady":[...]}
// body: always dedupes repeated long tokens in each message (kubelet's own
// wrapped-error strings commonly repeat the full image reference several
// times in one string) and always adds a "summary" grouping the
// pre-truncation full set by (kind, reason) with counts, namespaces, and a
// few examples. limit/since additionally cap/filter each section, adding
// matching *Total counts — applied after the summary is computed, so the
// summary always reflects the true total.
//
// attachLogs, when set, runs over the failed section after it's capped, so
// it only pays for the pods actually returned.
func shapeIssues(body []byte, limit int, since string, attachLogs func([]issueItemShape)) []byte {
	var parsed struct {
		Pending       []issueItemShape `json:"pending"`
		Failed        []issueItemShape `json:"failed"`
		NodesNotReady []issueItemShape `json:"nodesNotReady"`
		Volumes       []issueItemShape `json:"volumes"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return body
	}
	if parsed.Volumes == nil {
		parsed.Volumes = []issueItemShape{}
	}
	for _, list := range [][]issueItemShape{parsed.Pending, parsed.Failed, parsed.NodesNotReady, parsed.Volumes} {
		for i := range list {
			list[i].Message = dedupeRepeatedTokens(list[i].Message)
		}
	}

	summary := summarizeIssues(parsed.Pending, parsed.Failed, parsed.NodesNotReady, parsed.Volumes)

	// summary leads: a reader (or a naive `grep failed`) sees the totals by
	// cause before the per-section lists, most of which are usually empty.
	out := struct {
		Summary            []issueSummaryEntry `json:"summary"`
		Pending            []issueItemShape    `json:"pending"`
		Failed             []issueItemShape    `json:"failed"`
		NodesNotReady      []issueItemShape    `json:"nodesNotReady"`
		Volumes            []issueItemShape    `json:"volumes"`
		PendingTotal       *int                `json:"pendingTotal,omitempty"`
		FailedTotal        *int                `json:"failedTotal,omitempty"`
		NodesNotReadyTotal *int                `json:"nodesNotReadyTotal,omitempty"`
		VolumesTotal       *int                `json:"volumesTotal,omitempty"`
	}{Summary: summary, Pending: parsed.Pending, Failed: parsed.Failed, NodesNotReady: parsed.NodesNotReady, Volumes: parsed.Volumes}
	if limit > 0 || since != "" {
		pendingTotal, failedTotal, nodesTotal, volumesTotal := len(parsed.Pending), len(parsed.Failed), len(parsed.NodesNotReady), len(parsed.Volumes)
		out.Pending = truncateIssues(parsed.Pending, limit, since)
		out.Failed = truncateIssues(parsed.Failed, limit, since)
		out.NodesNotReady = truncateIssues(parsed.NodesNotReady, limit, since)
		out.Volumes = truncateIssues(parsed.Volumes, limit, since)
		out.PendingTotal, out.FailedTotal, out.NodesNotReadyTotal, out.VolumesTotal = &pendingTotal, &failedTotal, &nodesTotal, &volumesTotal
	}
	if attachLogs != nil {
		attachLogs(out.Failed)
	}
	marshaled, err := json.Marshal(out)
	if err != nil {
		return body
	}
	return marshaled
}

func truncateIssues(items []issueItemShape, limit int, since string) []issueItemShape {
	if since != "" {
		if cutoff, err := time.Parse(time.RFC3339, since); err == nil {
			out := items[:0]
			for _, it := range items {
				t, err := time.Parse(time.RFC3339, it.Since)
				if err != nil || !t.Before(cutoff) {
					out = append(out, it)
				}
			}
			items = out
		}
	}
	if limit > 0 && limit < len(items) {
		items = items[:limit]
	}
	return items
}

type issueSummaryEntry struct {
	Kind       string   `json:"kind"`
	Reason     string   `json:"reason"`
	Count      int      `json:"count"`
	Namespaces []string `json:"namespaces"`
	Examples   []struct {
		Namespace string `json:"namespace,omitempty"`
		Name      string `json:"name"`
	} `json:"examples"`
}

// summarizeIssues groups every issue across all three sections by (kind,
// reason) — the direct answer to "66 pending pods were really ~6 causes
// across 4 namespaces."
func summarizeIssues(sections ...[]issueItemShape) []issueSummaryEntry {
	type key struct{ kind, reason string }
	byKey := map[key]*issueSummaryEntry{}
	var order []key
	for _, section := range sections {
		for _, it := range section {
			k := key{it.Kind, it.Reason}
			e, ok := byKey[k]
			if !ok {
				e = &issueSummaryEntry{Kind: it.Kind, Reason: it.Reason}
				byKey[k] = e
				order = append(order, k)
			}
			e.Count++
			if it.Namespace != "" && !containsStr(e.Namespaces, it.Namespace) {
				e.Namespaces = append(e.Namespaces, it.Namespace)
			}
			if len(e.Examples) < 3 {
				e.Examples = append(e.Examples, struct {
					Namespace string `json:"namespace,omitempty"`
					Name      string `json:"name"`
				}{it.Namespace, it.Name})
			}
		}
	}
	out := make([]issueSummaryEntry, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// dedupeRepeatedTokens collapses later occurrences of any single
// whitespace-delimited token ≥30 chars that appears more than once in msg.
// Not image-specific — kubelet's waiting-container messages commonly repeat
// the full image reference several times in one wrapped-error string, but
// this is generic enough to be safe against anything else that happens to
// repeat the same way, and never touches a message with no such token.
func dedupeRepeatedTokens(msg string) string {
	fields := strings.Fields(msg)
	seen := make(map[string]bool, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		// Trailing punctuation (a colon before a nested error, a trailing
		// quote/comma/paren) shouldn't stop the same underlying token from
		// being recognized as a repeat.
		key := strings.TrimRight(f, ":,.\"')]")
		if len(key) >= 30 {
			if seen[key] {
				out = append(out, "…")
				continue
			}
			seen[key] = true
		}
		out = append(out, f)
	}
	return strings.Join(out, " ")
}
