package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDisconnectCallsCountWhatZoorikNoLongerHolds(t *testing.T) {
	calls := map[string]func(*Client, context.Context) DisconnectAnswer{
		http.MethodPost + " " + AgentLeavingPath:     (*Client).Leaving,
		http.MethodDelete + " " + AgentNodePoolsPath: (*Client).DeleteNodePools,
		http.MethodPost + " " + AgentDisconnectPath:  (*Client).Disconnect,
	}
	answers := []struct {
		status int
		body   string
		want   DisconnectAnswer
	}{
		{http.StatusNoContent, ``, DisconnectAnswer{Told: true}},
		{http.StatusNotFound, `{"code":"cluster-not-registered"}`, DisconnectAnswer{Told: true}},
		{http.StatusUnauthorized, `{"title":"Agent credential revoked","code":"credential-revoked"}`,
			DisconnectAnswer{Reason: "it answered HTTP 401 (Agent credential revoked)"}},
		{http.StatusServiceUnavailable, ``, DisconnectAnswer{Unreachable: true, Reason: "it answered HTTP 503"}},
	}
	for route, call := range calls {
		for _, answer := range answers {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method+" "+r.URL.Path != route || r.Header.Get("Authorization") != "Bearer key" {
					t.Errorf("%s: got %s %s with %q", route, r.Method, r.URL.Path, r.Header.Get("Authorization"))
				}
				w.WriteHeader(answer.status)
				_, _ = w.Write([]byte(answer.body))
			}))
			if got := call(New(server.URL, "key"), context.Background()); got != answer.want {
				t.Errorf("%s answering %d %s: %+v, want %+v", route, answer.status, answer.body, got, answer.want)
			}
			server.Close()
		}
	}
}

func TestDisconnectCallsWithoutAnAnswerAreUnreachable(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	if got := New(server.URL, "key").Leaving(context.Background()); !got.Unreachable || got.Told {
		t.Fatalf("closed server: %+v", got)
	}
}

func TestFetchAgentSetupAsksForTheGuardLanesTurnedOn(t *testing.T) {
	for guard, query := range map[string]string{"": "", GuardScanning: "guard=scanning", GuardFixing: "guard=fixing"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != InstallSetupPath || r.URL.RawQuery != query {
				t.Errorf("guard %q: got %s?%s", guard, r.URL.Path, r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"setup":"kind: Namespace"}`))
		}))
		if _, err := New(server.URL, "key").FetchAgentSetup(context.Background(), guard); err != nil {
			t.Errorf("guard %q: %v", guard, err)
		}
		server.Close()
	}
}
