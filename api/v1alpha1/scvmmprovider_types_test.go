package v1alpha1

import "testing"

func TestScvmmProviderStatusExecHostStatus(t *testing.T) {
	var status ScvmmProviderStatus

	if got := status.GetExecHostStatus("host1"); got != nil {
		t.Fatalf("expected no status for unknown host, got %+v", got)
	}

	status.SetExecHostStatus("host1", "Failed", "connection refused")
	status.SetExecHostStatus("host2", "OK", "")
	if len(status.ExecHosts) != 2 {
		t.Fatalf("expected 2 exec hosts, got %d", len(status.ExecHosts))
	}

	// Setting an existing host updates it in place instead of adding a duplicate
	status.SetExecHostStatus("host1", "OK", "")
	if len(status.ExecHosts) != 2 {
		t.Fatalf("expected 2 exec hosts after update, got %d", len(status.ExecHosts))
	}
	got := status.GetExecHostStatus("host1")
	if got == nil || got.Status != "OK" || got.Message != "" {
		t.Fatalf("unexpected status for host1: %+v", got)
	}
	if other := status.GetExecHostStatus("host2"); other == nil || other.Status != "OK" {
		t.Fatalf("host2 should be untouched: %+v", other)
	}
}
