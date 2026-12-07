package kube

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	HoldZonal = "zoorik-hold-zonal"

	HoldRegional = "zoorik-hold-regional"

	releaseStepHold = "hold"
)

var HoldNames = []string{HoldZonal, HoldRegional}

type holdObject struct {
	resource schema.GroupVersionResource
	kind     string
	name     string
}

type HoldObjects struct {
	Items   []ReleaseItem
	objects []holdObject
}

func PlanHoldObjects(ctx context.Context, target *Target) (*HoldObjects, error) {
	holds := &HoldObjects{}
	for _, name := range HoldNames {
		found, err := holdObjectsNamed(ctx, target, name)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			continue
		}
		machines, err := poolClaims(ctx, target, name)
		if err != nil {
			return nil, err
		}
		for _, object := range found {
			if machines > 0 {
				holds.Items = append(holds.Items, ReleaseItem{Step: releaseStepHold, Kind: object.kind, Name: name,
					Left: true, Detail: "stays, with its capacity reservation group: " +
						countOf(machines, "machine is", "machines are") + " linked to it"})
				continue
			}
			holds.Items = append(holds.Items, ReleaseItem{Step: releaseStepHold, Kind: object.kind, Name: name,
				Detail: "no machine is linked to it; deleted"})
			holds.objects = append(holds.objects, object)
		}
	}
	return holds, nil
}

func (h *HoldObjects) Empty() bool {
	return len(h.objects) == 0
}

func (h *HoldObjects) Delete(ctx context.Context, target *Target, report func(ReleaseItem)) error {
	for _, object := range h.objects {
		machines, err := poolClaims(ctx, target, object.name)
		if err != nil {
			return err
		}
		if machines > 0 {
			report(ReleaseItem{Step: releaseStepHold, Kind: object.kind, Name: object.name, Left: true,
				Detail: "stays, with its capacity reservation group: " + countOf(machines, "machine is",
					"machines are") + " linked to it now"})
			continue
		}
		err = target.Dynamic.Resource(object.resource).Delete(ctx, object.name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		report(ReleaseItem{Step: releaseStepHold, Kind: object.kind, Name: object.name, Detail: "deleted"})
	}
	return nil
}

func holdObjectsNamed(ctx context.Context, target *Target, name string) ([]holdObject, error) {
	var found []holdObject
	for _, kind := range []struct{ group, kind string }{{KarpenterGroup, KindNodePool},
		{AKSNodeClassGroup, KindAKSNodeClass}} {
		resource, served := mappedResource(target, kind.group, kind.kind)
		if !served {
			continue
		}
		_, err := target.Dynamic.Resource(resource).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if absentAPI(err) {
				continue
			}
			return nil, err
		}
		found = append(found, holdObject{resource: resource, kind: kind.kind, name: name})
	}
	return found, nil
}
