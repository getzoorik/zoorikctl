package kube

import "github.com/getzoorik/zoorikctl/internal/setup"

const (
	ThreatSensorNamespace = "zoorik-threat-sensor"

	ThreatsGrant = "threats"
)

func SetupHasThreats(docs []setup.Document) bool {
	return len(OnlyGrant(docs, ThreatsGrant)) > 0
}
