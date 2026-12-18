//go:build !darwin && !windows && !linux

package takeover

import "context"

type stubRunner struct{}

func newNativeRunner() nativeRunner { return stubRunner{} }

func (stubRunner) Run(context.Context, func(rawInputEvent), func(monitorStatus)) error {
	return ErrTakeoverUnsupported
}
