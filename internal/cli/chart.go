package cli

import (
	"context"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

// chartSetup leaves to the coral-agent chart what it owns. On an agent the chart installed, connect applies none of the
// chart's objects and none of Guard's, which are the chart's whatever the connect token says, and Guard is on when the
// chart installed it. Elsewhere the setup stays as the pilot rendered it, with the token's Guard.
func chartSetup(ctx context.Context, out *ui.Printer, target *kube.Target, occupant kube.Occupant,
	docs []setup.Document, guard bool) ([]setup.Document, bool, error) {
	if !occupant.Chart() {
		return docs, guard, nil
	}
	unread := func(err error) error {
		return refusal.Wrap(refusal.CodeApply, err, "What the agent's chart owns could not be read.",
			"Check that your credentials may read the objects of the agent's setup, and run this again. Nothing has "+
				"been applied.")
	}
	kept, err := kube.WithoutChartOwned(ctx, target, kube.WithoutGrant(docs, kube.GuardGrant,
		kube.GuardScanningGrant))
	if err != nil {
		return nil, false, unread(err)
	}
	chartGuard, err := kube.ChartGuard(ctx, target)
	if err != nil {
		return nil, false, unread(err)
	}
	out.Info("The agent was installed from its chart (" + occupant.Route + "), so connect applies none of the " +
		"objects the chart owns, and Guard is as the chart installs it")
	out.Extra(func() {
		applied := map[setup.Document]bool{}
		for _, doc := range kept {
			applied[doc] = true
		}
		for _, doc := range docs {
			if !applied[doc] {
				out.Dim("Left to the chart: " + setup.Object{Kind: doc.GetKind(), Name: doc.GetName(),
					Namespace: doc.GetNamespace()}.String())
			}
		}
	})
	return kept, chartGuard, nil
}

// chartIdentity names the chart value to set when the chart's service account does not name the identity the agent
// signs in with: connect changes no object the chart owns. It returns whether it named one.
func chartIdentity(out *ui.Printer, occupant kube.Occupant, binding cloud.Binding) bool {
	named := occupant.CloudIdentityClientID
	switch {
	case binding.Via == cloud.ViaAzureWorkloadIdentity && !strings.EqualFold(named, binding.Identity):
		out.Warn("The chart's service account does not name " + binding.Identity + ", the identity the agent signs " +
			"in to Azure with")
		out.Detail("Set the chart value serviceAccount.azureClientId=" + binding.Identity + "; the agent restarts " +
			"once when the chart takes it.")
	case binding.Via == cloud.ViaPodIdentity && named != "":
		out.Warn("The chart's service account names " + named + ", and EKS Pod Identity hands the agent " +
			binding.Identity)
		out.Detail("Take " + kube.EKSRoleARNAnnotation + " out of the chart value serviceAccount.annotations; the " +
			"agent restarts once when the chart takes it.")
	default:
		return false
	}
	return true
}
