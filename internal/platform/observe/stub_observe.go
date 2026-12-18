//go:build !darwin && !windows && !linux

package observe

import (
	"context"
	"runtime"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/privacy"
)

type stubBackend struct{}

func newPlatformBackend() platformBackend {
	return stubBackend{}
}

func hostOS() string   { return runtime.GOOS }
func hostArch() string { return runtime.GOARCH }

func (stubBackend) Name() string { return "stub-" + runtime.GOOS }

func (stubBackend) Displays(context.Context) ([]domain.DisplayInfo, error) {
	return nil, ErrUnsupportedPlatform
}

func (stubBackend) ActiveWindow(context.Context, []int) (domain.WindowIdentity, *domain.WindowIdentity, error) {
	return domain.WindowIdentity{}, nil, ErrUnsupportedPlatform
}

func (stubBackend) ActiveDisplayID(context.Context, []domain.DisplayInfo, domain.WindowIdentity) string {
	return ""
}

func (stubBackend) CaptureDisplays(context.Context, []domain.DisplayInfo, []int, []uint64, SensitiveClassifier) ([]privacy.RawDisplayFrame, error) {
	return nil, ErrUnsupportedPlatform
}

func (stubBackend) Close() error { return nil }
