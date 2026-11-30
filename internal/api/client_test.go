package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/refusal"
)

// serve starts a control plane that answers every request with status, body and headers.
func serve(t *testing.T, status int, body string, headers map[string]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for name, value := range headers {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func refusalOf(t *testing.T, err error) *refusal.Refusal {
	t.Helper()
	var refused *refusal.Refusal
	if !errors.As(err, &refused) {
		t.Fatalf("error = %v (%T), want a *refusal.Refusal", err, err)
	}
	return refused
}

func TestFetchAgentSetupSendsTheTokenAndDecodes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != InstallSetupPath:
			t.Errorf("path = %s, want %s", r.URL.Path, InstallSetupPath)
		case r.Header.Get("Authorization") != "Bearer zoorik_v1_token":
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		case !strings.HasPrefix(r.Header.Get("User-Agent"), "zoorikctl/"):
			t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		_, _ = w.Write([]byte(`{"imageRef":"r.io/coral/agent:v1","organizationId":"org-1","setup":"kind: X"}`))
	}))
	defer server.Close()

	got, err := New(server.URL+"/", "zoorik_v1_token").FetchAgentSetup(context.Background())
	if err != nil {
		t.Fatalf("FetchAgentSetup() error = %v", err)
	}
	if got.ImageRef != "r.io/coral/agent:v1" || got.OrganizationID != "org-1" || got.Setup != "kind: X" {
		t.Errorf("FetchAgentSetup() = %+v", got)
	}
}

func TestFetchAgentSetupRefusals(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		headers    map[string]string
		wantCode   refusal.Code
		wantDetail string
		noDetail   string
	}{
		{name: "spent or expired token", status: http.StatusUnauthorized, body: `{"code":"unauthenticated"}`,
			wantCode: refusal.CodeCredential, wantDetail: "single-use"},
		{name: "server error keeps the body and request id", status: http.StatusInternalServerError,
			body: "upstream down", headers: map[string]string{RequestIDHeader: "req-123"},
			wantCode: refusal.CodeControlPlane, wantDetail: "Request id: req-123"},
		{name: "a request id that is not one is dropped", status: http.StatusBadGateway, body: "bad gateway",
			headers: map[string]string{RequestIDHeader: "<script>"}, wantCode: refusal.CodeControlPlane,
			noDetail: "<script>"},
		{name: "a login page instead of JSON", status: http.StatusOK, body: "<html>sign in</html>",
			wantCode: refusal.CodeControlPlane},
		{name: "an install with no documents", status: http.StatusOK, body: `{"setup":"   "}`,
			wantCode: refusal.CodeControlPlane},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := serve(t, tt.status, tt.body, tt.headers)
			_, err := New(server.URL, "token").FetchAgentSetup(context.Background())
			refused := refusalOf(t, err)
			if refused.Code != tt.wantCode {
				t.Errorf("Code = %d, want %d (%s)", refused.Code, tt.wantCode, refused.What)
			}
			detail := strings.Join(refused.Detail, "\n")
			if tt.wantDetail != "" && !strings.Contains(detail, tt.wantDetail) {
				t.Errorf("Detail = %q, want it to contain %q", detail, tt.wantDetail)
			}
			if tt.noDetail != "" && strings.Contains(detail, tt.noDetail) {
				t.Errorf("Detail = %q, want no %q", detail, tt.noDetail)
			}
		})
	}
}

func TestUnreachableControlPlane(t *testing.T) {
	server := serve(t, http.StatusOK, "", nil)
	server.Close()
	_, err := New(server.URL, "token").FetchAgentSetup(context.Background())
	if refused := refusalOf(t, err); refused.Code != refusal.CodeControlPlane || refused.Cause == nil {
		t.Errorf("refusal = %d, cause %v; want CodeControlPlane with the dial error as cause", refused.Code,
			refused.Cause)
	}
}

func TestFetchConnectTokenStatus(t *testing.T) {
	t.Run("token no longer answered for", func(t *testing.T) {
		server := serve(t, http.StatusUnauthorized, "", nil)
		_, err := New(server.URL, "token").FetchConnectTokenStatus(context.Background())
		if !errors.Is(err, ErrStatusRefused) {
			t.Fatalf("error = %v, want ErrStatusRefused", err)
		}
		if refusalOf(t, err).Code != refusal.CodeAgentNotReady {
			t.Error("a refused status check should exit as agent-not-ready, not as a credential failure")
		}
	})
	t.Run("answer without a phase", func(t *testing.T) {
		server := serve(t, http.StatusOK, `{"orgId":"o"}`, nil)
		_, err := New(server.URL, "token").FetchConnectTokenStatus(context.Background())
		if refusalOf(t, err).Code != refusal.CodeControlPlane {
			t.Errorf("error = %v, want CodeControlPlane", err)
		}
	})
	t.Run("redeemed", func(t *testing.T) {
		server := serve(t, http.StatusOK, `{"phase":"REDEEMED","clusterId":"c-1"}`, nil)
		status, err := New(server.URL, "token").FetchConnectTokenStatus(context.Background())
		if err != nil || status.Phase != "REDEEMED" || status.ClusterID != "c-1" {
			t.Errorf("FetchConnectTokenStatus() = %+v, %v", status, err)
		}
	})
}

func TestDisconnect(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   DisconnectAnswer
	}{
		{"accepted", http.StatusNoContent, "", DisconnectAnswer{Told: true}},
		{"already gone counts as told", http.StatusNotFound, `{"code":"cluster-not-registered"}`,
			DisconnectAnswer{Told: true}},
		{"other not found is not told", http.StatusNotFound, `{"title":"Not Found"}`,
			DisconnectAnswer{Reason: "it answered HTTP 404 (Not Found)"}},
		{"refused", http.StatusForbidden, "denied", DisconnectAnswer{Reason: "it answered HTTP 403"}},
		{"server error is unreachable", http.StatusServiceUnavailable, "",
			DisconnectAnswer{Unreachable: true, Reason: "it answered HTTP 503"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := serve(t, tt.status, tt.body, nil)
			if got := New(server.URL, "agent-key").Disconnect(context.Background()); got != tt.want {
				t.Errorf("Disconnect() = %+v, want %+v", got, tt.want)
			}
		})
	}
	t.Run("no answer at all", func(t *testing.T) {
		server := serve(t, http.StatusOK, "", nil)
		server.Close()
		got := New(server.URL, "agent-key").Disconnect(context.Background())
		if !got.Unreachable || got.Told || got.Reason == "" {
			t.Errorf("Disconnect() = %+v, want unreachable with a reason", got)
		}
	})
}

func TestRegisterVMRefusals(t *testing.T) {
	tests := []struct {
		code     string
		wantCode refusal.Code
	}{
		{"CONNECT_TOKEN_INVALID", refusal.CodeCredential},
		{"VM_IN_ANOTHER_ORG", refusal.CodeWrongCluster},
		{"VM_REPLACED", refusal.CodeWrongCluster},
		{"VM_BUSY", refusal.CodeControlPlane},
		{"SOMETHING_NEW", refusal.CodeControlPlane},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			server := serve(t, http.StatusConflict, `{"code":"`+tt.code+`"}`, nil)
			_, err := New(server.URL, "token").RegisterVM(context.Background(), VMDetails{Cloud: "AWS"},
				"2026-01-01T00:00:00Z")
			if got := refusalOf(t, err).Code; got != tt.wantCode {
				t.Errorf("Code = %d, want %d", got, tt.wantCode)
			}
		})
	}
}

func TestProblemOfIsBestEffort(t *testing.T) {
	if got := problemOf([]byte("<html>")); got != (Problem{}) {
		t.Errorf("problemOf(html) = %+v, want the zero Problem", got)
	}
	// A field of the wrong type is skipped, the others are kept.
	if got := problemOf([]byte(`{"title":"Busy","code":5}`)); got.Title != "Busy" || got.Code != "" {
		t.Errorf("problemOf(mixed) = %+v, want Title kept and Code empty", got)
	}
}
