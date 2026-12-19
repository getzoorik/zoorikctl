package kube

import (
	"context"
	"slices"

	"github.com/getzoorik/zoorikctl/internal/setup"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	installedByEnv = "CORAL_AGENT_INSTALLED_BY"

	agentContainer = "agent"

	helmManager = "Helm"

	routeHelm = "helm"
)

// chartRoutes are the ways the coral-agent chart installs the agent, as the chart writes them into installedByEnv on
// the agent container. zoorikctl's setup sets no route.
var chartRoutes = []string{routeHelm, "terraform", "aks-app", "eks-addon"}

// chartRoute says how the coral-agent chart installed the agent: the route its agent container names, or helm when
// Helm's metadata is on its objects. It is empty when zoorikctl installed the agent.
func chartRoute(deployment *appsv1.Deployment, objects ...metav1.Object) string {
	if deployment != nil {
		for _, container := range deployment.Spec.Template.Spec.Containers {
			if container.Name != agentContainer {
				continue
			}
			for _, env := range container.Env {
				if env.Name == installedByEnv && slices.Contains(chartRoutes, env.Value) {
					return env.Value
				}
			}
		}
		objects = append(objects, deployment)
	}
	for _, object := range objects {
		if helmOwned(object) {
			return routeHelm
		}
	}
	return ""
}

// ChartOwns says whether the coral-agent chart owns the object. Helm's metadata on it says so on any agent. On an
// agent the chart installed, so does an object no field of which zoorikctl applied: EKS applies an add-on's objects
// without Helm's metadata.
func ChartOwns(object metav1.Object, chart bool) bool {
	return helmOwned(object) || (chart && !appliedByZoorikctl(object))
}

func helmOwned(object metav1.Object) bool {
	return object.GetLabels()[ManagedByLabelKey] == helmManager ||
		object.GetAnnotations()[HelmReleaseNameAnnotation] != ""
}

func appliedByZoorikctl(object metav1.Object) bool {
	return slices.ContainsFunc(object.GetManagedFields(), func(entry metav1.ManagedFieldsEntry) bool {
		return entry.Manager == FieldManager
	})
}

// WithoutChartOwned leaves out each object whose copy in the cluster the chart owns, on an agent the chart installed:
// connect applies none of them. An object of a kind the cluster does not serve stays, so the apply names it.
func WithoutChartOwned(ctx context.Context, target *Target, docs []setup.Document) ([]setup.Document, error) {
	kept := make([]setup.Document, 0, len(docs))
	for _, doc := range docs {
		resource, err := resourceFor(target, doc)
		if err != nil {
			kept = append(kept, doc)
			continue
		}
		live, err := resource.Get(ctx, doc.GetName(), metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, err
		case ChartOwns(live, true):
			continue
		}
		kept = append(kept, doc)
	}
	return kept, nil
}

// ChartGuard says whether the chart installed Guard: the admission policy that locks Guard's pods is the chart's.
func ChartGuard(ctx context.Context, target *Target) (bool, error) {
	policy, err := target.Dynamic.Resource(policyResources[validatingPolicyKind]).Get(ctx, GuardPodsPolicy,
		metav1.GetOptions{})
	if err != nil {
		if absentAPI(err) {
			return false, nil
		}
		return false, err
	}
	return ChartOwns(policy, true), nil
}
