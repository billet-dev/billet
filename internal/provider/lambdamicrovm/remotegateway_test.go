package lambdamicrovm

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/provider"
)

func remoteTestKey(t *testing.T, usage x509.ExtKeyUsage) (tls.Certificate, [32]byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, browsergateway.KeyDigest(cert)
}

// remoteTestGateway is a gateway's remote control channel at addr, under cert, admitting node's key
// as "node-a", until the answered stop, answering its registry, address and admission.
func remoteTestGateway(t *testing.T, addr string, cert tls.Certificate, identity, node [32]byte) (
	*browsergateway.Registry, string, func(), *browsergateway.Admission,
) {
	t.Helper()

	l, err := tls.Listen("tcp", addr, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true})
	if err != nil {
		t.Fatal(err)
	}

	reg := browsergateway.NewRegistry()
	admission := browsergateway.NewAdmission(map[[32]byte]string{node: "node-a"}, nil)
	s := &browsergateway.ControlServer{Registry: reg, Identity: identity, Log: slog.New(slog.DiscardHandler),
		Admit: func(int) bool { return false }, Remote: admission}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = s.ServeTLS(ctx, l) //nolint:errcheck // what it serves is the test's to judge
	}()

	stop := func() {
		cancel()
		<-done
	}

	t.Cleanup(stop)

	return reg, l.Addr().String(), stop, admission
}

// THE KEEPER REGISTERS AGAIN WHAT A RESTARTED GATEWAY ON ANOTHER HOST LOST (#2200): the provider
// reaches its gateway over the remote channel as it reaches a local one, its session registered
// under the node's name, and once the gateway restarts holding nothing, the keeper registers it
// again with its list.
func TestTheKeeperRegistersAgainThroughARemoteGateway(t *testing.T) {
	t.Parallel()

	cert, identity := remoteTestKey(t, x509.ExtKeyUsageServerAuth)
	key, node := remoteTestKey(t, x509.ExtKeyUsageClientAuth)

	reg, addr, stop, _ := remoteTestGateway(t, "127.0.0.1:0", cert, identity, node)

	gw := &browsergateway.RemoteControl{Address: addr, Pin: identity,
		Key: func() (tls.Certificate, error) { return key, nil }}
	r := newRigGateway(t, gw)
	spec := browserSpec(t, "billet-ws-remote", []string{"example.com"})

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))
	if got := reg.Registered("node:node-a"); !slices.Equal(got, []browsergateway.Digest{d}) {
		t.Fatalf("the remote gateway holds %x under node:node-a, want the session", got)
	}

	// THE GATEWAY RESTARTS AT ITS ADDRESS, ITS KEY ITS OWN, HOLDING NOTHING.
	stop()

	reg, _, _, _ = remoteTestGateway(t, addr, cert, identity, node)

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := reg.Registered("node:node-a"); !slices.Equal(got, []browsergateway.Digest{d}) {
		t.Errorf("after the restart and a keep, the gateway holds %x, want the session again", got)
	}

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Errorf("destroy: %v, %v", td, err)
	}
}

// A NODE ITS GATEWAY NO LONGER ADMITS HOLDS ITS SESSIONS' TEARDOWN (#2200): it cannot have the
// gateway forget them, so it proves nothing and ends nothing, its MicroVM left running and its
// record kept; once the gateway admits it again, the same destroy settles.
func TestARemovedNodeHoldsItsTeardownUntilItIsAdmittedAgain(t *testing.T) {
	t.Parallel()

	cert, identity := remoteTestKey(t, x509.ExtKeyUsageServerAuth)
	key, node := remoteTestKey(t, x509.ExtKeyUsageClientAuth)

	reg, addr, _, admission := remoteTestGateway(t, "127.0.0.1:0", cert, identity, node)

	r := newRigGateway(t, &browsergateway.RemoteControl{Address: addr, Pin: identity,
		Key: func() (tls.Certificate, error) { return key, nil }})
	spec := browserSpec(t, "billet-ws-removed", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	admission.Replace(reg, nil, nil)

	if td, err := r.p.Destroy(t.Context(), spec.Name); !errors.Is(err, browsergateway.ErrNotAdmitted) ||
		td != provider.TeardownRequested {
		t.Errorf("a destroy by a node its gateway no longer admits: %v, %v, want held on ErrNotAdmitted", td, err)
	}

	if slices.Contains(r.order, "terminate") {
		t.Errorf("a MicroVM was ended before its gateway forgot its session: %v", r.order)
	}

	_ = mustRecord(t, r.p, spec.Name)

	admission.Replace(reg, map[[32]byte]string{node: "node-a"}, nil)

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Errorf("a destroy once admitted again: %v, %v", td, err)
	}
}

// THE KEEPER FORGETS ONLY WHAT ITS PROCESS RELEASED: a registration the gateway holds that no record
// names and this process never released is kept, since its absence proves nothing; one this process
// released and the gateway holds again (a cancelled launch's landing after its destroy's forget) is
// forgotten; and a recorded session's is kept.
func TestTheKeeperForgetsOnlyWhatItReleased(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	kept, gone := browserSpec(t, "billet-ws-kept", nil), browserSpec(t, "billet-ws-gone", nil)

	for _, spec := range []provider.Spec{kept, gone} {
		if _, err := r.launch(t, spec); err != nil {
			t.Fatal(err)
		}
	}

	t.Cleanup(func() {
		if _, err := r.p.Destroy(context.Background(), kept.Name); err != nil { //nolint:usetesting // t.Context() is cancelled before a cleanup runs
			t.Errorf("end the kept session: %v", err)
		}
	})

	keptDigest := mustDigest(t, mustRecord(t, r.p, kept.Name))
	goneDigest := mustDigest(t, mustRecord(t, r.p, gone.Name))

	if td, err := r.p.Destroy(t.Context(), gone.Name); err != nil || td != provider.TeardownStopped {
		t.Fatalf("destroy: %v, %v", td, err)
	}

	unknown := browsergateway.Digest{9}

	r.g.mu.Lock()
	r.g.held[goneDigest] = nil
	r.g.held[unknown] = nil
	r.g.mu.Unlock()

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, goneHeld := r.g.held[goneDigest]
	_, unknownHeld := r.g.held[unknown]
	_, keptHeld := r.g.held[keptDigest]
	r.g.mu.Unlock()

	if goneHeld {
		t.Error("a registration this process released, held again, was kept")
	}

	if !unknownHeld {
		t.Error("a registration this process never released was forgotten on its absence from the records")
	}

	if !keptHeld {
		t.Error("a recorded session's registration was forgotten")
	}
}

// A NODE THAT LOST ITS RECORDS FORGETS NOTHING AND STARTS OVER NONE (#2263): its keeper's pass
// cannot tell what it held, so it fails and the gateway keeps every registration; and a provider
// made anew over the lost directory is refused, never one that starts with an empty inventory.
func TestANodeThatLostItsRecordsForgetsNothing(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-lost", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { r.p.dropConns(spec.Name) })

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))

	if err := os.RemoveAll(r.p.rs.dir); err != nil {
		t.Fatal(err)
	}

	// THE DIRECTORY GONE: the keeper cannot tell what the node held.
	if err := r.p.keepOnce(t.Context()); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Fatalf("a keeper pass over a lost records directory: %v, want it to say it cannot tell", err)
	}

	if _, err := os.Stat(r.p.rs.dir); !os.IsNotExist(err) {
		t.Fatalf("the records directory is back: %v", err)
	}

	// A NEW PROVIDER OVER IT IS REFUSED, and makes nothing anew.
	if _, err := New(r.p.cfg); err == nil || !strings.Contains(err.Error(), establishedName) {
		t.Fatalf("a provider over a lost records directory: %v, want it refused naming %s", err, establishedName)
	}

	if _, err := os.Stat(r.p.rs.dir); !os.IsNotExist(err) {
		t.Fatalf("a refused provider made the records directory anew: %v", err)
	}

	r.g.mu.Lock()
	_, held := r.g.held[d]
	r.g.mu.Unlock()

	if !held {
		t.Error("a node that lost its records, or a new one over them, had the gateway forget a session")
	}
}

// A REGISTRATION LANDING WHILE A DESTROY WAITS ON ITS TERMINATE IS THE KEEPER'S TO FORGET AT ONCE: the
// destroy released it before its forget, so a keeper pass while the destroy still holds the name
// forgets it, never waiting for the record to go.
func TestARegistrationLandingDuringADestroyIsForgottenDuringIt(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-landed", []string{"example.com"})

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))

	r.l.terminating = make(chan struct{})
	r.l.release = make(chan struct{})

	var released sync.Once

	release := func() { released.Do(func() { close(r.l.release) }) }

	// ONE RESULT, AND THE CHANNEL CLOSED AFTER IT, so every reader past the first sees it ended.
	done := make(chan error, 1)

	go func() {
		_, err := r.p.Destroy(t.Context(), spec.Name)
		done <- err
		close(done)
	}()

	t.Cleanup(func() {
		release()

		for range done {
		}
	})

	select {
	case <-r.l.terminating:
	case err := <-done:
		t.Fatalf("the destroy ended before its terminate: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the destroy did not reach its terminate within 10 s")
	}

	r.g.mu.Lock()
	_, forgotten := r.g.held[d]
	r.g.held[d] = []string{"example.com"}
	r.g.mu.Unlock()

	if forgotten {
		t.Fatal("the destroy had not forgotten its session before its terminate")
	}

	// THE DESTROY HOLDS THE NAME, waiting on its terminate.
	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, held := r.g.held[d]
	r.g.mu.Unlock()

	if held {
		t.Error("a registration that landed while the destroy waited on its terminate is still held")
	}

	release()

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if _, found, err := r.p.rs.get(spec.Name); err != nil || found {
		t.Errorf("after the destroy its record: %v, %v, want gone", found, err)
	}
}

// A RUN RECORD IS ONE DOCUMENT AND NOTHING AFTER IT: a record followed by a stray closing delimiter is
// refused, never read as the record.
func TestARunRecordIsOneDocument(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-doc", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { r.p.dropConns(spec.Name) })

	path := r.p.rs.path(spec.Name)

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, append(body, '}'), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := r.p.rs.get(spec.Name); err == nil {
		t.Error("a run record with a stray closing delimiter after it was read")
	}
}

// A RELEASING RECORD IS EVIDENCE ACROSS A RESTART: a node that restarted mid-release released nothing
// in its new process, yet its record says the session is being released, so the keeper forgets the
// registration the gateway still holds for it.
func TestAReleasingRecordIsEvidenceAcrossARestart(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-mid", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { r.p.dropConns(spec.Name) })

	rec := mustRecord(t, r.p, spec.Name)
	d := mustDigest(t, rec)
	rec.Releasing = true

	if err := r.p.rs.put(rec); err != nil {
		t.Fatal(err)
	}

	again, err := New(r.p.cfg)
	if err != nil {
		t.Fatal(err)
	}

	if err := again.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, held := r.g.held[d]
	r.g.mu.Unlock()

	if held {
		t.Error("a releasing record's registration was kept by a node that restarted mid-release")
	}
}

// A RELEASED SESSION'S WINDOW OUTLASTS A PASS THAT SAW NOTHING, AND ENDS: a keeper pass that finds the
// gateway not holding a released session keeps its evidence, so a cancelled launch's registration
// landing after that pass is still forgotten; past releasedFor, by the provider's own clock, the
// evidence goes.
func TestAReleasedSessionsWindowOutlastsAPassAndEnds(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	var now atomic.Int64

	now.Store(time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC).UnixNano())
	r.p.cfg.Now = func() time.Time { return time.Unix(0, now.Load()) }

	spec := browserSpec(t, "billet-ws-window", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Fatalf("destroy: %v, %v", td, err)
	}

	released := func() bool {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()

		_, ok := r.p.released[d]

		return ok
	}

	// A PASS THAT SAW NOTHING HELD keeps the evidence.
	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if !released() {
		t.Fatal("a pass that found the released session not held dropped its evidence")
	}

	r.g.mu.Lock()
	r.g.held[d] = nil
	r.g.mu.Unlock()

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, held := r.g.held[d]
	r.g.mu.Unlock()

	if held {
		t.Error("a registration landing after a pass that saw nothing was kept")
	}

	// PAST ITS WINDOW, the evidence goes.
	now.Add(int64(releasedFor + time.Minute))

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if released() {
		t.Error("a released session's evidence outlived its window")
	}
}

// A RUN RECORD WITH THE LARGEST LIST OF HOSTS IS ONE BILLET WRITES AND READS BACK, releasing among it:
// its bound holds every list an application may name.
func TestARunRecordWithTheLargestListIsReadBack(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-large", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { r.p.dropConns(spec.Name) })

	rec := mustRecord(t, r.p, spec.Name)

	label := strings.Repeat("a", 61)
	for i := range 64 {
		// FOUR LABELS AND A SUFFIX, 253 BYTES, each name its own.
		rec.Hosts = append(rec.Hosts, fmt.Sprintf("%s.%s.%s.%s.x%02d", label, label, label, strings.Repeat("b", 63), i))
	}

	if len(rec.Hosts[0]) != 253 {
		t.Fatalf("a host of %d bytes, want 253", len(rec.Hosts[0]))
	}

	rec.Registered, rec.Releasing = true, true

	if err := r.p.rs.put(rec); err != nil {
		t.Fatalf("put the largest record: %v", err)
	}

	got, found, err := r.p.rs.get(spec.Name)
	if err != nil || !found {
		t.Fatalf("the largest record read back: %v, %v", found, err)
	}

	// THE WHOLE RECORD, compared by its encoding and never printed, since it holds the session's secrets.
	want, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}

	if body, err := json.Marshal(got); err != nil || !bytes.Equal(body, want) {
		t.Errorf("the largest record read back is not the record written (%d hosts)", len(got.Hosts))
	}

	// PAST ITS BOUND, never written, and the record before it stays.
	large := *got
	large.Hosts = slices.Repeat(rec.Hosts, maxRecord/len(want)+2)

	if err := r.p.rs.put(&large); err == nil || !strings.Contains(err.Error(), "past its bound") {
		t.Errorf("a run record past its bound: %v, want refused for its bound", err)
	}

	again, found, err := r.p.rs.get(spec.Name)
	if err != nil || !found {
		t.Fatalf("the record before a refused write: %v, %v", found, err)
	}

	if !bytes.Equal(mustJSON(t, again), want) {
		t.Error("the record before a refused write changed")
	}
}
