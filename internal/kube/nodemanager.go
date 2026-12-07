package kube

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/setup"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
)

const (
	ConnectRecordName = "zoorik-connect-record"

	NodeManagerGrant = "node-manager"

	CoralNodePool = "zoorik"

	CoralSystemNodePool = "zoorik-system"

	AnswerYes = "yes"

	AnswerNo = "no"

	recordAnswer = "answer"

	recordBlocker = "blocker"

	recordProvisioner = "provisioner"

	recordRecordedAt = "recordedAt"

	recordProvisionerRole = "provisionerRole"

	provisionerPending = "pending"

	provisionerReady = "ready"

	recordPoolName = "name"

	recordPoolSize = "aks.size."

	recordPoolSizeTo = "aks.sizeTo."

	gateHoldKey = "hold"

	gateMarkedKey = "marked"

	onlyReadyCopy = "only-ready-copy"

	EKSNodeGroupLabel = "eks.amazonaws.com/nodegroup"

	AKSPoolLabel = "kubernetes.azure.com/agentpool"

	nodePoolPoll = 5 * time.Second
)

type ConnectRecord struct {
	Answer          string
	Blocker         string
	Key             string
	Pools           string
	ProvisionerRole string
}

func WithoutNodeManagerGrant(docs []setup.Document) []setup.Document {
	kept := make([]setup.Document, 0, len(docs))
	for _, doc := range docs {
		if doc.GetLabels()[GrantLabel] != NodeManagerGrant {
			kept = append(kept, doc)
		}
	}
	return kept
}

// WriteConnectRecord keeps the pool values once a Yes connect has written them, through every later connect: by then
// Coral may have emptied the pools, and disconnect puts back what the record holds.
func WriteConnectRecord(ctx context.Context, target *Target, record ConnectRecord, now time.Time) error {
	configMaps := target.Clientset.CoreV1().ConfigMaps(AgentNamespace)
	existing, err := configMaps.Get(ctx, ConnectRecordName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = configMaps.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: ConnectRecordName, Namespace: AgentNamespace,
				Labels: map[string]string{ManagedByLabelKey: FieldManager}},
			Data: recordData(nil, record, now),
		}, metav1.CreateOptions{FieldManager: FieldManager})
		return err
	}
	if err != nil {
		return err
	}
	existing.Data = recordData(existing.Data, record, now)
	_, err = configMaps.Update(ctx, existing, metav1.UpdateOptions{FieldManager: FieldManager})
	return err
}

func recordData(previous map[string]string, record ConnectRecord, now time.Time) map[string]string {
	data := map[string]string{
		recordAnswer:     record.Answer,
		recordBlocker:    record.Blocker,
		recordRecordedAt: now.UTC().Format(time.RFC3339),
	}
	if record.ProvisionerRole != "" {
		data[recordProvisionerRole] = record.ProvisionerRole
	}
	if provisioner, written := previous[recordProvisioner]; written {
		data[recordProvisioner] = provisioner
		if pools, held := previous[record.Key]; held && record.Answer == AnswerYes {
			data[record.Key] = withNewPools(pools, record.Pools)
		}
		for key, value := range previous {
			if _, set := data[key]; !set {
				data[key] = value
			}
		}
		if record.ProvisionerRole == "" {
			delete(data, recordProvisionerRole)
		}
		return data
	}
	if record.Key != "" {
		data[record.Key] = record.Pools
	}
	if record.Answer == AnswerYes {
		data[recordProvisioner] = provisionerPending
	}
	return data
}

// withNewPools adds the pools made since the record was written: this connect may change them too.
func withNewPools(held, found string) string {
	var record, now map[string]any
	if json.Unmarshal([]byte(held), &record) != nil || json.Unmarshal([]byte(found), &now) != nil {
		return held
	}
	for list, value := range now {
		pools, _ := value.([]any)
		kept, _ := record[list].([]any)
		for _, pool := range pools {
			if !slices.ContainsFunc(kept, func(one any) bool { return recordedName(one) == recordedName(pool) }) {
				kept = append(kept, pool)
				record[list] = kept
			}
		}
	}
	merged, err := json.Marshal(record)
	if err != nil {
		return held
	}
	return string(merged)
}

func recordedName(pool any) any {
	fields, _ := pool.(map[string]any)
	return fields[recordPoolName]
}

func MarkProvisionerReady(ctx context.Context, target *Target) error {
	configMaps := target.Clientset.CoreV1().ConfigMaps(AgentNamespace)
	existing, err := configMaps.Get(ctx, ConnectRecordName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if existing.Data == nil {
		existing.Data = map[string]string{}
	}
	existing.Data[recordProvisioner] = provisionerReady
	_, err = configMaps.Update(ctx, existing, metav1.UpdateOptions{FieldManager: FieldManager})
	return err
}

// RecordedPools returns what a Yes connect noted about the pools, by cloud key, and whether the record exists. A
// record that only No or blocked connects wrote holds nothing to put back.
func RecordedPools(ctx context.Context, target *Target) (map[string]string, bool, error) {
	existing, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, ConnectRecordName,
		metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if _, yes := existing.Data[recordProvisioner]; !yes {
		return nil, true, nil
	}
	return existing.Data, true, nil
}

// PoolSize is the machine size zoorikctl left on an AKS node pool and, while that change is not known to have ended,
// the one it asked for. Both are empty when zoorikctl asked for none.
func PoolSize(recorded map[string]string, pool string) (left, asked string) {
	return recorded[recordPoolSize+pool], recorded[recordPoolSizeTo+pool]
}

func NotePoolSize(ctx context.Context, target *Target, pool, left, asked string) error {
	data := map[string]any{recordPoolSize + pool: left, recordPoolSizeTo + pool: nil}
	if asked != "" {
		data[recordPoolSizeTo+pool] = asked
	}
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return err
	}
	_, err = target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Patch(ctx, ConnectRecordName,
		types.MergePatchType, body, metav1.PatchOptions{FieldManager: FieldManager})
	return err
}

func NoteProvisionerRole(ctx context.Context, target *Target, role string) (bool, error) {
	body, err := json.Marshal(map[string]any{"data": map[string]string{recordProvisionerRole: role}})
	if err != nil {
		return false, err
	}
	_, err = target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Patch(ctx, ConnectRecordName,
		types.MergePatchType, body, metav1.PatchOptions{FieldManager: FieldManager})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func DeleteConnectRecord(ctx context.Context, target *Target) error {
	return deleteConfigMap(ctx, target, ConnectRecordName)
}

func ConnectRecordAnswer(ctx context.Context, target *Target) (string, error) {
	existing, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, ConnectRecordName,
		metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return existing.Data[recordAnswer], nil
}

// PinnedPods lists, for each built-in pool, the pods that can run on it and on none of Coral's pools, judged only
// by the karpenter.sh/nodepool label in their node selector and required node affinity, and the pods on its machines
// that the agent marked: the only Ready copy of an app it cannot copy.
func PinnedPods(ctx context.Context, target *Target, builtIn, coral []string) (map[string][]string, error) {
	pods, err := target.Clientset.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	nodes, err := target.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: karpenterNodePoolLabel})
	if err != nil {
		return nil, err
	}
	poolOfNode := map[string]string{}
	for _, node := range nodes.Items {
		poolOfNode[node.Name] = node.Labels[karpenterNodePoolLabel]
	}
	pinned := map[string][]string{}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		onCoral := slices.ContainsFunc(coral, func(pool string) bool { return runsOnPool(pod, pool) })
		marked := pod.Annotations[AnnotationDoNotDisruptBy] == onlyReadyCopy
		for _, pool := range builtIn {
			if (marked && poolOfNode[pod.Spec.NodeName] == pool) || (!onCoral && runsOnPool(pod, pool)) {
				pinned[pool] = append(pinned[pool], pod.Namespace+"/"+pod.Name)
			}
		}
	}
	return pinned, nil
}

func runsOnPool(pod corev1.Pod, pool string) bool {
	if value, set := pod.Spec.NodeSelector[karpenterNodePoolLabel]; set && value != pool {
		return false
	}
	affinity := pod.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil ||
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return true
	}
	terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		return true
	}
	return slices.ContainsFunc(terms, func(term corev1.NodeSelectorTerm) bool { return poolTermAllows(term, pool) })
}

var nodeOperators = map[corev1.NodeSelectorOperator]selection.Operator{
	corev1.NodeSelectorOpIn:           selection.In,
	corev1.NodeSelectorOpNotIn:        selection.NotIn,
	corev1.NodeSelectorOpExists:       selection.Exists,
	corev1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
	corev1.NodeSelectorOpGt:           selection.GreaterThan,
	corev1.NodeSelectorOpLt:           selection.LessThan,
}

func poolTermAllows(term corev1.NodeSelectorTerm, pool string) bool {
	set := labels.Set{karpenterNodePoolLabel: pool}
	for _, expression := range term.MatchExpressions {
		if expression.Key != karpenterNodePoolLabel {
			continue
		}
		operator, known := nodeOperators[expression.Operator]
		if !known {
			return false
		}
		requirement, err := labels.NewRequirement(expression.Key, operator, expression.Values)
		if err != nil || !requirement.Matches(set) {
			return false
		}
	}
	return true
}

// AwaitSwitchOff waits until Coral's pools are Ready, the gate holds and the agent has marked the only Ready copies it
// cannot copy. The switch-off drains the built-in pools' machines at once: a gate that does not hold lets every
// eviction through before the new copy is Ready, and the machine of a copy that is not marked yet stays draining, or on
// EKS Auto Mode takes the copy with it after 24 hours.
func AwaitSwitchOff(ctx context.Context, target *Target, names []string, deadline time.Time) (bool, error) {
	if err := forgetMarked(ctx, target); err != nil {
		return false, err
	}
	for {
		ready, err := false, target.Rediscover()
		if err == nil {
			ready, err = switchOffReady(ctx, target, names)
		}
		if ready || !time.Now().Before(deadline) {
			return ready, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(nodePoolPoll):
		}
	}
}

func switchOffReady(ctx context.Context, target *Target, names []string) (bool, error) {
	for _, name := range names {
		if ready, err := NodePoolReady(ctx, target, name); err != nil || !ready {
			return false, err
		}
	}
	record, err := gateRecord(ctx, target)
	_, holds := record[gateHoldKey]
	_, marked := record[gateMarkedKey]
	return holds && marked, err
}

func NodePoolReady(ctx context.Context, target *Target, name string) (bool, error) {
	gvr, served := mappedResource(target, KarpenterGroup, KindNodePool)
	if !served {
		return false, nil
	}
	item, err := target.Dynamic.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return readyCondition(item), nil
}

func ReadyNodes(ctx context.Context, target *Target, selector string) (int, error) {
	nodes, err := target.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return 0, err
	}
	return countReady(nodes.Items, func(corev1.Node) bool { return true }), nil
}

func ReadyInstances(ctx context.Context, target *Target, instances []string) (int, error) {
	nodes, err := target.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	return countReady(nodes.Items, func(node corev1.Node) bool {
		match := awsProviderInstance.FindStringSubmatch(strings.TrimSpace(node.Spec.ProviderID))
		return match != nil && slices.Contains(instances, match[1])
	}), nil
}

func countReady(nodes []corev1.Node, counted func(corev1.Node) bool) int {
	ready := 0
	for _, node := range nodes {
		if counted(node) && slices.ContainsFunc(node.Status.Conditions, func(condition corev1.NodeCondition) bool {
			return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
		}) {
			ready++
		}
	}
	return ready
}

func readyCondition(item *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
	for _, condition := range conditions {
		entry, ok := condition.(map[string]any)
		if ok && entry["type"] == "Ready" {
			return entry["status"] == "True"
		}
	}
	return false
}

func KarpenterRunning(ctx context.Context, target *Target) (bool, error) {
	controllers, err := karpenterControllers(ctx, target)
	if err != nil {
		return false, err
	}
	return Autoprovisioner{Controllers: controllers}.KarpenterRunning(), nil
}

// KarpenterNodeGroups names the managed node groups that run a Karpenter controller pod, and the EC2 instance ids
// of the other nodes that do. Fargate nodes are left out.
func KarpenterNodeGroups(ctx context.Context, target *Target) ([]string, []string, error) {
	controllers, err := karpenterControllers(ctx, target)
	if err != nil {
		return nil, nil, err
	}
	var groups, instances []string
	for _, controller := range controllers {
		deployment, err := target.Clientset.AppsV1().Deployments(controller.Namespace).Get(ctx, controller.Name,
			metav1.GetOptions{})
		if err != nil {
			return nil, nil, err
		}
		selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
		if err != nil {
			return nil, nil, err
		}
		pods, err := target.Clientset.CoreV1().Pods(controller.Namespace).List(ctx,
			metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return nil, nil, err
		}
		for _, pod := range pods.Items {
			if pod.Spec.NodeName == "" {
				continue
			}
			node, err := target.Clientset.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			switch {
			case node.Labels[eksComputeTypeLabel] == "fargate":
			case node.Labels[EKSNodeGroupLabel] != "":
				groups = appendNew(groups, node.Labels[EKSNodeGroupLabel])
			default:
				if match := awsProviderInstance.FindStringSubmatch(strings.TrimSpace(node.Spec.ProviderID)); match != nil {
					instances = appendNew(instances, match[1])
				}
			}
		}
	}
	return groups, instances, nil
}

type ControllerAccount struct {
	Namespace string
	Name      string
	RoleARN   string
}

func KarpenterAccounts(ctx context.Context, target *Target) ([]ControllerAccount, error) {
	controllers, err := karpenterControllers(ctx, target)
	if err != nil {
		return nil, err
	}
	var accounts []ControllerAccount
	for _, controller := range controllers {
		deployment, err := target.Clientset.AppsV1().Deployments(controller.Namespace).Get(ctx, controller.Name,
			metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		name := deployment.Spec.Template.Spec.ServiceAccountName
		if name == "" {
			name = "default"
		}
		if slices.ContainsFunc(accounts, func(account ControllerAccount) bool {
			return account.Namespace == controller.Namespace && account.Name == name
		}) {
			continue
		}
		account := ControllerAccount{Namespace: controller.Namespace, Name: name}
		serviceAccount, err := target.Clientset.CoreV1().ServiceAccounts(controller.Namespace).Get(ctx, name,
			metav1.GetOptions{})
		switch {
		case err == nil:
			account.RoleARN = strings.TrimSpace(serviceAccount.Annotations[EKSRoleARNAnnotation])
		case !apierrors.IsNotFound(err):
			return nil, err
		}
		accounts = append(accounts, account)
	}
	return accounts, nil
}

func appendNew(list []string, value string) []string {
	if slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}
