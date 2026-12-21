package kube

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/text"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	LabelNodePool = "karpenter.sh/nodepool"
	KindNodeClaim = "NodeClaim"

	ProgressStall = 20 * time.Minute

	poolPoll        = 10 * time.Second
	releaseStepPool = "pool"
	kindPod         = "Pod"
	flagTrue        = "true"
)

var coralNamespaces = map[string]bool{AgentNamespace: true, LiveMigrationNamespace: true, GuardNamespace: true,
	ThreatSensorNamespace: true}

type coralPool struct {
	name     string
	deleting bool
	machines int
}

// Progress tells a wait that moves from one that stalled: it stalls once what is left has not shrunk for
// ProgressStall.
type Progress struct {
	seen   bool
	lowest int
	since  time.Time
}

func (p *Progress) Stalled(left int) bool {
	now := time.Now()
	if !p.seen || left < p.lowest {
		p.seen, p.lowest, p.since = true, left, now
	}
	return now.Sub(p.since) >= ProgressStall
}

func (p *ReleasePlan) readPools(ctx context.Context, target *Target) error {
	p.nodes = nil
	nodes, err := target.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, node := range nodes.Items {
		if nodeMarked(node) {
			p.nodes = append(p.nodes, node)
		}
	}
	p.pools, err = coralPools(ctx, target)
	return err
}

func coralPools(ctx context.Context, target *Target) ([]coralPool, error) {
	resource, served := mappedResource(target, KarpenterGroup, KindNodePool)
	if !served {
		return nil, nil
	}
	var pools []coralPool
	for _, name := range []string{CoralNodePool, CoralSystemNodePool} {
		item, err := target.Dynamic.Resource(resource).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if absentAPI(err) {
				continue
			}
			return nil, err
		}
		machines, err := poolClaims(ctx, target, name)
		if err != nil {
			return nil, err
		}
		pools = append(pools, coralPool{name: name, deleting: item.GetDeletionTimestamp() != nil,
			machines: machines})
	}
	return pools, nil
}

func (p *ReleasePlan) PoolNames() []string {
	names := make([]string, 0, len(p.pools))
	for _, pool := range p.pools {
		names = append(names, pool.name)
	}
	return names
}

func (p *ReleasePlan) poolItems() []ReleaseItem {
	items := make([]ReleaseItem, 0, len(p.pools))
	for _, pool := range p.pools {
		items = append(items, ReleaseItem{Step: releaseStepPool, Kind: KindNodePool, Name: pool.name,
			Detail: countOf(pool.machines, "machine", "machines") + "; Zoorik deletes it, with its node class, " +
				"and each app moves to your node pools, its new copy first"})
	}
	return items
}

// AwaitPoolsGone waits until Coral's NodePools are gone and no NodeClaim of theirs is left.
func (p *ReleasePlan) AwaitPoolsGone(ctx context.Context, target *Target, waiting func(string)) ([]string, error) {
	names := p.PoolNames()
	progress := &Progress{}
	for {
		pools, err := coralPools(ctx, target)
		if err != nil {
			return nil, err
		}
		machines := 0
		for _, name := range names {
			left, err := poolClaims(ctx, target, name)
			if err != nil {
				return nil, err
			}
			machines += left
		}
		if len(pools) == 0 && machines == 0 {
			return nil, nil
		}
		pods, err := podsOnPools(ctx, target, names)
		if err != nil {
			return nil, err
		}
		if progress.Stalled(len(pools) + machines + len(pods)) {
			return poolStuck(ctx, target, pools, pods, names, machines), nil
		}
		waiting(fmt.Sprintf("Waiting for Zoorik's node pools to go: %s and %s left...",
			countOf(machines, "machine", "machines"), countOf(len(pods), "pod", "pods")))
		if err := pause(ctx, poolPoll); err != nil {
			return nil, err
		}
	}
}

func poolStuck(ctx context.Context, target *Target, pools []coralPool, pods []corev1.Pod, names []string,
	machines int) []string {
	var stuck []string
	for _, pod := range pods {
		if !toleratesEverything(pod) {
			stuck = append(stuck, "pod "+pod.Name+" in "+pod.Namespace+" cannot leave machine "+pod.Spec.NodeName+
				": "+leaveReason(ctx, target, pod))
		}
	}
	if len(stuck) > 0 {
		return stuck
	}
	for _, pool := range pools {
		if !pool.deleting {
			stuck = append(stuck, "Zoorik has not deleted NodePool "+pool.name+" yet: `"+
				target.Kubectl("-n "+AgentNamespace+" logs deployment/"+AgentWorkload)+"` says why")
			continue
		}
		stuck = append(stuck, "NodePool "+pool.name+" still has "+countOf(pool.machines, "machine", "machines")+": "+
			text.OrText(poolWarning(ctx, target, pool.name), "they have not been removed yet"))
	}
	if len(stuck) > 0 {
		return stuck
	}
	warning := ""
	for _, name := range names {
		warning = text.OrText(warning, poolWarning(ctx, target, name))
	}
	return []string{countOf(machines, "machine", "machines") + " of Zoorik's deleted node pools still run: " +
		text.OrText(warning, "they have not been removed yet")}
}

func poolClaims(ctx context.Context, target *Target, pool string) (int, error) {
	resource, served := mappedResource(target, KarpenterGroup, KindNodeClaim)
	if !served {
		return 0, nil
	}
	list, err := target.Dynamic.Resource(resource).List(ctx, metav1.ListOptions{LabelSelector: LabelNodePool + "=" +
		pool})
	if err != nil {
		if absentAPI(err) {
			return 0, nil
		}
		return 0, err
	}
	return len(list.Items), nil
}

func podsOnPools(ctx context.Context, target *Target, pools []string) ([]corev1.Pod, error) {
	if len(pools) == 0 {
		return nil, nil
	}
	core := target.Clientset.CoreV1()
	nodes, err := core.Nodes().List(ctx, metav1.ListOptions{LabelSelector: LabelNodePool + " in (" +
		strings.Join(pools, ",") + ")"})
	if err != nil {
		return nil, err
	}
	var pods []corev1.Pod
	for _, node := range nodes.Items {
		listed, err := core.Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" +
			node.Name})
		if err != nil {
			return nil, err
		}
		for _, pod := range listed.Items {
			if !podExempt(pod) {
				pods = append(pods, pod)
			}
		}
	}
	return pods, nil
}

func podExempt(pod corev1.Pod) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed ||
		pod.DeletionTimestamp != nil || coralNamespaces[pod.Namespace] {
		return true
	}
	if _, mirror := pod.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return true
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == kindDaemonSet {
			return true
		}
	}
	controller := metav1.GetControllerOf(&pod)
	return controller != nil && controller.Kind == kindNode
}

func toleratesEverything(pod corev1.Pod) bool {
	for _, toleration := range pod.Spec.Tolerations {
		if toleration.Key == "" && toleration.Operator == corev1.TolerationOpExists &&
			(toleration.Effect == "" || toleration.Effect == corev1.TaintEffectNoSchedule) {
			return true
		}
	}
	return false
}

func poolWarning(ctx context.Context, target *Target, pool string) string {
	newest, newestAt := "", time.Time{}
	consider := func(kind, name string) {
		if warning, at := warningOf(ctx, target, metav1.NamespaceAll, kind, name); warning != "" && at.After(newestAt) {
			newest, newestAt = warning, at
		}
	}
	selector := metav1.ListOptions{LabelSelector: LabelNodePool + "=" + pool}
	if nodes, err := target.Clientset.CoreV1().Nodes().List(ctx, selector); err == nil {
		for _, node := range nodes.Items {
			consider(kindNode, node.Name)
		}
	}
	if resource, served := mappedResource(target, KarpenterGroup, KindNodeClaim); served {
		if claims, err := target.Dynamic.Resource(resource).List(ctx, selector); err == nil {
			for _, claim := range claims.Items {
				consider(KindNodeClaim, claim.GetName())
			}
		}
	}
	return newest
}

func leaveReason(ctx context.Context, target *Target, pod corev1.Pod) string {
	budgets, err := target.Clientset.PolicyV1().PodDisruptionBudgets(pod.Namespace).List(ctx, metav1.ListOptions{})
	if err == nil {
		for _, budget := range budgets.Items {
			selector, err := metav1.LabelSelectorAsSelector(budget.Spec.Selector)
			if err == nil && !selector.Empty() && selector.Matches(labels.Set(pod.Labels)) &&
				budget.Status.DisruptionsAllowed == 0 {
				return "PodDisruptionBudget " + budget.Name + " allows no disruption now"
			}
		}
	}
	if pod.Annotations[AnnotationDoNotDisrupt] == flagTrue {
		return "it is marked " + AnnotationDoNotDisrupt
	}
	warning, _ := warningOf(ctx, target, pod.Namespace, kindPod, pod.Name)
	return text.OrText(warning, "it has not left yet")
}

func warningOf(ctx context.Context, target *Target, namespace, kind, name string) (string, time.Time) {
	events, err := target.Clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "type=" +
		corev1.EventTypeWarning + ",involvedObject.kind=" + kind + ",involvedObject.name=" + name})
	if err != nil {
		return "", time.Time{}
	}
	newest, newestAt := "", time.Time{}
	for _, event := range events.Items {
		at := event.LastTimestamp.Time
		if event.EventTime.After(at) {
			at = event.EventTime.Time
		}
		if newest == "" || at.After(newestAt) {
			newest, newestAt = event.Reason+": "+text.OneLine(event.Message), at
		}
	}
	return newest, newestAt
}
