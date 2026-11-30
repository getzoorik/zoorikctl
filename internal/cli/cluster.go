package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

// openCluster loads the kubeconfig context, prints what it names, connects, identifies
// the cloud the cluster runs on and checks a --cluster-resource-id pin against it: the
// opening that prepare and grant-node-deletion share. Kubernetes warnings raised along
// the way are collected in the returned kubeWarnings and printed before it returns.
func openCluster(ctx context.Context, out *ui.Printer, common commonOptions, clusterResourceID string) (
	*kube.Target, kube.Identity, *kubeWarnings, error) {
	target, err := kube.Load(common.Kubeconfig, common.KubeContext)
	if err != nil {
		return nil, kube.Identity{}, nil, err
	}
	warnings := newKubeWarnings(out)
	target.OnWarning = warnings.add

	out.Section("Configuration")
	out.Success("Kubeconfig loaded.")
	out.Field("Kube context", target.ContextName)
	out.Field("Cluster", text.OrNone(target.ClusterName))
	out.Field("API server", target.ServerURL)
	out.Field("Kubeconfig", text.OrNone(target.Origin))
	if clusterResourceID != "" {
		out.Field("Cluster resource", clusterResourceID)
	}

	out.Section("Cluster Access")
	spinner := out.Spin("Connecting to " + target.ServerURL + "...")
	if err := target.Connect(); err != nil {
		spinner.Fail("Cluster could not be reached")
		return nil, kube.Identity{}, nil, err
	}
	spinner.Success("Cluster access verified.")
	spinner = out.Spin("Identifying the cluster...")
	identity, err := kube.Identify(ctx, target)
	if err != nil {
		spinner.Fail("Cluster could not be identified")
		return nil, kube.Identity{}, nil, err
	}
	spinner.Success("Cluster identified")
	out.Field("Provider", providerName(identity.Cloud))
	if identity.Region != "" {
		out.Field("Region", identity.Region)
	}
	if err := requirePinMatches(clusterResourceID, identity); err != nil {
		return nil, kube.Identity{}, nil, err
	}
	warnings.flush()
	return target, identity, warnings, nil
}

// clusterResourceFlag trims a --cluster-resource-id value and checks that it is an AKS
// managed cluster's ARM id or an EKS cluster's ARN. An empty value is allowed: the
// cluster is then found from its nodes.
func clusterResourceFlag(command, raw string) (string, error) {
	pin := strings.TrimSpace(raw)
	if pin == "" {
		return "", nil
	}
	if _, ok := kube.ParseClusterResource(pin); !ok {
		return "", usageError(command, fmt.Sprintf("--cluster-resource-id=%q is neither an AKS managed "+
			"cluster's ARM id nor an EKS cluster's ARN.", pin))
	}
	return pin, nil
}

func newKubeWarnings(out *ui.Printer) *kubeWarnings {
	return &kubeWarnings{out: out, seen: map[string]bool{}}
}
