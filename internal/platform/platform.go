package platform

import (
	"context"
	"errors"
	"os"
	"time"
)

const (
	DefaultApproveLabel    = "Allow Once"
	DefaultDenyLabel       = "Deny"
	DefaultApprovalTimeout = 60 * time.Second
)

var (
	ErrNoApprovalBackend     = errors.New("no native approval dialog backend available")
	ErrNoNotificationBackend = errors.New("no native notification backend available")
	ErrUnsupportedPlatform   = errors.New("unsupported platform")
)

// ApprovalOutcome represents the user's decision on a native approval dialog.
type ApprovalOutcome string

const (
	ApprovedOnce   ApprovalOutcome = "approved_once"
	ApprovedAlways ApprovalOutcome = "approved_always"
	Denied         ApprovalOutcome = "denied"
	TimedOut       ApprovalOutcome = "timed_out"
)

// ApprovalRequest configures a native 2-button or 3-button approval dialog.
type ApprovalRequest struct {
	Title            string
	Body             string
	ApproveLabel     string        // defaults to "Allow Once"
	AllowAlwaysLabel string        // optional 3rd button (e.g. "Always Allow Prefix")
	DenyLabel        string        // defaults to "Deny"
	Timeout          time.Duration // defaults to 60s
	// Details carries the structured facts behind Body for approvers that
	// render their own UI (the in-app approval channel). Native dialogs
	// ignore it.
	Details *ApprovalDetails
}

// ApprovalDetails describes a lease request in machine-readable form.
type ApprovalDetails struct {
	PeerID          string
	PeerName        string
	Agent           string
	Provider        string
	Mode            string
	Model           string
	WeeklyPct       float64
	FiveHourPct     float64
	MaxUSD          float64
	MaxTokens       int64
	DurationSeconds int64
}

func (r ApprovalRequest) withDefaults() ApprovalRequest {
	if r.Title == "" {
		r.Title = "Approve request?"
	}
	if r.ApproveLabel == "" {
		r.ApproveLabel = DefaultApproveLabel
	}
	if r.DenyLabel == "" {
		r.DenyLabel = DefaultDenyLabel
	}
	if r.Timeout <= 0 {
		r.Timeout = DefaultApprovalTimeout
	}
	return r
}

// ApprovalResult reports the outcome and which OS dialog backend handled it.
type ApprovalResult struct {
	Outcome ApprovalOutcome
	Backend string
}

// Approved reports whether the request was approved (once or always).
func (r ApprovalResult) Approved() bool {
	return r.Outcome == ApprovedOnce || r.Outcome == ApprovedAlways
}

// Urgency controls desktop notification priority.
type Urgency string

const (
	UrgencyLow      Urgency = "low"
	UrgencyNormal   Urgency = "normal"
	UrgencyCritical Urgency = "critical"
)

// Notification describes a non-blocking desktop notification.
type Notification struct {
	Title   string
	Body    string
	Urgency Urgency
}

func (n Notification) withDefaults() Notification {
	if n.Title == "" {
		n.Title = "agent-lend"
	}
	if n.Urgency == "" {
		n.Urgency = UrgencyNormal
	}
	return n
}

// Approver presents a native approval prompt to the local user.
type Approver interface {
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalResult, error)
}

// Notifier displays a non-blocking desktop notification.
type Notifier interface {
	Notify(ctx context.Context, n Notification) error
}

// EphemeralDir is a private (0700) temporary directory, backed by RAM when supported.
type EphemeralDir struct {
	Path  string
	InRAM bool
}

// Cleanup removes the ephemeral directory and all its contents.
func (d *EphemeralDir) Cleanup() error {
	if d == nil || d.Path == "" {
		return nil
	}
	return os.RemoveAll(d.Path)
}

// Platform groups native OS dialog, notification, and ephemeral storage capabilities.
type Platform interface {
	Approver
	Notifier
	CreateEphemeralDir(prefix string) (*EphemeralDir, error)
}

// New returns the Platform implementation for the current operating system.
func New() Platform {
	return newOSPlatform()
}

func createTempEphemeralDir(baseDir, prefix string, inRAM bool) (*EphemeralDir, error) {
	if prefix == "" {
		prefix = "agent-lend"
	}
	dir, err := os.MkdirTemp(baseDir, prefix+"-*")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	return &EphemeralDir{Path: dir, InRAM: inRAM}, nil
}
