package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestInspectOccupantReadsTheAuditLogSource(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: AgentConfigMap, Namespace: AgentNamespace},
		Data:       map[string]string{AgentAuditLogsKey: " cloudwatch:/aws/eks/shop/cluster "}})}
	occupant, err := InspectOccupant(context.Background(), target)
	if err != nil || occupant.AuditLogs != "cloudwatch:/aws/eks/shop/cluster" {
		t.Fatalf("occupant = %+v, %v", occupant, err)
	}
}
