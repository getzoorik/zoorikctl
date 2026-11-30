// Package cloud plans and makes the changes zoorikctl makes in an Azure or AWS account,
// through the user's own az or aws sign-in, which it runs as a subprocess; Karpenter is
// installed with Helm's library. A Plan lists Steps that each carry a Check, so a step
// already in place is skipped and a run that stopped part-way resumes where it stopped.
// zoorikctl never stores a cloud credential.
package cloud
