package cloud

import (
	"errors"
	"fmt"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/refusal"
)

func TestCommandString(t *testing.T) {
	command := Cmd("az", "role", "definition", "create", "--role-definition", `{"Name":"Zoorik Node Removal v2"}`)
	want := `az role definition create --role-definition '{"Name":"Zoorik Node Removal v2"}'`
	if got := command.String(); got != want {
		t.Errorf("String() = %s\nwant       %s", got, want)
	}
}

func TestCommandError(t *testing.T) {
	failed := &CommandError{
		Command: Cmd("aws", "iam", "get-role", "--role-name", "x"),
		Stderr:  "\nAn error occurred (NoSuchEntity)\n  when calling GetRole\n",
		Err:     errors.New("exit status 254"),
	}
	if got, want := failed.Error(), "aws iam get-role --role-name: An error occurred (NoSuchEntity) when calling GetRole"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	noStderr := &CommandError{Command: Cmd("az", "version"), Err: errors.New("exec: not found")}
	if got := noStderr.Error(); got != "az version: exec: not found" {
		t.Errorf("Error() without stderr = %q", got)
	}
	if !errors.Is(failed, failed.Err) {
		t.Error("CommandError does not unwrap to the process error")
	}
}

func TestNotFound(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"aws NoSuchEntity", &CommandError{Stderr: "An error occurred (NoSuchEntity) when calling GetRole"}, true},
		{"az ResourceNotFound", &CommandError{Stderr: "(ResourceNotFound) The Resource was not found"}, true},
		{"wrapped command error", fmt.Errorf("step: %w", &CommandError{Stderr: "does not exist"}), true},
		{"other command error", &CommandError{Stderr: "AccessDenied"}, false},
		{"marker outside a command error", errors.New("the role was not found"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NotFound(tt.err); got != tt.want {
				t.Errorf("NotFound() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPermissionDenied(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"aws AccessDenied in stderr", &CommandError{Command: Cmd("aws"), Stderr: "An error occurred (AccessDenied)"}, true},
		{"az AuthorizationFailed", &CommandError{Command: Cmd("az"), Stderr: "(AuthorizationFailed) The client"}, true},
		{"Kubernetes Forbidden in a wrapped message", fmt.Errorf("apply: %w", errors.New("Forbidden: user x")), true},
		{"marker only in a refusal's headline", refusal.New(refusal.CodeApply, "AccessDenied for role", ""), true},
		{"unrelated failure", &CommandError{Command: Cmd("aws"), Stderr: "Throttling"}, false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PermissionDenied(tt.err); got != tt.want {
				t.Errorf("PermissionDenied() = %v, want %v", got, tt.want)
			}
		})
	}
}
