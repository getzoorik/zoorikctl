// Package kube is everything zoorikctl does through the Kubernetes API: resolving the
// kubeconfig context, telling which cloud a cluster runs on, applying the agent install
// with server-side apply, reading the node provisioner and live-migration readiness, and
// planning and carrying out a disconnect that hands back what Zoorik changed.
package kube
