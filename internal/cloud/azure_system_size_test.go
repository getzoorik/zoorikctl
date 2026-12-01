package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/getzoorik/zoorikctl/internal/kube"
)

func systemNodePool(size string) aksPoolProfile {
	return aksPoolProfile{Name: "nodepool1", Mode: aksSystemMode, Type: scaleSetPool, ProvisioningState: poolSucceeded,
		OSType: "Linux", VMSize: size, OSDiskType: "Managed", AvailabilityZones: []string{"1"}, Count: intPointer(1),
		MaxPods: intPointer(250)}
}

func testSize(name, cores, memory string, capabilities ...string) vmSize {
	size := vmSize{name: name, family: "family", zones: []string{"1", "2", "3"}, capabilities: map[string]string{
		"vCPUs": cores, "MemoryGB": memory, "CpuArchitectureType": "x64", "HyperVGenerations": "V1,V2",
		"PremiumIO": "True", "AcceleratedNetworkingEnabled": "True", "EncryptionAtHostSupported": "True",
		"MaxDataDiskCount": "8"}}
	for i := 0; i < len(capabilities); i += 2 {
		size.capabilities[capabilities[i]] = capabilities[i+1]
	}
	return size
}

func testMarket(priced map[float64]vmSize) sizeMarket {
	market := sizeMarket{sizes: map[string]vmSize{}, prices: map[string]float64{},
		left: map[string]int{"family": 100, totalCores: 100}}
	for price, size := range priced {
		key := strings.ToLower(size.name)
		market.sizes[key], market.prices[key] = size, price
	}
	return market
}

func TestCheaperSizeKeepsCPUAndMemoryOnFirstConnect(t *testing.T) {
	current := testSize("Standard_D2s_v5", "2", "8")
	same := testSize("Standard_D2as_v5", "2", "8")
	change := func(size vmSize, change func(*vmSize)) vmSize {
		change(&size)
		return size
	}
	for what, wrong := range map[string]vmSize{
		"burstable":            testSize("Standard_B2ms", "2", "8"),
		"promo":                testSize("Standard_D2s_v5_Promo", "2", "8"),
		"Arm":                  testSize("Standard_D2ps_v5", "2", "8", "CpuArchitectureType", "Arm64"),
		"GPU":                  testSize("Standard_NV2as_v4", "2", "8", "GPUs", "1"),
		"NVMe only":            testSize("Standard_D2as_v6", "2", "8", "DiskControllerTypes", "NVMe"),
		"generation 2 only":    testSize("Standard_D2x_v5", "2", "8", "HyperVGenerations", "V2"),
		"no premium disks":     testSize("Standard_D2x_v5", "2", "8", "PremiumIO", "False"),
		"no fast network":      testSize("Standard_D2x_v5", "2", "8", "AcceleratedNetworkingEnabled", "False"),
		"no host encryption":   testSize("Standard_D2x_v5", "2", "8", "EncryptionAtHostSupported", "False"),
		"no trusted launch":    testSize("Standard_D2x_v5", "2", "8", "TrustedLaunchDisabled", "True"),
		"confidential":         testSize("Standard_D2x_v5", "2", "8", "ConfidentialComputingType", "SNP"),
		"too few data disks":   testSize("Standard_D2x_v5", "2", "8", "MaxDataDiskCount", "4"),
		"less memory":          testSize("Standard_D2als_v5", "2", "4"),
		"fewer cores":          testSize("Standard_D4-1x_v5", "2", "8", "vCPUsAvailable", "1"),
		"blocked in the zone":  change(same, func(s *vmSize) { s.name, s.blocked = "Standard_D2x_v5", []string{"1"} }),
		"not sold in the zone": change(same, func(s *vmSize) { s.name, s.zones = "Standard_D2x_v5", []string{"2"} }),
		"not sold here":        change(same, func(s *vmSize) { s.name, s.closed = "Standard_D2x_v5", true }),
		"no quota":             change(same, func(s *vmSize) { s.name, s.family = "Standard_D2x_v5", "other" }),
	} {
		market := testMarket(map[float64]vmSize{0.096: current, 0.086: same, 0.05: wrong})
		to, found := cheaperSize(systemNodePool(current.name), market, kube.PoolLoad{Volumes: 5}, false)
		if !found || to.name != same.name {
			t.Errorf("%s: %q, %v, want %s", what, to.name, found, same.name)
		}
	}
	for controllers, want := range map[string]bool{"SCSI": true, "SCSI, NVMe": false, "NVMe": false} {
		market := testMarket(map[float64]vmSize{0.096: current,
			0.05: testSize("Standard_D2as_v6", "2", "8", "DiskControllerTypes", controllers)})
		if to, found := cheaperSize(systemNodePool(current.name), market, kube.PoolLoad{}, false); found != want {
			t.Errorf("disk controllers %s in place of SCSI: picked %q, want %v", controllers, to.name, want)
		}
	}
	plain := testSize("Standard_D2_v5", "2", "8", "PremiumIO", "False")
	if to, found := cheaperSize(systemNodePool(plain.name), testMarket(map[float64]vmSize{0.096: plain, 0.086: same}),
		kube.PoolLoad{}, false); found {
		t.Errorf("a size with a dearer OS disk was picked: %s", to.name)
	}
	market := testMarket(map[float64]vmSize{0.096: current, 0.086: same})
	if saving := fmt.Sprintf("%.2f", market.monthlySaving("Standard_D2s_v5", "standard_d2as_v5")); saving != "7.30" {
		t.Errorf("saving = %s, want 7.30", saving)
	}
	delete(market.prices, "standard_d2as_v5")
	if to, found := cheaperSize(systemNodePool(current.name), market, kube.PoolLoad{}, false); found {
		t.Errorf("a size with no price was picked: %s", to.name)
	}
	market = testMarket(map[float64]vmSize{0.172: testSize("Standard_D4as_v5", "4", "16"),
		0.05: testSize("Standard_E2as_v5", "2", "16")})
	if to, found := cheaperSize(systemNodePool("Standard_D4as_v5"), market, kube.PoolLoad{}, false); found {
		t.Errorf("a size with fewer cores was picked: %s", to.name)
	}
	first := testSize("Standard_D2ads_v5", "2", "8")
	market = testMarket(map[float64]vmSize{0.096: current, 0.086: same})
	market.sizes["standard_d2ads_v5"], market.prices["standard_d2ads_v5"] = first, 0.086
	for range 20 {
		if to, _ := cheaperSize(systemNodePool(current.name), market, kube.PoolLoad{}, false); to.name != first.name {
			t.Fatalf("two sizes of one price: %s, want the first by name", to.name)
		}
	}
}

func TestCheaperSizeKeepsTheLocalDisks(t *testing.T) {
	disks := []string{"EphemeralOSDiskSupported", "True", "CachedDiskBytes", "100", "MaxResourceVolumeMB", "100",
		"NvmeDiskSizeInMiB", "100"}
	current := testSize("Standard_D2ds_v5", "2", "8", disks...)
	for _, test := range []struct {
		what, capability, value string
		want                    bool
	}{
		{"the same", "CachedDiskBytes", "100", true},
		{"no ephemeral OS disk", "EphemeralOSDiskSupported", "False", false},
		{"a smaller cache", "CachedDiskBytes", "99", false},
		{"a smaller temporary disk", "MaxResourceVolumeMB", "99", false},
		{"a smaller NVMe disk", "NvmeDiskSizeInMiB", "99", false},
	} {
		to := testSize("Standard_D2ads_v5", "2", "8", append(append([]string{}, disks...), test.capability, test.value)...)
		market := testMarket(map[float64]vmSize{0.113: current, 0.103: to})
		ephemeral, temporary := systemNodePool(current.name), systemNodePool(current.name)
		ephemeral.OSDiskType, temporary.KubeletDiskType = "Ephemeral", "Temporary"
		for _, pool := range []aksPoolProfile{ephemeral, temporary} {
			if _, found := cheaperSize(pool, market, kube.PoolLoad{}, false); found != test.want {
				t.Errorf("%s, OS disk %s, kubelet disk %q: picked %v, want %v", test.what, pool.OSDiskType,
					pool.KubeletDiskType, found, test.want)
			}
		}
		if _, found := cheaperSize(systemNodePool(current.name), market, kube.PoolLoad{}, false); !found {
			t.Errorf("%s, managed disks: not picked", test.what)
		}
	}
}

func TestCheaperSizeTakesASmallerMachineOnceThePodsFit(t *testing.T) {
	market := testMarket(map[float64]vmSize{
		0.172: testSize("Standard_D4as_v5", "4", "16"),
		0.086: testSize("Standard_D2as_v5", "2", "8"),
		0.02:  testSize("Standard_E4x_v5", "4", "32"),
		0.03:  testSize("Standard_D8x_v5", "8", "16"),
		0.01:  testSize("Standard_D1x_v5", "1", "8"),
		0.005: testSize("Standard_D2x_v5", "2", "3.5"),
	})
	now := kube.PoolLoad{Machines: 1, Pods: 30, MilliCPU: 1162, Memory: 3810525184, AllocatableMilliCPU: 3860,
		AllocatableMemory: 12780044288}
	for _, test := range []struct {
		what    string
		change  func(*aksPoolProfile, *kube.PoolLoad)
		smaller bool
		want    string
	}{
		{"everything fits", func(*aksPoolProfile, *kube.PoolLoad) {}, true, "Standard_D2as_v5"},
		{"almost nothing runs", func(_ *aksPoolProfile, load *kube.PoolLoad) { load.MilliCPU, load.Memory = 1, 1 }, true,
			"Standard_D2as_v5"},
		{"not sized yet", func(*aksPoolProfile, *kube.PoolLoad) {}, false, ""},
		{"too much CPU", func(_ *aksPoolProfile, load *kube.PoolLoad) { load.MilliCPU = 1950 }, true, ""},
		{"too much memory", func(_ *aksPoolProfile, load *kube.PoolLoad) { load.Memory = 6337593345 }, true, ""},
		{"all the memory", func(_ *aksPoolProfile, load *kube.PoolLoad) { load.Memory = 6337593344 }, true,
			"Standard_D2as_v5"},
		{"the machine offers less CPU than the formula", func(_ *aksPoolProfile, load *kube.PoolLoad) {
			load.AllocatableMilliCPU = 3860 - 739
		}, true, ""},
		{"the machine offers less memory than the formula", func(_ *aksPoolProfile, load *kube.PoolLoad) {
			load.AllocatableMemory -= 3 << 30
		}, true, ""},
		{"the machine offers more than the formula", func(_ *aksPoolProfile, load *kube.PoolLoad) {
			load.AllocatableMilliCPU, load.MilliCPU = 4000, 1901
		}, true, ""},
		{"more pods than the pool allows", func(pool *aksPoolProfile, _ *kube.PoolLoad) {
			pool.MaxPods = intPointer(29)
		}, true, ""},
		{"no pod limit read", func(pool *aksPoolProfile, _ *kube.PoolLoad) { pool.MaxPods = nil }, true, ""},
		{"no machine read", func(_ *aksPoolProfile, load *kube.PoolLoad) { load.Machines = 0 }, true, ""},
	} {
		pool, load := systemNodePool("Standard_D4as_v5"), now
		test.change(&pool, &load)
		if to, _ := cheaperSize(pool, market, load, test.smaller); to.name != test.want {
			t.Errorf("%s: %q, want %q", test.what, to.name, test.want)
		}
	}
}

func TestCheaperSizeNeedsQuotaAndACentOfSaving(t *testing.T) {
	current := testSize("Standard_E2s_v5", "2", "16")
	constrained := testSize("Standard_E4-2as_v5", "4", "16", "vCPUsAvailable", "2")
	for _, test := range []struct {
		price             float64
		left, cores, pool int
		want              bool
	}{
		{0.1, 8, 4, 1, true},
		{0.1, 7, 4, 1, false},
		{0.1, 8, 3, 1, false},
		{0.1, 8, 4, 2, false},
		{0.1, 12, 4, 2, true},
		{0.126, 8, 8, 1, false},
		{0.127, 8, 8, 1, false},
		{0.125999, 8, 8, 1, false},
		{0.12598, 8, 8, 1, true},
	} {
		market := testMarket(map[float64]vmSize{0.126: current, test.price: constrained})
		market.sizes["standard_e2s_v5"], market.prices["standard_e2s_v5"] = current, 0.126
		market.left = map[string]int{"family": test.left, totalCores: test.cores}
		pool := systemNodePool(current.name)
		pool.Count = intPointer(test.pool)
		if _, found := cheaperSize(pool, market, kube.PoolLoad{}, false); found != test.want {
			t.Errorf("%+v: picked %v", test, found)
		}
	}
}

func TestAKSAllocatable(t *testing.T) {
	for _, test := range []struct {
		cores, maxPods   int
		memoryGB         float64
		milliCPU, memory int64
		known            bool
	}{
		{2, 30, 8, 1900, 7803502592, true},
		{4, 250, 16, 3860, 12780044288, true},
		{3, 30, 8, 2860, 7803502592, true},
		{96, 30, 384, 0, 0, false},
	} {
		milliCPU, memory, known := aksAllocatable(test.cores, test.memoryGB, test.maxPods)
		if milliCPU != test.milliCPU || memory != test.memory || known != test.known {
			t.Errorf("%d cores, %v GB, %d pods: %d, %d, %v", test.cores, test.memoryGB, test.maxPods, milliCPU, memory,
				known)
		}
	}
}

func TestSizeCase(t *testing.T) {
	const old, set = "Standard_D2s_v5", "Standard_D2as_v5"
	recorded := &aksRecordPool{Name: "nodepool1", Mode: "System", VMSize: old}
	found := systemPool{recorded: recorded, left: old}
	asked := systemPool{recorded: recorded, left: old, asked: set}
	left := systemPool{recorded: recorded, left: set}
	for _, test := range []struct {
		what   string
		change func(*aksPoolProfile)
		pool   systemPool
		action sizeAction
		reason string
	}{
		{"first connect", func(*aksPoolProfile) {}, systemPool{}, findSize, ""},
		{"as connect found it", func(*aksPoolProfile) {}, found, findSize, ""},
		{"as zoorikctl left it", func(p *aksPoolProfile) { p.VMSize = "standard_d2as_v5" }, left, findSize, ""},
		{"asked, and Azure did not take it", func(*aksPoolProfile) {}, asked, findSize, ""},
		{"asked, and Azure made it", func(p *aksPoolProfile) { p.VMSize = "standard_d2as_v5" }, asked, findSize, ""},
		{"older record", func(p *aksPoolProfile) { p.Type = "AvailabilitySet" },
			systemPool{recorded: &aksRecordPool{Name: "nodepool1"}}, leaveSize, ""},
		{"stopped part-way", func(p *aksPoolProfile) { p.VMSize, p.ProvisioningState = set, "Failed" }, asked, finishSize,
			""},
		{"canceled part-way", func(p *aksPoolProfile) { p.VMSize, p.ProvisioningState = set, "Canceled" }, asked,
			finishSize, ""},
		{"still changing", func(p *aksPoolProfile) { p.VMSize, p.ProvisioningState = set, "Upgrading" }, asked,
			finishSize, ""},
		{"changing since, by someone else", func(p *aksPoolProfile) { p.VMSize, p.ProvisioningState = set, "Upgrading" },
			left, leaveSize, "Azure reports it Upgrading, not Succeeded"},
		{"failed at another size", func(p *aksPoolProfile) { p.ProvisioningState = "Failed" }, asked, leaveSize,
			"Azure reports it Failed, not Succeeded"},
		{"failed before any change", func(p *aksPoolProfile) { p.ProvisioningState = "Failed" }, systemPool{}, leaveSize,
			"Azure reports it Failed, not Succeeded"},
		{"availability set", func(p *aksPoolProfile) { p.Type = "AvailabilitySet" }, systemPool{}, leaveSize,
			"its type is AvailabilitySet, and only scale-set pools change size in place"},
		{"windows", func(p *aksPoolProfile) { p.OSType = "Windows" }, systemPool{}, leaveSize, "it runs Windows"},
		{"no surge", func(p *aksPoolProfile) { p.UpgradeSettings.MaxSurge = "0" }, systemPool{}, leaveSize,
			"its max surge is 0, and Azure needs an extra machine to change the size"},
		{"spot", func(p *aksPoolProfile) { p.ScaleSetPriority = "Spot" }, systemPool{}, leaveSize, "it runs spot machines"},
		{"reservation", func(p *aksPoolProfile) { p.CapacityReservationGroupID = "id" }, systemPool{}, leaveSize,
			"it uses a capacity reservation group"},
		{"dedicated host", func(p *aksPoolProfile) { p.HostGroupID = "id" }, systemPool{}, leaveSize,
			"it runs on a dedicated host group"},
		{"changed after zoorikctl", func(p *aksPoolProfile) { p.VMSize = "Standard_D8s_v5" }, left, leaveSize,
			"zoorikctl left Standard_D2as_v5 on it, and someone has changed it since"},
		{"put back by the customer", func(*aksPoolProfile) {}, left, leaveSize,
			"zoorikctl left Standard_D2as_v5 on it, and someone has changed it since"},
		{"changed after connect", func(p *aksPoolProfile) { p.VMSize = "Standard_D8s_v5" }, found, leaveSize,
			"zoorikctl left Standard_D2s_v5 on it, and someone has changed it since"},
	} {
		pool := test.pool
		pool.aksPoolProfile = systemNodePool(old)
		test.change(&pool.aksPoolProfile)
		if action, reason := sizeCase(pool); action != test.action || reason != test.reason {
			t.Errorf("%s: %v %q, want %v %q", test.what, action, reason, test.action, test.reason)
		}
	}
}

func TestSizeChangePutsBackTheSizeBefore(t *testing.T) {
	pool := systemPool{aksPoolProfile: systemNodePool("Standard_D2as_v5"), left: "Standard_D2s_v5",
		asked: "Standard_D2as_v5"}
	if change := finishChange(pool); change.to != "Standard_D2as_v5" || change.back != "Standard_D2s_v5" ||
		change.from != "Standard_D2as_v5" {
		t.Errorf("finish: from %s to %s, back %s", change.from, change.to, change.back)
	}
	market := testMarket(map[float64]vmSize{0.086: testSize("Standard_D2as_v5", "2", "8")})
	change := cheaperChange(pool, testSize("Standard_D2x_v5", "2", "8"), market, kube.PoolLoad{}, "centralindia")
	if change.to != "Standard_D2x_v5" || change.back != "Standard_D2as_v5" || change.from != "Standard_D2as_v5" {
		t.Errorf("cheaper: from %s to %s, back %s", change.from, change.to, change.back)
	}
}

func TestUnswappable(t *testing.T) {
	size := testSize("Standard_D2s_v5", "2", "8")
	for _, test := range []struct {
		size  vmSize
		price float64
		want  string
	}{
		{size, 0.096, ""},
		{testSize("Standard_D4s_v5", "4", "16"), 0.192,
			"Azure does not list Standard_D2s_v5 in centralindia for this subscription"},
		{testSize("Standard_D2s_v5", "2", "8", "CpuArchitectureType", "Arm64"), 0.096,
			"it runs Arm64 machines, and zoorikctl changes only x64 pools"},
		{testSize("Standard_D2s_v5", "2", "8", "GPUs", "1"), 0.096, "it runs GPU machines"},
		{size, 0, "Azure's price list has no Linux pay-as-you-go price for Standard_D2s_v5 in centralindia"},
	} {
		market := testMarket(map[float64]vmSize{test.price: test.size})
		if got := unswappable(systemNodePool("Standard_D2s_v5"), "centralindia", market); got != test.want {
			t.Errorf("got %q, want %q", got, test.want)
		}
	}
}

func TestSurgeMachines(t *testing.T) {
	for _, test := range []struct {
		surge       string
		count, want int
	}{{"", 3, 1}, {"1", 1, 1}, {"2", 5, 2}, {"5", 3, 3}, {"33%", 10, 4}, {"10%", 1, 1}, {"0", 3, 0}, {"0%", 3, 0},
		{"1", 0, 1}, {"33%", 0, 1}} {
		pool := aksPoolProfile{Count: intPointer(test.count)}
		pool.UpgradeSettings.MaxSurge = test.surge
		if got := surgeMachines(pool); got != test.want {
			t.Errorf("max surge %q of %d machines: %d, want %d", test.surge, test.count, got, test.want)
		}
	}
}

const testSKUs = `case "$*" in
*skiptoken*) echo '{"value":[{"resourceType":"virtualMachines","name":"Standard_D2as_v5","family":"standardDASv5Family",
"locationInfo":[{"location":"CentralIndia","zones":["1","2"]}],
"restrictions":[{"type":"Zone","restrictionInfo":{"zones":["2"]}}],
"capabilities":[{"name":"vCPUs","value":"2"},{"name":"MemoryGB","value":"8"},{"name":"PremiumIO","value":"True"}]}]}' ;;
*api-version=2021-07-01*"location eq 'centralindia'"*) echo '{"value":[
{"resourceType":"disks","name":"Premium_LRS","locationInfo":[{"location":"centralindia"}]},
{"resourceType":"virtualMachines","name":"Standard_E2as_v5","locationInfo":[{"location":"eastus"}]},
{"resourceType":"virtualMachines","name":"Standard_D2ps_v5","locationInfo":[{"location":"centralindia"}],
"restrictions":[{"type":"Location","restrictionInfo":{"locations":["centralindia"]}}]}],
"nextLink":"https://management.azure.com/next?skiptoken=1"}' ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`

func TestReadVMSizes(t *testing.T) {
	fakeCLI(t, azureCLI, testSKUs)
	sizes, err := readVMSizes(context.Background(), &Runner{}, testAKS, "centralindia")
	if err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 2 {
		t.Fatalf("%d sizes, want 2: %v", len(sizes), sizes)
	}
	size := sizes["standard_d2as_v5"]
	if size.name != "Standard_D2as_v5" || size.family != "standardDASv5Family" || size.vcpus() != 2 ||
		size.memoryGB() != 8 || !size.has("PremiumIO") {
		t.Errorf("size = %+v", size)
	}
	for zone, want := range map[string]bool{"1": true, "2": false, "3": false} {
		if got := size.soldIn([]string{zone}); got != want {
			t.Errorf("sold in zone %s: %v", zone, got)
		}
	}
	if !size.soldIn(nil) || sizes["standard_d2ps_v5"].soldIn(nil) {
		t.Error("a pool without zones: want the size with no region restriction only")
	}
}

func TestReadQuota(t *testing.T) {
	fakeCLI(t, azureCLI, `echo '[{"name":{"value":"standardDASv5Family"},"currentValue":"12","limit":"65"},
{"name":{"value":"cores"},"currentValue":70,"limit":65}]'`)
	left, err := readQuota(context.Background(), &Runner{}, testAKS, "centralindia")
	want := map[string]int{"standarddasv5family": 53, "cores": 0}
	if err != nil || !reflect.DeepEqual(left, want) {
		t.Fatalf("left = %v, %v, want %v", left, err, want)
	}
	fakeCLI(t, azureCLI, `echo '[{"name":{"value":"cores"},"currentValue":"12"}]'`)
	if left, err := readQuota(context.Background(), &Runner{}, testAKS, "centralindia"); err == nil {
		t.Fatalf("a quota with no limit was read: %v", left)
	}
}

func servePrices(t *testing.T, pages map[string]string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		page, served := pages[request.URL.Query().Get("page")]
		if !served || request.UserAgent() != "zoorikctl" {
			http.Error(response, "unavailable", http.StatusInternalServerError)
			return
		}
		filter := request.URL.Query().Get("$filter")
		if request.URL.Query().Get("page") == "" && !strings.Contains(filter, "armRegionName eq 'centralindia'") {
			t.Errorf("filter %q", filter)
		}
		fmt.Fprint(response, strings.ReplaceAll(page, "SERVER", "http://"+request.Host))
	}))
	t.Cleanup(server.Close)
	list := azurePriceList
	azurePriceList = server.URL
	t.Cleanup(func() { azurePriceList = list })
}

func TestReadPrices(t *testing.T) {
	first := `{"Items":[{"armSkuName":"Standard_D2s_v5","retailPrice":0.101,"unitOfMeasure":"1 Hour"},
{"armSkuName":"Standard_E2s_v5","retailPrice":0.1,"unitOfMeasure":"1 Hour"},
{"armSkuName":"","retailPrice":0.1,"unitOfMeasure":"1 Hour"},
{"armSkuName":"Standard_D8s_v5","retailPrice":0,"unitOfMeasure":"1 Hour"},
{"armSkuName":"Standard_D16s_v5","retailPrice":100,"unitOfMeasure":"1 Month"}],"NextPageLink":"SERVER/?page=2"}`
	second := `{"Items":[{"armSkuName":"Standard_D2as_v5","retailPrice":0.0556,"unitOfMeasure":"1 Hour"},
{"armSkuName":"Standard_E2s_v5","retailPrice":0.2,"unitOfMeasure":"1 Hour"}],"NextPageLink":null}`
	servePrices(t, map[string]string{"": first, "2": second})
	prices, err := readPrices(context.Background(), "centralindia")
	want := map[string]float64{"standard_d2s_v5": 0.101, "standard_d2as_v5": 0.0556}
	if err != nil || !reflect.DeepEqual(prices, want) {
		t.Fatalf("prices = %v, %v, want %v", prices, err, want)
	}
	servePrices(t, map[string]string{"": first})
	if prices, err := readPrices(context.Background(), "centralindia"); err == nil {
		t.Fatalf("a list that stopped half-way was read: %v", prices)
	}
	azurePriceList = "http://127.0.0.1:1"
	if _, err := readPrices(context.Background(), "centralindia"); err == nil || strings.Contains(err.Error(), "filter") {
		t.Fatalf("no price list: %v, want the reason without the address", err)
	}
}

func pool1(size, state string) string {
	return `{"agentPoolProfiles":[{"name":"nodepool1","mode":"System","type":"VirtualMachineScaleSets","vmSize":"` + size +
		`","provisioningState":"` + state + `"}]}`
}

const (
	resizeTo = "az aks nodepool update --subscription sub --resource-group rg --cluster-name shop --name nodepool1 " +
		"--node-vm-size Standard_D2as_v5 --yes -o none"

	resizeBack = "az aks nodepool update --subscription sub --resource-group rg --cluster-name shop --name nodepool1 " +
		"--node-vm-size Standard_D2s_v5 --yes -o none"
)

// pollFast has awaitSettled read Azure at once, and give up on it after unread.
func pollFast(t *testing.T, unread time.Duration) {
	t.Helper()
	poll, wait := settlePoll, unreadWait
	settlePoll, unreadWait = time.Millisecond, unread
	t.Cleanup(func() { settlePoll, unreadWait = poll, wait })
}

// inTurn is a script that answers "az aks show" with each state in turn, then with the last one again.
func inTurn(t *testing.T, states ...string) string {
	reads := filepath.Join(t.TempDir(), "reads")
	script := "case \"$*\" in *show*)\necho x >> '" + reads + "'\ncase $(wc -l < '" + reads + "' | tr -d ' ') in\n"
	for i, state := range states {
		pattern := fmt.Sprint(i + 1)
		if i == len(states)-1 {
			pattern = "*"
		}
		answer := "echo '" + state + "'"
		if state == "" {
			answer = "echo no network >&2; exit 1"
		}
		script += pattern + ") " + answer + " ;;\n"
	}
	return script + "esac ;;\n"
}

// applySize runs a change from Standard_D2s_v5 to Standard_D2as_v5, and returns why it was not made, what the connect
// record holds before each change of the pool and at the end, and those changes.
func applySize(t *testing.T, script string) (string, []string) {
	t.Helper()
	fakeCLI(t, azureCLI, script)
	record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: kube.ConnectRecordName,
		Namespace: kube.AgentNamespace}}
	target := &kube.Target{Clientset: fake.NewSimpleClientset(record)}
	var happened []string
	held := func() {
		recorded, err := target.Clientset.CoreV1().ConfigMaps(kube.AgentNamespace).Get(context.Background(),
			kube.ConnectRecordName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		left, asked := kube.PoolSize(recorded.Data, "nodepool1")
		happened = append(happened, "left "+left+", asked "+asked)
	}
	runner := &Runner{OnRun: func(command Command) {
		if argAfter(command, "--node-vm-size") != "" {
			held()
			happened = append(happened, command.String())
		}
	}}
	step := sizeStep(runner, target, testAKS, Cmd(azureCLI, "aks", "show"), sizeChange{pool: "nodepool1",
		to: "Standard_D2as_v5", back: "Standard_D2s_v5", after: "Connect goes on."})
	if !reflect.DeepEqual(step.Commands, []string{resizeTo}) {
		t.Fatalf("commands %q", step.Commands)
	}
	if err := step.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatalf("a change Azure did not make stopped the run: %v", err)
	}
	held()
	return step.Kept(), happened
}

func TestSizeStep(t *testing.T) {
	const (
		asked = "left Standard_D2s_v5, asked Standard_D2as_v5"
		made  = "left Standard_D2as_v5, asked "
		back  = "left Standard_D2s_v5, asked "
	)
	before, after := pool1("Standard_D2s_v5", "Succeeded"), pool1("Standard_D2as_v5", "Succeeded")
	changing, stopped := pool1("Standard_D2as_v5", "Upgrading"), pool1("Standard_D2as_v5", "Failed")
	refuse := "*) echo 'SkuNotAvailable: no stock' >&2; exit 1 ;;\nesac"
	for _, test := range []struct {
		what     string
		script   string
		kept     string
		happened []string
	}{
		{"made", inTurn(t, before, after) + "esac", "", []string{asked, resizeTo, made}},
		{"an earlier run's change still running", inTurn(t, changing, after) + "esac", "", []string{made}},
		{"an earlier run's change stopped", inTurn(t, changing, stopped, after) + "esac", "",
			[]string{asked, resizeTo, made}},
		{"Azure read again after a failure", inTurn(t, before, "", "", changing, "", after) + refuse, "",
			[]string{asked, resizeTo, made}},
		{"refused", inTurn(t, before) + refuse, "Azure did not make the change: az aks nodepool update: SkuNotAvailable: " +
			"no stock. Node pool nodepool1 is Standard_D2s_v5, Succeeded. Connect goes on.",
			[]string{asked, resizeTo, back}},
		{"dropped", inTurn(t, before) + "esac", "Azure did not make the change: it reported no error. Node pool " +
			"nodepool1 is Standard_D2s_v5, Succeeded. Connect goes on.", []string{asked, resizeTo, back}},
		{"stopped part-way", inTurn(t, before, stopped, before) + "esac", "Azure did not make the change: the pool did " +
			"not reach Succeeded. Node pool nodepool1 is Standard_D2s_v5, Succeeded. Connect goes on.",
			[]string{asked, resizeTo, asked, resizeBack, back}},
		{"stopped part-way, and the old size too", inTurn(t, before, stopped) + refuse, "Azure did not make the change: " +
			"az aks nodepool update: SkuNotAvailable: no stock. Node pool nodepool1 is Standard_D2as_v5, Failed. " +
			"Connect goes on.", []string{asked, resizeTo, asked, resizeBack, asked}},
	} {
		pollFast(t, time.Minute)
		kept, happened := applySize(t, test.script)
		if kept != test.kept || !reflect.DeepEqual(happened, test.happened) {
			t.Errorf("%s: kept %q, want %q; happened %q, want %q", test.what, kept, test.kept, happened, test.happened)
		}
	}

	pollFast(t, 0)
	kept, happened := applySize(t, inTurn(t, before, "")+refuse)
	if !strings.HasPrefix(kept, "whether Azure made the change could not be read (az aks show: no network). Connect") ||
		!reflect.DeepEqual(happened, []string{asked, resizeTo, asked}) {
		t.Errorf("not read: kept %q, happened %q", kept, happened)
	}

	fakeCLI(t, azureCLI, inTurn(t, before)+"esac")
	ran := false
	unwritten := sizeStep(&Runner{OnRun: func(command Command) {
		ran = ran || argAfter(command, "--node-vm-size") != ""
	}}, &kube.Target{Clientset: fake.NewSimpleClientset()}, testAKS, Cmd(azureCLI, "aks", "show"),
		sizeChange{pool: "nodepool1", to: "Standard_D2as_v5", back: "Standard_D2s_v5", after: "Connect goes on."})
	if err := unwritten.Apply(context.Background(), func(string) {}); err != nil || ran ||
		!strings.HasPrefix(unwritten.Kept(), "it stays Standard_D2s_v5: the connect record could not be written (") ||
		!strings.HasSuffix(unwritten.Kept(), "). Connect goes on.") {
		t.Fatalf("an unwritten record: %v, ran az %v, kept %q", err, ran, unwritten.Kept())
	}
	for shown, want := range map[string]bool{
		pool1("standard_d2as_v5", "Succeeded"): true,
		changing:                               false,
		before:                                 false,
		`{}`:                                   true,
	} {
		fakeCLI(t, azureCLI, `echo '`+shown+`'`)
		if done, err := unwritten.Check(context.Background()); err != nil || done != want {
			t.Errorf("%s: in place %v, %v, want %v", shown, done, err, want)
		}
	}
}

func TestSizeStepStopsWhenInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fakeCLI(t, azureCLI, inTurn(t, pool1("Standard_D2s_v5", "Succeeded"))+"esac")
	record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: kube.ConnectRecordName,
		Namespace: kube.AgentNamespace}}
	runner := &Runner{OnRun: func(command Command) {
		if argAfter(command, "--node-vm-size") != "" {
			cancel()
		}
	}}
	step := sizeStep(runner, &kube.Target{Clientset: fake.NewSimpleClientset(record)}, testAKS,
		Cmd(azureCLI, "aks", "show"), sizeChange{pool: "nodepool1", to: "Standard_D2as_v5", back: "Standard_D2s_v5"})
	if err := step.Apply(ctx, func(string) {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the interruption", err)
	}
}

// canceling refuses a patch once its context is canceled, as a real client does and the fake one does not.
type canceling struct{ dynamic.Interface }

type cancelingResource struct {
	dynamic.NamespaceableResourceInterface
}

func (c canceling) Resource(resource schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return cancelingResource{c.Interface.Resource(resource)}
}

func (r cancelingResource) Patch(ctx context.Context, name string, kind types.PatchType, body []byte,
	options metav1.PatchOptions, subresources ...string) (*unstructured.Unstructured, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return r.NamespaceableResourceInterface.Patch(ctx, name, kind, body, options, subresources...)
}

// heldTarget holds the connect record and two NodePools with CPU limit 8, system-surge and zoorik-system. limits
// returns the limits they have, and refuse has the agent's changes of zoorik-system fail.
func heldTarget(t *testing.T) (target *kube.Target, limits func() string, refuse func()) {
	t.Helper()
	nodePools := schema.GroupVersionResource{Group: kube.KarpenterGroup, Version: "v1", Resource: "nodepools"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{nodePools.GroupVersion()})
	mapper.Add(nodePools.GroupVersion().WithKind(kube.KindNodePool), meta.RESTScopeRoot)
	names := []string{"system-surge", "zoorik-system"}
	var pools []runtime.Object
	for _, name := range names {
		pools = append(pools, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "karpenter.sh/v1",
			"kind": kube.KindNodePool, "metadata": map[string]any{"name": name},
			"spec": map[string]any{"limits": map[string]any{"cpu": "8"}}}})
	}
	admin := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), pools...)
	agent := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	agent.PrependReactor("*", "*", clienttesting.ObjectReaction(admin.Tracker()))
	target = &kube.Target{Mapper: mapper, Dynamic: canceling{admin}, Agent: canceling{agent}}
	target.Clientset = fake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: kube.ConnectRecordName, Namespace: kube.AgentNamespace}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"},
			Status: corev1.PodStatus{Phase: corev1.PodPending}})
	limits = func() string {
		var found []string
		for _, name := range names {
			pool, err := admin.Resource(nodePools).Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			limit, _, _ := unstructured.NestedString(pool.Object, "spec", "limits", "cpu")
			found = append(found, limit)
		}
		return strings.Join(found, " and ")
	}
	refuse = func() {
		agent.PrependReactor("patch", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("refused")
		})
	}
	return target, limits, refuse
}

func TestSizeStepHoldsTheSystemPools(t *testing.T) {
	pollFast(t, time.Minute)
	wait := systemPodsWait
	systemPodsWait = 20 * time.Millisecond
	t.Cleanup(func() { systemPodsWait = wait })
	before, after := pool1("Standard_D2s_v5", "Succeeded"), pool1("Standard_D2as_v5", "Succeeded")
	change := sizeChange{pool: "nodepool1", from: "Standard_D2s_v5", to: "Standard_D2as_v5", back: "Standard_D2s_v5",
		after: "Connect goes on."}
	const open, closed = "8 and 8", "0 and 0"
	stays := "NodePool zoorik-system stays closed to new machines (refused). The next zoorikctl cluster connect opens it."
	for _, test := range []struct {
		what    string
		from    string
		states  []string
		refused string
		asked   string
		kept    string
		limits  string
	}{
		{"made", change.from, []string{before, after}, "", closed, "", open},
		{"not made", change.from, []string{before}, "", closed, "Azure did not make the change: it reported no error. " +
			"Node pool nodepool1 is Standard_D2s_v5, Succeeded. Connect goes on.", open},
		{"a pool not closed", change.from, []string{before}, "close", "", "it stays Standard_D2s_v5: NodePool " +
			"zoorik-system could not be held from adding a machine (refused). Connect goes on.", open},
		{"made, and a pool not opened", change.from, []string{before, after}, "open", closed, stays, "8 and 0"},
		{"not made, and a pool not opened", change.from, []string{before}, "open", closed, "Azure did not make the " +
			"change: it reported no error. Node pool nodepool1 is Standard_D2s_v5, Succeeded. Connect goes on. " + stays,
			"8 and 0"},
		{"disconnect's put-back", "", []string{before, after}, "", open, "", open},
	} {
		fakeCLI(t, azureCLI, inTurn(t, test.states...)+"esac")
		target, limits, refuse := heldTarget(t)
		if test.refused == "close" {
			refuse()
		}
		asked, waited := "", ""
		target.Clientset.(*fake.Clientset).PrependReactor("list", "pods", func(clienttesting.Action) (bool,
			runtime.Object, error) {
			waited = limits()
			return false, nil, nil
		})
		change.from = test.from
		step := sizeStep(&Runner{OnRun: func(command Command) {
			if argAfter(command, "--node-vm-size") != "" {
				asked = limits()
				if test.refused == "open" {
					refuse()
				}
			}
		}}, target, testAKS, Cmd(azureCLI, "aks", "show"), change)
		if err := step.Apply(context.Background(), func(string) {}); err != nil {
			t.Fatalf("%s: %v", test.what, err)
		}
		if held := test.asked == closed; held != (waited == closed) {
			t.Errorf("%s: waited for the kube-system pods with limits %q", test.what, waited)
		}
		if asked != test.asked || step.Kept() != test.kept || limits() != test.limits {
			t.Errorf("%s: Azure asked with limits %q, want %q; kept %q, want %q; left %q, want %q", test.what, asked,
				test.asked, step.Kept(), test.kept, limits(), test.limits)
		}
	}

	systemPodsWait = time.Minute
	change.from = "Standard_D2s_v5"
	for _, test := range []struct{ refused, err, limits string }{{"", "context canceled", open},
		{"open", "context canceled\n" + stays, "8 and 0"}} {
		ctx, cancel := context.WithCancel(context.Background())
		fakeCLI(t, azureCLI, inTurn(t, before)+"esac")
		target, limits, refuse := heldTarget(t)
		step := sizeStep(&Runner{OnRun: func(command Command) {
			if argAfter(command, "--node-vm-size") != "" {
				cancel()
				if test.refused == "open" {
					refuse()
				}
			}
		}}, target, testAKS, Cmd(azureCLI, "aks", "show"), change)
		err := step.Apply(ctx, func(string) {})
		if !errors.Is(err, context.Canceled) || err.Error() != test.err || limits() != test.limits {
			t.Errorf("interrupted: %v, want %s; limits %q, want %q", err, test.err, limits(), test.limits)
		}
	}
}

func TestAwaitSettledWaitsForAFinalState(t *testing.T) {
	pollFast(t, time.Minute)
	for _, final := range []string{"Succeeded", "Failed", "Canceled", ""} {
		last := pool1("Standard_D2as_v5", final)
		if final == "" {
			last = `{}`
		}
		changing := pool1("Standard_D2as_v5", "Upgrading")
		fakeCLI(t, azureCLI, inTurn(t, changing, "", changing, last)+"esac")
		reads := 0
		pool, exists, err := awaitSettled(context.Background(), &Runner{OnRun: func(Command) { reads++ }},
			Cmd(azureCLI, "aks", "show"), "nodepool1", func(string) {})
		if err != nil || pool.ProvisioningState != final || exists != (final != "") || reads != 4 {
			t.Errorf("%q: state %q, exists %v, %d reads, %v", final, pool.ProvisioningState, exists, reads, err)
		}
	}
}

func TestAzResizes(t *testing.T) {
	for version, want := range map[string]bool{"2.90.0": false, "2.92.9": false, "2.93.0": true, "2.100.1": true,
		"3.0.0": true, "": false} {
		fakeCLI(t, azureCLI, `echo '{"azure-cli":"`+version+`"}'`)
		if got, resizes := azResizes(context.Background(), &Runner{}); resizes != want || got != version {
			t.Errorf("az %q: %v (%q), want %v", version, resizes, got, want)
		}
	}
}

func TestSystemSizeSteps(t *testing.T) {
	var shown aksCluster
	if err := json.Unmarshal([]byte(`{"location":"centralindia","agentPoolProfiles":[
{"name":"nodepool1","mode":"System","type":"VirtualMachineScaleSets","provisioningState":"Succeeded","count":1,
"vmSize":"Standard_D4as_v5","maxPods":250,"osDiskType":"Managed","availabilityZones":["1"],
"upgradeSettings":{"maxSurge":"1"}},
{"name":"workers","mode":"User","type":"VirtualMachineScaleSets","provisioningState":"Succeeded","count":3,
"vmSize":"Standard_D4as_v5"}]}`), &shown); err != nil {
		t.Fatal(err)
	}
	size := func(name, cores, memory string) string {
		return `{"resourceType":"virtualMachines","name":"` + name + `","family":"f","locationInfo":[{"location":` +
			`"centralindia","zones":["1"]}],"capabilities":[{"name":"vCPUs","value":"` + cores + `"},{"name":"MemoryGB",` +
			`"value":"` + memory + `"},{"name":"CpuArchitectureType","value":"x64"}]}`
	}
	az := func(version, d4 string) string {
		return `case "$*" in
version*) echo '{"azure-cli":"` + version + `"}' ;;
*skus*) echo '{"value":[` + size("Standard_D4as_v5", "4", "16") + `,` + size(d4, "4", "16") + `,` +
			size("Standard_D2as_v5", "2", "8") + `]}' ;;
*list-usage*) echo '[{"name":{"value":"f"},"currentValue":"0","limit":"100"},{"name":{"value":"cores"},` +
			`"currentValue":"0","limit":"100"}]' ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	}
	price := func(name, price string) string {
		return `{"armSkuName":"` + name + `","retailPrice":` + price + `,"unitOfMeasure":"1 Hour"}`
	}
	prices := map[string]string{"": `{"Items":[` + price("Standard_D4as_v5", "0.111") + `,` +
		price("Standard_D4x_v5", "0.101") + `,` + price("Standard_D2as_v5", "0.0556") + `]}`}
	budget := &policyv1.PodDisruptionBudget{}
	run := func(t *testing.T, record map[string]string, sized bool) ([]Step, Plan) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"},
			Spec: corev1.PodSpec{NodeName: "node1", Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m"),
					corev1.ResourceMemory: resource.MustParse("4Gi")}}}}}}
		if sized {
			pod.Annotations = map[string]string{"coral.zoorik.com/recommendation-hash": "vh-1"}
		}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{
			kube.AKSPoolLabel: "nodepool1"}}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("3860m"), corev1.ResourceMemory: resource.MustParse("12780044288")}}}
		target := &kube.Target{Clientset: fake.NewSimpleClientset(pod, node, budget)}
		if record != nil {
			target.Clientset = fake.NewSimpleClientset(pod, node, budget, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: kube.ConnectRecordName, Namespace: kube.AgentNamespace}, Data: record})
		}
		var plan Plan
		steps := systemSizeSteps(context.Background(), &Runner{}, target, testAKS, shown, Cmd(azureCLI, "aks", "show"), &plan)
		return steps, plan
	}
	const held = `{"pools":[{"name":"nodepool1","mode":"System","vmSize":"Standard_D4s_v5"}]}`
	second := map[string]string{"provisioner": "ready", "aks.json": held, "aks.size.nodepool1": "Standard_D4as_v5"}
	asked := map[string]string{"provisioner": "ready", "aks.json": held, "aks.size.nodepool1": "Standard_D4x_v5",
		"aks.sizeTo.nodepool1": "Standard_D4as_v5"}

	servePrices(t, prices)
	fakeCLI(t, azureCLI, az("2.93.0", "Standard_D4x_v5"))
	steps, plan := run(t, nil, true)
	want := "Saves $7.30 a month at Azure's list price for Linux, pay as you go, in centralindia. The new size has the " +
		"same CPU and memory. Azure starts a machine of the new size, moves the pods onto it and removes the old one, so " +
		"the pool has one extra machine for about 5 minutes. Meanwhile node auto provisioning adds no system machine. " +
		"Each pod on an old machine restarts on a new one, within its PodDisruptionBudget. If Azure cannot finish, zoorikctl puts Standard_D4as_v5 back and goes on. If Terraform or " +
		"Bicep sets this pool's size, change vm_size (Terraform) or vmSize (Bicep) " +
		"to Standard_D4x_v5 there too, or its next run changes the pool back. zoorikctl disconnect puts " +
		"Standard_D4as_v5 back."
	if len(steps) != 1 || steps[0].Title != "Change system node pool nodepool1 from Standard_D4as_v5 to Standard_D4x_v5" ||
		steps[0].Why != want || len(plan.Notes) != 0 {
		t.Fatalf("first connect: %v, notes %q", titlesOf(steps), plan.Notes)
	}

	steps, _ = run(t, second, true)
	if len(steps) != 1 ||
		steps[0].Title != "Change system node pool nodepool1 from Standard_D4as_v5 to Standard_D2as_v5" ||
		!strings.Contains(steps[0].Why, "Everything on the pool's machines fits on one Standard_D2as_v5: the pods request "+
			"1.50 CPU and 4.0 GiB memory, and it offers 1.90 and 5.9 GiB.") ||
		!strings.Contains(steps[0].Why, "Saves $40.44 a month at") ||
		!strings.HasSuffix(steps[0].Why, "zoorikctl disconnect puts Standard_D4s_v5 back.") {
		t.Fatalf("a later connect: %v", steps)
	}
	if steps, _ = run(t, second, false); len(steps) != 1 || !strings.HasSuffix(steps[0].Title, "to Standard_D4x_v5") {
		t.Fatalf("a later connect, nothing sized: %v", titlesOf(steps))
	}

	found := map[string]string{"provisioner": "ready",
		"aks.json": `{"pools":[{"name":"nodepool1","mode":"System","vmSize":"Standard_D4as_v5"}]}`}
	if steps, plan = run(t, found, false); len(steps) != 1 || !strings.HasSuffix(steps[0].Title, "to Standard_D4x_v5") {
		t.Fatalf("a later connect, no size asked for before: %v, notes %q", titlesOf(steps), plan.Notes)
	}

	shown.AgentPoolProfiles[0].Count = intPointer(3)
	steps, _ = run(t, nil, false)
	if len(steps) != 1 || !strings.HasPrefix(steps[0].Why, "Saves $7.30 a month on each of its 3 machines at") ||
		!strings.Contains(steps[0].Why, "Azure replaces its 3 machines in turn, 1 extra at a time: it starts a machine of "+
			"the new size, moves the pods onto it and removes an old one, about 5 minutes each. Meanwhile") {
		t.Fatalf("three machines: %v", steps)
	}
	shown.AgentPoolProfiles[0].ProvisioningState = "Failed"
	steps, _ = run(t, asked, false)
	if len(steps) != 1 || steps[0].Title != "Finish changing system node pool nodepool1 to Standard_D4as_v5" ||
		steps[0].Why != "An earlier run started this change, and Azure reports the pool Failed. zoorikctl waits until "+
			"Azure is done, and runs the same command again if the change stopped part-way. Meanwhile node auto "+
			"provisioning adds no system machine. If Azure cannot finish, zoorikctl puts Standard_D4x_v5 back and goes on." {
		t.Fatalf("stopped part-way: %v", steps)
	}
	shown.AgentPoolProfiles[0].ProvisioningState, shown.AgentPoolProfiles[0].Count = "Succeeded", intPointer(1)

	noted := func(what, want string, steps []Step, plan Plan) {
		t.Helper()
		if len(steps) != 0 || len(plan.Notes) != 1 || !strings.HasPrefix(plan.Notes[0], want) {
			t.Errorf("%s: %v, notes %q, want %q", what, titlesOf(steps), plan.Notes, want)
		}
	}
	budget = &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"},
		Spec: policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{}}}
	steps, plan = run(t, nil, false)
	noted("a budget", "System node pool nodepool1 keeps its machine size Standard_D4as_v5: the PodDisruptionBudget "+
		"kube-system/coredns lets none of its pods leave.", steps, plan)
	budget = &policyv1.PodDisruptionBudget{}
	onSystem(t, "linux")
	fakeCLI(t, azureCLI, az("2.90.0", "Standard_D4x_v5"))
	steps, plan = run(t, nil, false)
	noted("az too old", "System node pool nodepool1 could change from Standard_D4as_v5 to Standard_D4x_v5 and save $7.30 "+
		"a month, but this Azure CLI is 2.90.0, and changing a pool's machine size needs 2.93.0 or later. Run `az "+
		"upgrade`, then zoorikctl cluster connect again.", steps, plan)
	fakeCLI(t, azureCLI, az("2.93.0", "Standard_D4as_v5"))
	if steps, plan = run(t, nil, false); len(steps) != 0 || len(plan.Notes) != 0 {
		t.Errorf("no cheaper size: %v, notes %q", titlesOf(steps), plan.Notes)
	}
	steps, plan = run(t, map[string]string{"provisioner": "ready", "aks.json": "{"}, false)
	noted("the record", "The system pool keeps its machine size: the connect record could not be read (", steps, plan)
	fakeCLI(t, azureCLI, `echo "denied" >&2; exit 1`)
	steps, plan = run(t, nil, false)
	noted("the sizes", "The system pool keeps its machine size: Azure's machine sizes for centralindia could not be read "+
		"(az rest --method get: denied).", steps, plan)
	shown.AgentPoolProfiles[0].ScaleSetPriority = "Spot"
	steps, plan = run(t, nil, false)
	noted("a pool that does not qualify", "System node pool nodepool1 keeps its machine size Standard_D4as_v5: it runs "+
		"spot machines.", steps, plan)
	shown.AgentPoolProfiles[0].ScaleSetPriority = ""
	fakeCLI(t, azureCLI, strings.Replace(az("2.93.0", "Standard_D4x_v5"), "*list-usage*)", "*none*)", 1))
	steps, plan = run(t, nil, false)
	noted("the quota", "The system pool keeps its machine size: the subscription's quota in centralindia could not be "+
		"read (", steps, plan)
	fakeCLI(t, azureCLI, az("2.93.0", "Standard_D4x_v5"))
	servePrices(t, nil)
	steps, plan = run(t, nil, false)
	noted("the prices", "The system pool keeps its machine size: Azure's price list could not be read (it answered 500 "+
		"Internal Server Error).", steps, plan)
}

func TestConnectChangesTheSizeBeforeNodeAutoProvisioning(t *testing.T) {
	clusterResource, parsed := kube.ParseClusterResource("/subscriptions/00000000-0000-0000-0000-000000000000/" +
		"resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop")
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	fakeCLI(t, azureCLI, `case "$*" in
version*) echo '{"azure-cli":"2.93.0"}' ;;
*help*) echo '--node-provisioning-mode --node-provisioning-default-pools' ;;
"aks show"*) echo '{"fqdn":"shop.example","networkProfile":{"networkPlugin":"azure","networkPluginMode":"overlay",
"networkDataplane":"cilium"},"identity":{"type":"SystemAssigned"},"agentPoolProfiles":[{"name":"nodepool1",
"mode":"System","enableAutoScaling":true,"count":1,"minCount":1,"maxCount":3,"vmSize":"Standard_D2as_v5",
"provisioningState":"Failed"}]}' ;;
*) echo '{}' ;;
esac`)
	record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: kube.ConnectRecordName,
		Namespace: kube.AgentNamespace}, Data: map[string]string{"provisioner": "pending",
		"aks.size.nodepool1": "Standard_D2s_v5", "aks.sizeTo.nodepool1": "Standard_D2as_v5",
		"aks.json": `{"pools":[{"name":"nodepool1","mode":"System","vmSize":"Standard_D2s_v5","count":1}]}`}}
	plan := func(objects ...runtime.Object) Plan {
		return PlanAKS(context.Background(), &Runner{}, Input{Resource: &clusterResource,
			Found: kube.Autoprovisioner{ClusterAutoscaler: true, ClusterAutoscalerNamespace: "kube-system"},
			Target: &kube.Target{ServerURL: "https://shop.example:443",
				Clientset: fake.NewSimpleClientset(objects...)}})
	}
	with, without := plan(record), plan()
	got, rest := titlesOf(with.Steps), titlesOf(without.Steps)
	if len(rest) < 2 || len(got) != len(rest)+1 ||
		!reflect.DeepEqual(got, append([]string{rest[0],
			"Finish changing system node pool nodepool1 to Standard_D2as_v5"}, rest[1:]...)) {
		t.Fatalf("steps = %v, without the size change %v", got, rest)
	}
	if !strings.Contains(rest[0], "autoscaler") || !strings.Contains(rest[1], "auto provisioning") {
		t.Fatalf("steps = %v", rest)
	}
}
