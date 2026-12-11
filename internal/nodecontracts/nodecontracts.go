// Package nodecontracts is the document a split deployment's image reap is proved from
// (#1710): what the controller's ledger says of every host's guest contract, written where the
// ledger opens (`billet nodes contracts --json`) and read where the image pool is
// (`billet images reap --proof`). A leaf of the standard library.
//
// NOT SIGNED, ON PURPOSE: the reap already removes generations on the operator's word, given on
// the same host with the same rights, so whoever could put a forged proof where it is read could
// give the word instead. A proof is held to its format, its deployment and its age, and nothing
// short of all three is a proof: it is could-not-tell, which needs the word.
package nodecontracts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	// Format names a document of this shape; any other is refused.
	Format = "billet-node-contracts/1"
	// MaxAge is how old a proof may be: a node can register below the reap's contract after
	// the ledger was read, and the proof does not see it, so it stands only for the minutes it
	// takes to carry it to the image pool's host.
	MaxAge = 5 * time.Minute
	// MaxAhead is how far past now a proof may be dated, for two hosts' clocks.
	MaxAhead = 2 * time.Minute
	// MaxBytes bounds a document read.
	MaxBytes = 1 << 20
)

// Node is one host as the ledger records it: the fields a reap judges.
type Node struct {
	Name           string `json:"name"`
	Provider       string `json:"provider"`
	Contract       string `json:"contract,omitempty"`
	Live           bool   `json:"live"`
	Decommissioned bool   `json:"decommissioned"`
	Released       bool   `json:"released"`
}

// Document is a proof of what every host of a deployment said its guest contract was.
type Document struct {
	Format     string `json:"format"`
	Deployment string `json:"deployment"`
	// Epoch is the controller claim's epoch the ledger was read at, by the controller that
	// held it, proved running on the host that wrote this.
	Epoch int64     `json:"epoch"`
	Read  time.Time `json:"read"`
	Nodes []Node    `json:"nodes"`
}

// ErrNotAProof is a document that cannot stand for the ledger: unreadable, of another format,
// of another deployment, or too old or too new.
var ErrNotAProof = errors.New("not a proof of this deployment's nodes")

// Write writes doc as one JSON value.
func Write(w io.Writer, doc Document) error {
	doc.Format, doc.Read = Format, doc.Read.UTC()
	if doc.Nodes == nil {
		doc.Nodes = []Node{}
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	return enc.Encode(doc)
}

// Read reads a proof from r and holds it to deployment and to now: one JSON value of Format,
// nothing after it and no field it does not know, at most MaxBytes, of deployment, read within
// MaxAge before now and no more than MaxAhead after it. Every refusal wraps ErrNotAProof.
func Read(r io.Reader, deployment string, now time.Time) (Document, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxBytes+1))
	if err != nil {
		return Document{}, fmt.Errorf("%w: %w", ErrNotAProof, err)
	}

	if len(raw) > MaxBytes {
		return Document{}, fmt.Errorf("%w: larger than %d bytes", ErrNotAProof, MaxBytes)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var doc Document
	if err := dec.Decode(&doc); err != nil {
		return Document{}, fmt.Errorf("%w: %w", ErrNotAProof, err)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Document{}, fmt.Errorf("%w: something follows the document", ErrNotAProof)
	}

	switch {
	case doc.Format != Format:
		return Document{}, fmt.Errorf("%w: its format is %q, not %q", ErrNotAProof, doc.Format, Format)
	case deployment == "" || doc.Deployment != deployment:
		return Document{}, fmt.Errorf("%w: it is of deployment %q, and this host is of %q", ErrNotAProof,
			doc.Deployment, deployment)
	case doc.Read.IsZero():
		return Document{}, fmt.Errorf("%w: it says no time it was read", ErrNotAProof)
	case doc.Epoch <= 0:
		return Document{}, fmt.Errorf("%w: it names no controller claim it was read under", ErrNotAProof)
	case now.Sub(doc.Read) > MaxAge:
		return Document{}, fmt.Errorf("%w: it was read %s ago, past the %s a proof stands for; write it again",
			ErrNotAProof, now.Sub(doc.Read).Round(time.Second), MaxAge)
	case doc.Read.Sub(now) > MaxAhead:
		return Document{}, fmt.Errorf("%w: it is dated %s ahead of this host's clock", ErrNotAProof,
			doc.Read.Sub(now).Round(time.Second))
	}

	for _, n := range doc.Nodes {
		if n.Name == "" || n.Provider == "" {
			return Document{}, fmt.Errorf("%w: a node is named without its name or its backend", ErrNotAProof)
		}
	}

	return doc, nil
}
