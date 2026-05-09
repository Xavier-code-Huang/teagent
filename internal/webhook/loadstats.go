package webhook

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// LoadRange selects which time window the load chart covers.
type LoadRange string

const (
	RangeDay   LoadRange = "day"
	RangeWeek  LoadRange = "week"
	RangeMonth LoadRange = "month"
)

// LoadBucket is one column on the chart: a timestamp plus per-tag tick counts.
// Counts is keyed by agent name (or "webhook" for inbound HTTP events).
type LoadBucket struct {
	TS     int64          `json:"ts"`     // bucket start, unix seconds
	Counts map[string]int `json:"counts"` // tag -> events in this bucket
}

// LoadResult is the JSON payload served by /api/load.
type LoadResult struct {
	Range   LoadRange    `json:"range"`
	Tags    []string     `json:"tags"`    // all known tags (stable order, for legend)
	Buckets []LoadBucket `json:"buckets"` // ordered oldest -> newest
}

type loadCacheEntry struct {
	at      time.Time
	payload LoadResult
}

type loadStats struct {
	logDir   string
	mu       sync.Mutex
	cache    map[LoadRange]loadCacheEntry
	cacheTTL time.Duration
}

func newLoadStats(logDir string) *loadStats {
	return &loadStats{
		logDir:   logDir,
		cache:    map[LoadRange]loadCacheEntry{},
		cacheTTL: 30 * time.Second,
	}
}

// compute returns aggregated buckets for the given range, served from cache
// when fresh. tags is the set of agent names to track (plus implicit "webhook").
func (s *loadStats) compute(r LoadRange, tags []string, now time.Time) LoadResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.cache[r]; ok && now.Sub(e.at) < s.cacheTTL {
		return e.payload
	}
	res := s.aggregate(r, tags, now)
	s.cache[r] = loadCacheEntry{at: now, payload: res}
	return res
}

// aggregate is the actual scanner. day=24×1h buckets ending at this hour;
// week=7×1d buckets ending today; month=30×1d buckets ending today.
func (s *loadStats) aggregate(r LoadRange, tags []string, now time.Time) LoadResult {
	wanted := map[string]bool{"webhook": true}
	for _, t := range tags {
		wanted[t] = true
	}

	// Set up empty buckets first so the chart is dense even on quiet days.
	var (
		bucketSize time.Duration
		nBuckets   int
		startAt    time.Time
	)
	switch r {
	case RangeDay:
		bucketSize = time.Hour
		nBuckets = 24
		hr := now.Truncate(time.Hour)
		startAt = hr.Add(-time.Duration(nBuckets-1) * bucketSize)
	case RangeWeek:
		bucketSize = 24 * time.Hour
		nBuckets = 7
		day := truncDay(now)
		startAt = day.Add(-time.Duration(nBuckets-1) * bucketSize)
	default: // month
		r = RangeMonth
		bucketSize = 24 * time.Hour
		nBuckets = 30
		day := truncDay(now)
		startAt = day.Add(-time.Duration(nBuckets-1) * bucketSize)
	}

	buckets := make([]LoadBucket, nBuckets)
	for i := range buckets {
		buckets[i] = LoadBucket{
			TS:     startAt.Add(time.Duration(i) * bucketSize).Unix(),
			Counts: map[string]int{},
		}
	}

	// Decide which log files to read. One per day, even for the day range
	// (so an hour-bucket chart at 00:30 still picks up yesterday's tail).
	days := nBuckets
	if r == RangeDay {
		days = 2
	}
	for d := 0; d < days; d++ {
		day := truncDay(now).Add(-time.Duration(d) * 24 * time.Hour)
		path := filepath.Join(s.logDir, day.Format("2006-01-02")+".log")
		s.scanFile(path, wanted, buckets, startAt, bucketSize)
	}

	tagList := make([]string, 0, len(wanted))
	for t := range wanted {
		tagList = append(tagList, t)
	}
	sort.Strings(tagList)
	return LoadResult{Range: r, Tags: tagList, Buckets: buckets}
}

func (s *loadStats) scanFile(path string, wanted map[string]bool, buckets []LoadBucket, startAt time.Time, bucketSize time.Duration) {
	f, err := os.Open(path)
	if err != nil {
		return // missing file is fine; that day was simply quiet (or rotated away)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	end := startAt.Add(time.Duration(len(buckets)) * bucketSize)
	for sc.Scan() {
		line := sc.Text()
		if len(line) < 21 {
			continue
		}
		// "2006-01-02T15:04:05 [tag] ..."
		ts, err := time.ParseInLocation("2006-01-02T15:04:05", line[:19], time.Local)
		if err != nil {
			continue
		}
		if ts.Before(startAt) || !ts.Before(end) {
			continue
		}
		// Find [tag]
		rest := line[20:]
		if len(rest) == 0 || rest[0] != '[' {
			continue
		}
		close := strings.IndexByte(rest, ']')
		if close < 0 {
			continue
		}
		tag := rest[1:close]
		if !wanted[tag] {
			continue
		}
		// For webhook, count one per inbound event. For agents, count every
		// log line — busy ticks write many lines, idle ticks write few, so
		// raw line count is the most honest "how much work is happening".
		if tag == "webhook" {
			body := rest[close+1:]
			if !strings.Contains(body, "event=") {
				continue
			}
		}
		idx := int(ts.Sub(startAt) / bucketSize)
		if idx < 0 || idx >= len(buckets) {
			continue
		}
		buckets[idx].Counts[tag]++
	}
}

func truncDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}
