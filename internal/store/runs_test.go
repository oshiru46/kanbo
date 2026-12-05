package store

import (
	"context"
	"testing"
	"time"
)

// A job counts as being worked on only while its lease holds: one left "running" by a Kanbo that was killed
// must not keep a restart waiting.
func TestRunningJobsLeavesOutExpiredLeases(t *testing.T) {
	ctx := context.Background()
	st, _ := openTest(t)
	if _, _, err := st.AddEvent(ctx, "", "手動", "自分", "一件", ""); err != nil {
		t.Fatal(err)
	}
	if j, err := st.ClaimJob(ctx, time.Now(), time.Minute); err != nil || j == nil {
		t.Fatalf("claim: %v %v", j, err)
	}
	if n, err := st.RunningJobs(ctx); err != nil || n != 1 {
		t.Fatalf("a job with a live lease is running: %d %v", n, err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE jobs SET lease_until=? WHERE state='running'`, time.Now().Add(-time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if n, err := st.RunningJobs(ctx); err != nil || n != 0 {
		t.Fatalf("a job whose lease ran out is not: %d %v", n, err)
	}
}
