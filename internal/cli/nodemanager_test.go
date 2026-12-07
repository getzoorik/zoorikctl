package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

// apiServer answers for a cluster whose agent has been down: its gate record still says that it marked the pods, and
// the pod apps/only-1, on a machine of the pool general-purpose, has no mark. The agent marks it and writes the key
// again once the key is gone.
func apiServer(t *testing.T) *kube.Target {
	t.Helper()
	const gateRecord = "/api/v1/namespaces/zoorik-agent/configmaps/zoorik-agent-eviction-gate"
	var marked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if request.Method == http.MethodPatch && request.URL.Path == gateRecord {
			patch, _ := io.ReadAll(request.Body)
			marked.Store(string(patch) == `[{"op":"test","path":"/data/marked","value":"true"},`+
				`{"op":"remove","path":"/data/marked"}]`)
		}
		mark := ""
		if marked.Load() {
			mark = `,"annotations":{"coral.zoorik.com/do-not-disrupt-by":"only-ready-copy"}`
		}
		answer, known := map[string]string{
			"/api": `{"kind":"APIVersions","versions":["v1"]}`,
			"/apis": `{"kind":"APIGroupList","groups":[{"name":"karpenter.sh","versions":[{"groupVersion":` +
				`"karpenter.sh/v1","version":"v1"}]}]}`,
			"/api/v1": `{"kind":"APIResourceList","groupVersion":"v1"}`,
			"/apis/karpenter.sh/v1": `{"kind":"APIResourceList","groupVersion":"karpenter.sh/v1","resources":[` +
				`{"name":"nodepools","kind":"NodePool"}]}`,
			"/apis/karpenter.sh/v1/nodepools/zoorik": `{"apiVersion":"karpenter.sh/v1","kind":"NodePool","metadata":` +
				`{"name":"zoorik"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`,
			"/api/v1/namespaces/zoorik-agent/configmaps/zoorik-connect-record": `{"kind":"ConfigMap","apiVersion":` +
				`"v1","metadata":{"name":"zoorik-connect-record"}}`,
			gateRecord: `{"kind":"ConfigMap","apiVersion":"v1","data":{"hold":"true","marked":"true"}}`,
			"/api/v1/nodes": `{"kind":"NodeList","apiVersion":"v1","items":[{"metadata":{"name":"node1","labels":` +
				`{"karpenter.sh/nodepool":"general-purpose"}}}]}`,
			"/api/v1/pods": `{"kind":"PodList","apiVersion":"v1","items":[{"metadata":{"name":"only-1","namespace":"apps"` +
				mark + `},"spec":{"nodeName":"node1"},"status":{"phase":"Running"}}]}`,
		}[request.URL.Path]
		if !known {
			http.NotFound(w, request)
			return
		}
		fmt.Fprint(w, answer)
	}))
	t.Cleanup(server.Close)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(`{"apiVersion":"v1","kind":"Config","current-context":"shop","contexts":[`+
		`{"name":"shop","context":{"cluster":"shop","user":"me"}}],"users":[{"name":"me","user":{}}],"clusters":[`+
		`{"name":"shop","cluster":{"server":"`+server.URL+`"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	target, err := kube.Load(kubeconfig, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Connect(); err != nil {
		t.Fatal(err)
	}
	return target
}

func TestFinishDecidesTheBuiltInPoolsAfterTheWait(t *testing.T) {
	target := apiServer(t)
	var kept []string
	manager := &nodeManager{answer: kube.AnswerYes, plan: cloud.Plan{Cloud: kube.CloudAWS,
		BuiltIn: []string{"general-purpose", "system"}, SwitchOff: func(pinned []string) []cloud.Step {
			kept = pinned
			return nil
		}}}
	planned, err := manager.pinnedPods(context.Background(), target)
	if err != nil || len(planned) != 0 {
		t.Fatalf("before the agent marked the pod: %v, %v", planned, err)
	}
	var printed bytes.Buffer
	manager.finish(context.Background(), ui.New(&printed), target, time.Now().Add(time.Minute).Format(time.RFC3339))
	if !reflect.DeepEqual(kept, []string{"general-purpose"}) || manager.unfinished {
		t.Fatalf("kept on %v, unfinished %v:\n%s", kept, manager.unfinished, printed.String())
	}
	for _, line := range []string{
		"NodePool zoorik is Ready, the copy-first gate holds, and the agent has checked the apps",
		"The built-in pool general-purpose stays on while apps are pinned to it or can't move without stopping: " +
			"apps/only-1."} {
		if !strings.Contains(strings.Join(strings.Fields(printed.String()), " "), line) {
			t.Errorf("%q is not in\n%s", line, printed.String())
		}
	}
}

func TestFinishNamesBothPools(t *testing.T) {
	target := apiServer(t)
	manager := &nodeManager{answer: kube.AnswerYes, plan: cloud.Plan{Cloud: kube.CloudAzure,
		BuiltIn: []string{"default", "system-surge"}, SwitchOff: func([]string) []cloud.Step { return nil }}}
	var printed bytes.Buffer
	manager.finish(context.Background(), ui.New(&printed), target, "")
	line := "NodePools zoorik and zoorik-system are not Ready, the copy-first gate does not hold yet, or the agent has " +
		"not checked the apps"
	if !manager.unfinished || !strings.Contains(strings.Join(strings.Fields(printed.String()), " "), line) {
		t.Fatalf("%q is not in\n%s", line, printed.String())
	}
}

func TestPrintPinned(t *testing.T) {
	manager := &nodeManager{plan: cloud.Plan{Cloud: kube.CloudAzure, BuiltIn: []string{"default", "system-surge"}}}
	var printed bytes.Buffer
	manager.printPinned(ui.New(&printed), map[string][]string{"default": {"apps/only-1", "apps/pinned-1"}})
	want := "The built-in pool default stays on while apps are pinned to it or can't move without stopping: " +
		"apps/only-1, apps/pinned-1. AKS switches default and system-surge off only together, so one keeps both on."
	if got := strings.Join(strings.Fields(printed.String()), " "); got != want {
		t.Fatalf("printed %q, want %q", got, want)
	}
}

func TestNodeOptimizationOffChangesNothingInTheCloud(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var printed bytes.Buffer
	manager, err := askNodeManager(context.Background(), &session{out: ui.New(&printed)}, &kube.Target{},
		kube.Identity{Cloud: kube.CloudAWS}, kube.Occupant{}, &connectOptions{}, false)
	if err != nil || manager.answer != kube.AnswerNo || manager.grantKept || len(manager.plan.Steps) > 0 {
		t.Fatalf("answer %q, grant kept %v, %d step(s), %v", manager.answer, manager.grantKept,
			len(manager.plan.Steps), err)
	}
	line := "Node optimization is off, so Zoorik does not run the machines of this cluster"
	if !strings.Contains(strings.Join(strings.Fields(printed.String()), " "), line) {
		t.Fatalf("%q is not in\n%s", line, printed.String())
	}
}
