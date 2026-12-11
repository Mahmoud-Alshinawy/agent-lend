//go:build !linux && !darwin && !windows

package platform

import "context"

type otherPlatform struct{}

func newOSPlatform() Platform {
	return &otherPlatform{}
}

func (p *otherPlatform) RequestApproval(_ context.Context, _ ApprovalRequest) (ApprovalResult, error) {
	return ApprovalResult{}, ErrUnsupportedPlatform
}

func (p *otherPlatform) Notify(_ context.Context, _ Notification) error {
	return ErrUnsupportedPlatform
}

func (p *otherPlatform) CreateEphemeralDir(prefix string) (*EphemeralDir, error) {
	return createTempEphemeralDir("", prefix, false)
}
