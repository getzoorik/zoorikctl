package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func agentPod(name, restartedAt string, ready, deleting bool) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: AgentNamespace,
		Labels:      map[string]string{"app.kubernetes.io/name": AgentWorkload},
		Annotations: map[string]string{RestartedAtAnnotation: restartedAt}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	if ready {
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	if deleting {
		pod.DeletionTimestamp = &metav1.Time{}
	}
	return pod
}

func TestAgentRestartedNeedsEveryLivePodRestartedAndOneReady(t *testing.T) {
	const now = "2026-12-17T10:00:00Z"
	running, leaving := agentPod("old", "", true, false), agentPod("old", "", true, true)
	for name, test := range map[string]struct {
		pods []*corev1.Pod
		want bool
	}{
		"no pod":                         {nil, false},
		"the old pod still runs":         {[]*corev1.Pod{running, agentPod("new", now, true, false)}, false},
		"the restarted pod is not ready": {[]*corev1.Pod{leaving, agentPod("new", now, false, false)}, false},
		"the restarted pod is ready":     {[]*corev1.Pod{leaving, agentPod("new", now, true, false)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			for _, pod := range test.pods {
				if _, err := clientset.CoreV1().Pods(AgentNamespace).Create(context.Background(), pod,
					metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			restarted, err := AgentRestarted(context.Background(), &Target{Clientset: clientset}, now)
			if err != nil || restarted != test.want {
				t.Fatalf("restarted = %v, %v; want %v", restarted, err, test.want)
			}
		})
	}
}
