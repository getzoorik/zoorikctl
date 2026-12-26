package upgrade

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getzoorik/zoorikctl/internal/api"
	"github.com/getzoorik/zoorikctl/internal/refusal"
)

func TestNewerComparesReleaseNumbers(t *testing.T) {
	for _, check := range []struct {
		latest, installed string
		newer             bool
	}{
		{"v0.13.1", "v0.13.0", true},
		{"v0.13.1", "v0.13.1", false},
		{"v0.13.0", "v0.13.1", false},
		{"v0.10.0", "v0.9.9", true},
		{"v1.0.0", "v0.99.99", true},
		{"v0.9.10", "v0.10.0", false},
		{"v0.13.1", "dev", false},
		{"v0.13.1", "v0.13.0-dirty", false},
		{"0.13.1", "v0.13.0", false},
		{"", "v0.13.0", false},
	} {
		if got := Newer(check.latest, check.installed); got != check.newer {
			t.Errorf("Newer(%q, %q) = %v, want %v", check.latest, check.installed, got, check.newer)
		}
	}
	for version, released := range map[string]bool{"v0.13.1": true, "dev": false, "v0.13": false,
		"v0.13.1-rc.1": false, "v99999999999999999999.0.0": false} {
		if Released(version) != released {
			t.Errorf("Released(%q) = %v", version, !released)
		}
	}
}

func TestLatestReadsTheTagFromTheRedirectWithoutFollowingIt(t *testing.T) {
	for _, check := range []struct {
		name     string
		location string
		status   int
		hang     bool
		tag      string
	}{
		{name: "good Location", location: "/tag/v0.13.1", status: http.StatusFound, tag: "v0.13.1"},
		{name: "Location without a tag", location: "/releases", status: http.StatusFound},
		{name: "Location naming no release", location: "/tag/nightly", status: http.StatusFound},
		{name: "server error", status: http.StatusInternalServerError},
		{name: "timeout", hang: true},
	} {
		t.Run(check.name, func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path != "/latest":
					t.Errorf("followed the redirect to %s", r.URL.Path)
				case r.Header.Get("User-Agent") != api.UserAgent():
					t.Errorf("User-Agent %q", r.Header.Get("User-Agent"))
				case check.hang:
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				if check.location != "" {
					w.Header().Set("Location", "http://"+r.Host+check.location)
				}
				w.WriteHeader(check.status)
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			pointAt(t, server.URL)

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			tag, err := Latest(ctx)
			var refused *refusal.Refusal
			switch {
			case check.tag != "" && (err != nil || tag != check.tag):
				t.Fatalf("Latest = %q, %v; want %q", tag, err, check.tag)
			case check.tag == "" && (!errors.As(err, &refused) || refused.Code != refusal.CodeControlPlane ||
				!strings.Contains(refused.Next, "Nothing has been changed.")):
				t.Fatalf("Latest = %q, %v; want a refusal", tag, err)
			}
		})
	}
}

func pointAt(t *testing.T, url string) {
	t.Helper()
	original := BaseURL
	BaseURL = url
	t.Cleanup(func() { BaseURL = original })
}
