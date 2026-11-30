package refusal

import (
	"errors"
	"fmt"
	"testing"
)

func TestExitCode(t *testing.T) {
	refused := New(CodePermission, "may not", "ask an admin")
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil is success", nil, 0},
		{"refusal uses its code", refused, int(CodePermission)},
		{"wrapped refusal uses its code", fmt.Errorf("context: %w", refused), int(CodePermission)},
		{"plain error is 1", errors.New("boom"), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ExitCode(tt.err); got != tt.want {
				t.Errorf("ExitCode() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestWithDetailDoesNotChangeTheOriginal(t *testing.T) {
	base := New(CodeApply, "stopped", "").WithDetail("first")
	extended := base.WithDetail("second")

	if len(base.Detail) != 1 || base.Detail[0] != "first" {
		t.Fatalf("base.Detail = %q, want [first]", base.Detail)
	}
	if len(extended.Detail) != 2 || extended.Detail[1] != "second" {
		t.Fatalf("extended.Detail = %q, want [first second]", extended.Detail)
	}
	// Two extensions of the same base must not share a backing array.
	other := base.WithDetail("third")
	if extended.Detail[1] != "second" || other.Detail[1] != "third" {
		t.Fatalf("extensions share storage: %q and %q", extended.Detail, other.Detail)
	}
}

func TestIsMatchesKindOnly(t *testing.T) {
	sentinel := errors.New("token expired")
	other := errors.New("other")
	refused := New(CodeCredential, "expired", "").WithKind(sentinel)

	if !errors.Is(refused, sentinel) {
		t.Error("errors.Is(refused, sentinel) = false, want true")
	}
	if errors.Is(refused, other) {
		t.Error("errors.Is(refused, other) = true, want false")
	}
	if errors.Is(New(CodeCredential, "no kind", ""), sentinel) {
		t.Error("a refusal without a Kind matched a sentinel")
	}
}

func TestWrapUnwrapsToCause(t *testing.T) {
	cause := errors.New("connection refused")
	wrapped := Wrap(CodeControlPlane, cause, "could not reach", "check egress")

	if !errors.Is(wrapped, cause) {
		t.Error("errors.Is(wrapped, cause) = false, want true")
	}
	if wrapped.Error() != "could not reach" {
		t.Errorf("Error() = %q, want the What text", wrapped.Error())
	}
	var typed *Refusal
	if !errors.As(fmt.Errorf("outer: %w", wrapped), &typed) || typed.Code != CodeControlPlane {
		t.Errorf("errors.As did not find the refusal through a wrap")
	}
}
