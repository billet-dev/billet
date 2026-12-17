package app

import (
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
// control plane's own user, by the kernel's word) holds this route as it holds every other, and the
// control plane relays it to one node that lately proved it reaches the file system, at the wire that
// carries the emptying, waits for its answer, and says which node it asked. It decides nothing and
// keeps nothing: one ask, one answer.

// operatorHomeEmptyPath is the route an emptying is asked on.
const operatorHomeEmptyPath = "/v1/homes/empty"

// homeEmptyProbeStale is how old a node's probe of the file system may be for it to be asked to empty
// a home there: three of the controller's probes missed, as billet check reads it.
const homeEmptyProbeStale = 30 * time.Minute

// homeEmptyAsk is how long the control plane waits for a node's answer, past the emptying's window by
// the node's command loop's reach.
const homeEmptyAsk = 75 * time.Second

// HomeEmptyAsk is what a command hands the control plane to have a home emptied: the home, minted for
// one removal, the instant its node must have ended by, the file system the node must lately have
// proved it reaches, and the node last asked, which is asked after every other.
type HomeEmptyAsk struct {
	Removal    string                  `json:"removal"`
	FileSystem string                  `json:"file_system"`
	Home       nodeapi.EFSHomeDelivery `json:"home"`
	NotAfter   time.Time               `json:"not_after"`
	After      string                  `json:"after,omitempty"`
}

// HomeEmptyReply is what the control plane says of an emptying it asked: the node it asked, always
// once one was asked, and either that node's answer or what could not be told of it.
type HomeEmptyReply struct {
	Node       string                     `json:"node,omitempty"`
	Answer     *nodeapi.HomeEmptiedAnswer `json:"answer,omitempty"`
	Unanswered string                     `json:"unanswered,omitempty"`
}

// operatorHomesLedger is what the socket reads of the ledger to choose a node for an emptying.
type operatorHomesLedger interface {
	WorkspaceNodes(ctx context.Context) ([]alloc.WorkspaceNode, error)
	EFSHomeProbes(ctx context.Context) ([]alloc.EFSHomeProbe, error)
}

// emptyHome relays one emptying to one node and answers what became of it. Nothing asked is 503 and
// says why; a node asked is 200, with its answer or with what could not be told of it.
func (s *operatorServer) emptyHome(w http.ResponseWriter, r *http.Request) {
	if s.homes == nil {
		http.Error(w, "this control plane's homes are not EFS", http.StatusServiceUnavailable)

		return
	}

	var ask HomeEmptyAsk

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, operatorReadLimit))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&ask); err != nil || dec.More() {
		http.Error(w, "not an emptying", http.StatusBadRequest)

		return
	}

	now := s.now()

	switch {
	case ask.Removal == "" || ask.FileSystem == "":
		http.Error(w, "an emptying names its removal and its file system", http.StatusBadRequest)

		return
	case !ask.NotAfter.After(now) || ask.NotAfter.After(now.Add(homeEmptyAsk)):
		http.Error(w, "an emptying ends after now and within its ask", http.StatusBadRequest)

		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), homeEmptyAsk)
	defer cancel()

	target, err := s.emptyingNode(ctx, ask.FileSystem, ask.After, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

		return
	}

	reply := HomeEmptyReply{Node: target.Node}

	res, _, err := s.plane.WorkspaceCommand(ctx, target.Node, nodeapi.CommandHomeEmpty, nodeapi.WorkspaceCommand{
		HomeEmpty: &nodeapi.HomeEmpty{EFS: &ask.Home, NotAfter: ask.NotAfter}},
		nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation, MinWire: nodeapi.VersionHomeEmpty})

	switch {
	case err != nil:
		reply.Unanswered = fmt.Sprintf("node %s did not answer its emptying, which may have run until %s: %v",
			target.Node, ask.NotAfter.UTC().Format(time.RFC3339), err)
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

// emptyingNode is the node an emptying goes to: one that attaches EFS homes at the emptying's wire and
// whose current process lately proved it reaches fileSystem; the first after after, in name order,
// round all of them, so a node that answers is reached however many before it keep failing.
func (s *operatorServer) emptyingNode(ctx context.Context, fileSystem, after string, now time.Time,
) (nodeplane.WorkspaceTarget, error) {
	nodes, err := s.homes.WorkspaceNodes(ctx)
	if err != nil {
		return nodeplane.WorkspaceTarget{}, err
	}

	probes, err := s.homes.EFSHomeProbes(ctx)
	if err != nil {
		return nodeplane.WorkspaceTarget{}, err
	}

	// ONLY THE CURRENT PROCESS'S ANSWER IS LISTED (alloc.EFSHomeProbes), so a node listed reached is.
	reached := map[string]bool{}

	for i := range probes {
		p := &probes[i]
		if p.FileSystem != fileSystem || now.Sub(p.ProbedAt) > homeEmptyProbeStale || p.Unreadable != "" {
			continue
		}

		for _, t := range p.Targets {
			if t.Outcome == nodeapi.ProbeReached {
				reached[p.Node] = true
			}
		}
	}

	var candidates []nodeplane.WorkspaceTarget

	for i := range nodes {
		t, ok := s.plane.WorkspaceTargetOf(nodes[i].Name)
		if ok && t.Wire >= nodeapi.VersionHomeEmpty && t.ServesHome(config.HomesEFS) && reached[t.Node] {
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

// ErrNothingAsked says the control plane asked no node to empty the home: none could take it, or the
// ask was refused before one was chosen. Nothing ran, and the command may ask again.
var ErrNothingAsked = errors.New("the control plane asked no node to empty the home")

// EmptyHomeThrough asks the control plane running on this host to have one node empty a home, and
// answers what it said: a reply naming the node it asked, with that node's answer or what could not be
// told of it. ErrNoController says nothing answered on the socket, which is could-not-tell of whether
// any node was asked; ErrNothingAsked says none was.
func EmptyHomeThrough(ctx context.Context, cfg *config.Config, ask HomeEmptyAsk) (HomeEmptyReply, error) {
	body, err := json.Marshal(ask)
	if err != nil {
		return HomeEmptyReply{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://operator"+operatorHomeEmptyPath,
		strings.NewReader(string(body)))
	if err != nil {
		return HomeEmptyReply{}, err
	}

	client := operatorClient(cfg)
	client.Timeout = homeEmptyAsk + 15*time.Second

	resp, err := client.Do(req)
	if err != nil {
		return HomeEmptyReply{}, fmt.Errorf("%w: %w", ErrNoController, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10)) //nolint:errcheck // the status is the answer

		return HomeEmptyReply{}, fmt.Errorf("%w: the control plane answered %s: %s", ErrNothingAsked, resp.Status,
			strings.TrimSpace(string(text)))
	}

	var reply HomeEmptyReply

	dec := json.NewDecoder(io.LimitReader(resp.Body, operatorReadLimit))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&reply); err != nil || reply.Node == "" {
		return HomeEmptyReply{}, fmt.Errorf("the control plane's answer to an emptying could not be read, so whether "+
			"a node was asked cannot be told: %v", err)
	}

	switch {
	case reply.Answer == nil && reply.Unanswered == "":
		return HomeEmptyReply{}, fmt.Errorf("the control plane asked node %s and said nothing of its answer",
			reply.Node)
	case reply.Answer != nil && reply.Unanswered != "":
		return HomeEmptyReply{}, fmt.Errorf("the control plane said both an answer and none of node %s", reply.Node)
	case reply.Answer != nil:
		if err := reply.Answer.Check(); err != nil {
			return HomeEmptyReply{}, fmt.Errorf("node %s: %w", reply.Node, err)
		}
	}

	return reply, nil
}
