package api

import (
	"errors"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/refusal"
)

func TestResolveBaseURL(t *testing.T) {
	tests := []struct {
		name, region, override, want string
		wantCode                     refusal.Code
	}{
		{name: "known region", region: "us", want: regions["us"].api},
		{name: "region is matched case-insensitively", region: " LAB ", want: regions["lab"].api},
		{name: "override wins and loses its trailing slash", region: "us", override: "http://localhost:8080/",
			want: "http://localhost:8080"},
		{name: "unknown region", region: "mars", wantCode: refusal.CodeUsage},
		{name: "no region", region: "", wantCode: refusal.CodeUsage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveBaseURL(tt.region, tt.override)
			if tt.wantCode != 0 {
				var refused *refusal.Refusal
				if !errors.As(err, &refused) || refused.Code != tt.wantCode {
					t.Fatalf("ResolveBaseURL() error = %v, want code %d", err, tt.wantCode)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("ResolveBaseURL() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestConsoleURLIsUnknownForAnOverride(t *testing.T) {
	if got := ConsoleURL("us", "http://localhost:8080"); got != "" {
		t.Errorf("ConsoleURL() with --api-url = %q, want none", got)
	}
	if got := ConsoleURL("us", ""); got != regions["us"].console {
		t.Errorf("ConsoleURL(us) = %q", got)
	}
}

func TestIsRequestID(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"0f8a-41_c.9", true},
		{"", false},
		{"has space", false},
		{"<script>", false},
		{string(make([]byte, maxRequestIDLength+1)), false},
	}
	for _, tt := range tests {
		if got := isRequestID(tt.value); got != tt.want {
			t.Errorf("isRequestID(%q) = %v, want %v", tt.value, got, tt.want)
		}
	}
}
