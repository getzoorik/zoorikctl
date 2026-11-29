package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/refusal"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/yaml"
)

const (
	KarpenterGroup = "karpenter.sh"

	KindNodePool = "NodePool"

	AKSNodeClassGroup = "karpenter.azure.com"

	KindAKSNodeClass = "AKSNodeClass"

	EC2NodeClassGroup = "karpenter.k8s.aws"

	KindEC2NodeClass = "EC2NodeClass"

	AutoModeNodeClassGroup = "eks.amazonaws.com"

	KindAutoModeNodeClass = "NodeClass"

	KarpenterNamespace = "kube-system"

	KarpenterControllerImageMark = "/karpenter/controller"

	KarpenterServiceAccount = "karpenter"

	karpenterSelector = "app.kubernetes.io/name=karpenter"

	controllerDeploymentPage = 500

	HelmReleaseNameAnnotation = "meta.helm.sh/release-name"

	HelmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"

	ClusterAutoscalerStatus = "cluster-autoscaler-status"

	ClusterAutoscalerStatusKey = "status"

	legacyNodeGroupsHeader = "NodeGroups:"

	legacyNodeGroupName = "Name:"

	autoscalerInitializing = "Initializing"

	LabelOwnedBy = ZoorikKeyPrefix + "owned-by"

	OwnedByOnboarding = "onboarding"

	BaseNodeClassName = "zoorik-base"

	DefaultProvisionerName = "default"
)

type Autoprovisioner struct {
	NodePools                  schema.GroupVersionResource
	NodePoolsServed            bool
	AKSNodeClasses             schema.GroupVersionResource
	AKSClassesServed           bool
	EC2NodeClasses             schema.GroupVersionResource
	EC2ClassesServed           bool
	AutoModeServed             bool
	ClusterAutoscaler          bool
	ClusterAutoscalerNamespace string
	Controllers                []ControllerState
	Pools                      []AutoprovisionerPool
	Classes                    []AutoprovisionerClass
}

type ControllerState struct {
	Namespace string
	Name      string
	Ready     int32
	Desired   int32
	Image     string
}

type autoscalerStatusDocument struct {
	AutoscalerStatus string `json:"autoscalerStatus"`
	NodeGroups       []struct {
		Name string `json:"name"`
	} `json:"nodeGroups"`
}

type AutoprovisionerPool struct {
	Name          string
	NodeClass     string
	Weight        string
	LimitsCPU     string
	CreatesNoNode bool
}

type AutoprovisionerClass struct {
	Kind        string
	Name        string
	ImageFamily string
}

func (a Autoprovisioner) KarpenterRunning() bool {
	for _, controller := range a.Controllers {
		if controller.Ready > 0 {
			return true
		}
	}
	return false
}

func (a Autoprovisioner) Resource(kind string) (schema.GroupVersionResource, bool) {
	switch kind {
	case KindNodePool:
		return a.NodePools, a.NodePoolsServed
	case KindAKSNodeClass:
		return a.AKSNodeClasses, a.AKSClassesServed
	case KindEC2NodeClass:
		return a.EC2NodeClasses, a.EC2ClassesServed
	}
	return schema.GroupVersionResource{}, false
}

func (a Autoprovisioner) Has(kind, name string) bool {
	if kind == KindNodePool {
		for _, pool := range a.Pools {
			if pool.Name == name {
				return true
			}
		}
		return false
	}
	for _, class := range a.Classes {
		if class.Kind == kind && class.Name == name {
			return true
		}
	}
	return false
}

func (t *Target) Rediscover() error {
	discoveryClient, err := t.discoveryClient()
	if err != nil {
		return err
	}
	groups, err := restmapper.GetAPIGroupResources(discoveryClient)
	if err != nil {
		return err
	}
	t.Mapper = restmapper.NewDiscoveryRESTMapper(groups)
	return nil
}

func (t *Target) discoveryClient() (*discovery.DiscoveryClient, error) {
	if t.restConfig == nil {
		return nil, fmt.Errorf("the cluster was never connected")
	}
	return discovery.NewDiscoveryClientForConfig(t.restConfig)
}

func mappedResource(target *Target, group, kind string) (schema.GroupVersionResource, bool) {
	mapping, err := target.Mapper.RESTMapping(schema.GroupKind{Group: group, Kind: kind})
	if err != nil || mapping.Scope.Name() != meta.RESTScopeNameRoot {
		return schema.GroupVersionResource{}, false
	}
	return mapping.Resource, true
}

func DetectAutoprovisioner(ctx context.Context, target *Target) (Autoprovisioner, error) {
	var found Autoprovisioner
	found.NodePools, found.NodePoolsServed = mappedResource(target, KarpenterGroup, KindNodePool)
	found.AKSNodeClasses, found.AKSClassesServed = mappedResource(target, AKSNodeClassGroup, KindAKSNodeClass)
	found.EC2NodeClasses, found.EC2ClassesServed = mappedResource(target, EC2NodeClassGroup, KindEC2NodeClass)
	_, found.AutoModeServed = mappedResource(target, AutoModeNodeClassGroup, KindAutoModeNodeClass)

	if found.NodePoolsServed {
		list, err := target.Dynamic.Resource(found.NodePools).List(ctx, metav1.ListOptions{})
		if err != nil {
			return found, readRefused(target, err, "NodePools", "get nodepools.karpenter.sh")
		}
		for _, item := range list.Items {
			found.Pools = append(found.Pools, poolOf(item))
		}
	}
	for _, class := range []struct {
		served bool
		gvr    schema.GroupVersionResource
		kind   string
		field  string
	}{
		{found.AKSClassesServed, found.AKSNodeClasses, KindAKSNodeClass, "imageFamily"},
		{found.EC2ClassesServed, found.EC2NodeClasses, KindEC2NodeClass, "amiFamily"},
	} {
		if !class.served {
			continue
		}
		list, err := target.Dynamic.Resource(class.gvr).List(ctx, metav1.ListOptions{})
		if err != nil {
			return found, readRefused(target, err, class.kind+" objects",
				"get "+class.gvr.Resource+"."+class.gvr.Group)
		}
		for _, item := range list.Items {
			family, _, _ := unstructured.NestedString(item.Object, "spec", class.field)
			if family == "" && class.kind == KindEC2NodeClass {
				family = amiAliasFamily(item)
			}
			found.Classes = append(found.Classes, AutoprovisionerClass{Kind: class.kind, Name: item.GetName(),
				ImageFamily: family})
		}
	}
	sort.Slice(found.Pools, func(i, j int) bool { return found.Pools[i].Name < found.Pools[j].Name })
	sort.Slice(found.Classes, func(i, j int) bool {
		return found.Classes[i].Kind+found.Classes[i].Name < found.Classes[j].Kind+found.Classes[j].Name
	})

	status, err := clusterAutoscalerStatus(ctx, target)
	if err != nil {
		return found, err
	}
	if status != nil {
		found.ClusterAutoscaler = true
		found.ClusterAutoscalerNamespace = status.Namespace
	}

	controllers, err := karpenterControllers(ctx, target)
	switch {
	case err == nil:
		found.Controllers = controllers
	case !apierrors.IsForbidden(err):
		return found, readRefused(target, err, "Deployments", "get deployments -A")
	}
	return found, nil
}

func karpenterControllers(ctx context.Context, target *Target) ([]ControllerState, error) {
	deployments := target.Clientset.AppsV1().Deployments(metav1.NamespaceAll)
	labelled, err := deployments.List(ctx, metav1.ListOptions{LabelSelector: karpenterSelector})
	if err != nil {
		return nil, err
	}
	var controllers []ControllerState
	for _, deployment := range labelled.Items {
		controllers = append(controllers, controllerOf(deployment))
	}
	if len(controllers) > 0 {
		return controllers, nil
	}
	options := metav1.ListOptions{Limit: controllerDeploymentPage}
	for {
		page, err := deployments.List(ctx, options)
		if err != nil {
			return nil, err
		}
		for _, deployment := range page.Items {
			if _, marked := karpenterContainer(deployment.Spec.Template.Spec.Containers); marked {
				controllers = append(controllers, controllerOf(deployment))
			}
		}
		if page.Continue == "" {
			return controllers, nil
		}
		options.Continue = page.Continue
	}
}

func controllerOf(deployment appsv1.Deployment) ControllerState {
	state := ControllerState{
		Namespace: deployment.Namespace,
		Name:      deployment.Name,
		Ready:     deployment.Status.ReadyReplicas,
	}
	if deployment.Spec.Replicas != nil {
		state.Desired = *deployment.Spec.Replicas
	}
	containers := deployment.Spec.Template.Spec.Containers
	controller, marked := karpenterContainer(containers)
	if !marked && len(containers) > 0 {
		controller = containers[0]
	}
	state.Image = controller.Image
	return state
}

func karpenterContainer(containers []corev1.Container) (corev1.Container, bool) {
	for _, container := range containers {
		if strings.Contains(imageRepository(container.Image), KarpenterControllerImageMark) {
			return container, true
		}
	}
	return corev1.Container{}, false
}

func poolOf(item unstructured.Unstructured) AutoprovisionerPool {
	pool := AutoprovisionerPool{Name: item.GetName()}
	pool.NodeClass, _, _ = unstructured.NestedString(item.Object, "spec", "template", "spec", "nodeClassRef", "name")
	if weight, found, _ := unstructured.NestedFieldNoCopy(item.Object, "spec", "weight"); found {
		pool.Weight = fmt.Sprint(weight)
	}
	cpu, cpuFound, _ := unstructured.NestedFieldNoCopy(item.Object, "spec", "limits", "cpu")
	if cpuFound {
		pool.LimitsCPU = fmt.Sprint(cpu)
	}
	pool.CreatesNoNode = cpuFound && zeroQuantity(cpu)
	return pool
}

func zeroQuantity(value any) bool {
	switch typed := value.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return false
		}
		number := strings.TrimRight(trimmed, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
		parsed, err := strconv.ParseFloat(number, 64)
		return err == nil && parsed == 0
	case int64:
		return typed == 0
	case float64:
		return typed == 0
	}
	return false
}

func amiAliasFamily(item unstructured.Unstructured) string {
	terms, _, _ := unstructured.NestedSlice(item.Object, "spec", "amiSelectorTerms")
	for _, term := range terms {
		entry, ok := term.(map[string]any)
		if !ok {
			continue
		}
		if alias, ok := entry["alias"].(string); ok && alias != "" {
			family, _, _ := strings.Cut(alias, "@")
			return family
		}
	}
	return ""
}

func readRefused(target *Target, err error, what, kubectl string) error {
	return refusal.Wrap(refusal.CodePermission, err,
		"This cluster would not list its "+what+", so what provisions its nodes cannot be read.",
		"The context's credential needs to read them: `"+target.Kubectl(kubectl)+"`. Nothing has been changed.")
}

func karpenterObject(gvr schema.GroupVersionResource, kind, name string, spec map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": gvr.GroupVersion().String(),
		"kind":       kind,
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}
}

func CreateKarpenterObject(ctx context.Context, target *Target, gvr schema.GroupVersionResource, kind, name string,
	spec map[string]any) error {
	object := &unstructured.Unstructured{Object: karpenterObject(gvr, kind, name, spec)}
	_, err := target.Dynamic.Resource(gvr).Create(ctx, object, metav1.CreateOptions{FieldManager: FieldManager})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func KarpenterObjectManifest(gvr schema.GroupVersionResource, kind, name string, spec map[string]any) string {
	encoded, err := json.MarshalIndent(karpenterObject(gvr, kind, name, spec), "", "  ")
	if err != nil {
		return ""
	}
	return string(encoded)
}

func AutoscaledNodeGroups(ctx context.Context, target *Target) ([]string, error) {
	status, err := clusterAutoscalerStatus(ctx, target)
	if err != nil || status == nil {
		return nil, err
	}
	return nodeGroupNames(status.Data[ClusterAutoscalerStatusKey])
}

func clusterAutoscalerStatus(ctx context.Context, target *Target) (*corev1.ConfigMap, error) {
	list, err := target.Clientset.CoreV1().ConfigMaps(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: "metadata.name=" + ClusterAutoscalerStatus})
	if err != nil {
		return nil, readRefused(target, err, "ConfigMaps", "get configmap -A --field-selector metadata.name="+
			ClusterAutoscalerStatus)
	}
	if len(list.Items) == 0 {
		return nil, nil
	}
	sort.Slice(list.Items, func(i, j int) bool {
		if (list.Items[i].Namespace == metav1.NamespaceSystem) != (list.Items[j].Namespace == metav1.NamespaceSystem) {
			return list.Items[i].Namespace == metav1.NamespaceSystem
		}
		return list.Items[i].Namespace < list.Items[j].Namespace
	})
	return &list.Items[0], nil
}

func nodeGroupNames(status string) ([]string, error) {
	var names []string
	var document autoscalerStatusDocument
	parsed := yaml.Unmarshal([]byte(status), &document) == nil &&
		(document.AutoscalerStatus != "" || document.NodeGroups != nil)
	switch {
	case parsed && document.AutoscalerStatus == autoscalerInitializing:
		return nil, fmt.Errorf("the cluster autoscaler reports %s and has not listed its node groups yet",
			autoscalerInitializing)
	case parsed:
		for _, group := range document.NodeGroups {
			names = append(names, strings.TrimSpace(group.Name))
		}
	default:
		legacy, listed := legacyNodeGroupNames(status)
		if !listed {
			return nil, fmt.Errorf("its %q key is in a form zoorikctl does not read", ClusterAutoscalerStatusKey)
		}
		names = legacy
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == "" })
	slices.Sort(names)
	return slices.Compact(names), nil
}

func legacyNodeGroupNames(status string) ([]string, bool) {
	var names []string
	inNodeGroups := false
	for _, line := range strings.Split(status, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == legacyNodeGroupsHeader {
			inNodeGroups = true
			continue
		}
		if !inNodeGroups {
			continue
		}
		if name, named := strings.CutPrefix(trimmed, legacyNodeGroupName); named {
			names = append(names, strings.TrimSpace(name))
		}
	}
	return names, inNodeGroups
}

func imageRepository(image string) string {
	repository, _ := splitImage(image)
	return repository
}

func splitImage(image string) (string, string) {
	image, _, _ = strings.Cut(image, "@")
	slash := strings.LastIndex(image, "/")
	if colon := strings.LastIndex(image, ":"); colon > slash {
		return image[:colon], image[colon+1:]
	}
	return image, ""
}

var azureProviderGroup = regexp.MustCompile(`(?i)^azure:///subscriptions/([^/]+)/resourceGroups/([^/]+)/`)

var awsProviderInstance = regexp.MustCompile(`^aws:///[^/]+/(i-[0-9a-f]+)$`)

func (t *Target) HelmArgs() []string {
	args := []string{"--kube-context", t.ContextName}
	if t.kubeconfigPath != "" {
		args = append(args, "--kubeconfig", t.kubeconfigPath)
	}
	return args
}

func AzureNodeResourceGroup(ctx context.Context, target *Target) (string, string, error) {
	nodes, err := target.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: identityNodeSample})
	if err != nil {
		return "", "", err
	}
	for _, node := range nodes.Items {
		if match := azureProviderGroup.FindStringSubmatch(strings.TrimSpace(node.Spec.ProviderID)); match != nil {
			return strings.ToLower(match[1]), match[2], nil
		}
	}
	return "", "", nil
}

func AWSInstanceID(ctx context.Context, target *Target) (string, error) {
	nodes, err := target.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: identityNodeSample})
	if err != nil {
		return "", err
	}
	for _, node := range nodes.Items {
		if match := awsProviderInstance.FindStringSubmatch(strings.TrimSpace(node.Spec.ProviderID)); match != nil {
			return match[1], nil
		}
	}
	return "", nil
}

func PreferredVersion(target *Target, group, kind string) schema.GroupVersionResource {
	if gvr, served := mappedResource(target, group, kind); served {
		return gvr
	}
	switch kind {
	case KindAKSNodeClass:
		return schema.GroupVersionResource{Group: group, Version: "v1beta1", Resource: "aksnodeclasses"}
	case KindEC2NodeClass:
		return schema.GroupVersionResource{Group: group, Version: "v1", Resource: "ec2nodeclasses"}
	}
	return schema.GroupVersionResource{Group: group, Version: "v1", Resource: strings.ToLower(kind) + "s"}
}
