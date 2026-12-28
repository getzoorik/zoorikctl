package kube

import (
	"context"

	"github.com/getzoorik/zoorikctl/internal/setup"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	GrantLabel = ZoorikKeyPrefix + "grant"

	LiveMigrationCASecret = "zoorik-lm-ca"
)

func LeftBehind(ctx context.Context, target *Target, name string, chart bool) (bool, error) {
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

func SetupHasLiveMigration(docs []setup.Document) bool {
	for _, doc := range docs {
		if doc.GetNamespace() == LiveMigrationNamespace ||
			(doc.GetKind() == kindNamespace && doc.GetName() == LiveMigrationNamespace) {
			return true
		}
	}
	return false
}

// RemoveLiveMigrationCA deletes the migration CA the agent keeps in its own namespace, unless the chart owns it, and
// reports whether it did.
func RemoveLiveMigrationCA(ctx context.Context, target *Target, chart bool) (bool, error) {
	secrets := target.Clientset.CoreV1().Secrets(AgentNamespace)
	secret, err := secrets.Get(ctx, LiveMigrationCASecret, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	case secret.Labels[PartOfLabelKey] != PartOfLabelValue || ChartOwns(secret, chart):
		return false, nil
	}
	if err := secrets.Delete(ctx, LiveMigrationCASecret, metav1.DeleteOptions{}); err != nil &&
		!apierrors.IsNotFound(err) {
		return false, err
	}
	return true, nil
}
