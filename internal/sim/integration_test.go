package sim

import (
	"context"
	"testing"
	"time"
)

func TestFullClusterSelfTest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	results, err := RunSelfTest(ctx)
	for _, r := range results {
		status := "PASS"
		if !r.Passed {
			status = "FAIL"
		}
		t.Logf("[%s] %s — %s", status, r.Name, r.Detail)
	}
	if err != nil {
		t.Fatalf("RunSelfTest failed: %v", err)
	}
	if len(results) != 7 {
		t.Fatalf("expected 7 selftest stages, got %d", len(results))
	}
}
