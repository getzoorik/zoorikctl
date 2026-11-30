package kube

import "testing"

func TestParseClusterResource(t *testing.T) {
	const subscription = "0b1f6471-1bf0-4dda-aec3-111122223333"
	tests := []struct {
		name string
		raw  string
		want ClusterResource
		ok   bool
	}{
		{
			name: "AKS ARM id",
			raw:  "/subscriptions/" + subscription + "/resourceGroups/rg-prod/providers/Microsoft.ContainerService/managedClusters/Prod-AKS",
			want: ClusterResource{Cloud: CloudAzure, Account: subscription, Name: "Prod-AKS"},
			ok:   true,
		},
		{
			name: "AKS ARM id is matched case-insensitively, keeps the name's case and lowers the subscription",
			raw:  "  /SUBSCRIPTIONS/0B1F6471-1BF0-4DDA-AEC3-111122223333/RESOURCEGROUPS/RG/PROVIDERS/MICROSOFT.CONTAINERSERVICE/MANAGEDCLUSTERS/MyCluster  ",
			want: ClusterResource{Cloud: CloudAzure, Account: subscription, Name: "MyCluster"},
			ok:   true,
		},
		{
			name: "EKS ARN",
			raw:  "arn:aws:eks:us-east-1:123456789012:cluster/Demo",
			want: ClusterResource{Cloud: CloudAWS, Account: "123456789012", Region: "us-east-1", Name: "Demo"},
			ok:   true,
		},
		{
			name: "EKS ARN in another partition",
			raw:  "arn:aws-us-gov:eks:us-gov-west-1:123456789012:cluster/gov",
			want: ClusterResource{Cloud: CloudAWS, Account: "123456789012", Region: "us-gov-west-1", Name: "gov"},
			ok:   true,
		},
		{name: "empty", raw: ""},
		{name: "an AKS id with a trailing segment", raw: "/subscriptions/" + subscription +
			"/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/c/agentPools/p"},
		{name: "not an AKS cluster", raw: "/subscriptions/" + subscription +
			"/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm"},
		{name: "subscription is not a GUID", raw: "/subscriptions/abc/resourceGroups/rg/providers/" +
			"Microsoft.ContainerService/managedClusters/c"},
		{name: "account is not 12 digits", raw: "arn:aws:eks:us-east-1:1234:cluster/demo"},
		{name: "not an EKS cluster", raw: "arn:aws:iam::123456789012:role/demo"},
		{name: "space inside the name", raw: "arn:aws:eks:us-east-1:123456789012:cluster/de mo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseClusterResource(tt.raw)
			if ok != tt.ok {
				t.Fatalf("ParseClusterResource(%q) ok = %v, want %v", tt.raw, ok, tt.ok)
			}
			if !ok {
				return
			}
			tt.want.Raw = got.Raw
			if got != tt.want {
				t.Errorf("ParseClusterResource(%q) = %+v, want %+v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestAzureSubscriptionOf(t *testing.T) {
	tests := []struct {
		providerID, want string
	}{
		{"azure:///subscriptions/ABC-123/resourceGroups/mc_rg/providers/Microsoft.Compute/virtualMachineScaleSets/x/virtualMachines/0", "abc-123"},
		{"aws:///us-east-1a/i-0123", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := azureSubscriptionOf(tt.providerID); got != tt.want {
			t.Errorf("azureSubscriptionOf(%q) = %q, want %q", tt.providerID, got, tt.want)
		}
	}
}

func TestShellWord(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"", "''"},
		{"plain-context_1", "plain-context_1"},
		{"arn:aws:eks:us-east-1:123456789012:cluster/demo", "arn:aws:eks:us-east-1:123456789012:cluster/demo"},
		{"with space", "'with space'"},
		{"it's", `'it'\''s'`},
		{"$(rm -rf /)", "'$(rm -rf /)'"},
	}
	for _, tt := range tests {
		if got := ShellWord(tt.in); got != tt.want {
			t.Errorf("ShellWord(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}
