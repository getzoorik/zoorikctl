package cli

import (
	"context"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

const (
	routeTerraform = "terraform"

	routeAKSApp = "aks-app"

	routeEKSAddon = "eks-addon"
)

// chartSetup leaves to the coral-agent chart everything it ships. On an agent the chart installed, connect applies
// only the node-manager grant, which the chart never ships, and Guard is on when the chart installed it, whatever the
// connect token says. Elsewhere the setup stays as the pilot rendered it, with the token's Guard.
func chartSetup(ctx context.Context, out *ui.Printer, target *kube.Target, occupant kube.Occupant,
	docs []setup.Document, guard bool) ([]setup.Document, bool, error) {
	if !occupant.Chart() {
		return docs, guard, nil
	}
	chartGuard, err := kube.ChartGuard(ctx, target)
	if err != nil {
		return nil, false, refusal.Wrap(refusal.CodeApply, err, "Whether the agent's chart installed Guard could "+
			"not be read.", "Check that your credentials may read ValidatingAdmissionPolicies, and run this again. "+
			"Nothing has been applied.")
	}
	kept := kube.OnlyGrant(docs, kube.NodeManagerGrant)
	out.Info("The agent was installed from its chart (" + occupant.Route + "), so connect applies only the " +
		"node-manager grant, which the chart does not ship, and Guard and Threats are as the chart installs them")
	if !out.Quiet() {
		left, err := kube.InCluster(ctx, target, kube.WithoutGrant(docs, kube.NodeManagerGrant))
		if err != nil {
			out.Detail("What the chart holds of this setup could not be listed: " + whatOf(err) + ".")
		}
		for _, doc := range left {
			out.Dim("Left to the chart: " + setup.Object{Kind: doc.GetKind(), Name: doc.GetName(),
				Namespace: doc.GetNamespace()}.String())
		}
	}
	return kept, chartGuard, nil
}

// chartValues names, on an agent the chart installed, what connect may not change there: the identity the agent
// signs in with, the cluster resource, and the flags that are the chart's own. It returns whether a value is still to
// be set.
func chartValues(out *ui.Printer, occupant kube.Occupant, options *connectOptions, binding *cloud.Binding) bool {
	given := options.CloudIdentity != "" && binding == nil
	if given {
		out.Warn("--cloud-identity-client-id is the chart's identity, which connect leaves to the chart")
		binding = &cloud.Binding{Identity: options.CloudIdentity, Via: cloud.ViaAzureWorkloadIdentity,
			Annotate: true}
		if cloudIdentityAnnotation(options.CloudIdentity) == kube.EKSRoleARNAnnotation {
			binding.Via = cloud.ViaIRSA
		}
	}
	if options.WebhookHostNetwork {
		out.Warn("--webhook-host-network is the chart's value webhook.hostNetwork, which connect leaves to the chart")
	}
	if options.ClusterResourceGiven {
		out.Warn("--cluster-resource-id is the chart's value clusterResourceId, which connect leaves to the chart")
	}
	if binding == nil {
		return chartClusterResource(out, occupant, options.ClusterResourceID)
	}
	return chartBinding(out, occupant, *binding, options.ClusterResourceID)
}

// chartBinding names, on an agent the chart installed, the identity and cluster resource to set for the cloud
// permission granted: zoorikctl patches none of the chart's objects. It returns whether one is still to be set.
func chartBinding(out *ui.Printer, occupant kube.Occupant, binding cloud.Binding, cluster string) bool {
	identity := chartIdentity(out, occupant, binding)
	return chartClusterResource(out, occupant, cluster) || identity
}

// chartIdentity names how the install's route sets the identity the agent signs in with, when the agent's service
// account does not name it. It returns whether it named one.
func chartIdentity(out *ui.Printer, occupant kube.Occupant, binding cloud.Binding) bool {
	named := occupant.CloudIdentityClientID
	switch {
	case binding.Via == cloud.ViaPodIdentity && named != "":
		out.Warn("The agent's service account names " + named + ", and EKS Pod Identity hands the agent " +
			binding.Identity)
		out.Detail(withoutRoleAnnotation(occupant.Route) + "; the agent restarts once when it takes the change.")
	case binding.Via == cloud.ViaPodIdentity || strings.EqualFold(named, binding.Identity):
		return false
	default:
		out.Warn("The agent's service account does not name " + binding.Identity + ", the identity it signs in with")
		out.Detail(identityValue(occupant.Route, binding) + "; the agent restarts once when it takes it.")
	}
	return true
}

// chartClusterResource names how the install's route sets the cluster resource, when the agent holds another. It
// returns whether it named one.
func chartClusterResource(out *ui.Printer, occupant kube.Occupant, cluster string) bool {
	if cluster == "" || strings.EqualFold(cluster, occupant.ClusterResourceID) {
		return false
	}
	out.Warn("The agent's chart names the cluster resource " + text.OrNone(occupant.ClusterResourceID) + ", and this " +
		"cluster is " + cluster)
	out.Detail("Set " + chartSetting(occupant.Route) + " clusterResourceId=" + cluster + ".")
	return true
}

func identityValue(route string, binding cloud.Binding) string {
	if binding.Via == cloud.ViaIRSA {
		if route == routeEKSAddon {
			return "Set the add-on's service account role to " + binding.Identity
		}
		return "Set " + chartSetting(route) + " serviceAccount.annotations." + escapedRoleAnnotation + "=" +
			binding.Identity
	}
	if route == routeAKSApp {
		return "Pick the managed identity with client id " + binding.Identity + " in the AKS app's form"
	}
	return "Set " + chartSetting(route) + " serviceAccount.azureClientId=" + binding.Identity
}

func withoutRoleAnnotation(route string) string {
	if route == routeEKSAddon {
		return "Clear the add-on's service account role"
	}
	return "Take " + kube.EKSRoleARNAnnotation + " out of " + chartSetting(route) + " serviceAccount.annotations"
}

// escapedRoleAnnotation is the IRSA annotation as a dotted chart value path writes it.
var escapedRoleAnnotation = strings.ReplaceAll(kube.EKSRoleARNAnnotation, ".", `\.`)

// chartSetting says where the install's route keeps the chart's values.
func chartSetting(route string) string {
	switch route {
	case routeTerraform:
		return "the Terraform module's chart value"
	case routeAKSApp:
		return "the AKS app's setting"
	case routeEKSAddon:
		return "the EKS add-on's configuration value"
	}
	return "the chart value"
}
