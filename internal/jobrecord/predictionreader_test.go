package jobrecord

import (
	"encoding/json"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
)

// A PREDICTION FROM THE WHOLE TIER IS NOT SHOWN TO A REPOSITORY'S READER (#519): it is every repository's
// jobs on the tier, so the reader is told it is withheld, and one from the job's own history is shown.
func TestATierWidePredictionIsNotShownToARepositorysReader(t *testing.T) {
	t.Parallel()

	read := func(level alloc.RuntimeLevel) map[string]any {
		t.Helper()
		r := Record{Prediction: &PredictionJSON{MedianSeconds: 60, P90Seconds: 90, Samples: 3, Level: PredictionLevel(level)}}
		raw, err := r.ForRepositoryReader()
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}

		return doc
	}

	if doc := read(alloc.RuntimeByTier); doc["prediction"] != nil || doc["prediction_unavailable"] == "" ||
		doc["prediction_unavailable"] == nil {
		t.Errorf("a tier-wide prediction to a reader = %v / %v; want withheld and said so", doc["prediction"],
			doc["prediction_unavailable"])
	}
	if doc := read(alloc.RuntimeByName); doc["prediction"] == nil {
		t.Error("a prediction from the job's own history was withheld from its reader")
	}
}
