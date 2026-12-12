package awsmicrovm

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// fixture serves one answer Lambda gave the image probe (testdata/images, 2026-12-12).
func fixture(t *testing.T, name string) *Client {
	t.Helper()

	body, err := os.ReadFile(filepath.Join("testdata", "images", name))
	if err != nil {
		t.Fatal(err)
	}

	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body) //nolint:errcheck // the client's reading is the assertion
	})

	return c
}

const fixtureImage = "arn:aws:lambda:us-west-2:111122223333:microvm-image:woei282-i-a"

// BILLET'S CLIENT READS WHAT LAMBDA ANSWERED: the listing by name and ARN, an image built and one
// failed with their states, versions and tags, and their versions' states.
func TestTheClientReadsWhatLambdaAnswered(t *testing.T) {
	t.Parallel()

	listed, err := fixture(t, "list-microvm-images.json").ListImages(t.Context(), "woei282-i")
	if err != nil || len(listed) != 2 || listed[0].ARN != fixtureImage || listed[0].Name != "woei282-i-a" {
		t.Errorf("the listing: %+v %v", listed, err)
	}

	built, err := fixture(t, "get-microvm-image.json").GetImage(t.Context(), fixtureImage)
	if err != nil || built.State != ImageCreated || built.Active != "1.0" || built.Failed != "" || len(built.Tags) != 3 {
		t.Errorf("an image built: %+v %v", built, err)
	}

	failedARN := "arn:aws:lambda:us-west-2:111122223333:microvm-image:woei282-i-f"

	failed, err := fixture(t, "get-microvm-image-failed.json").GetImage(t.Context(), failedARN)
	if err != nil || failed.State != ImageCreateFailed || failed.Failed != "1.0" || failed.Active != "" {
		t.Errorf("an image failed: %+v %v", failed, err)
	}

	v, err := fixture(t, "get-microvm-image-version.json").GetImageVersion(t.Context(), fixtureImage, "1.0")
	if err != nil || v.State != VersionSuccessful || v.Artifact != "s3://woei282-i-mvm-111122223333/ok.zip" {
		t.Errorf("a version built: %+v %v", v, err)
	}

	v, err = fixture(t, "get-microvm-image-version-failed.json").GetImageVersion(t.Context(), failedARN, "1.0")
	if err != nil || v.State != VersionFailed {
		t.Errorf("a version failed: %+v %v", v, err)
	}
}
