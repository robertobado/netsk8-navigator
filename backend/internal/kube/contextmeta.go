package kube

import (
	"regexp"
	"strings"

	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ContextMeta is what a kubeconfig context says about the cloud cluster
// behind it — read from the kubeconfig alone (context and cluster names,
// server URL, the exec plugin's args and env), never by calling the cloud.
// Every field is best-effort and empty when the kubeconfig doesn't say.
type ContextMeta struct {
	Provider    string `json:"provider,omitempty"`    // eks | gke | aks
	Account     string `json:"account,omitempty"`     // AWS account ID or GCP project
	Region      string `json:"region,omitempty"`      // AWS/Azure region or GCP location
	ClusterName string `json:"clusterName,omitempty"` // the cloud's own name for the cluster
	ARN         string `json:"arn,omitempty"`         // EKS cluster ARN
	Profile     string `json:"profile,omitempty"`     // AWS profile the exec plugin uses
}

var (
	eksARNRE     = regexp.MustCompile(`arn:aws[a-z-]*:eks:([a-z0-9-]+):(\d{12}):cluster/([A-Za-z0-9_.-]+)`)
	iamAccountRE = regexp.MustCompile(`arn:aws[a-z-]*:iam::(\d{12}):`)
	eksServerRE  = regexp.MustCompile(`\.([a-z]{2}(?:-[a-z]+)+-\d)\.eks\.amazonaws\.com`)
	aksServerRE  = regexp.MustCompile(`\.hcp\.([a-z0-9]+)\.azmk8s\.io`)
	gkeContextRE = regexp.MustCompile(`^gke_([a-z][a-z0-9-]+)_([a-z0-9-]+)_(.+)$`)
)

func contextMeta(name string, ctx *clientcmdapi.Context, cluster *clientcmdapi.Cluster, user *clientcmdapi.AuthInfo) ContextMeta {
	var m ContextMeta
	server := ""
	if cluster != nil {
		server = cluster.Server
	}
	for _, s := range []string{name, ctx.Cluster} {
		if g := eksARNRE.FindStringSubmatch(s); g != nil {
			m = ContextMeta{Provider: "eks", ARN: g[0], Region: g[1], Account: g[2], ClusterName: g[3]}
			break
		}
	}
	if m.Provider == "" {
		for _, s := range []string{name, ctx.Cluster} {
			if g := gkeContextRE.FindStringSubmatch(s); g != nil {
				m = ContextMeta{Provider: "gke", Account: g[1], Region: g[2], ClusterName: g[3]}
				break
			}
		}
	}
	switch {
	case m.Provider != "":
	case strings.Contains(server, ".eks.amazonaws.com"):
		m.Provider = "eks"
	case strings.Contains(server, ".azmk8s.io"):
		m.Provider = "aks"
	}
	if m.Region == "" {
		if g := eksServerRE.FindStringSubmatch(server); g != nil {
			m.Region = g[1]
		} else if g := aksServerRE.FindStringSubmatch(server); g != nil {
			m.Region = g[1]
		}
	}
	if user != nil && user.Exec != nil {
		execMeta(user.Exec, &m)
	}
	if m.Provider == "eks" && m.ARN == "" && m.Account != "" && m.Region != "" && m.ClusterName != "" {
		m.ARN = "arn:aws:eks:" + m.Region + ":" + m.Account + ":cluster/" + m.ClusterName
	}
	return m
}

// execMeta reads `aws eks get-token --cluster-name X --region R --profile P
// [--role-arn arn:aws:iam::ACCOUNT:role/...]`, aws-iam-authenticator's
// `token -i X`, and the AWS_PROFILE / AWS_REGION env the plugin runs with.
func execMeta(e *clientcmdapi.ExecConfig, m *ContextMeta) {
	cmd := e.Command
	if i := strings.LastIndexAny(cmd, `/\`); i >= 0 {
		cmd = cmd[i+1:]
	}
	isAWS := strings.HasPrefix(cmd, "aws")
	if isAWS && m.Provider == "" {
		m.Provider = "eks"
	}
	if strings.HasPrefix(cmd, "gke-gcloud-auth-plugin") && m.Provider == "" {
		m.Provider = "gke"
	}
	if cmd == "kubelogin" && m.Provider == "" {
		m.Provider = "aks"
	}
	if !isAWS {
		return
	}
	setIfEmpty(&m.ClusterName, flagValue(e.Args, "--cluster-name", "-i", "--cluster-id"))
	setIfEmpty(&m.Region, flagValue(e.Args, "--region"))
	setIfEmpty(&m.Profile, flagValue(e.Args, "--profile"))
	if g := iamAccountRE.FindStringSubmatch(flagValue(e.Args, "--role-arn", "-r", "--role")); g != nil {
		setIfEmpty(&m.Account, g[1])
	}
	for _, env := range e.Env {
		switch env.Name {
		case "AWS_PROFILE":
			setIfEmpty(&m.Profile, env.Value)
		case "AWS_REGION", "AWS_DEFAULT_REGION":
			setIfEmpty(&m.Region, env.Value)
		}
	}
}

// flagValue returns the value of the first of names found in args, as
// "--name value" or "--name=value".
func flagValue(args []string, names ...string) string {
	for i, a := range args {
		for _, n := range names {
			if a == n && i+1 < len(args) {
				return args[i+1]
			}
			if v, ok := strings.CutPrefix(a, n+"="); ok {
				return v
			}
		}
	}
	return ""
}

func setIfEmpty(dst *string, v string) {
	if *dst == "" {
		*dst = v
	}
}

// deriveAliases gives each context a short name an agent can type instead
// of an ARN: the cloud's cluster name, qualified with the region when two
// contexts share it. Only contexts still named the way the cloud CLI wrote
// them (an EKS ARN, gke_PROJECT_LOCATION_NAME) get one: a context someone
// already renamed — say flex-prod-green-readonly, pointing at the same
// cluster as the ARN-named admin context — needs none and doesn't compete
// for it. An alias that would collide with another context's name, or that
// still repeats after qualifying, is dropped rather than made ambiguous.
func deriveAliases(infos []ContextInfo) {
	names := make(map[string]bool, len(infos))
	for _, c := range infos {
		names[c.Name] = true
	}
	candidate := func(c ContextInfo, qualify bool) string {
		if c.ClusterName == "" || !cloudGeneratedName(c.Name) {
			return ""
		}
		if qualify && c.Region != "" {
			return c.ClusterName + "-" + c.Region
		}
		return c.ClusterName
	}
	count := map[string]int{}
	for _, c := range infos {
		count[candidate(c, false)]++
	}
	picked := make([]string, len(infos))
	seen := map[string]int{}
	for i, c := range infos {
		a := candidate(c, count[candidate(c, false)] > 1)
		picked[i] = a
		seen[a]++
	}
	for i := range infos {
		a := picked[i]
		if a == "" || a == infos[i].Name || names[a] || seen[a] > 1 {
			continue
		}
		infos[i].Alias = a
	}
}

// cloudGeneratedName reports whether a context name is the long form
// `aws eks update-kubeconfig`, eksctl (user@cluster.region.eksctl.io) or
// `gcloud container clusters get-credentials` writes, which is what an
// alias is for.
func cloudGeneratedName(name string) bool {
	return eksARNRE.MatchString(name) || gkeContextRE.MatchString(name) || strings.HasSuffix(name, ".eksctl.io")
}
