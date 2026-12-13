package guestbrowser

import (
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
)

// A SESSION'S HOSTS, RECORDED FOR AN OPERATOR WRITING ITS ALLOWED HOSTS (#1587): on a
// session its application's operator asked to record, the engine reads the network events of
// every page and worker it attaches and keeps the host each request named, nothing else of
// it: no path, query, port, fragment, header, cookie or body, and nothing a page wrote. What
// is kept is the guest's word, read by the operator, and decides nothing; the plane holds
// every host to the allowed-hosts grammar before it keeps one.

// MaxRecordedHosts is how many hosts a session's record keeps; any more are counted.
const MaxRecordedHosts = 256

// maxHostLen is the longest name DNS carries.
const maxHostLen = 253

// RecordedHost is one host a session's requests named: how many asked it, and whether any
// was answered (a response, as against a request refused or failed before one).
type RecordedHost struct {
	Host     string `json:"host"`
	Requests int    `json:"requests"`
	Answered bool   `json:"answered,omitempty"`
}

// RecordedHosts is a session's record: its hosts, sorted; how many requests named no
// hostname (an address, a single label, a name too long or not one), never their text; and
// how many hosts were past MaxRecordedHosts.
type RecordedHosts struct {
	Hosts        []RecordedHost `json:"hosts"`
	NotHostnames int            `json:"not_hostnames,omitempty"`
	Dropped      int            `json:"dropped,omitempty"`
}

// hostRecorder keeps a recording session's hosts as its network events arrive. Safe for one
// writer and concurrent snapshots.
type hostRecorder struct {
	mu sync.Mutex
	// requests are the hosts the requests in flight named, by request id, so a response
	// or a failure is put to the host its request named. A request whose host was not
	// kept is not here.
	requests map[string]string
	hosts    map[string]*RecordedHost
	notHosts int
	dropped  int
}

func newHostRecorder() *hostRecorder {
	return &hostRecorder{requests: map[string]string{}, hosts: map[string]*RecordedHost{}}
}

// maxInFlight bounds the requests a recorder remembers awaiting an answer; past it the
// oldest are forgotten, which only leaves a host unanswered.
const maxInFlight = 4096

// request records a request a page or worker named: its id, unique within its target's
// session, and its URL, of which only the host is read.
func (r *hostRecorder) request(id, rawURL string) {
	host, ok := hostOf(rawURL)

	r.mu.Lock()
	defer r.mu.Unlock()

	switch {
	case host == "" && !ok:
		// A SCHEME WITH NO NETWORK (data:, blob:, about:): no request left the guest.
		return
	case !ok:
		r.notHosts++

		return
	}

	h := r.hosts[host]
	if h == nil {
		if len(r.hosts) >= MaxRecordedHosts {
			r.dropped++

			return
		}

		h = &RecordedHost{Host: host}
		r.hosts[host] = h
	}

	h.Requests++

	if len(r.requests) >= maxInFlight {
		clear(r.requests)
	}

	r.requests[id] = host
}

// answered records that request id was answered, and finished forgets one that ended
// either way.
func (r *hostRecorder) answered(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if host, ok := r.requests[id]; ok {
		r.hosts[host].Answered = true
	}
}

func (r *hostRecorder) finished(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.requests, id)
}

// snapshot is the record as it stands.
func (r *hostRecorder) snapshot() RecordedHosts {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := RecordedHosts{Hosts: make([]RecordedHost, 0, len(r.hosts)), NotHostnames: r.notHosts, Dropped: r.dropped}
	for _, h := range r.hosts {
		out.Hosts = append(out.Hosts, *h)
	}

	slices.SortFunc(out.Hosts, func(a, b RecordedHost) int { return strings.Compare(a.Host, b.Host) })

	return out
}

// checkRecorded holds a record from the guest to its own bounds before the node answers it:
// at most MaxRecordedHosts hosts, sorted and each once, each a hostname hostOf would keep, each
// asked at least once, and its counts not negative.
func checkRecorded(r RecordedHosts) error {
	if len(r.Hosts) > MaxRecordedHosts || r.NotHostnames < 0 || r.Dropped < 0 {
		return ErrUnknown
	}

	for i, h := range r.Hosts {
		if kept, ok := hostOf("https://" + h.Host + "/"); !ok || kept != h.Host || h.Requests < 1 ||
			(i > 0 && r.Hosts[i-1].Host >= h.Host) {
			return ErrUnknown
		}
	}

	return nil
}

// hostOf is the hostname a request's URL names, lower-cased and without its port or a
// trailing dot, with ok true; an empty host with ok false for a URL whose scheme reaches no
// network; and ok false with a host for one that names something that is no hostname: an
// address, a single label, a name too long, or a URL that does not parse.
func hostOf(rawURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "-", false
	}

	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ws", "wss":
	default:
		return "", false
	}

	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")

	switch {
	case host == "", len(host) > maxHostLen, !strings.Contains(host, "."), net.ParseIP(host) != nil:
		return "-", false
	}

	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return "-", false
		}
	}

	return host, true
}
