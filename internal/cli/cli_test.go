package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/getzoorik/zoorikctl/internal/api"
	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

func codeOf(t *testing.T, err error) refusal.Code {
	t.Helper()
	var refused *refusal.Refusal
	if !errors.As(err, &refused) {
		t.Fatalf("error = %v (%T), want a *refusal.Refusal", err, err)
	}
	return refused.Code
}

func TestRedactHidesConnectTokens(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"flag=value", []string{"cluster", "connect", "--connect-token=zoorik_v1_secret", "--api-region=us"},
			[]string{"cluster", "connect", "--connect-token=<redacted>", "--api-region=us"}},
		{"flag then value", []string{"vm", "connect", "--connect-token", "zoorik_v1_secret", "--yes"},
			[]string{"vm", "connect", "--connect-token", "<redacted>", "--yes"}},
		{"single dash and upper case", []string{"-CONNECT-TOKEN=zoorik_v1_secret"},
			[]string{"-CONNECT-TOKEN=<redacted>"}},
		{"other flags and values are kept", []string{"--kube-context", "prod", "token"},
			[]string{"--kube-context", "prod", "token"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := redact(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("redact() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRedactingWriter(t *testing.T) {
	var log bytes.Buffer
	line := []byte(`dialing with "zoorik_v1_abc.DEF-123" and zoorik_v1_x` + "\n")
	n, err := redactingWriter{target: &log}.Write(line)
	if err != nil || n != len(line) {
		t.Fatalf("Write() = %d, %v; want %d, nil (the caller's length, not the redacted one)", n, err, len(line))
	}
	if got := log.String(); strings.Contains(got, "zoorik_v1_") || strings.Count(got, redactedToken) != 2 {
		t.Errorf("log = %q, want both tokens redacted", got)
	}
}

func TestParseConnectValidation(t *testing.T) {
	const guid = "0b1f6471-1bf0-4dda-aec3-111122223333"
	tests := []struct {
		name     string
		args     []string
		wantCode refusal.Code
		check    func(*testing.T, *connectOptions)
	}{
		{name: "token is required", args: nil, wantCode: refusal.CodeUsage},
		{name: "blank token is refused", args: []string{"--connect-token=  "}, wantCode: refusal.CodeUsage},
		{name: "positional argument", args: []string{"--connect-token=t", "extra"}, wantCode: refusal.CodeUsage},
		{name: "identity that is neither a GUID nor a role ARN",
			args: []string{"--connect-token=t", "--cloud-identity-client-id=admin"}, wantCode: refusal.CodeUsage},
		{name: "resource id that is neither ARM nor ARN",
			args: []string{"--connect-token=t", "--cluster-resource-id=prod"}, wantCode: refusal.CodeUsage},
		{name: "defaults", args: []string{"--connect-token=t"}, check: func(t *testing.T, o *connectOptions) {
			if o.APIRegion != "us" || o.ClusterResourceGiven || o.DryRun || o.Yes {
				t.Errorf("options = %+v", o)
			}
		}},
		{name: "trims and accepts a managed identity and an EKS ARN",
			args: []string{"--connect-token=t", "--cloud-identity-client-id= " + guid + " ",
				"--cluster-resource-id=arn:aws:eks:eu-west-1:123456789012:cluster/c", "-y", "--context= prod "},
			check: func(t *testing.T, o *connectOptions) {
				if o.CloudIdentity != guid || !o.ClusterResourceGiven || !o.Yes || o.KubeContext != "prod" {
					t.Errorf("options = %+v", o)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options, err := parseConnect(tt.args, io.Discard, io.Discard)
			if tt.wantCode != 0 {
				if code := codeOf(t, err); code != tt.wantCode {
					t.Errorf("code = %d, want %d", code, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseConnect() error = %v", err)
			}
			tt.check(t, options)
		})
	}
}

func TestParseHelpPrintsUsageAndStops(t *testing.T) {
	var out bytes.Buffer
	options, err := parsePrepare([]string{"--help"}, &out, io.Discard)
	if options != nil || err != nil {
		t.Fatalf("parsePrepare(--help) = %v, %v; want nil, nil", options, err)
	}
	if !strings.Contains(out.String(), "USAGE") {
		t.Error("--help did not print the usage to stdout")
	}
}

func TestClusterResourceFlag(t *testing.T) {
	arn := "arn:aws:eks:us-east-1:123456789012:cluster/demo"
	if got, err := clusterResourceFlag("cmd", "  "+arn+"  "); err != nil || got != arn {
		t.Errorf("clusterResourceFlag(arn) = %q, %v", got, err)
	}
	if got, err := clusterResourceFlag("cmd", " "); err != nil || got != "" {
		t.Errorf("clusterResourceFlag(blank) = %q, %v; want empty and no error", got, err)
	}
	if _, err := clusterResourceFlag("cmd", "my-cluster"); codeOf(t, err) != refusal.CodeUsage {
		t.Error("clusterResourceFlag(name) is not a usage error")
	}
}

func TestPinMismatch(t *testing.T) {
	const sub = "0b1f6471-1bf0-4dda-aec3-111122223333"
	aks := "/subscriptions/" + sub + "/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/c"
	eks := "arn:aws:eks:us-east-1:123456789012:cluster/c"
	tests := []struct {
		name     string
		pin      string
		identity kube.Identity
		mismatch bool
	}{
		{"no pin", "", kube.Identity{Cloud: kube.CloudAWS, Nodes: 3}, false},
		{"no node yet cannot be checked", eks, kube.Identity{Cloud: kube.CloudLocal}, false},
		{"other cloud", eks, kube.Identity{Cloud: kube.CloudAzure, Nodes: 1}, true},
		{"other AWS region", eks, kube.Identity{Cloud: kube.CloudAWS, Region: "eu-west-1", Nodes: 1}, true},
		{"same AWS region", eks, kube.Identity{Cloud: kube.CloudAWS, Region: "US-EAST-1", Nodes: 1}, false},
		{"same subscription", aks, kube.Identity{Cloud: kube.CloudAzure, Nodes: 1, Subscriptions: []string{sub}}, false},
		{"other subscription", aks, kube.Identity{Cloud: kube.CloudAzure, Nodes: 1, Subscriptions: []string{"x"}}, true},
		{"nodes in two subscriptions", aks, kube.Identity{Cloud: kube.CloudAzure, Nodes: 2,
			Subscriptions: []string{sub, "x"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pinMismatch(tt.pin, tt.identity)
			if (got != "") != tt.mismatch {
				t.Errorf("pinMismatch() = %q, want mismatch %v", got, tt.mismatch)
			}
			err := requirePinMatches(tt.pin, tt.identity)
			if tt.mismatch && codeOf(t, err) != refusal.CodeWrongCluster {
				t.Error("requirePinMatches() is not CodeWrongCluster")
			}
			if !tt.mismatch && err != nil {
				t.Errorf("requirePinMatches() = %v, want nil", err)
			}
		})
	}
}

func TestStepFailedClassifiesPermissionErrors(t *testing.T) {
	plan := cloud.Plan{Provisioner: cloud.ProvisionerKarpenter, Steps: []cloud.Step{{Title: "a", Done: true}}}
	pending := []cloud.Step{{Title: "b"}, {Title: "c"}}
	tests := []struct {
		name string
		err  error
		want refusal.Code
	}{
		{"denied by AWS", &cloud.CommandError{Command: cloud.Cmd("aws"), Stderr: "An error occurred (AccessDenied)"},
			refusal.CodePermission},
		{"denied by Azure", errors.New("(AuthorizationFailed) does not have authorization"), refusal.CodePermission},
		{"other failure", errors.New("Throttling: rate exceeded"), refusal.CodeApply},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := stepFailed(plan, pending, 1, tt.err)
			if got := codeOf(t, err); got != tt.want {
				t.Errorf("code = %d, want %d", got, tt.want)
			}
			var refused *refusal.Refusal
			errors.As(err, &refused)
			want := []string{"Already set up before this run: a", "Done in this run: b"}
			if !reflect.DeepEqual(refused.Detail, want) {
				t.Errorf("Detail = %q, want %q", refused.Detail, want)
			}
			if !errors.Is(err, tt.err) {
				t.Error("the step's own error is not kept as the cause")
			}
		})
	}
}

// statuses returns a fetch that answers with each status or error in turn, then the last.
func statuses(answers ...any) func(context.Context) (*api.ConnectTokenStatus, error) {
	calls := 0
	return func(context.Context) (*api.ConnectTokenStatus, error) {
		answer := answers[min(calls, len(answers)-1)]
		calls++
		if err, ok := answer.(error); ok {
			return nil, err
		}
		status := answer.(api.ConnectTokenStatus)
		return &status, nil
	}
}

func TestWaitForRedemption(t *testing.T) {
	target := &kube.Target{ContextName: "prod"}
	refused := refusal.New(refusal.CodeAgentNotReady, "no longer answered", "").WithKind(api.ErrStatusRefused)

	t.Run("waits through pending until redeemed", func(t *testing.T) {
		var progress []string
		status, err := waitForRedemption(context.Background(), target,
			statuses(api.ConnectTokenStatus{Phase: "PENDING"}, api.ConnectTokenStatus{Phase: "REDEEMED", ClusterID: "c-1"}),
			"", time.Minute, time.Millisecond, func(line string) { progress = append(progress, line) })
		if err != nil || status.ClusterID != "c-1" {
			t.Fatalf("waitForRedemption() = %+v, %v", status, err)
		}
		if len(progress) != 1 || !strings.HasPrefix(progress[0], "connect token pending") {
			t.Errorf("progress = %q", progress)
		}
	})
	t.Run("expired token", func(t *testing.T) {
		_, err := waitForRedemption(context.Background(), target, statuses(api.ConnectTokenStatus{Phase: "EXPIRED"}),
			"", time.Minute, time.Millisecond, func(string) {})
		if !errors.Is(err, errConnectTokenExpired) || codeOf(t, err) != refusal.CodeCredential {
			t.Errorf("error = %v, want errConnectTokenExpired with CodeCredential", err)
		}
	})
	t.Run("status check refused keeps its kind", func(t *testing.T) {
		_, err := waitForRedemption(context.Background(), target, statuses(refused), "", time.Minute,
			time.Millisecond, func(string) {})
		if !errors.Is(err, api.ErrStatusRefused) || codeOf(t, err) != refusal.CodeAgentNotReady {
			t.Errorf("error = %v, want ErrStatusRefused with CodeAgentNotReady", err)
		}
	})
	t.Run("timeout while the status cannot be read", func(t *testing.T) {
		_, err := waitForRedemption(context.Background(), target, statuses(errors.New("connection reset")), "", 0,
			time.Millisecond, func(string) {})
		if !errors.Is(err, errRegistrationUnconfirmed) || codeOf(t, err) != refusal.CodeAgentNotReady {
			t.Errorf("error = %v, want errRegistrationUnconfirmed", err)
		}
	})
	t.Run("timeout while still pending", func(t *testing.T) {
		_, err := waitForRedemption(context.Background(), target, statuses(api.ConnectTokenStatus{Phase: "PENDING"}),
			"", 0, time.Millisecond, func(string) {})
		if errors.Is(err, errRegistrationUnconfirmed) || codeOf(t, err) != refusal.CodeAgentNotReady {
			t.Errorf("error = %v, want a plain not-registered-yet refusal", err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := waitForRedemption(ctx, target, statuses(api.ConnectTokenStatus{Phase: "PENDING"}), "", time.Minute,
			time.Millisecond, func(string) {})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	})
}

func TestAskCloudChanges(t *testing.T) {
	plan := cloud.Plan{Credential: "your Azure CLI sign-in (az)"}
	tests := []struct {
		name        string
		input       string
		interactive bool
		yes         bool
		byDefault   bool
		agreed      bool
		wantCode    refusal.Code
	}{
		{name: "--yes skips the question", yes: true, agreed: true},
		{name: "no terminal and no --yes", wantCode: refusal.CodeNotConfirmed},
		{name: "answered y", input: "y\n", interactive: true, agreed: true},
		{name: "answered YES", input: "YES\n", interactive: true, agreed: true},
		{name: "answered n", input: "n\n", interactive: true},
		{name: "end of input", input: "", interactive: true, byDefault: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var printed bytes.Buffer
			s := &session{
				streams: Streams{In: strings.NewReader(tt.input), Interactive: tt.interactive},
				out:     ui.New(&printed),
				errs:    ui.New(&printed),
			}
			err := askCloudChanges(context.Background(), s, plan, 2, tt.yes, "Canceled.", tt.byDefault, "Proceed? [y/N]")
			switch {
			case tt.agreed && err != nil:
				t.Errorf("askCloudChanges() = %v, want agreement", err)
			case tt.wantCode != 0:
				if codeOf(t, err) != tt.wantCode {
					t.Errorf("code = %d, want %d", codeOf(t, err), tt.wantCode)
				}
			case !tt.agreed:
				var stopped *declined
				if !errors.As(err, &stopped) {
					t.Errorf("askCloudChanges() = %v, want a declined answer", err)
				}
				if !notAgreed(err) {
					t.Error("notAgreed() = false for a declined answer")
				}
			}
		})
	}
}
