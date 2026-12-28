// Command mkchannelstatement writes one signed-channel pointer.
//
// A GO PROGRAM FOR THE REASON mkreleasemanifest IS ONE: the statement's schema is
// a contract between the publisher and every deployment that reads it, and a
// document assembled by jq is a second implementation of that schema. Here the
// writer imports the reader's own type and puts its output through the reader's
// own validation, so a publisher cannot emit a pointer its own fleet refuses —
// which is otherwise discovered when every deployment stops updating.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/billet-dev/billet/internal/releasesource"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "mkchannelstatement: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	channel := flag.String("channel", releasesource.ChannelStable, "the channel to write")
	tag := flag.String("tag", "", "the immutable release this channel names")
	manifest := flag.String("manifest", "", "that release's manifest, as published")
	after := flag.String("after", "", "the statement this one replaces, empty for a channel's first")
	out := flag.String("out", "", "where to write the statement")

	flag.Parse()

	if *tag == "" || *manifest == "" || *out == "" {
		return fmt.Errorf("--tag, --manifest and --out are required")
	}

	// THE BYTES THE STATEMENT NAMES ARE THE ONES READ HERE, as a deployment reads them: a
	// channel naming a manifest no deployment takes stops every one of them updating.
	published, err := os.ReadFile(*manifest)
	if err != nil {
		return fmt.Errorf("read the manifest: %w", err)
	}

	named, err := releasesource.ParseManifest(published)
	if err != nil {
		return err
	}

	if named.Version != *tag {
		return fmt.Errorf("the manifest published under %s says it is %s", *tag, named.Version)
	}

	sum := sha256.Sum256(published)

	// THE VALIDITY WINDOW IS THE PACKAGE'S, not a flag. An expiry a publisher can
	// choose is an expiry a publisher can set to a century, and a pointer with no
	// bounded lifetime cannot be told from a replay.
	at, err := dated(*after, time.Now())
	if err != nil {
		return err
	}

	statement, err := releasesource.NewChannelStatement(*channel, *tag, hex.EncodeToString(sum[:]), at)
	if err != nil {
		return err
	}

	body, err := statement.Marshal()
	if err != nil {
		return err
	}

	if err := os.WriteFile(*out, body, 0o600); err != nil { //nolint:gosec // --out is where the publisher asked for the statement
		return fmt.Errorf("write %s: %w", *out, err)
	}

	fmt.Printf("wrote %s: %s -> %s, valid until %s\n", *out, statement.Channel,
		statement.Tag, statement.ExpiresAt.Format(time.RFC3339))

	return nil
}

// dated is when the statement that replaces the one in after is published: now, and later
// than that one whatever this machine's clock says. ONLY THAT ORDER
// TELLS A WITHDRAWAL FROM AN OLD COPY, so one dated before the release it withdraws could
// be taken for one, and a release dated before a withdrawal could be read as one (#2619). No further
// past the clock than a deployment takes a statement.
func dated(after string, now time.Time) (time.Time, error) {
	if after == "" {
		return now, nil
	}

	body, err := os.ReadFile(after)
	if err != nil {
		return time.Time{}, fmt.Errorf("read the statement this one replaces: %w", err)
	}

	var last releasesource.ChannelStatement
	if err := json.Unmarshal(body, &last); err != nil {
		return time.Time{}, fmt.Errorf("read the statement this one replaces: %w", err)
	}

	if last.PublishedAt.IsZero() {
		return time.Time{}, errors.New("the statement this one replaces does not say when it was published")
	}

	if now.After(last.PublishedAt) {
		return now, nil
	}

	at := last.PublishedAt.Add(time.Second)
	if at.Sub(now) > releasesource.ChannelClockSkew {
		return time.Time{}, fmt.Errorf("the statement this one replaces is dated %s, too far past this machine's clock (%s)",
			last.PublishedAt.Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}

	return at, nil
}
