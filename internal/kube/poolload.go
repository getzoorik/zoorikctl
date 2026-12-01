package kube

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const annotationRecommendationHash = ZoorikKeyPrefix + "recommendation-hash"

// PoolLoad is everything that runs on a pool's machines, piled onto one machine: each DaemonSet counts once. The
// allocatable values are the smallest machine's, and Sized says that Zoorik has sized at least one of the pods. Budget
// is a PodDisruptionBudget that lets none of them leave, although all its pods are healthy.
type PoolLoad struct {
	Machines            int
	Pods                int
	Volumes             int
	MilliCPU            int64
	Memory              int64
	AllocatableMilliCPU int64
	AllocatableMemory   int64
	Sized               bool
	Budget              string
}

func AKSPoolLoad(ctx context.Context, target *Target, pool string) (PoolLoad, error) {
	nodes, err := target.Clientset.CoreV1().Nodes().List(ctx,
		metav1.ListOptions{LabelSelector: AKSPoolLabel + "=" + pool})
	if err != nil {
		return PoolLoad{}, err
	}
	pods, err := target.Clientset.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return PoolLoad{}, err
	}
	budgets, err := target.Clientset.PolicyV1().PodDisruptionBudgets(metav1.NamespaceAll).List(ctx,
		metav1.ListOptions{})
	if err != nil {
		return PoolLoad{}, err
	}
	var load PoolLoad
	names := map[string]bool{}
	for _, node := range nodes.Items {
		milliCPU := amountOf(node.Status.Allocatable, corev1.ResourceCPU)
		memory := amountOf(node.Status.Allocatable, corev1.ResourceMemory)
		if load.Machines == 0 {
			load.AllocatableMilliCPU, load.AllocatableMemory = milliCPU, memory
		}
		load.AllocatableMilliCPU = min(load.AllocatableMilliCPU, milliCPU)
		load.AllocatableMemory = min(load.AllocatableMemory, memory)
		load.Machines++
		load.Volumes += len(node.Status.VolumesAttached)
		names[node.Name] = true
	}
	type request struct{ milliCPU, memory int64 }
	daemons := map[string]request{}
	for _, pod := range pods.Items {
		if !names[pod.Spec.NodeName] || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		load.Sized = load.Sized || pod.Annotations[annotationRecommendationHash] != ""
		milliCPU, memory := podRequests(pod, corev1.ResourceCPU), podRequests(pod, corev1.ResourceMemory)
		if owner := metav1.GetControllerOf(&pod); owner != nil && owner.Kind == kindDaemonSet {
			key := pod.Namespace + "/" + owner.Name
			largest := daemons[key]
			daemons[key] = request{max(largest.milliCPU, milliCPU), max(largest.memory, memory)}
			continue
		}
		load.Pods++
		load.MilliCPU += milliCPU
		load.Memory += memory
		if load.Budget == "" {
			load.Budget = blockingBudget(pod, budgets.Items)
		}
	}
	for _, largest := range daemons {
		load.Pods++
		load.MilliCPU += largest.milliCPU
		load.Memory += largest.memory
	}
	return load, nil
}

// blockingBudget leaves out a budget that allows no eviction only because a copy is not healthy yet.
func blockingBudget(pod corev1.Pod, budgets []policyv1.PodDisruptionBudget) string {
	for _, budget := range budgets {
		selector, err := metav1.LabelSelectorAsSelector(budget.Spec.Selector)
		if err == nil && budget.Namespace == pod.Namespace && selector.Matches(labels.Set(pod.Labels)) &&
			budget.Status.DisruptionsAllowed == 0 && budget.Status.CurrentHealthy >= budget.Status.ExpectedPods {
			return budget.Namespace + "/" + budget.Name
		}
	}
	return ""
}

// podRequests is what the scheduler reserves for the pod, CPU in millicores: its containers and sidecars together,
// or an init container with the sidecars before it when that is more. A request of the pod itself replaces both, and
// its overhead is added.
func podRequests(pod corev1.Pod, name corev1.ResourceName) int64 {
	var sidecars, starting, running int64
	for _, container := range pod.Spec.InitContainers {
		request := amountOf(container.Resources.Requests, name)
		if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecars += request
			continue
		}
		starting = max(starting, sidecars+request)
	}
	for _, container := range pod.Spec.Containers {
		running += amountOf(container.Resources.Requests, name)
	}
	total := max(running+sidecars, starting)
	if pod.Spec.Resources != nil {
		if _, stated := pod.Spec.Resources.Requests[name]; stated {
			total = amountOf(pod.Spec.Resources.Requests, name)
		}
	}
	return total + amountOf(pod.Spec.Overhead, name)
}

func amountOf(list corev1.ResourceList, name corev1.ResourceName) int64 {
	quantity := list[name]
	if name == corev1.ResourceCPU {
		return quantity.MilliValue()
	}
	return quantity.Value()
}
