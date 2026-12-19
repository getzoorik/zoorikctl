package kube

import (
	"context"

	"github.com/getzoorik/zoorikctl/internal/setup"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const helmManager = "Helm"

// HelmOwned says whether a Helm release owns the object: Helm labels and annotates every object it installs.
func HelmOwned(object metav1.Object) bool {
	return object.GetLabels()[ManagedByLabelKey] == helmManager ||
		object.GetAnnotations()[HelmReleaseNameAnnotation] != ""
}

// WithoutHelmOwned leaves out each object whose copy in the cluster a Helm release owns: connect applies none of them.
// An object of a kind the cluster does not serve stays, so the apply names it.
func WithoutHelmOwned(ctx context.Context, target *Target, docs []setup.Document) ([]setup.Document, error) {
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
		case HelmOwned(live):
			continue
		}
		kept = append(kept, doc)
	}
	return kept, nil
}

// HelmGuard says whether the chart installed Guard: the admission policy that locks Guard's pods is the chart's.
func HelmGuard(ctx context.Context, target *Target) (bool, error) {
	policy, err := target.Dynamic.Resource(policyResources[validatingPolicyKind]).Get(ctx, GuardPodsPolicy,
		metav1.GetOptions{})
	if err != nil {
		if absentAPI(err) {
			return false, nil
		}
		return false, err
	}
	return HelmOwned(policy), nil
}
