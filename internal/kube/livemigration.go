package kube

import (
	"context"

	"github.com/getzoorik/zoorikctl/internal/setup"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const GrantLabel = ZoorikKeyPrefix + "grant"

func LiveMigrationInstalled(ctx context.Context, target *Target) (bool, error) {
	return zoorikNamespace(ctx, target, LiveMigrationNamespace)
}

func zoorikNamespace(ctx context.Context, target *Target, name string) (bool, error) {
	namespace, err := target.Clientset.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return namespace.Labels[PartOfLabelKey] == PartOfLabelValue, nil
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
