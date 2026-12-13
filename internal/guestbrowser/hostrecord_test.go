package guestbrowser

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A RECORD KEEPS A REQUEST'S HOSTNAME AND NOTHING ELSE OF IT (#1587): lower-cased, without
// its port, path, query or fragment; an address, a single label or a name that is not one is
// counted and never kept; a scheme that reaches no network is not a request; and a host is
// answered once any request to it was.
func TestARecordKeepsAHostnameAndNothingElse(t *testing.T) {
	t.Parallel()

	r := newHostRecorder()

	for id, u := range map[string]string{
		"1": "https://WWW.Example.com:8443/path/secret?token=abc#frag",
		"2": "https://www.example.com/other",
		"3": "wss://live.example.org./socket",
		"4": "https://10.0.0.1/admin",
		"5": "http://[2001:db8::1]/",
		"6": "http://localhost:3000/",
		"7": "data:text/plain,hello",
		"8": "blob:https://www.example.com/uuid",
		"9": "https://bad_label.example.com/",
	} {
		r.request(id, u)
	}

	r.answered("2")
	r.finished("2")
	r.answered("3")
	r.answered("4")

	got := r.snapshot()

	want := []RecordedHost{
		{Host: "live.example.org", Requests: 1, Answered: true},
		{Host: "www.example.com", Requests: 2, Answered: true},
	}
	if !slices.Equal(got.Hosts, want) {
		t.Fatalf("the record kept %+v; want %+v", got.Hosts, want)
	}

	// THE ADDRESS, THE IPv6 LITERAL, THE SINGLE LABEL AND THE BAD LABEL ARE COUNTED; THE
	// DATA AND BLOB URLS ARE NOT REQUESTS.
	if got.NotHostnames != 4 || got.Dropped != 0 {
		t.Fatalf("counted %d requests naming no hostname and %d dropped; want 4 and 0", got.NotHostnames,
			got.Dropped)
	}

	for _, h := range got.Hosts {
		for _, never := range []string{"path", "secret", "token", "8443", "frag", "socket"} {
			if strings.Contains(h.Host, never) {
				t.Errorf("a kept host carries %q: %q", never, h.Host)
			}
		}
	}
}

// A RECORD IS BOUNDED: hosts past MaxRecordedHosts are counted, a request to one already
// kept still counts, and a host none of whose requests was answered is said unanswered.
func TestARecordIsBounded(t *testing.T) {
	t.Parallel()

	r := newHostRecorder()
	for i := range MaxRecordedHosts + 5 {
		r.request(fmt.Sprint(i), fmt.Sprintf("https://h%03d.example.com/", i))
	}

	r.request("again", "https://h000.example.com/")

	got := r.snapshot()
	if len(got.Hosts) != MaxRecordedHosts || got.Dropped != 5 {
		t.Fatalf("kept %d hosts and dropped %d; want %d and 5", len(got.Hosts), got.Dropped, MaxRecordedHosts)
	}

	if got.Hosts[0].Host != "h000.example.com" || got.Hosts[0].Requests != 2 || got.Hosts[0].Answered {
		t.Fatalf("the first host is %+v; want two requests, unanswered", got.Hosts[0])
	}
}
