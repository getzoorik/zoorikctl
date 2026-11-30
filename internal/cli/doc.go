// Package cli parses zoorikctl's arguments and runs its commands: cluster prepare,
// connect, grant-node-deletion and disconnect, and vm connect. It owns the questions
// asked before any cloud change, the printed plan and progress, the run log kept for
// support, and the mapping of a returned error to the process exit code.
package cli
