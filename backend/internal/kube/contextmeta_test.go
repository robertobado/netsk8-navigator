package kube

import (
	"testing"

	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestContextMeta(t *testing.T) {
	arn := "arn:aws:eks:us-east-1:123456789012:cluster/prod-main"
	cases := map[string]struct {
		name    string
		ctx     *clientcmdapi.Context
		cluster *clientcmdapi.Cluster
		user    *clientcmdapi.AuthInfo
		want    ContextMeta
	}{
		"eks context named by its ARN": {
			name: arn, ctx: &clientcmdapi.Context{Cluster: arn},
			user: &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{
				Command: "aws", Args: []string{"--region", "us-east-1", "eks", "get-token", "--cluster-name", "prod-main"},
				Env: []clientcmdapi.ExecEnvVar{{Name: "AWS_PROFILE", Value: "prod-admin"}},
			}},
			want: ContextMeta{Provider: "eks", Account: "123456789012", Region: "us-east-1", ClusterName: "prod-main", ARN: arn, Profile: "prod-admin"},
		},
		"eks aliased context: everything from the exec args": {
			name: "prod", ctx: &clientcmdapi.Context{Cluster: "prod"},
			cluster: &clientcmdapi.Cluster{Server: "https://ABC.gr7.sa-east-1.eks.amazonaws.com"},
			user: &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{
				Command: "/usr/local/bin/aws", Args: []string{"eks", "get-token", "--cluster-name=payments", "--profile", "pay", "--role-arn", "arn:aws:iam::210987654321:role/ops"},
			}},
			want: ContextMeta{Provider: "eks", Account: "210987654321", Region: "sa-east-1", ClusterName: "payments", ARN: "arn:aws:eks:sa-east-1:210987654321:cluster/payments", Profile: "pay"},
		},
		"gke": {
			name: "gke_acme-prod_us-central1_web", ctx: &clientcmdapi.Context{Cluster: "gke_acme-prod_us-central1_web"},
			want: ContextMeta{Provider: "gke", Account: "acme-prod", Region: "us-central1", ClusterName: "web"},
		},
		"aks": {
			name: "aks-1", ctx: &clientcmdapi.Context{Cluster: "aks-1"},
			cluster: &clientcmdapi.Cluster{Server: "https://aks-1-dns-abc.hcp.brazilsouth.azmk8s.io:443"},
			want:    ContextMeta{Provider: "aks", Region: "brazilsouth"},
		},
		"home lab": {
			name: "cosmos", ctx: &clientcmdapi.Context{Cluster: "cosmos"},
			cluster: &clientcmdapi.Cluster{Server: "https://10.0.0.10:6443"},
			want:    ContextMeta{},
		},
	}
	for name, tc := range cases {
		if got := contextMeta(tc.name, tc.ctx, tc.cluster, tc.user); got != tc.want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, tc.want)
		}
	}
}

func TestDeriveAliases(t *testing.T) {
	infos := []ContextInfo{
		{Name: "arn:aws:eks:us-east-1:111111111111:cluster/api", ContextMeta: ContextMeta{ClusterName: "api", Region: "us-east-1"}},
		{Name: "arn:aws:eks:eu-west-1:111111111111:cluster/api", ContextMeta: ContextMeta{ClusterName: "api", Region: "eu-west-1"}},
		{Name: "arn:aws:eks:us-east-1:111111111111:cluster/billing", ContextMeta: ContextMeta{ClusterName: "billing", Region: "us-east-1"}},
		{Name: "payments", ContextMeta: ContextMeta{ClusterName: "payments"}},                                        // already short
		{Name: "arn:aws:eks:us-east-1:111111111111:cluster/cosmos", ContextMeta: ContextMeta{ClusterName: "cosmos"}}, // another context's name
		{Name: "cosmos"},
		// A renamed read-only context on the same cluster as the ARN-named
		// admin one must not take the admin context's alias away.
		{Name: "arn:aws:eks:us-east-1:222222222222:cluster/prod-green", ContextMeta: ContextMeta{ClusterName: "prod-green", Region: "us-east-1"}},
		{Name: "prod-green-readonly", ContextMeta: ContextMeta{ClusterName: "prod-green", Region: "us-east-1"}},
		{Name: "me@dev.eu-west-1.eksctl.io", ContextMeta: ContextMeta{ClusterName: "dev", Region: "eu-west-1"}},
		{Name: "gke_proj_us-central1_web", ContextMeta: ContextMeta{ClusterName: "web", Region: "us-central1"}},
	}
	deriveAliases(infos)
	want := []string{"api-us-east-1", "api-eu-west-1", "billing", "", "", "", "prod-green", "", "dev", "web"}
	for i, w := range want {
		if infos[i].Alias != w {
			t.Errorf("%s: alias %q, want %q", infos[i].Name, infos[i].Alias, w)
		}
	}
}
