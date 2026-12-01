package kube

import (
	"context"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
)

func gateRecord(ctx context.Context, target *Target) (map[string]string, error) {
	record, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, EvictionGate, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return record.Data, nil
}

func patchGateRecord(ctx context.Context, target *Target, patch jsonPatch) error {
	_, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Patch(ctx, EvictionGate, types.JSONPatchType,
		patch.body(), jsonPatchOptions)
	_, err = outcomeOf(err)
	return err
}

// forgetMarked makes the agent say again that it has marked the pods. An agent that was down until this connect has
// marked none of the pods started since, and the key it wrote before that is still there.
func forgetMarked(ctx context.Context, target *Target) error {
	record, err := gateRecord(ctx, target)
	written, marked := record[gateMarkedKey]
	if err != nil || !marked {
		return err
	}
	var patch jsonPatch
	patch.drop(pointer("data", gateMarkedKey), written)
	return patchGateRecord(ctx, target, patch)
}

// DeleteGateRecord ends the gate's hold with the gate: the next agent installed here holds pods only once it runs the
// machines.
func DeleteGateRecord(ctx context.Context, target *Target) error {
	return deleteConfigMap(ctx, target, EvictionGate)
}

func deleteConfigMap(ctx context.Context, target *Target, name string) error {
	err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func gateRows(record map[string]string) []handoverRow {
	var rows []handoverRow
	for _, key := range slices.Sorted(maps.Keys(record)) {
		var entry struct {
			Copy map[string]any `json:"copy"`
		}
		if json.Unmarshal([]byte(record[key]), &entry) == nil && entry.Copy != nil {
			rows = append(rows, handoverRow{entry: key, written: record[key], value: entry.Copy})
		}
	}
	return rows
}

func keptPods(ctx context.Context, target *Target) ([]corev1.Pod, error) {
	pods, err := target.Clientset.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		_, pinned := pod.Annotations[AnnotationDoNotDisruptBy]
		return !pinned
	}), nil
}
