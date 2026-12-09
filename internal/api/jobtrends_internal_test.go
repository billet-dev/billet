package api

import "testing"

// EVERY WINDOW THE STATISTICS TAKE HAS ITS TRENDS' STRETCH, dividing it whole: a window added to
// one table and not the other would divide by a stretch of none.
func TestEveryStatisticsWindowHasItsTrendStretch(t *testing.T) {
	if len(trendBuckets) != len(statsWindows) {
		t.Errorf("%d trend stretches for %d windows", len(trendBuckets), len(statsWindows))
	}
	for window, span := range statsWindows {
		bucket, ok := trendBuckets[window]
		if !ok || bucket <= 0 || span%bucket != 0 {
			t.Errorf("window %s of %s has stretch %s (%v); want one dividing it whole", window, span, bucket, ok)
		}
	}
}
