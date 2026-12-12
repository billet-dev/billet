package awsmicrovm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func imageItem(name, state string) string {
	return fmt.Sprintf(`{"name":%q,"imageArn":"arn:aws:lambda:us-west-2:111122223333:microvm-image:%s",`+
		`"state":%q,"latestActiveImageVersion":"1.0","createdAt":1.7967E9}`, name, name, state)
}

// IMAGES ARE LISTED BY A NAME'S PREFIX, PAGE BY PAGE: what Lambda's filter matches by containing it
// and does not begin with it is left out, and an image listed twice is kept once.
func TestImagesAreListedByTheirPrefixPageByPage(t *testing.T) {
	t.Parallel()

	var asked []string

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/2025-09-09/microvm-images" ||
			r.URL.Query().Get("nameFilter") != "billet-" || r.URL.Query().Get("maxResults") != "50" {
			t.Errorf("asked %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}

		asked = append(asked, r.URL.Query().Get("nextToken"))

		switch r.URL.Query().Get("nextToken") {
		case "":
			_, _ = io.WriteString(w, `{"items":[`+imageItem("billet-a", "CREATED")+`,`+ //nolint:errcheck // the client's reading is the assertion
				imageItem("x-billet-b", "CREATED")+`],"nextToken":"p2"}`)
		default:
			_, _ = io.WriteString(w, `{"items":[`+imageItem("billet-a", "CREATED")+`,`+ //nolint:errcheck // as above
				imageItem("billet-c", "CREATING")+`],"nextToken":null}`)
		}
	})

	got, err := c.ListImages(t.Context(), "billet-")
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 2 || got[0].Name != "billet-a" || got[1].Name != "billet-c" || !got[1].State.Building() ||
		got[0].Active != "1.0" {
		t.Errorf("listed %+v, want billet-a and billet-c, once each", got)
	}

	if strings.Join(asked, ",") != ",p2" {
		t.Errorf("pages asked %q", asked)
	}
}

// A LISTING THAT IS NOT WHOLE IS AN ERROR, NEVER A SHORT LIST: an answer naming what the filter
// could not match, an ARN of another name, a state the model does not name, a page repeating
// itself, and a pager that does not advance.
func TestAnImageListingThatIsNotWholeIsAnError(t *testing.T) {
	t.Parallel()

	for name, pages := range map[string][]string{
		"unfiltered":    {`{"items":[` + imageItem("other", "CREATED") + `]}`},
		"another's arn": {`{"items":[{"name":"billet-a","imageArn":"arn:aws:lambda:us-west-2:111122223333:microvm-image:billet-b","state":"CREATED"}]}`},
		"unknown state": {`{"items":[` + imageItem("billet-a", "MELTED") + `]}`},
		"no items":      {`{"nextToken":null}`},
		"twice on a page": {
			`{"items":[` + imageItem("billet-a", "CREATED") + `,` + imageItem("billet-a", "CREATED") + `]}`,
		},
		"a pager that does not advance": {
			`{"items":[` + imageItem("billet-a", "CREATED") + `],"nextToken":"p2"}`,
			`{"items":[` + imageItem("billet-a", "CREATED") + `],"nextToken":"p3"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			page := 0

			c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, pages[min(page, len(pages)-1)]) //nolint:errcheck // the client's reading is the assertion
				page++
			})

			if got, err := c.ListImages(t.Context(), "billet-"); !errors.Is(err, ErrBadAnswer) {
				t.Errorf("%s listed %+v, %v; want ErrBadAnswer", name, got, err)
			}
		})
	}
}

// A PAGER THAT HANDS A NEW TOKEN EVERY PAGE AND NOTHING NEW ON IT IS NO LISTING.
func TestAnImagePagerThatDoesNotAdvanceIsAnError(t *testing.T) {
	t.Parallel()

	page := 0

	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		page++
		_, _ = io.WriteString(w, `{"items":[`+imageItem("billet-a", "CREATED")+ //nolint:errcheck // the client's reading is the assertion
			`],"nextToken":"p`+fmt.Sprint(page)+`"}`)
	})

	if got, err := c.ListImages(t.Context(), "billet-"); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("a pager that does not advance listed %+v, %v; want ErrBadAnswer", got, err)
	}

	if page != 2 {
		t.Errorf("%d pages were asked, want the second refused", page)
	}
}

// AN IMAGE IS READ WITH ITS TAGS, held to the ARN it was asked by.
func TestAnImageIsReadWithItsTags(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/2025-09-09/microvm-images/billet-golden-1" {
			t.Errorf("asked %s %s", r.Method, r.URL.Path)
		}

		_, _ = io.WriteString(w, `{"name":"billet-golden-1","imageArn":"`+testImageARN+ //nolint:errcheck // as above
			`","state":"CREATED","latestActiveImageVersion":"1.0","tags":{"sh.billet.owner":"deployment-1"}}`)
	})

	img, err := c.GetImage(t.Context(), testImageARN)
	if err != nil || img.Tags["sh.billet.owner"] != "deployment-1" || img.State != ImageCreated || img.Active != "1.0" {
		t.Errorf("read %+v, %v", img, err)
	}

	other, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, imageItem("billet-golden-2", "CREATED")) //nolint:errcheck // as above
	})

	if _, err := other.GetImage(t.Context(), testImageARN); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("an answer naming another image: %v, want ErrBadAnswer", err)
	}
}

// AN IMAGE'S TAGS ARE SENT WITH ITS FIRST VERSION ALONE, and refused before anything is sent when
// the model would refuse them.
func TestAnImagesTagsAreItsFirstVersions(t *testing.T) {
	t.Parallel()

	var body map[string]any

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(b, &body) != nil {
			t.Errorf("the request's body: %v", err)
		}

		_, _ = io.WriteString(w, `{"imageArn":"`+testImageARN+`","imageVersion":"1.0"}`) //nolint:errcheck // as above
	})

	in := testImageInput()
	in.Tags = map[string]string{"sh.billet.owner": "deployment-1"}

	if _, err := c.CreateImage(t.Context(), in); err != nil {
		t.Fatal(err)
	}

	if tags, ok := body["tags"].(map[string]any); !ok || tags["sh.billet.owner"] != "deployment-1" {
		t.Errorf("the image was asked with tags %v", body["tags"])
	}

	for name, tags := range map[string]map[string]string{
		"an empty key":     {"": "v"},
		"a newline":        {"k": "a\nb"},
		"a value too long": {"k": strings.Repeat("v", 257)},
	} {
		bad := testImageInput()
		bad.Tags = tags

		if _, err := c.CreateImage(t.Context(), bad); !errors.Is(err, ErrInvalidRun) {
			t.Errorf("tags with %s: %v, want refused before they are sent", name, err)
		}
	}

	if _, err := c.UpdateImage(t.Context(), testImageARN, in); !errors.Is(err, ErrInvalidRun) {
		t.Errorf("an update with tags: %v, want refused", err)
	}
}
