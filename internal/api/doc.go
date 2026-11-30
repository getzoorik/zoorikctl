// Package api is the HTTP client for Zoorik's control planes: Coral, which renders a
// cluster's agent install for a connect token and is told when a cluster disconnects,
// and Amoeba, which registers a VM. A refused or unreadable answer is returned as a
// *refusal.Refusal carrying the control plane's request id when it sent one; Disconnect
// reports its outcome as a DisconnectAnswer instead, since a disconnect goes on either way.
package api
