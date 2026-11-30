package refusal

import (
	"errors"
)

// Code is the process exit code a Refusal ends the run with. The values are part of the
// CLI's contract, listed under EXIT CODES in its help, so they must not be renumbered.
type Code int

const (
	// CodeUsage: the arguments are not ones zoorikctl understands.
	CodeUsage Code = 2

	// CodeCredential: the connect token is spent, expired or cut short.
	CodeCredential Code = 3

	// CodeControlPlane: the control plane could not be reached or refused the request.
	CodeControlPlane Code = 4

	// CodeKubeconfig: the kubeconfig or its context could not be used.
	CodeKubeconfig Code = 5

	// CodePermission: the user's credentials may not make a change or read what is needed.
	CodePermission Code = 6

	// CodeWrongCluster: the target is not one zoorikctl may act on, such as another
	// cluster than --cluster-resource-id names, an unsupported Kubernetes version or
	// architecture, or a VM of another organisation.
	CodeWrongCluster Code = 7

	// CodeApply: an apply was refused, or a cloud plan was blocked or stopped.
	CodeApply Code = 8

	// CodeAgentNotReady: the install applied but the agent did not start or report, or a
	// VM agent's install script failed.
	CodeAgentNotReady Code = 9

	// CodeNotConfirmed: the cloud changes were declined, or there was no terminal and no --yes.
	CodeNotConfirmed Code = 10

	// CodeNotSupported: vm connect runs only on an Azure or AWS Linux VM with systemd and a data disk.
	CodeNotSupported Code = 11
)

// Refusal is the error every command returns for an expected failure. What is the
// one-line headline, Detail adds lines under it, and Next says what to do about it.
// Cause is the underlying error, reached by errors.Unwrap. Kind is an optional sentinel
// that errors.Is matches, so callers can recognize a refusal without parsing its text.
type Refusal struct {
	Code   Code
	What   string
	Detail []string
	Next   string
	Cause  error
	Kind   error
}

func (r *Refusal) Error() string {
	return r.What
}

func (r *Refusal) Unwrap() error {
	return r.Cause
}

func (r *Refusal) Is(target error) bool {
	return r.Kind != nil && r.Kind == target
}

func New(code Code, what string, next string) *Refusal {
	return &Refusal{Code: code, What: what, Next: next}
}

func Wrap(code Code, cause error, what string, next string) *Refusal {
	return &Refusal{Code: code, What: what, Next: next, Cause: cause}
}

// WithDetail returns a copy of r with lines appended to its Detail; r is not changed, so
// a shared Refusal can be extended safely.
func (r *Refusal) WithDetail(lines ...string) *Refusal {
	out := *r
	out.Detail = append(append([]string(nil), r.Detail...), lines...)
	return &out
}

func (r *Refusal) WithKind(kind error) *Refusal {
	out := *r
	out.Kind = kind
	return &out
}

// ExitCode returns the exit code for err: 0 for nil, the Code of the first Refusal in its
// chain, and 1 for any other error.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var refusal *Refusal
	if errors.As(err, &refusal) {
		return int(refusal.Code)
	}
	return 1
}
