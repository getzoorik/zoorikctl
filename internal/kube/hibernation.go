package kube

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/text"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	HibernationConfigMap = "zoorik-agent-hibernation"
	HibernationHold      = ZoorikKeyPrefix + "hibernation"

	hibernationAsleep  = "asleep"
	hibernationLeaving = "leaving"
	releaseStepWake    = "wake"
)

var holdOffPatch = []byte(`{"spec":{"schedulingGates":[{"$patch":"delete","name":"` + HibernationHold + `"}]}}`)

func (p *ReleasePlan) readHibernation(ctx context.Context, target *Target) error {
	record, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, HibernationConfigMap,
		metav1.GetOptions{})
	switch {
	case err == nil:
		p.hibernation = true
		_, p.asleep = record.Data[hibernationAsleep]
	case !apierrors.IsNotFound(err):
		return err
	}
	held, err := heldPods(ctx, target)
	p.held = len(held)
	return err
}

func (p *ReleasePlan) wakeItems() []ReleaseItem {
	var items []ReleaseItem
	if p.hibernation {
		detail := "marked leaving, so the agent never puts the cluster to sleep again"
		if p.asleep {
			detail = "the night's mark taken off and marked leaving, so the agent wakes the cluster and never " +
				"puts it to sleep again"
		}
		items = append(items, ReleaseItem{Step: releaseStepWake, Kind: kindConfigMap, Namespace: AgentNamespace,
			Name: HibernationConfigMap, Detail: detail})
	}
	if p.held > 0 {
		items = append(items, ReleaseItem{Step: releaseStepWake, Name: countOf(p.held, "pod", "pods") +
			" held for the night", Detail: "the hold taken off, so they start"})
	}
	return items
}

// WakeCluster wakes a sleeping cluster before anything else leaves: with the mark off and the cluster marked leaving,
// the agent and its webhook hold no new pod, and every pod already held is let go here with the person's own login,
// so no app stays stopped once the agent is gone.
func (p *ReleasePlan) WakeCluster(ctx context.Context, target *Target, now time.Time,
	report func(ReleaseItem)) error {
	if len(p.Wake) == 0 {
		return nil
	}
	if p.hibernation {
		body, err := json.Marshal(map[string]any{"data": map[string]any{
			hibernationLeaving: now.UTC().Format(time.RFC3339), hibernationAsleep: nil}})
		if err != nil {
			return err
		}
		_, err = target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Patch(ctx, HibernationConfigMap,
			types.MergePatchType, body, metav1.PatchOptions{FieldManager: FieldManager})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		report(p.Wake[0])
	}
	woken := 0
	refused := map[string]string{}
	for {
		held, err := heldPods(ctx, target)
		if err != nil {
			return err
		}
		patched := 0
		for _, pod := range held {
			key := pod.Namespace + "/" + pod.Name
			if _, already := refused[key]; already {
				continue
			}
			_, err := target.Clientset.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name,
				types.StrategicMergePatchType, holdOffPatch, metav1.PatchOptions{FieldManager: FieldManager})
			switch {
			case err == nil:
				woken++
				patched++
			case apierrors.IsNotFound(err):
			case ctx.Err() != nil:
				return ctx.Err()
			default:
				refused[key] = strings.TrimSuffix(text.OneLine(err.Error()), ".")
			}
		}
		if patched == 0 {
			break
		}
	}
	if woken > 0 {
		report(ReleaseItem{Step: releaseStepWake, Name: countOf(woken, "pod", "pods") + " held for the night",
			Detail: "the hold taken off, so they start"})
	}
	keys := make([]string, 0, len(refused))
	for key := range refused {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		namespace, name, _ := strings.Cut(key, "/")
		report(ReleaseItem{Step: releaseStepWake, Kind: kindPod, Namespace: namespace, Name: name,
			Detail: "Kubernetes refused to take its hold off (" + refused[key] + "); it stays held until the " +
				"scheduling gate " + HibernationHold + " is removed", Left: true})
	}
	return nil
}

// ClearLeaving takes off the mark an earlier disconnect left, so the agent this connect installs may sleep the
// cluster again. It says whether there was one.
func ClearLeaving(ctx context.Context, target *Target) (bool, error) {
	record, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, HibernationConfigMap,
		metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	written, marked := record.Data[hibernationLeaving]
	if !marked {
		return false, nil
	}
	var patch jsonPatch
	patch.drop(pointer("data", hibernationLeaving), written)
	_, err = target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Patch(ctx, HibernationConfigMap,
		types.JSONPatchType, patch.body(), jsonPatchOptions)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func ClearLeavingCommand(target *Target) string {
	return target.Kubectl("-n " + AgentNamespace + " patch configmap " + HibernationConfigMap +
		` --type merge -p '{"data":{"` + hibernationLeaving + `":null}}'`)
}

func heldPods(ctx context.Context, target *Target) ([]corev1.Pod, error) {
	pods, err := target.Clientset.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return !slices.ContainsFunc(pod.Spec.SchedulingGates, func(gate corev1.PodSchedulingGate) bool {
			return gate.Name == HibernationHold
		})
	}), nil
}
