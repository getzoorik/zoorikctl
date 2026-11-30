package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func amounts(cpu, memory string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu),
		corev1.ResourceMemory: resource.MustParse(memory)}
}

func requesting(cpu, memory string) corev1.Container {
	return corev1.Container{Resources: corev1.ResourceRequirements{Requests: amounts(cpu, memory)}}
}

func sidecar(cpu, memory string) corev1.Container {
	always := corev1.ContainerRestartPolicyAlways
	container := requesting(cpu, memory)
	container.RestartPolicy = &always
	return container
}

func podOn(machine, name string, phase corev1.PodPhase, cpu, memory string) *corev1.Pod {
	item := pod(name, phase, nil)
	item.Spec.NodeName = machine
	item.Spec.Containers = []corev1.Container{requesting(cpu, memory)}
	return item
}

func ofDaemonSet(item *corev1.Pod, name string) *corev1.Pod {
	controller := true
	item.OwnerReferences = []metav1.OwnerReference{{Kind: kindDaemonSet, Name: name, Controller: &controller}}
	return item
}

func TestAKSPoolLoad(t *testing.T) {
	machine := func(name, pool, cpu, memory string, volumes int) *corev1.Node {
		item := node(name, "azure:///"+name, true, map[string]string{AKSPoolLabel: pool})
		item.Status.Allocatable = amounts(cpu, memory)
		item.Status.VolumesAttached = make([]corev1.AttachedVolume, volumes)
		return item
	}
	inits := podOn("system-1", "inits", corev1.PodRunning, "100m", "100Mi")
	inits.Spec.InitContainers = []corev1.Container{requesting("300m", "50Mi")}
	namesake := ofDaemonSet(podOn("system-1", "disks-1", corev1.PodRunning, "20m", "20Mi"), "disks")
	namesake.Namespace = "kube-system"
	objects := []runtime.Object{
		machine("system-1", "nodepool1", "1900m", "9Gi", 2),
		machine("system-2", "nodepool1", "1800m", "8Gi", 1),
		machine("system-3", "nodepool1", "1850m", "10Gi", 0),
		machine("user-1", "userpool", "500m", "1Gi", 4),
		podOn("system-1", "app", corev1.PodRunning, "200m", "200Mi"),
		inits,
		ofDaemonSet(podOn("system-1", "proxy-1", corev1.PodRunning, "100m", "60Mi"), "proxy"),
		ofDaemonSet(podOn("system-2", "proxy-2", corev1.PodRunning, "50m", "70Mi"), "proxy"),
		ofDaemonSet(podOn("system-2", "disks-1", corev1.PodRunning, "10m", "10Mi"), "disks"),
		namesake,
		podOn("system-1", "done", corev1.PodSucceeded, "1", "1Gi"),
		podOn("system-1", "failed", corev1.PodFailed, "1", "1Gi"),
		podOn("user-1", "other", corev1.PodRunning, "1", "1Gi"),
		podOn("", "waiting", corev1.PodPending, "1", "1Gi"),
	}
	load, err := AKSPoolLoad(context.Background(), &Target{Clientset: fake.NewSimpleClientset(objects...)}, "nodepool1")
	want := PoolLoad{Machines: 3, Pods: 5, Volumes: 3, MilliCPU: 200 + 300 + 100 + 10 + 20,
		Memory: (200 + 100 + 70 + 10 + 20) << 20, AllocatableMilliCPU: 1800, AllocatableMemory: 8 << 30}
	if err != nil || load != want {
		t.Fatalf("load = %+v, %v, want %+v", load, err, want)
	}

	for _, test := range []struct {
		machine string
		phase   corev1.PodPhase
		want    bool
	}{{"system-2", corev1.PodRunning, true}, {"user-1", corev1.PodRunning, false},
		{"system-2", corev1.PodSucceeded, false}} {
		sized := podOn(test.machine, "sized", test.phase, "10m", "10Mi")
		sized.Annotations = map[string]string{"coral.zoorik.com/recommendation-hash": "vh-1"}
		target := &Target{Clientset: fake.NewSimpleClientset(append(objects[:len(objects):len(objects)], sized)...)}
		if load, err := AKSPoolLoad(context.Background(), target, "nodepool1"); err != nil || load.Sized != test.want {
			t.Errorf("a sized pod on %s, %s: sized %v, %v, want %v", test.machine, test.phase, load.Sized, err, test.want)
		}
	}
}

func TestAKSPoolLoadNamesABudgetThatLetsNoneLeave(t *testing.T) {
	labels := map[string]string{"app": "dns"}
	for _, test := range []struct {
		what                       string
		namespace                  string
		selector                   map[string]string
		allowed, healthy, expected int32
		want                       string
	}{
		{"allows none, all healthy", "apps", labels, 0, 1, 1, "apps/keep"},
		{"allows none, a copy not healthy yet", "apps", labels, 0, 1, 2, ""},
		{"allows one", "apps", labels, 1, 2, 2, ""},
		{"covers another app", "apps", map[string]string{"app": "other"}, 0, 1, 1, ""},
		{"covers every pod of another namespace", "kube-system", map[string]string{}, 0, 1, 1, ""},
		{"covers every pod of the namespace", "apps", map[string]string{}, 0, 1, 1, "apps/keep"},
		{"covers the daemon", "apps", map[string]string{"app": "proxy"}, 0, 1, 1, ""},
		{"covers the app on another pool", "apps", map[string]string{"app": "elsewhere"}, 0, 1, 1, ""},
	} {
		app, daemon := podOn("system-1", "dns-1", corev1.PodRunning, "10m", "10Mi"),
			ofDaemonSet(podOn("system-1", "proxy-1", corev1.PodRunning, "10m", "10Mi"), "proxy")
		elsewhere := podOn("user-1", "elsewhere-1", corev1.PodRunning, "10m", "10Mi")
		app.Labels, daemon.Labels = labels, map[string]string{"app": "proxy"}
		elsewhere.Labels = map[string]string{"app": "elsewhere"}
		budget := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "keep", Namespace: test.namespace},
			Spec: policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: test.selector}},
			Status: policyv1.PodDisruptionBudgetStatus{DisruptionsAllowed: test.allowed, CurrentHealthy: test.healthy,
				ExpectedPods: test.expected}}
		load, err := AKSPoolLoad(context.Background(), &Target{Clientset: fake.NewSimpleClientset(
			node("system-1", "azure:///system-1", true, map[string]string{AKSPoolLabel: "nodepool1"}),
			node("user-1", "azure:///user-1", true, map[string]string{AKSPoolLabel: "userpool"}),
			app, daemon, elsewhere, budget)}, "nodepool1")
		if err != nil || load.Budget != test.want {
			t.Errorf("a budget that %s: %q, %v, want %q", test.what, load.Budget, err, test.want)
		}
	}
}

func TestPodRequests(t *testing.T) {
	app := requesting("200m", "200Mi")
	for _, test := range []struct {
		what     string
		spec     corev1.PodSpec
		milliCPU int64
		mebibyte int64
	}{
		{"containers together", corev1.PodSpec{Containers: []corev1.Container{app, app}}, 400, 400},
		{"no requests", corev1.PodSpec{Containers: []corev1.Container{{}}}, 0, 0},
		{"the largest init container", corev1.PodSpec{Containers: []corev1.Container{app},
			InitContainers: []corev1.Container{requesting("300m", "10Mi"), requesting("250m", "20Mi")}}, 300, 200},
		{"a sidecar", corev1.PodSpec{Containers: []corev1.Container{app},
			InitContainers: []corev1.Container{sidecar("100m", "50Mi")}}, 300, 250},
		{"an init container after a sidecar", corev1.PodSpec{Containers: []corev1.Container{app},
			InitContainers: []corev1.Container{sidecar("100m", "50Mi"), requesting("300m", "10Mi")}}, 400, 250},
		{"an init container before a sidecar", corev1.PodSpec{Containers: []corev1.Container{app},
			InitContainers: []corev1.Container{requesting("250m", "10Mi"), sidecar("100m", "50Mi")}}, 300, 250},
		{"a request of the pod", corev1.PodSpec{Containers: []corev1.Container{app},
			Resources: &corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("700m")}}}, 700, 200},
		{"overhead", corev1.PodSpec{Containers: []corev1.Container{app}, Overhead: amounts("50m", "30Mi")}, 250, 230},
	} {
		item := corev1.Pod{Spec: test.spec}
		milliCPU, memory := podRequests(item, corev1.ResourceCPU), podRequests(item, corev1.ResourceMemory)
		if milliCPU != test.milliCPU || memory != test.mebibyte<<20 {
			t.Errorf("%s: %d m, %d bytes, want %d m, %d Mi", test.what, milliCPU, memory, test.milliCPU, test.mebibyte)
		}
	}
}
