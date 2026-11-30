// Package vm is the Linux VM side of vm connect: it checks the machine, reads it from
// its cloud's metadata service, fetches the signed identity document that proves which
// VM it is, and writes the Amoeba agent's settings and runs its install script as root.
package vm
