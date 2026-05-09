package webhook

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeLog(t *testing.T, dir, day, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, day+".log"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAggregateDayBuckets(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 5, 3, 14, 30, 0, 0, time.Local)
	today := now.Format("2006-01-02")
	writeLog(t, dir, today, ""+
		"2026-05-03T13:05:00 [test-pm] INFO  starting role=pm interval=30m\n"+
		"2026-05-03T13:06:00 [test-pm] INFO  wake\n"+
		"2026-05-03T14:00:00 [test-sa] INFO  tick complete\n"+
		"2026-05-03T14:00:01 [webhook] INFO  event=issues -> wake=[sa,pm]\n"+
		"2026-05-03T14:00:02 [webhook] INFO  listening :7180 path=/x\n"+ // no event= — skip
		"2026-05-03T14:00:03 [unknown] INFO  ignored\n"+
		"corrupt line with no timestamp\n",
	)
	s := newLoadStats(dir)
	res := s.compute(RangeDay, []string{"test-pm", "test-sa"}, now)
	if res.Range != RangeDay {
		t.Fatalf("range=%s", res.Range)
	}
	if got := len(res.Buckets); got != 24 {
		t.Fatalf("buckets=%d", got)
	}
	// Find 13:00 and 14:00 buckets.
	hr := func(h int) *LoadBucket {
		want := time.Date(2026, 5, 3, h, 0, 0, 0, time.Local).Unix()
		for i := range res.Buckets {
			if res.Buckets[i].TS == want {
				return &res.Buckets[i]
			}
		}
		t.Fatalf("hour %d bucket missing", h)
		return nil
	}
	if c := hr(13).Counts["test-pm"]; c != 2 {
		t.Errorf("13:00 test-pm=%d, want 2", c)
	}
	if c := hr(14).Counts["test-sa"]; c != 1 {
		t.Errorf("14:00 test-sa=%d, want 1", c)
	}
	if c := hr(14).Counts["webhook"]; c != 1 {
		t.Errorf("14:00 webhook=%d, want 1 (only event= line)", c)
	}
	if _, ok := hr(14).Counts["unknown"]; ok {
		t.Errorf("unknown tag should not be counted")
	}
}

func TestCacheServesRepeated(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 5, 3, 14, 30, 0, 0, time.Local)
	today := now.Format("2006-01-02")
	writeLog(t, dir, today, "2026-05-03T14:00:00 [test-pm] INFO  x\n")
	s := newLoadStats(dir)
	first := s.compute(RangeDay, []string{"test-pm"}, now)
	// Mutate the file; if cache works, second call sees the same data.
	writeLog(t, dir, today, "")
	second := s.compute(RangeDay, []string{"test-pm"}, now.Add(5*time.Second))
	if first.Buckets[len(first.Buckets)-1].Counts["test-pm"] != second.Buckets[len(second.Buckets)-1].Counts["test-pm"] {
		t.Fatalf("cache miss: counts diverged")
	}
	// After TTL the cache should refill.
	third := s.compute(RangeDay, []string{"test-pm"}, now.Add(time.Minute))
	if third.Buckets[len(third.Buckets)-1].Counts["test-pm"] != 0 {
		t.Fatalf("expected refilled cache to see emptied file, got %d", third.Buckets[len(third.Buckets)-1].Counts["test-pm"])
	}
}

func TestMissingLogFileIsHarmless(t *testing.T) {
	dir := t.TempDir()
	s := newLoadStats(dir)
	res := s.compute(RangeWeek, []string{"x"}, time.Now())
	if len(res.Buckets) != 7 {
		t.Fatalf("week buckets=%d", len(res.Buckets))
	}
	for _, b := range res.Buckets {
		if len(b.Counts) != 0 {
			t.Fatalf("expected empty counts on missing files")
		}
	}
}
