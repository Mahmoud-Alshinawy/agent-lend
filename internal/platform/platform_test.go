package platform

import "testing"

func TestApprovalResult_Approved(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		outcome ApprovalOutcome
		want    bool
	}{
		{name: "approved once", outcome: ApprovedOnce, want: true},
		{name: "approved always", outcome: ApprovedAlways, want: true},
		{name: "denied", outcome: Denied, want: false},
		{name: "timed out", outcome: TimedOut, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := ApprovalResult{Outcome: tt.outcome}
			if got := r.Approved(); got != tt.want {
				t.Errorf("Approved() = %v, want %v", got, tt.want)
			}
		})
	}
}
