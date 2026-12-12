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

	if len(got) != 2 || got[0].Name != "billet-a" || got[1].Name != "billet-c" ||
		got[0].ARN != "arn:aws:lambda:us-west-2:111122223333:microvm-image:billet-a" {
		t.Errorf("listed %+v, want billet-a and billet-c, once each, by name and ARN", got)
	}

	if strings.Join(asked, ",") != ",p2" {
		t.Errorf("pages asked %q", asked)
	}
}

// A LISTING THAT IS NOT WHOLE IS AN ERROR, NEVER A SHORT LIST: an item with no ARN, an ARN of another
// name, a page repeating itself, and a pager that does not advance.
func TestAnImageListingThatIsNotWholeIsAnError(t *testing.T) {
	t.Parallel()

	for name, pages := range map[string][]string{
		"an item with no arn": {`{"items":[{"name":"x-billet-a","state":"CREATED"}]}`},
		"another's arn":       {`{"items":[{"name":"billet-a","imageArn":"arn:aws:lambda:us-west-2:111122223333:microvm-image:billet-b","state":"CREATED"}]}`},
		"no items":            {`{"nextToken":null}`},
		"a kept image's arn that is no arn": {
			`{"items":[{"name":"billet-a","imageArn":"anything:microvm-image:billet-a","state":"CREATED"}]}`,
		},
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

// A STRANGER'S IMAGE NEVER STOPS A LISTING: one not beginning with the prefix, in any shape the
// account holds it in, is counted for the pager and held to nothing else.
func TestAStrangersImageNeverStopsAListing(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"items":[`+imageItem("billet-a", "CREATED")+ //nolint:errcheck // the client's reading is the assertion
			`,{"name":"BILLET-UPPER","imageArn":"arn:aws:lambda:us-west-2:111122223333:microvm-image:BILLET-UPPER","state":"MELTED"}`+
			`,{"name":"x-billet-`+strings.Repeat("y", 100)+`","imageArn":"anything:microvm-image:x-billet-`+
			strings.Repeat("y", 100)+`","state":7}`+
			`,`+imageItem("billet-melted", "MELTED")+`]}`)
	})

	got, err := c.ListImages(t.Context(), "billet-")
	if err != nil || len(got) != 2 || got[0].Name != "billet-a" || got[1].Name != "billet-melted" {
		t.Errorf("listed %+v, %v; want billet-a and billet-melted, whatever its state", got, err)
	}
}

// A STRANGER IS ASKED NOTHING BUT A NAME AND AN ARN: one whose ARN does not end in its name, or that
// carries a kept image's ARN, neither stops the listing nor shadows the image.
func TestAStrangerIsAskedOnlyANameAndAnARN(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"items":[`+ //nolint:errcheck // the client's reading is the assertion
			`{"name":"x-billet-a","imageArn":"arn:aws:lambda:us-west-2:111122223333:microvm-image:billet-a","state":"CREATED"}`+
			`,{"name":"managed-billet-base","imageArn":"arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1:7","state":"CREATED"}`+
			`,`+imageItem("billet-a", "CREATED")+`]}`)
	})

	got, err := c.ListImages(t.Context(), "billet-")
	if err != nil || len(got) != 1 || got[0].Name != "billet-a" {
		t.Errorf("listed %+v, %v; want billet-a past the strangers", got, err)
	}
}

// A PAGE OF ONLY STRANGERS, WITH MORE TO COME, IS A PAGE THAT ADVANCED.
func TestAPageOfOnlyStrangersAdvances(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("nextToken") {
		case "":
			_, _ = io.WriteString(w, `{"items":[`+imageItem("x-billet-1", "CREATED")+`,`+ //nolint:errcheck // the client's reading is the assertion
				imageItem("x-billet-2", "CREATED")+`],"nextToken":"p2"}`)
		default:
			_, _ = io.WriteString(w, `{"items":[`+imageItem("billet-a", "CREATED")+`]}`) //nolint:errcheck // as above
		}
	})

	got, err := c.ListImages(t.Context(), "billet-")
	if err != nil || len(got) != 1 || got[0].Name != "billet-a" {
		t.Errorf("listed %+v, %v; want billet-a past a page of strangers", got, err)
	}
}

// AN IMAGE'S TAGS ARE READ AS THE MODEL GIVES THEM: absent is none, and a tags field that is not
// the model's map refuses the read, as does AWS's NotFound, its own word.
func TestAnImagesTagsAreReadAsTheModelGivesThem(t *testing.T) {
	t.Parallel()

	head := `{"name":"billet-golden-1","imageArn":"` + testImageARN + `","state":"CREATED"`

	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"absent":                  {head + `}`, true},
		"null":                    {head + `,"tags":null}`, true},
		"not a map":               {head + `,"tags":["a"]}`, false},
		"a key the model refuses": {head + `,"tags":{"a#b":"c"}}`, false},
	} {
		c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, tc.body) //nolint:errcheck // as above
		})

		img, err := c.GetImage(t.Context(), testImageARN)
		if tc.ok && (err != nil || len(img.Tags) != 0) {
			t.Errorf("tags %s: %+v %v, want none", name, img, err)
		}

		if !tc.ok && !errors.Is(err, ErrBadAnswer) {
			t.Errorf("tags %s: %+v %v, want ErrBadAnswer", name, img, err)
		}
	}

	gone, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		refuse(w, http.StatusNotFound, "ResourceNotFoundException", "no such image")
	})

	if _, err := gone.GetImage(t.Context(), testImageARN); !errors.Is(err, ErrNotFound) {
		t.Errorf("an image AWS does not find: %v, want ErrNotFound", err)
	}
}

// A TOKEN HANDED AGAIN IS NO LISTING, whatever its page holds.
func TestAnImageTokenHandedAgainIsAnError(t *testing.T) {
	t.Parallel()

	page := 0

	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		page++
		_, _ = io.WriteString(w, `{"items":[`+imageItem("billet-"+fmt.Sprint(page), "CREATED")+ //nolint:errcheck // as above
			`],"nextToken":"same"}`)
	})

	if got, err := c.ListImages(t.Context(), "billet-"); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("a token handed again listed %+v, %v; want ErrBadAnswer", got, err)
	}
}

// AN IMAGE IS READ WITH ITS TAGS, held to the ARN it was asked by.
func TestAnImageIsReadWithItsTags(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != "/2025-09-09/microvm-images/arn%3Aaws%3Alambda%3Aus-west-2%3A111122223333%3Amicrovm-image%3Abillet-golden-1" {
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
