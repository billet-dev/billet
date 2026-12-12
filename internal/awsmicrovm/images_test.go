package awsmicrovm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const testImageARN = "arn:aws:lambda:us-west-2:111122223333:microvm-image:billet-golden-1"

func testImageInput() ImageInput {
	return ImageInput{
		Name: "billet-golden-1", BaseImage: "arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1",
		BuildRole: "arn:aws:iam::111122223333:role/billet-build", Artifact: "s3://bucket/golden.zip",
		Architecture: "X86_64", MinimumMemoryMiB: 1024, AllCapabilities: true, HooksPort: 9000,
		RunTimeout: time.Minute, ReadyTimeout: 5 * time.Minute, ValidateTimeout: 10 * time.Minute,
		Description: "billet golden 1", ClientToken: "billet-token",
	}
}

// AN IMAGE'S FIRST VERSION IS ASKED WHOLE: its name, base, role, artifact, architecture, memory,
// every capability, every hook with its bound, and its client token; and its answer read as the
// image and version it began.
func TestAnImagesFirstVersionIsAskedWhole(t *testing.T) {
	t.Parallel()

	var body map[string]any

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/2025-09-09/microvm-images" {
			t.Errorf("asked %s %s", r.Method, r.URL.Path)
		}

		b, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(b, &body) != nil {
			t.Errorf("the request's body: %v", err)
		}

		_, _ = io.WriteString(w, `{"imageArn":"`+testImageARN+`","imageVersion":"1.0","state":"CREATING"}`) //nolint:errcheck // the client's reading is the assertion
	})

	v, err := c.CreateImage(t.Context(), testImageInput())
	if err != nil || v.Image != testImageARN || v.Version != "1.0" || v.State != VersionPending {
		t.Fatalf("create: %+v %v", v, err)
	}

	hooks, ok := body["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("the image was asked with no hooks: %v", body)
	}

	run, runs := hooks["microvmHooks"].(map[string]any)
	image, images := hooks["microvmImageHooks"].(map[string]any)

	if !runs || !images {
		t.Fatalf("the image's hooks are %v, want a run's and an image's", hooks)
	}

	for name, ok := range map[string]bool{
		"name":       body["name"] == "billet-golden-1",
		"token":      body["clientToken"] == "billet-token",
		"artifact":   strings.Contains(mustJSONString(t, body["codeArtifact"]), "s3://bucket/golden.zip"),
		"ALL":        mustJSONString(t, body["additionalOsCapabilities"]) == `["ALL"]`,
		"run hook":   run["run"] == "ENABLED" && run["runTimeoutInSeconds"] == float64(60),
		"suspend":    run["suspend"] == "ENABLED",
		"validate":   image["validate"] == "ENABLED" && image["validateTimeoutInSeconds"] == float64(600),
		"hooks port": hooks["port"] == float64(9000),
		"memory":     strings.Contains(mustJSONString(t, body["resources"]), `"minimumMemoryInMiB":1024`),
	} {
		if !ok {
			t.Errorf("the create's %s is not what was asked: %v", name, body)
		}
	}
}

// ANOTHER VERSION IS ASKED OF ITS IMAGE, WITHOUT A NAME, and an answer of another image is refused.
func TestAnotherVersionIsAskedOfItsImage(t *testing.T) {
	t.Parallel()

	var body map[string]any

	answer := `{"imageArn":"` + testImageARN + `","imageVersion":"2.0"}`

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.EscapedPath() != "/2025-09-09/microvm-images/arn%3Aaws%3Alambda%3Aus-west-2%3A111122223333%3Amicrovm-image%3Abillet-golden-1" {
			t.Errorf("asked %s %s", r.Method, r.URL.EscapedPath())
		}

		b, _ := io.ReadAll(r.Body)       //nolint:errcheck // the body is the assertion
		_ = json.Unmarshal(b, &body)     //nolint:errcheck // as above
		_, _ = io.WriteString(w, answer) //nolint:errcheck // the client's reading is the assertion
	})

	v, err := c.UpdateImage(t.Context(), testImageARN, testImageInput())
	if err != nil || v.Version != "2.0" {
		t.Fatalf("update: %+v %v", v, err)
	}

	if _, named := body["name"]; named {
		t.Error("an update named its image again")
	}

	answer = `{"imageArn":"arn:aws:lambda:us-west-2:111122223333:microvm-image:another","imageVersion":"2.0"}`

	if _, err := c.UpdateImage(t.Context(), testImageARN, testImageInput()); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("an update answered of another image: %v, want ErrBadAnswer", err)
	}
}

// A BUILD REFUSED BEFORE IT IS SENT IS NEVER SENT, and says so.
func TestABuildRefusedBeforeItIsSentIsNeverSent(t *testing.T) {
	t.Parallel()

	c, n := newTestClient(t, answering(`{}`))

	for name, edit := range map[string]func(*ImageInput){
		"no token":                 func(in *ImageInput) { in.ClientToken = "" },
		"a run hook past a minute": func(in *ImageInput) { in.RunTimeout = 2 * time.Minute },
		"a name with a space":      func(in *ImageInput) { in.Name = "a b" },
		"no artifact":              func(in *ImageInput) { in.Artifact = "" },
		"another architecture":     func(in *ImageInput) { in.Architecture = "SPARC" },
	} {
		in := testImageInput()
		edit(&in)

		if _, err := c.CreateImage(t.Context(), in); !errors.Is(err, ErrInvalidRun) {
			t.Errorf("a build with %s: %v, want ErrInvalidRun", name, err)
		}
	}

	if n.Load() != 0 {
		t.Errorf("%d refused builds were sent", n.Load())
	}
}

// A VERSION'S STATE IS READ AS AWS'S MODEL NAMES IT: another image's, another version's or a state
// the model does not name is a bad answer, and not found is AWS's, never proof of gone.
func TestAVersionsStateIsReadAsTheModelNamesIt(t *testing.T) {
	t.Parallel()

	answer := ""
	status := http.StatusOK

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != "/2025-09-09/microvm-images/arn%3Aaws%3Alambda%3Aus-west-2%3A111122223333%3Amicrovm-image%3Abillet-golden-1/versions/1.0" {
			t.Errorf("asked %s %s", r.Method, r.URL.EscapedPath())
		}

		if status != http.StatusOK {
			refuse(w, status, "ResourceNotFoundException", "no such version")

			return
		}

		_, _ = io.WriteString(w, answer) //nolint:errcheck // the client's reading is the assertion
	})

	answer = `{"imageArn":"` + testImageARN + `","imageVersion":"1.0","state":"SUCCESSFUL","stateReason":"anything"}`

	if v, err := c.GetImageVersion(t.Context(), testImageARN, "1.0"); err != nil || v.State != VersionSuccessful {
		t.Fatalf("a successful version: %+v %v", v, err)
	}

	for name, a := range map[string]string{
		"another image":    `{"imageArn":"arn:aws:lambda:us-west-2:111122223333:microvm-image:x","imageVersion":"1.0","state":"SUCCESSFUL"}`,
		"another version":  `{"imageArn":"` + testImageARN + `","imageVersion":"2.0","state":"SUCCESSFUL"}`,
		"an unknown state": `{"imageArn":"` + testImageARN + `","imageVersion":"1.0","state":"DONE"}`,
	} {
		answer = a

		if _, err := c.GetImageVersion(t.Context(), testImageARN, "1.0"); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("%s: %v, want ErrBadAnswer", name, err)
		}
	}

	status = http.StatusNotFound

	if _, err := c.GetImageVersion(t.Context(), testImageARN, "1.0"); !errors.Is(err, ErrNotFound) {
		t.Errorf("not found: %v, want ErrNotFound", err)
	}
}

// A DELETE NAMES WHAT IT DELETES: a version by its image and version, an image by its ARN.
func TestADeleteNamesWhatItDeletes(t *testing.T) {
	t.Parallel()

	var asked []string

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.EscapedPath())
		_, _ = io.WriteString(w, `{}`) //nolint:errcheck // the client's reading is the assertion
	})

	if err := c.DeleteImageVersion(t.Context(), testImageARN, "1.0"); err != nil {
		t.Fatal(err)
	}

	if err := c.DeleteImage(t.Context(), testImageARN); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"DELETE /2025-09-09/microvm-images/arn%3Aaws%3Alambda%3Aus-west-2%3A111122223333%3Amicrovm-image%3Abillet-golden-1/versions/1.0",
		"DELETE /2025-09-09/microvm-images/arn%3Aaws%3Alambda%3Aus-west-2%3A111122223333%3Amicrovm-image%3Abillet-golden-1",
	}

	if strings.Join(asked, "\n") != strings.Join(want, "\n") {
		t.Errorf("asked\n%s\nwant\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}
}

func mustJSONString(t *testing.T, v any) string {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// A VERSION THAT IS A DOT SEGMENT IS REFUSED BEFORE ANYTHING IS SENT: a path would read it as a step.
func TestADotVersionIsNeverSent(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("asked %s %s", r.Method, r.URL.EscapedPath())
	})

	for _, version := range []string{".", ".."} {
		if _, err := c.GetImageVersion(t.Context(), testImageARN, version); err == nil {
			t.Errorf("version %q was read", version)
		}

		if err := c.DeleteImageVersion(t.Context(), testImageARN, version); err == nil {
			t.Errorf("version %q was deleted", version)
		}
	}
}
