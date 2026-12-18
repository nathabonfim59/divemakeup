//go:build !darwin && !windows && !linux

package executor

import (
	"context"

	"github.com/web-casa/divemakeup/internal/broker"
	"github.com/web-casa/divemakeup/internal/domain"
)

type stubExecutor struct {
	opts Options
}

func newNativeExecutor(opts Options) broker.Executor {
	return &stubExecutor{opts: opts}
}

func (s *stubExecutor) Execute(_ context.Context, _ domain.Action) (domain.Outcome, error) {
	return domain.OutcomeRejected, ErrExecutorUnsupported
}

func (s *stubExecutor) ReleaseKey(_ string) error {
	return ErrExecutorUnsupported
}

func (s *stubExecutor) ReleaseButton(_ string) error {
	return ErrExecutorUnsupported
}
