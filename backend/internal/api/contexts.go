package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/robertobado/netsk8-navigator/backend/internal/kube"
)

// contextList is the kubeconfig's contexts with the aliases set by hand in
// the kubeconfig manager laid over the derived ones (kube.deriveAliases). A
// hand-set alias wins over a derived one it collides with; a context name
// always wins over any alias, so an alias can never shadow a real context.
func (s *Server) contextList() []kube.ContextInfo {
	infos := s.mgr.Contexts()
	overrides := s.mcpFlags.ContextAliases()
	if len(overrides) == 0 {
		return infos
	}
	names := make(map[string]bool, len(infos))
	handSet := map[string]bool{}
	for _, c := range infos {
		names[strings.ToLower(c.Name)] = true
		if a := overrides[c.Name]; a != "" {
			handSet[strings.ToLower(a)] = true
		}
	}
	for i := range infos {
		c := &infos[i]
		if a := overrides[c.Name]; a != "" {
			c.Alias = a
		} else if handSet[strings.ToLower(c.Alias)] {
			c.Alias = ""
		}
		if c.Alias != "" && (c.Alias == c.Name || names[strings.ToLower(c.Alias)]) {
			c.Alias = ""
		}
	}
	return infos
}

// resolveContext maps an alias (case-insensitive) to its context name; a
// context name, or anything unknown, comes back unchanged for the usual
// "unknown context" error downstream.
func (s *Server) resolveContext(nameOrAlias string) string {
	if nameOrAlias == "" {
		return nameOrAlias
	}
	infos := s.contextList()
	for _, c := range infos {
		if c.Name == nameOrAlias {
			return nameOrAlias
		}
	}
	for _, c := range infos {
		if c.Alias != "" && strings.EqualFold(c.Alias, nameOrAlias) {
			return c.Name
		}
	}
	return nameOrAlias
}

// validateAliases rejects hand-set aliases that would be ambiguous: equal to
// another context's name, or shared by two contexts.
func (s *Server) validateAliases(aliases map[string]string) error {
	names := map[string]string{}
	if s.mgr != nil {
		for _, c := range s.mgr.Contexts() {
			names[strings.ToLower(c.Name)] = c.Name
		}
	}
	owner := map[string]string{}
	for ctxName, alias := range aliases {
		key := strings.ToLower(alias)
		if n, ok := names[key]; ok && n != ctxName {
			return fmt.Errorf("alias %q is already the name of context %q", alias, n)
		}
		if other, ok := owner[key]; ok {
			return fmt.Errorf("alias %q is set on both %q and %q", alias, other, ctxName)
		}
		owner[key] = ctxName
	}
	return nil
}

// contextAliasMiddleware rewrites a tools/call's "context" (and each entry of
// "contexts") from an alias to the context name before the SDK validates the
// arguments against the tool's schema, so every tool takes either — and an
// alias set in the app reaches an already-connected client at once.
func (s *Server) contextAliasMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil && len(call.Params.Arguments) > 0 {
			call.Params.Arguments = s.resolveContextArgs(call.Params.Arguments)
		}
		return next(ctx, method, req)
	}
}

func (s *Server) resolveContextArgs(raw json.RawMessage) json.RawMessage {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil {
		return raw
	}
	changed := false
	var one string
	if v, ok := args["context"]; ok && json.Unmarshal(v, &one) == nil {
		if resolved := s.resolveContext(one); resolved != one {
			args["context"], _ = json.Marshal(resolved)
			changed = true
		}
	}
	var many []string
	if v, ok := args["contexts"]; ok && json.Unmarshal(v, &many) == nil {
		for i, c := range many {
			if resolved := s.resolveContext(c); resolved != c {
				many[i], changed = resolved, true
			}
		}
		args["contexts"], _ = json.Marshal(many)
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(args)
	if err != nil {
		return raw
	}
	return out
}

// contextEnum is what a tool's context argument accepts: every context name
// plus every alias known when the server was built (an alias set later still
// works through contextAliasMiddleware; it just isn't listed).
func contextEnum(infos []kube.ContextInfo) []string {
	out := make([]string, 0, len(infos)*2)
	for _, c := range infos {
		out = append(out, c.Name)
	}
	for _, c := range infos {
		if c.Alias != "" {
			out = append(out, c.Alias)
		}
	}
	return out
}

const maxMultiContexts = 10

type multiContextArgs struct {
	Context  string       `json:"context,omitempty" jsonschema:"kubeconfig context name or alias"`
	Contexts []string     `json:"contexts,omitempty" jsonschema:"instead of context: up to 10 contexts (names or aliases) to compare in one call; the result is then {contextName: result}. List them explicitly — there's no 'all', since each one may start an SSO login"`
	Filter   outputFilter `json:"filter,omitempty" jsonschema:"optional server-side filters that shrink the response before it's returned, to save context-window tokens: jq (gojq program), grep / grepV (RE2 line filters), head, tail, maxBytes"`
}

// perContext runs read for one context — exactly the single-context tool
// it always was — or, with several, for each in parallel, answering
// {contextName: result} with a failed or blocked context as {"error": "..."}
// in its slot rather than failing the rest. The filter runs over the whole
// answer, so jq sees the {contextName: ...} object.
func (s *Server) perContext(ctx context.Context, single string, many []string, f outputFilter, read func(context.Context, string) (int, []byte)) (*mcp.CallToolResult, any, error) {
	if len(many) == 0 {
		if single == "" {
			return nil, nil, fmt.Errorf("context is required (or contexts, to compare several)")
		}
		if err := s.readBlockedFor(single); err != nil {
			return nil, nil, err
		}
		status, body := read(ctx, single)
		return finishRead(status, body, f, false)
	}
	if len(many) > maxMultiContexts {
		return nil, nil, fmt.Errorf("at most %d contexts per call, got %d", maxMultiContexts, len(many))
	}
	results := make([]json.RawMessage, len(many))
	var wg sync.WaitGroup
	for i, name := range many {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.readBlockedFor(name); err != nil {
				results[i] = errorJSON(err.Error())
				return
			}
			status, body := read(ctx, name)
			if status < 200 || status >= 300 {
				results[i] = errorJSON(upstreamMessage(body))
				return
			}
			results[i] = body
		}()
	}
	wg.Wait()
	out := make(map[string]json.RawMessage, len(many))
	for i, name := range many {
		out[name] = results[i]
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	return finishRead(http.StatusOK, body, f, false)
}

func errorJSON(msg string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"error": msg})
	return b
}

// upstreamMessage pulls "error" out of a REST error body, or returns it whole.
func upstreamMessage(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(body))
}
