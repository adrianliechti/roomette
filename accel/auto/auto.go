// Package auto selects the accelerator that the host has.
package auto

import (
	"context"
	"errors"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/accel/capybara"
	"github.com/adrianliechti/roomette/accel/hvf"
	"github.com/adrianliechti/roomette/accel/kvm"
)

// Open implements accel.Backend with the first of Roomette's backends that
// is available: Capybara's shadow MMU, KVM, or macOS's hypervisor. Without
// one the error is accel.ErrUnavailable. Any other error is that of a
// backend which the host has and which did not start.
//
// A nil roomette.Config.Accelerator means the same, but has the translators
// run the guest after any error.
func Open(ctx context.Context, cfg accel.Config) (accel.VM, error) {
	return first(ctx, cfg, capybara.Open, kvm.Open, hvf.Open)
}

func first(ctx context.Context, cfg accel.Config, backends ...accel.Backend) (accel.VM, error) {
	var missing error
	for _, open := range backends {
		vm, err := open(ctx, cfg)
		if !errors.Is(err, accel.ErrUnavailable) {
			return vm, err
		}
		missing = errors.Join(missing, err)
	}
	return nil, missing
}
