package kube

import (
	"context"

	"github.com/getzoorik/zoorikctl/internal/setup"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const GrantLabel = ZoorikKeyPrefix + "grant"

func LiveMigrationInstalled(ctx context.Context, target *Target) (bool, error) {
	return zoorikNamespace(ctx, target, LiveMigrationNamespace)
}

func zoorikNamespace(ctx context.Context, target *Target, name string) (bool, error) {
	namespace, err := zoorikNamespaceNamed(ctx, target, name)
	return namespace != nil, err
}

// LiveMigrationLeftBehind says whether an earlier install's live-migration daemon is here for connect to remove: the
// chart does not own it.
func LiveMigrationLeftBehind(ctx context.Context, target *Target, chart bool) (bool, error) {
	return leftBehind(ctx, target, LiveMigrationNamespace, chart)
}

func leftBehind(ctx context.Context, target *Target, name string, chart bool) (bool, error) {
	namespace, err := zoorikNamespaceNamed(ctx, target, name)
	return namespace != nil && !ChartOwns(namespace, chart), err
}

// zoorikNamespaceNamed is the namespace when it is here and labelled as Zoorik's, and nil otherwise.
func zoorikNamespaceNamed(ctx context.Context, target *Target, name string) (*corev1.Namespace, error) {
	namespace, err := target.Clientset.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case namespace.Labels[PartOfLabelKey] != PartOfLabelValue:
		return nil, nil
	}
	return namespace, nil
}

func RemoveLiveMigration(ctx context.Context, target *Target) (string, error) {
	return deleteNamespaceNamed(ctx, target, LiveMigrationNamespace)
}

func SetupHasLiveMigration(docs []setup.Document) bool {
	for _, doc := range docs {
		if doc.GetLabels()[GrantLabel] == LiveMigrationGrant ||
			doc.GetNamespace() == LiveMigrationNamespace ||
			(doc.GetKind() == kindNamespace && doc.GetName() == LiveMigrationNamespace) {
			return true
		}
	}
	return false
}
