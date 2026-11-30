package kube

import "testing"

func TestVersionOf(t *testing.T) {
	tests := []struct {
		name                     string
		major, minor, gitVersion string
		wantMajor, wantMinor     int
		wantKnown                bool
	}{
		{"plain fields", "1", "30", "v1.30.2", 1, 30, true},
		{"managed providers add a plus", "1", "29+", "v1.29.8-eks-a737599", 1, 29, true},
		{"fields missing, read from git version", "", "", "v1.31.1-gke.100", 1, 31, true},
		{"nothing usable", "", "", "unknown", 0, 0, false},
		{"git version with one part", "", "", "v1", 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			major, minor, known := versionOf(tt.major, tt.minor, tt.gitVersion)
			if major != tt.wantMajor || minor != tt.wantMinor || known != tt.wantKnown {
				t.Errorf("versionOf(%q, %q, %q) = %d, %d, %v; want %d, %d, %v", tt.major, tt.minor, tt.gitVersion,
					major, minor, known, tt.wantMajor, tt.wantMinor, tt.wantKnown)
			}
		})
	}
}

func TestTierFor(t *testing.T) {
	tests := []struct {
		pods       int
		wantMemory string
		wantBeyond bool
	}{
		{0, "512Mi", false},
		{5000, "512Mi", false},
		{5001, "1Gi", false},
		{50000, "2Gi", false},
		{50001, "2Gi", true},
	}
	for _, tt := range tests {
		tier, beyond := tierFor(tt.pods)
		if tier.AgentMemory != tt.wantMemory || beyond != tt.wantBeyond {
			t.Errorf("tierFor(%d) = %s, %v; want %s, %v", tt.pods, tier.AgentMemory, beyond, tt.wantMemory,
				tt.wantBeyond)
		}
	}
}

func TestRegistryOf(t *testing.T) {
	tests := []struct {
		name, image, want string
	}{
		{"tag", "ghcr.io/getzoorik/coral/agent:v1.2.3", "ghcr.io/getzoorik"},
		{"digest", "registry.example.com:5000/mirror/coral/agent@sha256:abc", "registry.example.com:5000/mirror"},
		{"tag and digest", "r.io/coral/agent:v1@sha256:abc", "r.io"},
		{"port without tag", "localhost:5000/coral/agent", "localhost:5000"},
		{"other repository", "ghcr.io/getzoorik/other:v1", ""},
		{"repository only shares a suffix", "ghcr.io/x/notcoral/agent:v1", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AgentRegistry(tt.image); got != tt.want {
				t.Errorf("AgentRegistry(%q) = %q, want %q", tt.image, got, tt.want)
			}
		})
	}
}
