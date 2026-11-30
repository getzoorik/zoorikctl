package kube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/text"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	SystemSurgeNodePool = "system-surge"

	annotationCPULimitBefore = ZoorikKeyPrefix + "cpu-limit-before"

	systemPodsPoll = 5 * time.Second
)

// SystemPool is a NodePool that node auto provisioning may add a system machine to, with the CPU limit it has while it
// is open, empty for none. A closed one has the limit 0 and keeps the other in an annotation.
type SystemPool struct {
	Name     string
	resource schema.GroupVersionResource
	closed   bool
	limit    string
}

func systemPools(ctx context.Context, target *Target) ([]SystemPool, error) {
	gvr, served := mappedResource(target, KarpenterGroup, KindNodePool)
	if !served {
		return nil, nil
	}
	var pools []SystemPool
	for _, name := range []string{SystemSurgeNodePool, CoralSystemNodePool} {
		item, err := target.Dynamic.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pool := SystemPool{Name: name, resource: gvr, limit: poolOf(*item).LimitsCPU}
		if before, closed := item.GetAnnotations()[annotationCPULimitBefore]; closed {
			pool.closed, pool.limit = true, before
		}
		pools = append(pools, pool)
	}
	return pools, nil
}

func ClosedSystemPools(ctx context.Context, target *Target) ([]SystemPool, error) {
	pools, err := systemPools(ctx, target)
	return slices.DeleteFunc(pools, func(pool SystemPool) bool { return !pool.closed }), err
}

// CloseSystemPools keeps node auto provisioning from adding a system machine. It returns the pools that are closed, also
// when it fails.
func CloseSystemPools(ctx context.Context, target *Target) ([]SystemPool, error) {
	pools, err := systemPools(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("node auto provisioning could not be held from adding a machine (%s)",
			text.OneLine(err.Error()))
	}
	for i, pool := range pools {
		if pool.closed {
			continue
		}
		if err := pool.patch(ctx, target, cpuLimitPatch("0", pool.limit)); err != nil {
			return pools[:i], fmt.Errorf("NodePool %s could not be held from adding a machine (%s)", pool.Name,
				text.OneLine(err.Error()))
		}
	}
	return pools, nil
}

// OpenSystemPools opens closed pools. Its error names each one that stays closed.
func OpenSystemPools(ctx context.Context, target *Target, closed []SystemPool) error {
	var stay []string
	for _, pool := range closed {
		if err := pool.Open(ctx, target); err != nil {
			stay = append(stay, "NodePool "+pool.Name+" stays closed to new machines ("+text.OneLine(err.Error())+
				"). The next zoorikctl cluster connect opens it.")
		}
	}
	if len(stay) > 0 {
		return errors.New(strings.Join(stay, " "))
	}
	return nil
}

func (p SystemPool) Open(ctx context.Context, target *Target) error {
	err := p.patch(ctx, target, p.OpeningPatch())
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (p SystemPool) OpeningPatch() string {
	if p.limit == "" {
		return cpuLimitPatch(nil, nil)
	}
	return cpuLimitPatch(p.limit, nil)
}

func cpuLimitPatch(limit, before any) string {
	body, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{annotationCPULimitBefore: before}},
		"spec":     map[string]any{"limits": map[string]any{"cpu": limit}},
	})
	return string(body)
}

// patch changes zoorik-system as the agent, because the lock on Zoorik's pools lets no one else change its spec.
func (p SystemPool) patch(ctx context.Context, target *Target, body string) error {
	client := target.Dynamic
	if p.Name == CoralSystemNodePool {
		client = target.Agent
	}
	_, err := client.Resource(p.resource).Patch(ctx, p.Name, types.MergePatchType, []byte(body),
		metav1.PatchOptions{FieldManager: FieldManager})
	return err
}

// AwaitSystemPods waits until every pod of kube-system has a machine, because a pool opened before that adds one.
func AwaitSystemPods(ctx context.Context, target *Target, limit time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		pods, err := target.Clientset.CoreV1().Pods(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{})
		if err == nil && !slices.ContainsFunc(pods.Items, func(pod corev1.Pod) bool {
			return pod.Status.Phase == corev1.PodPending && pod.Spec.NodeName == ""
		}) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(systemPodsPoll):
		}
	}
}
