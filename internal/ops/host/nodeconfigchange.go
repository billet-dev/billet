package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/regularfile"
)

// configChangeSchema versions the answer `billet node config-change` prints.
const configChangeSchema = 1

// configChangeLimit bounds what the command reads of either configuration.
const configChangeLimit = 8 << 20

// The verdicts, a closed vocabulary. A reader treats anything but keep,
// including no answer, as restart: the zero value is the restart.
const (
	configChangeRestart = "restart"
	configChangeKeep    = "keep"
)

// nodeIgnores are the top-level keys of billet.yaml no part of a running node
// reads. The catalogue reaches a node in each launch command, and the policy in
// nodes: is the control plane's; the images refresh reads tiers on its own
// schedule from the file, so a change to either needs no node restart (#183).
// backup: is read only by the commands that back a host up and restore it, or
// check it, each a process of its own (`billet node backup|restore`, `local
// backup|offsite`, `billet check`, `billet server retire`), never by the running
// node, which TestNoRunningNodeReadsTheBackupBlock holds (#1650).
var nodeIgnores = []string{"tiers", "nodes", "backup"}

// stdinCandidate is --candidate's value for a candidate read from standard input,
// which a dry run of the host role passes rather than write a file (#1650); an
// answer judged on a candidate read from it, and loaded, says so, so a release that
// could not read it, or a candidate that could not be read, is told apart.
const stdinCandidate = "-"

// configChangeAnswer is what the command prints.
type configChangeAnswer struct {
	Schema  int    `json:"schema"`
	Verdict string `json:"verdict"`
	Why     string `json:"why"`
	// Candidate is "stdin" for an answer judged on a candidate read from standard
	// input and loaded, and absent otherwise: a file's answer is as it always was,
	// and a restart for a candidate that could not be read or loaded says nothing
	// of one, so no reader takes it for billet's word on the candidate.
	Candidate string `json:"candidate,omitempty"`
}

// NodeConfigChange is `billet node config-change`: whether a node running on
// the installed configuration must restart to run on the candidate.
//
// THE ANSWER IS keep ONLY WHEN IT IS PROVED, and every other case is restart:
// the two files read, both load, neither describes a control plane, and they
// are equal once the keys a node does not read are set aside. A host that also
// runs the control plane always restarts its node, because a retirement holds
// that host's own node to running the file it started with
// (config_changed_since_start), and a node kept across a changed file could
// never satisfy it.
//
// It is how the host role and macos_node decide a converge's node restart,
// which is a drain behind every running job: the role infers nothing from the
// configurations itself, so this is billet's word on what billet reads.
func NodeConfigChange(_ context.Context, env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet node config-change", env.Stdout)
	installed := flags.String("installed", "", "the configuration the running node started on (required)")
	candidate := flags.String("candidate", "",
		"the configuration about to replace it (required); - reads it from standard input")
	asJSON := flags.Bool("json", false, "print the answer as JSON (the only form)")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if !*asJSON {
		return errors.New("billet node config-change: pass --json; the answer is for the roles that converge a node")
	}
	if *installed == "" || *candidate == "" {
		return errors.New("billet node config-change: --installed and --candidate are both required")
	}

	answer := configChangeAnswer{Schema: configChangeSchema}

	var judged bool

	answer.Verdict, answer.Why, judged = judgeNodeConfigChange(*installed, *candidate, env.Stdin)
	if judged && *candidate == stdinCandidate {
		answer.Candidate = "stdin"
	}

	out, err := json.Marshal(answer)
	if err != nil {
		return fmt.Errorf("billet node config-change: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "%s\n", out)

	return err
}

// judgeNodeConfigChange decides the verdict, says why, and says whether both
// configurations were read and loaded, so the verdict is a judgement of the
// candidate; a candidate path of - is read from stdin.
func judgeNodeConfigChange(installedPath, candidatePath string, stdin io.Reader) (string, string, bool) {
	installed, err := readNodeView(installedPath, nil)
	if err != nil {
		return configChangeRestart, fmt.Sprintf("the installed configuration: %v", err), false
	}

	var from io.Reader
	if candidatePath == stdinCandidate {
		from = stdin
		if from == nil {
			from = eofReader{}
		}
	}

	candidate, err := readNodeView(candidatePath, from)
	if err != nil {
		return configChangeRestart, fmt.Sprintf("the candidate configuration: %v", err), false
	}

	if installed.server || candidate.server {
		return configChangeRestart, "this host runs the control plane too, and its node is held to " +
			"running the file it started with", true
	}

	if changed := changedKeys(installed.doc, candidate.doc); len(changed) > 0 {
		return configChangeRestart, fmt.Sprintf("what the node reads changed: %v", changed), true
	}

	// AND AS BILLET LOADS THEM, because the untyped document is not what the
	// node reads: `name: TRUE` and `name: true` decode to one boolean there and
	// load as two different names.
	if !reflect.DeepEqual(installed.loaded, candidate.loaded) {
		return configChangeRestart, "what the node reads changed as billet loads it", true
	}

	return configChangeKeep, fmt.Sprintf("only %v changed, which no running node reads", nodeIgnores), true
}

// nodeView is one configuration as the comparison sees it: its document and
// what billet loads from it, each without the keys a node does not read.
type nodeView struct {
	doc    map[string]any
	loaded config.Config
	server bool
}

// readNodeView reads a configuration, from the file at path or, given one, from
// stdin, proves it loads, and keeps its document without the keys a node does not
// read.
func readNodeView(path string, stdin io.Reader) (nodeView, error) {
	var (
		raw []byte
		err error
	)

	if stdin != nil {
		// BOUNDED AS A FILE IS: one byte past the bound is refused, never cut.
		raw, err = io.ReadAll(io.LimitReader(stdin, configChangeLimit+1))
		if err == nil && len(raw) > configChangeLimit {
			err = fmt.Errorf("standard input is larger than %d bytes", configChangeLimit)
		}
	} else {
		raw, err = regularfile.ReadFile(path, configChangeLimit, regularfile.Options{})
	}

	if err != nil {
		return nodeView{}, err
	}

	cfg, err := config.Parse(path, raw)
	if err != nil {
		return nodeView{}, fmt.Errorf("it does not load: %w", err)
	}

	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nodeView{}, fmt.Errorf("it is not a YAML mapping: %w", err)
	}

	for _, key := range nodeIgnores {
		delete(doc, key)
	}

	loaded := *cfg
	loaded.Tiers, loaded.Nodes, loaded.Backup = nil, nil, nil

	return nodeView{doc: doc, loaded: loaded, server: cfg.Server != nil}, nil
}

// changedKeys names the top-level keys whose values differ, sorted.
func changedKeys(a, b map[string]any) []string {
	var out []string

	for key, av := range a {
		if bv, ok := b[key]; !ok || !reflect.DeepEqual(av, bv) {
			out = append(out, key)
		}
	}

	for key := range b {
		if _, ok := a[key]; !ok {
			out = append(out, key)
		}
	}

	slices.Sort(out)

	return out
}

// eofReader is a standard input that holds nothing.
type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }
