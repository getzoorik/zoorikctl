package setup

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/refusal"
)

const install = `apiVersion: v1
kind: Namespace
metadata:
  name: zoorik-agent
---

` + "---  \t" + `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: zoorik-agent
  namespace: zoorik-agent
spec:
  replicas: 1
  template:
    spec:
      initContainers:
      - name: init
        image: ghcr.io/getzoorik/coral/agent:v1
      containers:
      - name: agent
        image: ghcr.io/getzoorik/coral/agent:v1
      - name: sidecar
        image: ghcr.io/getzoorik/coral/aaa:v1
      - name: no-image
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: zoorik-agent
  annotations:
    note: "a line --- that only contains the separator is not one"
`

func TestSplit(t *testing.T) {
	docs, err := Split(install)
	if err != nil {
		t.Fatalf("Split() error = %v", err)
	}
	var kinds []string
	for _, doc := range docs {
		kinds = append(kinds, doc.GetKind())
	}
	if want := []string{"Namespace", "Deployment", "ClusterRole"}; !reflect.DeepEqual(kinds, want) {
		t.Errorf("kinds = %v, want %v", kinds, want)
	}
}

func TestSplitRefusesWhatIsNotAnObject(t *testing.T) {
	tests := []struct {
		name, stream, want string
	}{
		{"invalid YAML", "kind: [unclosed", "Document 1 of the install is not valid YAML."},
		{"a list, not an object", "apiVersion: v1\nkind: X\n---\n- a\n- b\n", "Document 2 of the install is not a Kubernetes object."},
		{"no kind is caught by the decoder", "apiVersion: v1\nmetadata:\n  name: x\n",
			"Document 1 of the install is not a Kubernetes object."},
		{"no apiVersion", "kind: X\nmetadata:\n  name: x\n", "Document 1 of the install declares no kind or no apiVersion."},
		// Only whitespace-only documents are skipped; one holding only a comment is refused.
		{"comment-only document", "apiVersion: v1\nkind: X\n---\n# nothing here\n",
			"Document 2 of the install is not a Kubernetes object."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Split(tt.stream)
			var refused *refusal.Refusal
			if !errors.As(err, &refused) {
				t.Fatalf("Split() error = %v, want a refusal", err)
			}
			if refused.Code != refusal.CodeApply || refused.What != tt.want {
				t.Errorf("refusal = %d %q, want %d %q", refused.Code, refused.What, refusal.CodeApply, tt.want)
			}
		})
	}
}

func TestJoinRoundTrips(t *testing.T) {
	docs, err := Split(install)
	if err != nil {
		t.Fatal(err)
	}
	joined, err := Join(docs)
	if err != nil {
		t.Fatalf("Join() error = %v", err)
	}
	if strings.Count(joined, DocumentSeparator+"\n") != len(docs)-1 {
		t.Errorf("Join() wrote %d separators for %d documents", strings.Count(joined, DocumentSeparator+"\n"),
			len(docs))
	}
	again, err := Split(joined)
	if err != nil {
		t.Fatalf("Split(Join()) error = %v", err)
	}
	if len(again) != len(docs) {
		t.Fatalf("round trip has %d documents, want %d", len(again), len(docs))
	}
	for i := range docs {
		if !reflect.DeepEqual(docs[i].Object, again[i].Object) {
			t.Errorf("document %d changed in the round trip", i+1)
		}
	}
}

func TestSummarize(t *testing.T) {
	docs, err := Split(install)
	if err != nil {
		t.Fatal(err)
	}
	summary := Summarize(docs)

	if want := []string{"ghcr.io/getzoorik/coral/aaa:v1", "ghcr.io/getzoorik/coral/agent:v1"}; !reflect.DeepEqual(summary.Images, want) {
		t.Errorf("Images = %v, want %v (deduplicated and sorted)", summary.Images, want)
	}
	if want := []string{"zoorik-agent"}; !reflect.DeepEqual(summary.Namespaces, want) {
		t.Errorf("Namespaces = %v, want %v", summary.Namespaces, want)
	}
	if len(summary.Objects) != 3 || len(summary.ClusterScoped) != 2 {
		t.Errorf("got %d objects and %d cluster-scoped, want 3 and 2", len(summary.Objects), len(summary.ClusterScoped))
	}
	if want := []string{"Deployment/zoorik-agent runs 1 replica(s)"}; !reflect.DeepEqual(summary.Replicas, want) {
		t.Errorf("Replicas = %v, want %v", summary.Replicas, want)
	}
	if got := summary.Objects[1].String(); got != "Deployment/zoorik-agent in zoorik-agent" {
		t.Errorf("Object.String() = %q", got)
	}
}
