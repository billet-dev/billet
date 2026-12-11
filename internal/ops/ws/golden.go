package ws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"

	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/workspace"
)

// `billet ws golden request|requests|cancel` (#1588): a person asks for the first golden of a
// repository they may write that has none of its own; an operator approves it by building it, or
// the deployment's pre-approval builds it as it is asked.

const goldenUsage = "billet ws golden request <owner/name> [--note TEXT] | requests | cancel <request>"

// goldenCmd is `billet ws golden`.
func goldenCmd(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: " + goldenUsage)
	}

	switch args[0] {
	case "request":
		return requestGolden(ctx, env, args[1:])
	case "requests":
		return listGoldenRequests(ctx, env, args[1:])
	case "cancel":
		return cancelGoldenRequest(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown ws golden command %q; usage: %s", args[0], goldenUsage)
}

// requestGolden is `billet ws golden request`.
func requestGolden(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws golden request", env.Stdout)
	c := addCommon(fs)
	note := fs.String("note", "", "your words to the operator who decides it, at most 512 bytes")

	repository, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	if owner, name, ok := strings.Cut(repository, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return errors.New("usage: " + goldenUsage + ": the repository is owner/name")
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var got apiwire.GoldenRequestResponse
	if err := cl.do(ctx, http.MethodPost, "/api/v1/golden-requests",
		apiwire.GoldenRequestBody{Repository: repository, Note: *note}, &got); err != nil {
		return err
	}

	if !strings.EqualFold(got.Repository, repository) || workspace.CheckID(got.ID) != nil {
		return fmt.Errorf("the control plane's answer names request %q of %q, not this one; whether it was "+
			"recorded is not known", got.ID, got.Repository)
	}

	if *c.asJSON {
		return printJSON(env.Stdout, got)
	}

	if got.Pending {
		_, _ = fmt.Fprintf(env.Stdout, "A golden of %s is asked for already: request %s, %s since %s. Its operator "+
			"decides it; nothing more was recorded.\n", repository, got.ID, plainWord(got.State), plainWord(got.RequestedAt))

		return nil
	}

	_, _ = fmt.Fprintf(env.Stdout, "Asked for a golden of %s: request %s. An operator approves it by building it, "+
		"or the deployment builds it now where it pre-approves the repository; `billet ws golden requests` says "+
		"what became of it.\n", repository, got.ID)

	return nil
}

// listGoldenRequests is `billet ws golden requests`.
func listGoldenRequests(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws golden requests", env.Stdout)
	c := addCommon(fs)

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var list apiwire.GoldenRequestList
	if err := cl.do(ctx, http.MethodGet, "/api/v1/golden-requests", nil, &list); err != nil {
		return err
	}

	if *c.asJSON {
		return printJSON(env.Stdout, list)
	}

	return printGoldenRequests(env.Stdout, list.Requests)
}

// printGoldenRequests prints a person's requests, every word the control plane or the requester
// wrote printed plainly or quoted.
func printGoldenRequests(out io.Writer, requests []apiwire.GoldenRequest) error {
	if len(requests) == 0 {
		_, _ = fmt.Fprintln(out, "No golden requests.")

		return nil
	}

	w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	_, _ = fmt.Fprintln(w, "REQUEST\tREPOSITORY\tSTATE\tASKED\tGOLDEN\tDETAIL\tNOTE")

	for i := range requests {
		r := &requests[i]

		golden := r.Golden
		if golden == "" {
			golden = "-"
		}

		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", plainWord(r.ID), quotedUnlessPlain(r.Repository),
			plainWord(r.State), plainWord(r.RequestedAt), plainWord(golden), quoteOrDash(r.Detail),
			quoteOrDash(r.Note))
	}

	return w.Flush()
}

// cancelGoldenRequest is `billet ws golden cancel`.
func cancelGoldenRequest(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws golden cancel", env.Stdout)
	c := addCommon(fs)

	id, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	if workspace.CheckID(id) != nil {
		return errors.New("usage: " + goldenUsage + ": a request is named by its id, 32 lowercase hexadecimal " +
			"digits (`billet ws golden requests` prints it)")
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var got apiwire.GoldenRequest
	if err := cl.do(ctx, http.MethodDelete, "/api/v1/golden-requests/"+id, nil, &got); err != nil {
		return err
	}

	if got.ID != id || got.State != string(workspace.GoldenRequestCancelled) {
		return fmt.Errorf("the control plane's answer names request %q, %s, not this withdrawal; whether it was "+
			"withdrawn is not known", got.ID, plainWord(got.State))
	}

	if *c.asJSON {
		return printJSON(env.Stdout, got)
	}

	_, _ = fmt.Fprintf(env.Stdout, "Withdrew request %s for a golden of %s.\n", id, quotedUnlessPlain(got.Repository))

	return nil
}

// quotedUnlessPlain is a repository's name as written, or quoted when it holds anything but
// a name's letters.
func quotedUnlessPlain(s string) string {
	if s != "" && strings.Trim(s, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_./") == "" {
		return s
	}

	return fmt.Sprintf("%q", s)
}

// quoteOrDash is free text quoted, or a dash for none.
func quoteOrDash(s string) string {
	if s == "" {
		return "-"
	}

	return fmt.Sprintf("%q", s)
}

// describeGoldenRequest is what a show says of its repository's request for a first golden.
func describeGoldenRequest(repository string, r apiwire.RepositoryGoldenRequest) string {
	if r.ID == "" {
		return fmt.Sprintf("none asked for %s; ask with `billet ws golden request %s`", repository, repository)
	}

	words := fmt.Sprintf("request %s, %s since %s", plainWord(r.ID), plainWord(r.State), plainWord(r.RequestedAt))
	if r.Requestable {
		words += fmt.Sprintf("; ask again with `billet ws golden request %s`", repository)
	}

	return words
}
