// Package network is the podman network that VMs attach to, with the host's
// private destinations blocked from outside the VM; see README.md.
package network

import (
	"context"
	"errors"
)

// Network is the podman network VMs attach to, with the host's private destinations blocked from outside the VM.
type Network interface {
	// Ready loads the rules and reads them back. It is called at start-up
	// and immediately before each VM boots. An error means no VM may boot.
	Ready(ctx context.Context) error
	// Name is the podman network to attach a VM to.
	Name() string
	// Close is called once, after the last VM has exited. It is not
	// called if a VM could not be removed and may still be running.
	Close(ctx context.Context) error
}

// ErrNotImplemented is what Unimplemented.Ready returns.
var ErrNotImplemented = errors.New("network isolation is not implemented (#3)")

// Unimplemented stands in until network isolation is implemented: it is never
// ready, so no VM boots.
type Unimplemented struct{}

// Ready always fails.
func (Unimplemented) Ready(context.Context) error { return ErrNotImplemented }

// Name is never used, since Ready fails.
func (Unimplemented) Name() string { return "" }

// Close has nothing to undo.
func (Unimplemented) Close(context.Context) error { return nil }
