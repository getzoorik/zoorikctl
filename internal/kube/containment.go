package kube

import "github.com/getzoorik/zoorikctl/internal/setup"

const (
	ContainmentGrant = "containment"

	AgentSnapshotStorageKey = "guardSnapshotStorage"
)

func SetupHasContainment(docs []setup.Document) bool {
	return len(OnlyGrant(docs, ContainmentGrant)) > 0
}
