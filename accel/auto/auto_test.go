package auto

import (
	"context"
	"errors"
	"testing"

	"github.com/adrianliechti/roomette/accel"
)

type vm struct{ accel.VM }

func TestFirst(t *testing.T) {
	opened := 0
	backend := func(vm accel.VM, err error) accel.Backend {
		return func(context.Context, accel.Config) (accel.VM, error) {
			opened++
			return vm, err
		}
	}
	missing := backend(nil, accel.ErrUnavailable)
	failure, want := errors.New("failure"), &vm{}
	if got, err := first(t.Context(), accel.Config{}, missing, backend(want, nil), missing); got != want || err != nil || opened != 2 {
		t.Errorf("got %v, %v after %d backends", got, err, opened)
	}
	if _, err := first(t.Context(), accel.Config{}, missing, backend(nil, failure), backend(want, nil)); err != failure {
		t.Errorf("a backend that failed to start returned %v", err)
	}
	if _, err := first(t.Context(), accel.Config{}, missing, missing); !errors.Is(err, accel.ErrUnavailable) {
		t.Errorf("no backend returned %v", err)
	}
}
