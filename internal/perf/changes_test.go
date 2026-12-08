package perf

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	tk "github.com/dhis2/facility-hub/internal/testkit"
)

// TestPullAfterChanges fills a hub from the generated central at HUB_PERF_SCALE, then
// changes HUB_PERF_CHANGED people on central (default 3 000, about a busy HC IV's
// saves in a day) and reports what the next incremental pull asks of central: the
// listings, the fetches of people in full, their bytes and the time. A generated
// person is enrolled in one program, or in two when there are more enrollments than
// people, so the fetches show what fetching a changed person once per program costs
// (FINDINGS.md #60; docs/PERFORMANCE.md, "Pulling people enrolled in several programs").
func TestPullAfterChanges(t *testing.T) {
	s, users := scale(t)
	changed := 3000
	if v := os.Getenv("HUB_PERF_CHANGED"); v != "" {
		changed, _ = strconv.Atoi(v)
	}
	e := tk.Start(t)
	e.NeedFake()
	e.Fake.Generate(s)
	e.Setup()
	for i := 0; i < users; i++ {
		c := e.AndroidUser(fc.GenUser(i))
		if st, b := c.Do("GET", "/api/me?fields=id", nil); st != 200 {
			t.Fatalf("%s: %d %s", fc.GenUser(i), st, b)
		}
	}
	e.Sync() // after set-up's first pull: anything it left
	e.Net.Calls()

	// Later than the first pull's newest time, at millisecond resolution.
	time.Sleep(10 * time.Millisecond)
	e.Fake.Touch(changed)
	start := time.Now()
	e.Sync()
	pull := time.Since(start)

	var lists, fetches, people int
	var listBytes, fetchBytes int64
	for _, c := range e.Net.Calls() {
		if !strings.HasPrefix(c.URL.Path, "/api/tracker/trackedEntities") {
			continue
		}
		if tes := c.URL.Query().Get("trackedEntities"); tes != "" {
			fetches++
			people += len(strings.Split(tes, ","))
			fetchBytes += c.Bytes
		} else {
			lists++
			listBytes += c.Bytes
		}
	}
	report := []string{
		fmt.Sprintf("scale: %d TEs, %d enrollments, %d events, %d users", s.TEs, s.Enrollments, s.Events, users),
		fmt.Sprintf("changed on central: %d people", changed),
		fmt.Sprintf("next pull: %s; %d listing requests (%.1f MB); %d fetch requests for %d people (%.1f MB)",
			pull.Round(time.Millisecond), lists, float64(listBytes)/(1<<20), fetches, people, float64(fetchBytes)/(1<<20)),
	}
	out := strings.Join(report, "\n")
	t.Log("\n" + out)
	if p := os.Getenv("HUB_PERF_OUT"); p != "" {
		os.WriteFile(p, []byte(out+"\n"), 0o644)
	}
}
