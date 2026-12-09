package live

import (
	"slices"
	"testing"
)

// The oracle asks the same number of incremental queries in every run: a median that
// falls on the newest time (records imported in the same millisecond) does not drop a
// watermark, or a user's matches and refusals would move with the seed's timing and
// the baseline would fail with nothing changed in the hub (synthetic 2.42, 9 December
// 2026: 171 queries instead of 172).
func TestWatermarksAreAlwaysThree(t *testing.T) {
	for _, c := range []struct {
		name  string
		times []string
		want  []string
	}{
		{"no data", nil, []string{"2000-01-01T00:00:00.000"}},
		{"spread", []string{"2026-12-09T10:00:00.300", "2026-12-09T10:00:00.100", "2026-12-09T10:00:00.200"},
			[]string{"2000-01-01T00:00:00.000", "2026-12-09T10:00:00.200", "2026-12-09T10:00:00.300"}},
		{"median on the newest", []string{"2026-12-09T10:58:23.814", "2026-12-09T10:58:23.814", "2026-12-09T10:58:23.700"},
			[]string{"2000-01-01T00:00:00.000", "2026-12-09T10:58:23.813", "2026-12-09T10:58:23.814"}},
		{"one record", []string{"2026-12-09T10:58:23.000"},
			[]string{"2000-01-01T00:00:00.000", "2026-12-09T10:58:22.999", "2026-12-09T10:58:23.000"}},
	} {
		if got := watermarks(c.times); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
