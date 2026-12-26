package kube

import (
	"context"

	"github.com/getzoorik/zoorikctl/internal/setup"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ContainmentGrant = "containment"

	AgentSnapshotStorageKey = "guardSnapshotStorage"

	ContainmentsConfigMap = "zoorik-agent-guard-containments"
)

func SetupHasContainment(docs []setup.Document) bool {
	return len(OnlyGrant(docs, ContainmentGrant)) > 0
}

func ContainmentsHeld(ctx context.Context, target *Target) (int, error) {
	configMap, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, ContainmentsConfigMap,
		metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return len(configMap.Data), nil
}
