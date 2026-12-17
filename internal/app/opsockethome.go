package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// AN EFS HOME'S EMPTYING, ASKED OF A NODE THROUGH THIS HOST'S CONTROL PLANE (#1465). Its operator's
// command (`billet workspaces homes remove`) carries a removal out itself, and only a node in the file
// system's network reaches the home, which only the running control plane can ask: so the command
// hands the control plane the home it minted, over the operator socket, whose peer rule (root or the
// control plane's own user, by the kernel's word) holds this route as it holds every other. The control
// plane relays it only for the open removal the ask names, through that removal's own access point, for
// the run that holds it, inside the window that run recorded, and on its own homes' file system, to one
// node whose current process lately proved it reaches that file system, after the one last asked; waits
// for its answer, and says which node it asked. It decides nothing and keeps nothing: one ask, one
// answer.

// operatorHomeEmptyPath is the route an emptying is asked on.
const operatorHomeEmptyPath = "/v1/homes/empty"

// homeEmptyAnswer is how long past an emptying's window the control plane waits for its node's answer:
// the node's command loop's reach.
const homeEmptyAnswer = 15 * time.Second

// homeEmptySkew is how far past homeEmptyWindow from now an emptying's end may be asked, for the
// command's clock and this one, on one host.
const homeEmptySkew = 5 * time.Second

// HomeEmptyAsk is what a command hands the control plane to have a home emptied: the home, minted for
// one removal and its run, the instant its node must have ended by, the file system the node must
// lately have proved it reaches, and the node last asked, which is asked after every other.
type HomeEmptyAsk struct {
	Removal    string                  `json:"removal"`
	Run        string                  `json:"run"`
	FileSystem string                  `json:"file_system"`
	Home       nodeapi.EFSHomeDelivery `json:"home"`
	NotAfter   time.Time               `json:"not_after"`
	After      string                  `json:"after,omitempty"`
}

// HomeEmptyReply is what the control plane says of an emptying it asked: the node it asked, always,
// and that node's answer, that it took nothing (the plane delivered nothing), or what could not be told
// of it.
type HomeEmptyReply struct {
	Node       string                     `json:"node"`
	Answer     *nodeapi.HomeEmptiedAnswer `json:"answer,omitempty"`
	NotTaken   bool                       `json:"not_taken,omitempty"`
	Unanswered string                     `json:"unanswered,omitempty"`
}

// check refuses a reply that does not say exactly one thing of the node it names.
func (r HomeEmptyReply) check() error {
	said := 0

	for _, b := range []bool{r.Answer != nil, r.NotTaken, r.Unanswered != ""} {
		if b {
			said++
		}
	}

	switch {
	case r.Node == "":
		return errors.New("the control plane's answer to an emptying names no node")
	case said != 1:
		return fmt.Errorf("the control plane's answer of node %s says %d things of it, not one", r.Node, said)
	case r.Answer != nil:
		if err := r.Answer.Check(); err != nil {
			return fmt.Errorf("node %s: %w", r.Node, err)
		}
	}

	return nil
}

// operatorHomesLedger is what the socket reads of the ledger for an emptying: the removal it is for,
// and the nodes and their probes to choose one by.
type operatorHomesLedger interface {
	HomeRemoval(ctx context.Context, id string) (alloc.HomeRemoval, bool, error)
	WorkspaceNodes(ctx context.Context) ([]alloc.WorkspaceNode, error)
	EFSHomeProbes(ctx context.Context) ([]alloc.EFSHomeProbe, error)
}

// operatorHomes is the socket's EFS homes: the ledger it reads, and the file system the control
// plane's homes are on.
type operatorHomes struct {
	ledger     operatorHomesLedger
	fileSystem string
	// place is where those homes are, as a removal records the place it was admitted at.
	place string
}

// emptyHome relays one emptying to one node and answers what became of it. An ask that does not read,
// or that names something the ledger does not hold, is refused (400, 409) and a node that could not be
// chosen is 503, each with no node asked; a node asked is 200.
func (s *operatorServer) emptyHome(w http.ResponseWriter, r *http.Request) {
	if s.homes == nil {
		http.Error(w, "this control plane's homes are not EFS", http.StatusServiceUnavailable)

		return
	}

	ask, err := decodeOne[HomeEmptyAsk](http.MaxBytesReader(w, r.Body, operatorReadLimit))
	if err != nil {
		http.Error(w, "not an emptying", http.StatusBadRequest)

		return
	}

	if err := s.admitEmptying(r.Context(), ask); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)

		return
	}

	// AN ANSWER WAITED FOR NO LONGER THAN THE EMPTYING'S WINDOW AND THE NODE'S REACH, inside the step's
	// window the run recorded.
	ctx, cancel := context.WithTimeout(r.Context(), ask.NotAfter.Add(homeEmptyAnswer).Sub(s.now()))
	defer cancel()

	target, err := s.emptyingNode(ctx, ask.FileSystem, ask.After, s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

		return
	}

	if !ask.NotAfter.After(s.now()) {
		http.Error(w, "the emptying's window ended while a node was chosen", http.StatusServiceUnavailable)

		return
	}

	reply := HomeEmptyReply{Node: target.Node}

	res, took, err := s.plane.WorkspaceCommand(ctx, target.Node, nodeapi.CommandHomeEmpty, nodeapi.WorkspaceCommand{
		HomeEmpty: &nodeapi.HomeEmpty{EFS: &ask.Home, NotAfter: ask.NotAfter}},
		nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation, MinWire: nodeapi.VersionHomeEmpty})

	switch {
	case err != nil:
		reply.Unanswered = fmt.Sprintf("node %s did not answer its emptying, which may have run until %s: %v",
			target.Node, ask.NotAfter.UTC().Format(time.RFC3339), err)
	case res.Workspace != nil && res.Workspace.NotAttempted && !res.OK && res.Workspace.HomeEmptied == nil &&
		took == "":
		// ONLY A RESULT THAT SAYS NOTHING ELSE, of no process that took it, is nothing taken; anything
		// contradictory is could-not-tell.
		reply.NotTaken = true
	case res.Workspace != nil && res.Workspace.NotAttempted:
		reply.Unanswered = fmt.Sprintf("node %s's result says both that nothing was delivered and more, so what "+
			"became of the home cannot be told", target.Node)
	case !res.OK || res.Workspace == nil || res.Workspace.HomeEmptied == nil:
		// THE NODE'S WORDS ARE NOT QUOTED: its own log says why.
		reply.Unanswered = fmt.Sprintf("node %s could not tell what became of the home; its own log says why",
			target.Node)
	default:
		answer := *res.Workspace.HomeEmptied
		if err := answer.Check(); err != nil {
			reply.Unanswered = fmt.Sprintf("node %s: %v", target.Node, err)
		} else {
			reply.Answer = &answer
		}
	}

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(reply); err != nil {
		s.log.Warn("could not answer an emptying on the operator socket", "error", err)
	}
}

// admitEmptying is nil only for an ask the control plane may relay: a whole emptying of its own homes'
// file system, ending within one emptying's window from now, for the open EFS removal it names, through
// that removal's own access point, for the run that holds it, inside the window that run recorded.
func (s *operatorServer) admitEmptying(ctx context.Context, ask HomeEmptyAsk) error {
	now := s.now()

	if err := (nodeapi.HomeEmpty{EFS: &ask.Home, NotAfter: ask.NotAfter}).Check(); err != nil {
		return err
	}

	switch {
	case ask.Removal == "" || ask.Run == "":
		return errors.New("an emptying names its removal and its run")
	case ask.FileSystem != s.homes.fileSystem || ask.Home.FileSystem != s.homes.fileSystem:
		return fmt.Errorf("an emptying names file system %q and a home on %q, and this control plane's homes are "+
			"on %s", ask.FileSystem, ask.Home.FileSystem, s.homes.fileSystem)
	case config.EFSHomesPlace(ask.Home.Region, ask.Home.FileSystem) != s.homes.place:
		return fmt.Errorf("an emptying names a home at %s, and this control plane's homes are at %s",
			config.EFSHomesPlace(ask.Home.Region, ask.Home.FileSystem), s.homes.place)
	case !ask.NotAfter.After(now) || ask.NotAfter.After(now.Add(homeEmptyWindow+homeEmptySkew)):
		return fmt.Errorf("an emptying ends after now and within %s", homeEmptyWindow)
	}

	r, found, err := s.homes.ledger.HomeRemoval(ctx, ask.Removal)

	switch {
	case err != nil:
		return fmt.Errorf("removal %s could not be read: %w", ask.Removal, err)
	case !found || !r.Open || r.Backend != config.HomesEFS:
		return fmt.Errorf("removal %s is not an open EFS removal", ask.Removal)
	case r.Place != s.homes.place:
		return fmt.Errorf("removal %s was admitted at %s, and this control plane's homes are at %s", ask.Removal,
			r.Place, s.homes.place)
	case r.Target != ask.Home.AccessPoint:
		return fmt.Errorf("removal %s is bound to access point %s, not %s", ask.Removal, r.Target,
			ask.Home.AccessPoint)
	case r.Run != ask.Run:
		return fmt.Errorf("removal %s is held by another run", ask.Removal)
	}

	// THE WINDOW AS THE LEDGER WRITES IT, its record held to the same rule every decision of it is.
	until, err := r.Window()

	switch {
	case err != nil:
		return err
	case !until.After(now) || !ask.NotAfter.Add(homeEmptyAnswer).Before(until):
		// THE WHOLE DISPATCH, ITS ANSWER WAITED FOR, INSIDE THE RUN'S WINDOW.
		return fmt.Errorf("removal %s's window ends at %s, which the emptying and its answer do not end inside",
			ask.Removal, r.AttemptedUntil)
	}

	return nil
}

// emptyingNode is the node an emptying goes to: one that attaches EFS homes at the emptying's wire,
// whose registered process is the one whose answer to the probe of fileSystem the ledger lists, and
// which that answer judges reached (JudgeEFSTunnel, as billet check and the gauge judge it); the first
// after after, in name order, round all of them, so a node that answers is reached however many before
// it keep failing.
func (s *operatorServer) emptyingNode(ctx context.Context, fileSystem, after string, now time.Time,
) (nodeplane.WorkspaceTarget, error) {
	nodes, err := s.homes.ledger.WorkspaceNodes(ctx)
	if err != nil {
		return nodeplane.WorkspaceTarget{}, err
	}

	probes, err := s.homes.ledger.EFSHomeProbes(ctx)
	if err != nil {
		return nodeplane.WorkspaceTarget{}, err
	}

	byNode := map[string]alloc.EFSHomeProbe{}
	for i := range probes {
		byNode[probes[i].Node] = probes[i]
	}

	var candidates []nodeplane.WorkspaceTarget

	for i := range nodes {
		t, ok := s.plane.WorkspaceTargetOf(nodes[i].Name)
		if !ok || t.Wire < nodeapi.VersionHomeEmpty || !t.ServesHome(config.HomesEFS) {
			continue
		}

		// THE ANSWER OF THE PROCESS THAT WOULD BE ASKED, never one before it.
		p, answered := byNode[t.Node]
		if !answered || p.Incarnation == "" || p.Incarnation != t.Incarnation {
			continue
		}

		if v := JudgeEFSTunnel(nodes[i], p, answered, fileSystem, now); v.Unchecked == "" && len(v.Reached) > 0 {
			candidates = append(candidates, t)
		}
	}

	if len(candidates) == 0 {
		return nodeplane.WorkspaceTarget{}, fmt.Errorf("no node attaching EFS homes at wire %d, which empties one, "+
			"has lately proved it reaches %s; upgrade one, or see billet check's homes check",
			nodeapi.VersionHomeEmpty, fileSystem)
	}

	slices.SortFunc(candidates, func(x, y nodeplane.WorkspaceTarget) int { return strings.Compare(x.Node, y.Node) })

	for i := range candidates {
		if candidates[i].Node > after {
			return candidates[i], nil
		}
	}

	return candidates[0], nil
}

// decodeOne reads exactly one JSON value of T from r, of no field T lacks, with nothing after it.
func decodeOne[T any](r io.Reader) (T, error) {
	var v T

	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()

	if err := dec.Decode(&v); err != nil {
		return v, err
	}

	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return v, errors.New("something follows the one JSON value")
	}

	return v, nil
}

// ErrNothingAsked says the control plane asked no node to empty the home: it refused the ask, or no
// node could take it. Nothing ran, and the command may ask again.
var ErrNothingAsked = errors.New("the control plane asked no node to empty the home")

// EmptyHomeThrough asks the control plane running on this host to have one node empty a home, and
// answers what it said: a reply naming the node it asked, with that node's answer, that it took
// nothing, or what could not be told of it. ErrNothingAsked says no node was asked; any other error is
// could-not-tell of whether one was, ErrNoController among them, which says nothing answered.
func EmptyHomeThrough(ctx context.Context, cfg *config.Config, ask HomeEmptyAsk) (HomeEmptyReply, error) {
	body, err := json.Marshal(ask)
	if err != nil {
		return HomeEmptyReply{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://operator"+operatorHomeEmptyPath,
		bytes.NewReader(body))
	if err != nil {
		return HomeEmptyReply{}, err
	}

	client := operatorClient(cfg)
	client.Timeout = homeEmptyWindow + homeEmptySkew + homeEmptyAnswer + 15*time.Second

	resp, err := client.Do(req)
	if err != nil {
		return HomeEmptyReply{}, fmt.Errorf("%w: %w", ErrNoController, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, operatorReadLimit+1))

	switch {
	case err != nil:
		return HomeEmptyReply{}, fmt.Errorf("the control plane's answer to an emptying could not be read, so "+
			"whether a node was asked cannot be told: %w", err)
	case len(raw) > operatorReadLimit:
		return HomeEmptyReply{}, errors.New("the control plane's answer to an emptying is longer than any it " +
			"gives, so whether a node was asked cannot be told")
	}

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable:
		return HomeEmptyReply{}, fmt.Errorf("%w: the control plane answered %s: %s", ErrNothingAsked, resp.Status,
			strings.TrimSpace(string(raw[:min(len(raw), 1<<10)])))
	default:
		return HomeEmptyReply{}, fmt.Errorf("the control plane answered an emptying %s, so whether a node was "+
			"asked cannot be told", resp.Status)
	}

	reply, err := decodeOne[HomeEmptyReply](bytes.NewReader(raw))
	if err != nil {
		return HomeEmptyReply{}, fmt.Errorf("the control plane's answer to an emptying could not be read, so whether "+
			"a node was asked cannot be told: %w", err)
	}

	if err := reply.check(); err != nil {
		return HomeEmptyReply{}, err
	}

	return reply, nil
}
