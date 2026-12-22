package ceph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
)

// Homes provisions workspace owners' credential homes (ADR-017, #513): a CephFS
// subvolume per owner, and a cephx key that may mount that subvolume and reach its
// own RADOS namespace and nothing else.
//
// THE STORAGE SERVICE IS THE BOUNDARY, NOT THE GUEST. A home is mounted by guest
// root, who holds its key and can speak to the cluster directly, so what keeps one
// owner out of another's home is the key's caps, enforced by the MDS for the
// filesystem and by the OSDs for objects. Ensure proves those caps by reading them
// back before it hands a key out, and refuses a key it cannot prove.
//
// IT DRIVES THE VOLUMES MODULE THROUGH THE `ceph` COMMAND, with an identity of its
// own whose mgr caps name only the subvolume commands in one group, and whose mon
// caps let it read back only the keys under its own entity prefix. Measured on
// 19.2.3 and 20.2.0 on 2026-11-30 (docs/reference/records/credential-homes.md): it
// cannot create, list or export any other entity, `authorize` refuses an entity the
// module did not create, and a group or volume its caps do not name is refused.
//
// THE CONTROL PLANE'S ALONE (#1157): it is built from server.workspaces.homes.cephfs, on
// the controller's host, so no workspace node holds an identity that could create, read
// or revoke another owner's home. A node is handed one compute's key and checks the
// monitors it names against its own public network.
type Homes struct {
	cfg        config.CephFSHomesConfig
	deployment string
	ceph       string
	run        runner
	wait       time.Duration
}

// HomesOption configures Homes.
type HomesOption func(*Homes)

// withHomesRunner replaces the process runner, so a test asserts the arguments
// billet builds.
func withHomesRunner(r runner) HomesOption {
	return func(h *Homes) {
		if r != nil {
			h.run = r
			h.ceph = "ceph"
		}
	}
}

// Ceph's errnos, as the `ceph` command exits with them (measured, 19.2.3 and 20.2.0).
const (
	exitENOENT = 2
	exitEACCES = 13
)

// ErrIsolationUnproved is a home whose key billet could not prove is confined to
// it. The key is never handed out.
var ErrIsolationUnproved = errors.New("ceph: the home's key is not proved confined to its own subvolume")

// NewHomes builds the homes client for a control plane's CephFS homes block and its
// deployment.
func NewHomes(cfg config.CephFSHomesConfig, deployment string, opts ...HomesOption) (*Homes, error) {
	if errs := config.CheckCephFSHomes(cfg, ""); len(errs) > 0 {
		return nil, fmt.Errorf("ceph: %w", errors.Join(errs...))
	}

	if err := deploymentid.Validate(deployment); err != nil {
		return nil, fmt.Errorf("ceph: %w", err)
	}

	h := &Homes{cfg: cfg, deployment: deployment, run: execRunner, wait: DefaultTimeout}
	for _, opt := range opts {
		opt(h)
	}

	if h.ceph == "" {
		bin, err := exec.LookPath("ceph")
		if err != nil {
			return nil, fmt.Errorf("%w: billet drives the volumes module through it, so a control plane "+
				"whose homes are on cephfs needs the ceph client package installed: %w", ErrNoClient, err)
		}

		h.ceph = bin
	}

	return h, nil
}

// Name is the subvolume an owner's home is: from the deployment and the owner's
// ids, so it is the same wherever it is asked and in no other deployment, and names no
// one in the cluster's own listings.
func (h *Homes) Name(owner agentauth.Owner) string {
	sum := sha256.Sum256([]byte("billet-home\x00" + h.deployment + "\x00" + strconv.FormatInt(owner.Org, 10) +
		"\x00" + strconv.FormatInt(owner.User, 10)))

	return "h" + hex.EncodeToString(sum[:16])
}

// Namespace is the RADOS namespace an owner's home's objects are in: its group's and its name's, and so the same for
// every incarnation of the home, which a removal's purge empties of the file system's own objects and of nothing
// written into it raw.
func (h *Homes) Namespace(owner agentauth.Owner) string {
	return h.namespaceOf(h.Name(owner))
}

// namespaceOf is the namespace of the home named name, as the volumes module names one on Ceph 20.
func (h *Homes) namespaceOf(name string) string {
	return "fsvolumens__" + h.cfg.Group + "_" + name
}

// Entity is the cephx name of the key one compute mounts a home with, without
// `client.`: under the prefix the provisioning identity may read back, which names its
// volume and group, then the home and the compute.
//
// ONE KEY PER COMPUTE, NOT PER OWNER (#513): a workspace's key is revoked once its VMM is
// proved gone, and a key the owner's other workspaces shared would evict them with it.
// A home holds as many keys as its owner has workspaces, each with the same caps.
func (h *Homes) Entity(name, compute string) string {
	return EntityPrefix(h.cfg.FS, h.cfg.Group) + name + "-" + compute
}

// computeRe is a compute lease's id as the control plane gives one: 32 lower-case hex
// characters (workspace.CheckID), spelled here because a store imports no control plane.
var computeRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ErrNotACompute is a key asked for a compute whose id is not one.
var ErrNotACompute = errors.New("ceph: a home's key is named for a compute, and that is not a compute's id")

// EntityPrefix is the start of every home key's name in a volume's group, which the
// provisioning identity's `auth get` and `authorize` caps are restricted to.
//
// THE VOLUME AND THE GROUP, EACH ENDED BY A DASH NEITHER MAY HOLD. Two deployments
// on one cluster each have a volume of their own, and may name their groups alike;
// a prefix of the group alone would let either read the other's keys. Neither name
// holds a '-' (config's rule), so no deployment's prefix starts another's.
func EntityPrefix(fs, group string) string {
	return "billet-home-" + fs + "-" + group + "-"
}

func (h *Homes) cmd(ctx context.Context, command ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, h.wait)
	defer cancel()

	args := []string{"--id", h.cfg.User}
	if h.cfg.ConfPath != "" {
		args = append(args, "--conf", h.cfg.ConfPath)
	}

	if h.cfg.KeyringPath != "" {
		args = append(args, "--keyring", h.cfg.KeyringPath)
	}

	args = append(args, "--format", "json")

	// UNDER A PIN, ITS CLUSTER'S MONITORS ALONE (#2369).
	if p := pinOf(ctx, h); p != nil {
		args = append([]string{"-m", p.mons}, args...)
	}

	return h.run(ctx, h.ceph, append(args, command...))
}

// PinWhere binds every command ctx's operation runs on h to one cluster (#2369), the one h's configuration names
// now, and answers that context with where its homes are reached there, as Where names it, for its caller to hold
// to the place it expects: a pin of another place is refused by its caller, never adopted. A context already
// pinned for h answers its pin's place and asks nothing; one that cannot be read is could-not-tell.
func (h *Homes) PinWhere(ctx context.Context) (context.Context, string, error) {
	if p := pinOf(ctx, h); p != nil {
		return ctx, h.WhereOf(p.fsid), nil
	}

	out, err := h.cmd(ctx, "mon", "dump")
	if err != nil {
		return ctx, "", fmt.Errorf("ceph: read the monitor map to bind the operation to one cluster: %w", err)
	}

	p, err := pinFrom(h, out)
	if err != nil {
		return ctx, "", err
	}

	return withPin(ctx, p), h.WhereOf(p.fsid), nil
}

// subvolumeInfo is what `fs subvolume info` says that Ensure decides from.
type subvolumeInfo struct {
	Path       string          `json:"path"`
	Namespace  string          `json:"pool_namespace"`
	DataPool   string          `json:"data_pool"`
	BytesQuota json.RawMessage `json:"bytes_quota"`
	State      string          `json:"state"`
	Type       string          `json:"type"`
}

// Ensure provisions an owner's home, authorizes the key compute mounts it with, proves
// the key is confined to it, and returns what a guest needs to mount it. Every step is
// idempotent.
//
// A HOME IT MAKES IS GUARDED, AND EVERY GIVING MOVES ITS GENERATION, before the key is
// authorized (#2244, homeguard.go): a home read absent before its `create` is given its
// guard right after, while it is empty, and a home already there never is, since a guard
// taken of it would keep everything it holds. An identity whose caps refuse the guard or the
// generation (EACCES, one provisioned before them) still makes homes, unguarded, which no
// removal is available to until its caps are added; any other failure fails the start.
func (h *Homes) Ensure(ctx context.Context, owner agentauth.Owner, compute string) (agentauth.Home, error) {
	return h.EnsureFenced(ctx, owner, compute, func(context.Context) error { return nil })
}

// EnsureFenced is Ensure asking ready before each change it makes of the cluster (#2244): the subvolume's `create`
// (E2), its guard (E5), its generation (E6) and the key's authorize (E8). ready is nil only while the caller may
// still give the key: a control plane's proves it still holds its claim and the key is still owed
// (alloc.ProveComputeHomeOwed), so a give whose process stopped across a controller's handover changes nothing once
// its successor revoked the key or a removal was admitted. Ensure, its unfenced form, is for a caller that holds no
// claim to lose: tests and the real homes tests.
func (h *Homes) EnsureFenced(ctx context.Context, owner agentauth.Owner, compute string,
	ready func(context.Context) error,
) (agentauth.Home, error) {
	if err := owner.Validate(); err != nil {
		return agentauth.Home{}, err
	}

	if !computeRe.MatchString(compute) {
		return agentauth.Home{}, ErrNotACompute
	}

	// ONE CLUSTER FOR EVERY STEP (#2369), once the request is one: what it reads and what it changes are answered
	// by the cluster it began on.
	ctx, _, pinErr := h.PinWhere(ctx)
	if pinErr != nil {
		return agentauth.Home{}, pinErr
	}

	// NO HOME WHERE ANOTHER DEPLOYMENT KEEPS ITS OWN (#2436), and a group with no home in it is this one's from
	// here on; one that holds any is marked by the control plane's sweep, which knows whose each is.
	if _, err := h.Claim(ctx, func(string) bool { return false }, ready); err != nil {
		return agentauth.Home{}, err
	}

	name := h.Name(owner)
	entity := h.Entity(name, compute)
	size := strconv.FormatInt(int64(h.cfg.Size), 10)

	// ABSENT ON THE CLUSTER'S WORD, or there: anything else could not tell, and a guard taken
	// of a home that may hold something could keep it, so the start fails.
	_, err := h.cmd(ctx, "fs", "subvolume", "info", h.cfg.FS, name, "--group_name", h.cfg.Group)

	var absent bool

	switch {
	case err == nil:
	case exitedWith(err, exitENOENT):
		absent = true
	default:
		return agentauth.Home{}, fmt.Errorf("ceph: whether the home %s is there could not be told: %w", name, err)
	}

	// NAMESPACE-ISOLATED, ALWAYS. Without it the subvolume's objects share the data
	// pool's default namespace and `authorize` writes a pool-wide OSD cap, which
	// would read every other home's objects. Create on an existing subvolume
	// re-applies the size and mode (measured), so this converges a changed quota.
	// E2, FENCED.
	if err := ready(ctx); err != nil {
		return agentauth.Home{}, err
	}

	if _, err := h.cmd(ctx, "fs", "subvolume", "create", h.cfg.FS, name, "--group_name", h.cfg.Group,
		"--size", size, "--namespace-isolated", "--mode", "0700"); err != nil {
		return agentauth.Home{}, fmt.Errorf("ceph: create the home %s: %w", name, err)
	}

	info, err := h.info(ctx, name, size)
	if err != nil {
		return agentauth.Home{}, err
	}

	if err := h.guard(ctx, name, info.Path, absent, ready); err != nil {
		return agentauth.Home{}, err
	}

	// `authorize` PRINTS NOTHING (measured), so the key is read back below with the
	// caps it carries, which is the proof. A second authorize of the same entity
	// keeps its key.
	// E8, FENCED.
	if err := ready(ctx); err != nil {
		return agentauth.Home{}, err
	}

	if _, err := h.cmd(ctx, "fs", "subvolume", "authorize", h.cfg.FS, name, entity, "--group_name", h.cfg.Group,
		"--access_level", "rw"); err != nil {
		return agentauth.Home{}, fmt.Errorf("ceph: authorize the home %s's key: %w", name, err)
	}

	key, err := h.provedKey(ctx, entity, info)
	if err != nil {
		return agentauth.Home{}, err
	}

	// AND THE VOLUME STILL THIS DEPLOYMENT'S ALONE, at the moment a key is handed out:
	// another group's identity in it could add its own caps to this key, or reach
	// every object in it (checkVolumeAlone).
	if err := h.checkVolumeAlone(ctx); err != nil {
		return agentauth.Home{}, fmt.Errorf("%w: %w", ErrIsolationUnproved, err)
	}

	// NOR ANOTHER'S MARKER PUT THERE SINCE this start began.
	if _, err := h.Claimed(ctx); err != nil {
		return agentauth.Home{}, err
	}

	fsid, monitors, err := h.monitors(ctx)
	if err != nil {
		return agentauth.Home{}, err
	}

	home := agentauth.Home{FSID: fsid, Monitors: monitors, FS: h.cfg.FS, Path: info.Path, Entity: entity, Key: key}
	if err := home.Validate(); err != nil {
		return agentauth.Home{}, fmt.Errorf("ceph: the home %s: %w", name, err)
	}

	return home, nil
}

// guard gives name, at at, its guard where made says Ensure made it (absent before its
// `create`), and a new generation in any case; a refusal of either for the caps is a home
// left unguarded, and anything else fails the start. A `snapshot create` of a name already
// there exits 0 (measured), so two starts that both made the home make one guard.
//
// A HOME BEING REMOVED IS NEVER GIVEN (removingKey): its incarnation's mark at the generation
// read is refused before anything is moved, and read again once the generation is moved, just
// before the key, so a removal that marked the home between the two is seen there, as one that
// marked it after the move sees the generation moved and stops before it deletes anything.
//
// A GUARD IS NEVER DELETED HERE: a start that made the home takes it, and no start infers it is
// another's to delete, since nothing the cluster answers says whose a snapshot is. A start that
// stalled between its `create` and its guard, while another found the home there and gave a key,
// can take a guard holding what that key wrote: a guard kept until the home's removal, never a
// home removed (accepted, billet-manager 2026-12-20).
func (h *Homes) guard(ctx context.Context, name, at string, made bool, ready func(context.Context) error) error {
	incarnation, _ := strings.CutPrefix(at, "/volumes/"+h.cfg.Group+"/"+name+"/")
	if !config.CephFSIncarnationValid(incarnation) {
		return fmt.Errorf("ceph: the home %s's path does not end with one incarnation", name)
	}

	// E4: THE GENERATION AND THE MARK, before anything is moved. AN IDENTITY WHOSE CAPS REFUSE THE GENERATION'S READ
	// gives as before, moving nothing of it (#2244's accepted downgrade), decided here once: a generation is never
	// written by a start that could not read it.
	before, err := h.generation(ctx, name)
	if errors.Is(err, ErrRemovalUnavailable) {
		if !made {
			return nil
		}

		if err := ready(ctx); err != nil {
			return err
		}

		return h.takeGuard(ctx, name, incarnation)
	}

	if err == nil {
		err = h.notBeingRemoved(ctx, name, incarnation, before)
	}

	if err != nil {
		return err
	}

	// E5, FENCED.
	if made {
		if err := ready(ctx); err != nil {
			return err
		}

		if err := h.takeGuard(ctx, name, incarnation); err != nil {
			return err
		}
	}

	// E6, FENCED.
	generation, err := newGeneration()
	if err != nil {
		return err
	}

	if err := ready(ctx); err != nil {
		return err
	}

	// E7 BEFORE THE WRITE IT RECORDS: a generation is never on a home of the group while its marker is not, so Check
	// never misses a group whose homes were given one; a marker made for a write that then failed is the safe side.
	if err := h.markGenerations(ctx); err != nil {
		return err
	}

	// THE FENCE AGAIN, just before the write: the marker's command is a change of its own, and what its successor
	// did while it ran is seen here.
	if err := ready(ctx); err != nil {
		return err
	}

	_, err = h.cmd(ctx, "fs", "subvolume", "metadata", "set", h.cfg.FS, name, homeGenerationKey, generation,
		"--group_name", h.cfg.Group)

	if err != nil {
		// AN IDENTITY THAT READ THE GENERATION AND MAY NOT WRITE IT is no identity billet's caps make.
		return fmt.Errorf("ceph: the home %s's generation could not be moved: %w", name, err)
	}

	// E6.5: THE MARK AGAIN, at the generation read before the move, just before the key.
	return h.notBeingRemoved(ctx, name, incarnation, before)
}

// notBeingRemoved is nil unless name, incarnation, holds the mark of a removal at generation
// (ErrHomeBeingRemoved); a mark that could not be read is could-not-tell.
func (h *Homes) notBeingRemoved(ctx context.Context, name, incarnation, generation string) error {
	mark, err := h.metadata(ctx, name, removingKey(incarnation, generation))

	var removing bool
	if err == nil {
		removing, err = marked(mark)
	}

	switch {
	case err != nil:
		return fmt.Errorf("ceph: whether the home %s is being removed could not be told: %w", name, err)
	case removing:
		return fmt.Errorf("%w: the home %s (%s)", ErrHomeBeingRemoved, name, mark)
	}

	return nil
}

// takeGuard takes name's guard, the home made empty by this start (guard).
func (h *Homes) takeGuard(ctx context.Context, name, incarnation string) error {
	_, err := h.cmd(ctx, "fs", "subvolume", "snapshot", "create", h.cfg.FS, name, guardName(incarnation),
		"--group_name", h.cfg.Group)

	switch {
	case exitedWith(err, exitEACCES):
		return nil
	case err != nil:
		return fmt.Errorf("ceph: the home %s was made, and its guard could not be taken: %w", name, err)
	}

	return nil
}

// generationsMarker is a subvolume of the homes' group that is no home (a home is `h` and 32
// hex digits): there once any home of the group was given a generation (#2244). It is read
// with `fs subvolume info`, which every provisioning identity's caps grant, so `billet check`
// finds it as an identity whose caps no longer move generations, and a ledger restore never
// takes it back. It is empty, mode 0000, and no key is ever given to it.
const generationsMarker = "billet-generations"

// markGenerations makes the generations marker, at every giving that moved a generation: a `create` of it there
// already changes nothing (measured), and a marker made once a process would be missed by a cluster the process
// reached later.
func (h *Homes) markGenerations(ctx context.Context) error {
	if _, err := h.cmd(ctx, "fs", "subvolume", "create", h.cfg.FS, generationsMarker, "--group_name", h.cfg.Group,
		"--mode", "0000"); err != nil {
		return fmt.Errorf("ceph: the homes' generations marker could not be made: %w", err)
	}

	return nil
}

// generationsMovable is nil on proof the identity may read and move a home's generation: each
// command, asked of a name no home has, read absent first, answering ENOENT (its cap there);
// EACCES is ErrRemovalUnavailable, and anything else could-not-tell.
func (h *Homes) generationsMovable(ctx context.Context) error {
	if err := h.subvolumeAbsent(ctx, removalProbeName); err != nil {
		return fmt.Errorf("%s was not read absent: %w", removalProbeName, err)
	}

	for _, command := range [][]string{
		{"fs", "subvolume", "metadata", "get", h.cfg.FS, removalProbeName, homeGenerationKey},
		{"fs", "subvolume", "metadata", "set", h.cfg.FS, removalProbeName, homeGenerationKey, "0000000000000000"},
	} {
		what := strings.Join(command[:4], " ")

		_, err := h.cmd(ctx, append(command, "--group_name", h.cfg.Group)...)

		switch {
		case exitedWith(err, exitENOENT):
		case exitedWith(err, exitEACCES):
			return fmt.Errorf("%w: `%s` is refused", ErrRemovalUnavailable, what)
		case err == nil:
			return fmt.Errorf("%s answered `%s`, which it should not have found", removalProbeName, what)
		default:
			return fmt.Errorf("could not tell whether `%s` is granted: %w", what, err)
		}
	}

	return nil
}

// generationsGiven is whether the generations marker is there: on the cluster's word, and
// could-not-tell otherwise.
func (h *Homes) generationsGiven(ctx context.Context) (bool, error) {
	if err := h.groupThere(ctx); err != nil {
		return false, err
	}

	_, err := h.cmd(ctx, "fs", "subvolume", "info", h.cfg.FS, generationsMarker, "--group_name", h.cfg.Group)

	switch {
	case err == nil:
		return true, nil
	case exitedWith(err, exitENOENT):
		return false, nil
	default:
		return false, fmt.Errorf("whether %s is there could not be told: %w", generationsMarker, err)
	}
}

// info reads the subvolume back and refuses one that is not an isolated home of
// the configured size.
func (h *Homes) info(ctx context.Context, name, size string) (subvolumeInfo, error) {
	out, err := h.cmd(ctx, "fs", "subvolume", "info", h.cfg.FS, name, "--group_name", h.cfg.Group)
	if err != nil {
		return subvolumeInfo{}, fmt.Errorf("ceph: read the home %s back: %w", name, err)
	}

	var info subvolumeInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s's info is not what `fs subvolume info` prints", name)
	}

	// ITS PATH READ STRICTLY, as a removal reads it (oneString): Go's decoder takes the last of two members of one
	// name and matches names without regard to case, so an answer naming two paths would name an incarnation whose
	// mark this start never reads, nor the removal's (#2244).
	if at, err := oneString(out, "path"); err != nil || at != info.Path {
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s's info does not name one path", name)
	}

	// THE NAMESPACE MUST NAME THE GROUP. A key's OSD cap names its namespace, and a
	// namespace that does not carry the group is one any group's identity can reach:
	// on 19.2.3 the namespace is fsvolumens_<name>, and one group's identity created
	// a subvolume of another group's home's name, was authorized for it, and read that
	// home's objects; on 20.2.0 it is fsvolumens__<group>_<name> and the same theft
	// was refused (measured 2026-11-30). A group holds no '_' (config's rule), so the
	// group-qualified name cannot be forged by splitting a group and a name otherwise.
	// It is read and held to that form, never derived and used.
	wantNamespace := h.namespaceOf(name)

	switch {
	case info.State != "complete" || info.Type != "subvolume":
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s is %q, %q, not a complete subvolume", name,
			info.State, info.Type)
	case info.Namespace == "":
		return subvolumeInfo{}, fmt.Errorf("%w: the home %s has no isolated RADOS namespace, so its key "+
			"would reach the whole data pool; it is refused, never repaired", ErrIsolationUnproved, name)
	case info.Namespace != wantNamespace:
		return subvolumeInfo{}, fmt.Errorf("%w: the home %s's RADOS namespace %q does not name its group, so "+
			"another group's provisioning identity could be given a key to it; credential homes need a "+
			"cluster whose volumes module puts the group in the namespace (Ceph 20 does, 19 does not)",
			ErrIsolationUnproved, name, info.Namespace)
	case info.DataPool == "":
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s names no data pool", name)
	case string(info.BytesQuota) != size:
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s's quota is %s, not the %s billet set", name,
			info.BytesQuota, size)
	case !strings.HasPrefix(info.Path, "/volumes/"+h.cfg.Group+"/"+name+"/") || path.Clean(info.Path) != info.Path:
		return subvolumeInfo{}, fmt.Errorf("ceph: the home %s's path is not under its group", name)
	}

	return info, nil
}

// provedKey reads the entity's key with its caps, and returns the key only if the
// caps are exactly the three a confined home's key carries.
//
// EXACTLY, NOT AT LEAST. A cap added beside these (an `allow *` on mon, a `p` or
// `s` on mds, a second pool) widens the key, and a reader that checks only for the
// expected caps' presence would hand it out.
func (h *Homes) provedKey(ctx context.Context, entity string, info subvolumeInfo) (agentauth.Secret, error) {
	out, err := h.cmd(ctx, "auth", "get", "client."+entity)
	if err != nil {
		return "", fmt.Errorf("%w: its key could not be read back: %w", ErrIsolationUnproved, err)
	}

	// THE OUTPUT CARRIES THE KEY, so nothing below quotes it.
	var got []struct {
		Entity string            `json:"entity"`
		Key    string            `json:"key"`
		Caps   map[string]string `json:"caps"`
	}
	if err := json.Unmarshal(out, &got); err != nil || len(got) != 1 {
		return "", fmt.Errorf("%w: `auth get` did not answer with one entity", ErrIsolationUnproved)
	}

	if got[0].Entity != "client."+entity {
		return "", fmt.Errorf("%w: `auth get` answered for another entity", ErrIsolationUnproved)
	}

	want := map[string]string{
		"mds": "allow rw path=" + info.Path,
		"mon": "allow r",
		"osd": "allow rw pool=" + info.DataPool + " namespace=" + info.Namespace,
	}
	if !maps.Equal(got[0].Caps, want) {
		return "", fmt.Errorf("%w: client.%s carries caps %v, and a confined home's key carries exactly %v",
			ErrIsolationUnproved, entity, got[0].Caps, want)
	}

	return agentauth.Secret(got[0].Key), nil
}

// monitors reads the cluster's fsid and its monitors' msgr2 addresses, refusing a
// monitor a guest could not reach.
// Where is the cluster, volume and group these homes are in, by the cluster's own
// fsid as its monitors answer it, never by the path of a configuration that could name
// another cluster tomorrow. The fsid alone: whether a guest could reach the monitors is
// Ensure's question, and a monitor map that changed since a key was given must not hold
// that key's revocation.
func (h *Homes) Where(ctx context.Context) (string, error) {
	// UNDER A PIN, THE PINNED PLACE (#2369): every command the operation runs reaches its cluster alone.
	if p := pinOf(ctx, h); p != nil {
		return h.WhereOf(p.fsid), nil
	}

	out, err := h.cmd(ctx, "mon", "dump")
	if err != nil {
		return "", fmt.Errorf("ceph: read the cluster's fsid: %w", err)
	}

	// ONE FSID, read strictly (oneString): a removal is admitted and proved at the cluster it names, and an answer
	// naming two would be read as either.
	fsid, err := oneString(out, "fsid")
	if err != nil || !fsidRe.MatchString(fsid) {
		return "", errors.New("ceph: the monitor map names no fsid")
	}

	return h.WhereOf(fsid), nil
}

// WhereOf is Where's answer for the cluster fsid names: what a home given there says of
// where it was given.
func (h *Homes) WhereOf(fsid string) string {
	return "cephfs " + fsid + " " + h.cfg.FS + "/" + h.cfg.Group
}

// fsidRe is a cluster's fsid, a UUID.
var fsidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (h *Homes) monitors(ctx context.Context) (string, []netip.AddrPort, error) {
	out, err := h.cmd(ctx, "mon", "dump")
	if err != nil {
		return "", nil, fmt.Errorf("ceph: read the monitors: %w", err)
	}

	var dump struct {
		FSID string `json:"fsid"`
		Mons []struct {
			Name        string `json:"name"`
			PublicAddrs struct {
				Addrvec []struct {
					Type string `json:"type"`
					Addr string `json:"addr"`
				} `json:"addrvec"`
			} `json:"public_addrs"`
		} `json:"mons"`
	}
	if err := json.Unmarshal(out, &dump); err != nil {
		return "", nil, errors.New("ceph: the monitor map is not what `mon dump` prints")
	}

	var monitors []netip.AddrPort

	for _, mon := range dump.Mons {
		found := false

		for _, a := range mon.PublicAddrs.Addrvec {
			if a.Type != "v2" {
				continue
			}

			addr, err := netip.ParseAddrPort(a.Addr)
			if err != nil {
				return "", nil, fmt.Errorf("ceph: monitor %s's address is not an address and port", mon.Name)
			}

			// IPv4 ALONE, as a guest's document holds a home's monitors (agentauth.Home): a
			// guest's network is IPv4, and a dual-stack monitor's other address is passed over.
			if !addr.Addr().Is4() || addr.Port() == 0 {
				continue
			}

			// WHETHER A GUEST REACHES IT IS ITS NODE'S QUESTION, asked of the home it is
			// handed against its own node.ceph.homes.public_network: the control plane
			// serves nodes at every site.
			monitors = append(monitors, addr)
			found = true
		}

		// msgr2 BECAUSE THE MOUNT ASKS FOR ms_mode=secure, which only msgr2 speaks, and IPv4
		// because a guest's network is.
		if !found {
			return "", nil, fmt.Errorf("ceph: monitor %s has no IPv4 msgr2 address, and a home is mounted over msgr2 "+
				"from a guest whose network is IPv4", mon.Name)
		}
	}

	if len(monitors) == 0 {
		return "", nil, errors.New("ceph: the monitor map names no monitor")
	}

	return dump.FSID, monitors, nil
}

// Revoke ends the key compute mounted an owner's home with: the key is removed, its
// sessions are evicted, and the key's absence is then proved. The owner's other keys,
// their other workspaces', are untouched.
//
// THE KEY FIRST. An eviction blocklists the sessions open now, and a guest still
// holding a valid key mounts again under a new nonce the blocklist does not name;
// with the key gone first, nothing can open a session the eviction then misses.
//
// AND PROVED GONE, NOT INFERRED. The volumes module answers ENOENT both for an auth
// id it no longer has and for a subvolume or group it cannot find, and neither says
// the cephx entity is gone, so `auth get` must answer that it does not exist.
//
// WHAT IT DOES NOT END: the volumes module evicts a session only when the root its
// client reported is the subvolume's own path, so a guest that mounted a directory
// inside its home keeps that session, and a RADOS client keeps the tickets it holds,
// until they lapse (an hour by default) or its guest is gone. Fencing those needs an
// MDS-capable identity the control plane does not hold; a workspace's own destruction ends
// them, so a compute's key is revoked once its VMM is proved gone.
func (h *Homes) Revoke(ctx context.Context, owner agentauth.Owner, compute string) error {
	if err := owner.Validate(); err != nil {
		return err
	}

	if !computeRe.MatchString(compute) {
		return ErrNotACompute
	}

	name := h.Name(owner)
	entity := h.Entity(name, compute)

	// ONE CLUSTER FOR EVERY STEP (#2369): the key removed and its absence proved where the revocation began.
	ctx, _, err := h.PinWhere(ctx)
	if err != nil {
		return err
	}

	// ENOENT IS AN ANSWER: a second deauthorize says the auth id does not exist
	// (measured), and so does one of a home never authorized.
	if _, err := h.cmd(ctx, "fs", "subvolume", "deauthorize", h.cfg.FS, name, entity, "--group_name",
		h.cfg.Group); err != nil && !exitedWith(err, exitENOENT) {
		return fmt.Errorf("ceph: remove the home %s's key: %w", name, err)
	}

	// ANY OTHER FAILURE OF THE EVICTION IS COULD-NOT-TELL. With no session it answers 0
	// (measured); ENOENT says the subvolume, group or volume was not found, which
	// evicted nothing, and is an answer only once the group is read and the subvolume
	// is not in it: an owner's first start whose Ensure failed before the subvolume was
	// made holds no session to evict, and its release would otherwise never be proved.
	if _, err := h.cmd(ctx, "fs", "subvolume", "evict", h.cfg.FS, name, "--group_name", h.cfg.Group,
		"--auth_id", entity); err != nil {
		if !exitedWith(err, exitENOENT) {
			return fmt.Errorf("ceph: could not tell whether the home %s's sessions were evicted: %w", name, err)
		}

		if absentErr := h.subvolumeAbsent(ctx, name); absentErr != nil {
			return fmt.Errorf("ceph: could not tell whether the home %s's sessions were evicted: %w", name,
				errors.Join(err, absentErr))
		}
	}

	// THE OUTPUT OF A KEY THAT IS STILL THERE CARRIES IT, and is dropped unread.
	_, err = h.cmd(ctx, "auth", "get", "client."+entity)

	switch {
	case err == nil:
		return fmt.Errorf("ceph: client.%s still exists after its home was deauthorized, so its key still "+
			"works", entity)
	case exitedWith(err, exitENOENT):
		return nil
	default:
		return fmt.Errorf("ceph: could not tell whether client.%s is gone: %w", entity, err)
	}
}

// groupThere is nil only on the cluster's word that the homes' group is there: `fs subvolumegroup getpath`
// exiting 0 with exactly what it prints with --format json, the group's own path, `/volumes/<group>`, between two
// newlines (measured on 20.2.3, 2026-12-18, #2278). An answer that says anything else is could-not-tell, never the group there, so an
// ENOENT read after it is never taken for a subvolume's absence.
func (h *Homes) groupThere(ctx context.Context) error {
	out, err := h.cmd(ctx, "fs", "subvolumegroup", "getpath", h.cfg.FS, h.cfg.Group)

	switch {
	case err != nil:
		return fmt.Errorf("the group %s in %s could not be read: %w", h.cfg.Group, h.cfg.FS, err)
	case string(out) != "\n/volumes/"+h.cfg.Group+"\n":
		return fmt.Errorf("the group %s in %s was answered with a path that is not its own", h.cfg.Group, h.cfg.FS)
	}

	return nil
}

// subvolumeAbsent is nil only on proof the home name is no subvolume of a group that
// is there: the group read, and the subvolume's own read answering ENOENT.
func (h *Homes) subvolumeAbsent(ctx context.Context, name string) error {
	if err := h.groupThere(ctx); err != nil {
		return err
	}

	_, err := h.cmd(ctx, "fs", "subvolume", "info", h.cfg.FS, name, "--group_name", h.cfg.Group)

	switch {
	case err == nil:
		return fmt.Errorf("the home %s answered `info`, so it is not proved absent", name)
	case exitedWith(err, exitENOENT):
		return nil
	default:
		return fmt.Errorf("the home %s could not be read: %w", name, err)
	}
}

// HomesReport is what Check found, printed by `billet check` whether or not it
// passed.
type HomesReport struct {
	FS        string
	Group     string
	DataPools []string
	// PoolQuota is each data pool's quota in bytes, 0 for none.
	PoolQuota map[string]int64
	Monitors  []netip.AddrPort
	// Removal is nil when a home can be removed (RemovalAvailable): ErrRemovalUnavailable
	// for an identity without the cap, or could-not-tell. It fails no check.
	Removal error

	// HostLoss is what losing one of the cluster's hosts would do to the homes (#1156): advisory, and not
	// Judged where Check returned before it was asked, which is could-not-tell.
	HostLoss HomesHostLoss
}

// Check proves what the control plane needs before it provisions a home: the volume and the
// group are there, every data pool carries a quota, the monitors speak msgr2, and the
// provisioning identity cannot read another entity's key.
//
// A FAILED READ IS NOT A PASS. Every question here is yes, no or could not tell,
// and the last fails the check the way no does.
func (h *Homes) Check(ctx context.Context) (HomesReport, error) {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, _, pinErr := h.PinWhere(ctx)
	if pinErr != nil {
		return HomesReport{}, pinErr
	}

	report := HomesReport{FS: h.cfg.FS, Group: h.cfg.Group, PoolQuota: map[string]int64{}}

	pools, err := h.dataPools(ctx)
	if err != nil {
		return report, err
	}

	report.DataPools = pools

	var errs []error

	if err := h.checkRelease(ctx); err != nil {
		errs = append(errs, err)
	}

	// A HOME'S QUOTA IS ENFORCED BY ITS CLIENT, and its client is guest root holding
	// RADOS write access to its namespace, which writes past it (measured). The pool
	// quota is what bounds the homes, all together, short of the other pools.
	for _, pool := range pools {
		quota, err := h.poolQuota(ctx, pool)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		report.PoolQuota[pool] = quota
		if quota <= 0 {
			errs = append(errs, fmt.Errorf("ceph: the homes data pool %s has no quota, so one guest could fill "+
				"it and the cluster under it; set one with `ceph osd pool set-quota %s max_bytes <bytes>`",
				pool, pool))
		}
	}

	if _, err := h.cmd(ctx, "fs", "subvolumegroup", "getpath", h.cfg.FS, h.cfg.Group); err != nil {
		errs = append(errs, fmt.Errorf("ceph: the group %s in %s could not be read; it must exist, and %s's "+
			"mgr caps must name it: %w", h.cfg.Group, h.cfg.FS, h.cfg.User, err))
	}

	if err := h.checkVolumeAlone(ctx); err != nil {
		errs = append(errs, err)
	}

	if _, monitors, err := h.monitors(ctx); err != nil {
		errs = append(errs, err)
	} else {
		report.Monitors = monitors
	}

	errs = append(errs, h.checkNarrow(ctx)...)

	// ADVISORY: an identity provisioned before removal was still makes and revokes homes.
	report.Removal = h.RemovalAvailable(ctx)

	// BUT NOT WHERE GENERATIONS WERE GIVEN (#2244): an identity whose caps no longer move a home's
	// generation, in a group whose homes were given them, gives homes again without moving it, so a
	// removal a restored ledger puts back could be carried out against a home given since. Asked
	// whatever the removal's probe said, and proved by the generation's own commands: anything but
	// their proof, where the marker is there or could not be read, fails the check.
	switch given, err := h.generationsGiven(ctx); {
	case err != nil:
		errs = append(errs, fmt.Errorf("ceph: whether this group's homes were given generations could not be "+
			"told: %w", err))
	case given:
		if err := h.generationsMovable(ctx); err != nil {
			errs = append(errs, fmt.Errorf("ceph: this group's homes were given generations (%s is there), and "+
				"%s is not proved to move them, so a home given now could keep the one it has and a removal a "+
				"restored ledger puts back be carried out against it: give %s the caps again "+
				"(ceph.ProvisioningCaps): %w", generationsMarker, h.cfg.User, h.cfg.User, err))
		}
	}

	// LAST, AND BOUNDED: it is advisory, and takes no time from what the check is decided by.
	report.HostLoss = h.HostLoss(ctx)

	return report, errors.Join(errs...)
}

// checkVolumeAlone proves the volume was made for this deployment's homes (its
// pools carry the marker) and holds this deployment's group and nothing else: no
// other group and no subvolume outside a group.
//
// THE VOLUME IS THE BOUNDARY AGAINST THE PROVISIONING IDENTITY ITSELF. Its caps cannot
// require `--namespace-isolated` (a cap naming namespace_isolated=true refused even
// an isolated create, measured), so a host that lost the provisioning key could
// create an unisolated subvolume in its group, authorize a key under its prefix and
// be given a pool-wide OSD cap: every object in the volume's data pool. That is
// only this deployment's homes, whose keys that identity can read already, as long as
// the volume holds nothing else.
func (h *Homes) checkVolumeAlone(ctx context.Context) error {
	if err := h.checkMarked(ctx); err != nil {
		return err
	}

	var groups []struct {
		Name string `json:"name"`
	}

	out, err := h.cmd(ctx, "fs", "subvolumegroup", "ls", h.cfg.FS)
	if err != nil {
		return fmt.Errorf("ceph: could not list the groups in %s: %w", h.cfg.FS, err)
	}

	if err := json.Unmarshal(out, &groups); err != nil {
		return fmt.Errorf("ceph: the groups in %s are not what `fs subvolumegroup ls` prints", h.cfg.FS)
	}

	for _, g := range groups {
		if g.Name != h.cfg.Group {
			return fmt.Errorf("ceph: the volume %s holds the group %q beside %s; credential homes need a volume "+
				"of their own, because the provisioning identity could reach every object in it",
				h.cfg.FS, g.Name, h.cfg.Group)
		}
	}

	if len(groups) != 1 {
		return fmt.Errorf("ceph: the volume %s does not hold the group %s", h.cfg.FS, h.cfg.Group)
	}

	var ungrouped []json.RawMessage

	out, err = h.cmd(ctx, "fs", "subvolume", "ls", h.cfg.FS)
	if err != nil {
		return fmt.Errorf("ceph: could not list the subvolumes outside a group in %s: %w", h.cfg.FS, err)
	}

	if err := json.Unmarshal(out, &ungrouped); err != nil {
		return fmt.Errorf("ceph: the subvolumes in %s are not what `fs subvolume ls` prints", h.cfg.FS)
	}

	if len(ungrouped) > 0 {
		return fmt.Errorf("ceph: the volume %s holds %d subvolumes outside a group; credential homes need a "+
			"volume of their own", h.cfg.FS, len(ungrouped))
	}

	return nil
}

// minHomesRelease is the oldest Ceph whose volumes module puts a subvolume's group
// in its RADOS namespace: 20.2.0 did and 19.2.3 did not (measured 2026-11-30). Ensure
// refuses a home whose namespace does not, whatever the release says; this says so
// before a workspace asks.
const minHomesRelease = 20

// checkRelease proves every manager runs a release whose volumes module qualifies a
// namespace by its group.
func (h *Homes) checkRelease(ctx context.Context) error {
	out, err := h.cmd(ctx, "versions")
	if err != nil {
		return fmt.Errorf("ceph: could not read the managers' release: %w", err)
	}

	var versions struct {
		Mgr map[string]int `json:"mgr"`
	}
	if err := json.Unmarshal(out, &versions); err != nil || len(versions.Mgr) == 0 {
		return errors.New("ceph: `versions` did not say which release the managers run")
	}

	for v := range versions.Mgr {
		major, ok := releaseMajor(v)
		if !ok {
			return fmt.Errorf("ceph: could not read a manager's release from %q", v)
		}

		if major < minHomesRelease {
			return fmt.Errorf("ceph: a manager runs %s, and credential homes need Ceph %d or later, whose "+
				"volumes module puts each home's group in its RADOS namespace; on an earlier one, another "+
				"group's identity could be given a key to a home", strings.Fields(v)[2], minHomesRelease)
		}
	}

	return nil
}

// releaseMajor reads the major release from `ceph version 20.2.0 (...) tentacle ...`.
func releaseMajor(v string) (int, bool) {
	fields := strings.Fields(v)
	if len(fields) < 3 || fields[0] != "ceph" || fields[1] != "version" {
		return 0, false
	}

	major, _, _ := strings.Cut(fields[2], ".")

	n, err := strconv.Atoi(major)

	return n, err == nil
}

// dataPools reads the volume's data pools.
func (h *Homes) dataPools(ctx context.Context) ([]string, error) {
	data, _, err := h.volumePools(ctx)

	return data, err
}

// volumePools reads the volume's data pools and its metadata pool.
func (h *Homes) volumePools(ctx context.Context) ([]string, string, error) {
	out, err := h.cmd(ctx, "fs", "ls")
	if err != nil {
		return nil, "", fmt.Errorf("ceph: list the volumes: %w", err)
	}

	var volumes []struct {
		Name         string   `json:"name"`
		MetadataPool string   `json:"metadata_pool"`
		DataPools    []string `json:"data_pools"`
	}
	if err := json.Unmarshal(out, &volumes); err != nil {
		return nil, "", errors.New("ceph: the volume list is not what `fs ls` prints")
	}

	for _, v := range volumes {
		if v.Name == h.cfg.FS {
			if len(v.DataPools) == 0 || v.MetadataPool == "" {
				return nil, "", fmt.Errorf("ceph: the volume %s names no data pool or no metadata pool", h.cfg.FS)
			}

			return v.DataPools, v.MetadataPool, nil
		}
	}

	return nil, "", fmt.Errorf("ceph: there is no CephFS volume %s; create it with `ceph fs volume create %s`",
		h.cfg.FS, h.cfg.FS)
}

// OwnerMarker is the pool application key the host role sets on a homes volume's
// pools when it creates the volume, to the group, and that nothing but an
// administrator can set (the provisioning identity is refused, measured).
const OwnerMarker = "billet_homes"

// checkMarked proves every pool of the volume carries billet's marker for this
// group: the positive evidence that the volume was made for these homes, which a
// listing of subvolumes is not (files at a volume's root are in no listing).
func (h *Homes) checkMarked(ctx context.Context) error {
	data, meta, err := h.volumePools(ctx)
	if err != nil {
		return err
	}

	for _, pool := range append(slices.Clone(data), meta) {
		out, err := h.cmd(ctx, "osd", "pool", "application", "get", pool)
		if err != nil {
			return fmt.Errorf("ceph: could not read the applications of %s: %w", pool, err)
		}

		var apps map[string]map[string]string
		if err := json.Unmarshal(out, &apps); err != nil {
			return fmt.Errorf("ceph: the applications of %s are not what `osd pool application get` prints", pool)
		}

		if got := apps["cephfs"][OwnerMarker]; got != h.cfg.Group {
			return fmt.Errorf("ceph: the pool %s of %s is not marked billet's homes volume for group %s (cephfs %s "+
				"is %q); billet's homes need a volume made for them, which the host role marks with `ceph osd pool "+
				"application set %s cephfs %s %s`", pool, h.cfg.FS, h.cfg.Group, OwnerMarker, got, pool, OwnerMarker,
				h.cfg.Group)
		}
	}

	return nil
}

func (h *Homes) poolQuota(ctx context.Context, pool string) (int64, error) {
	out, err := h.cmd(ctx, "osd", "pool", "get-quota", pool)
	if err != nil {
		return 0, fmt.Errorf("ceph: read the quota of %s: %w", pool, err)
	}

	var q struct {
		MaxBytes *int64 `json:"quota_max_bytes"`
	}
	if err := json.Unmarshal(out, &q); err != nil || q.MaxBytes == nil {
		return 0, fmt.Errorf("ceph: the quota of %s is not what `osd pool get-quota` prints", pool)
	}

	return *q.MaxBytes, nil
}

// checkAbsentSubvolume names no home: a home is h and 32 hex digits.
const checkAbsentSubvolume = "billet-check-absent"

// checkNarrow proves the provisioning identity is not an administrator, on both
// sides of its caps: the monitors must refuse it another entity's key and the list
// of every entity, and the manager must refuse it an authorize outside its homes'
// prefix and a listing of every volume (each answered EACCES with these caps,
// 2026-11-30). An identity with `mgr "allow *"` passes the first two and fails the
// last two.
//
// FUNCTIONAL, because the identity cannot read its own caps (its `auth get` names
// only its homes' prefix), so what it can do is asked of the cluster directly.
// Refused is EACCES and nothing else: any other failure could not tell.
func (h *Homes) checkNarrow(ctx context.Context) []error {
	var errs []error

	for _, probe := range []struct {
		what    string
		command []string
	}{
		{"read client.admin's key", []string{"auth", "get", "client.admin"}},
		{"list every entity", []string{"auth", "ls"}},
		// A KEY JUST PAST ITS PREFIX: refused by `entity prefix client.billet-home-
		// <fs>-<group>-`, answered ENOENT by any wider prefix.
		{"read a key outside its homes' prefix", []string{"auth", "get",
			"client." + strings.TrimSuffix(EntityPrefix(h.cfg.FS, h.cfg.Group), "-") + "x-probe"}},
		// A GROUP JUST PAST ITS OWN: refused by `group_name=<group>`, answered ENOENT
		// by caps that name the volume alone.
		{"reach another group", []string{"fs", "subvolumegroup", "getpath", h.cfg.FS, h.cfg.Group + "x"}},
		// AN ID OUTSIDE ITS PREFIX, FOR A SUBVOLUME NO HOME IS NAMED: refused (EACCES)
		// by an authorize cap with `auth_id prefix`, and answered ENOENT by one
		// without, which could be made to hand out client.admin's key. Harmless
		// either way, because the subvolume does not exist.
		{"authorize a key outside its homes' prefix", []string{"fs", "subvolume", "authorize", h.cfg.FS,
			checkAbsentSubvolume, "billet-check-probe", "--group_name", h.cfg.Group, "--access_level", "r"}},
		{"list every volume", []string{"fs", "volume", "ls"}},
		// A REMOVAL IN ANOTHER GROUP, of a subvolume no home is named: refused by `rm`'s
		// `group_name=<group>`, and by an identity without `rm` at all; answered ENOENT by
		// caps that name the volume alone, which could remove another deployment's group's
		// homes. Harmless either way, because the subvolume does not exist.
		{"remove a subvolume in another group", []string{"fs", "subvolume", "rm", h.cfg.FS, checkAbsentSubvolume,
			"--group_name", h.cfg.Group + "x"}},
		// A GUARD'S REMOVAL IN ANOTHER GROUP: refused by `snapshot rm`'s `group_name=<group>`, and by an
		// identity without it (measured EACCES either way, 20.2.3, 2026-12-19); answered ENOENT by caps naming
		// the volume alone, which could strip another deployment's homes of their guards.
		{"remove a snapshot in another group", []string{"fs", "subvolume", "snapshot", "rm", h.cfg.FS,
			checkAbsentSubvolume, guardPrefix + "probe", "--group_name", h.cfg.Group + "x"}},
	} {
		_, err := h.cmd(ctx, probe.command...)

		switch {
		case err == nil:
			// THE ANSWER CARRIED SOMEONE ELSE'S KEY, and it is dropped unread.
			errs = append(errs, fmt.Errorf("ceph: %s can %s, so a host holding it holds every home's key and "+
				"more; give it only the caps `billet check` and the operating page name", h.cfg.User, probe.what))
		case exitedWith(err, exitEACCES):
		default:
			errs = append(errs, fmt.Errorf("ceph: could not tell whether %s can %s: %w", h.cfg.User, probe.what, err))
		}
	}

	return errs
}

// provisioningCommands are the volumes module's commands the control plane runs: Ensure's,
// Revoke's, Remove's (#1465), the guard's and the generation's (#2244), the listing of a home's
// keys its ledger forgot (#1279) and Check's, and no other. An identity granted these before Remove's was, or before
// the guard's, is still accepted: its homes are made and revoked as before, unguarded, and
// Check reports their removal unavailable (RemovalAvailable).
var provisioningCommands = []string{"fs subvolume create", "fs subvolume info", "fs subvolume authorize",
	"fs subvolume deauthorize", "fs subvolume evict", "fs subvolume rm", "fs subvolumegroup getpath",
	"fs subvolume snapshot create", "fs subvolume snapshot rm", "fs subvolume snapshot ls",
	"fs subvolume metadata set", "fs subvolume metadata get", "fs subvolume authorized_list"}

// guardCommands are the commands the current caps add to those from before guards: a home's guard
// and generation (#2244), and the read-only listing of a home's keys (#1279), granted with them so
// an identity's caps change once.
var guardCommands = []string{"fs subvolume snapshot create", "fs subvolume snapshot rm", "fs subvolume snapshot ls",
	"fs subvolume metadata set", "fs subvolume metadata get", "fs subvolume authorized_list"}

// volumeCommands are the listings Check reads to prove the volume is this
// deployment's alone, granted in the volume and no further.
var volumeCommands = []string{"fs subvolumegroup ls", "fs subvolume ls"}

// ProvisioningCaps is the caps the provisioning identity needs and no more, for
// the operating page and the host role: read-only monitors plus `auth get` on its
// homes' keys, the volumes module's commands in its own volume and group, and the
// two listings of the volume Check reads.
//
// AUTHORIZE NAMES ONLY ITS HOMES' KEYS. With `--tenant_id` and
// `--allow-existing-id`, `authorize` adds a subvolume's caps to an entity that
// already exists and prints that entity's key: measured on 20.2.0 (2026-11-30), an
// identity whose authorize cap named only the volume and group was handed
// client.admin's key that way. `auth_id prefix` confines it to client.billet-home-
// <group>-, and an authorize of any other id is refused (EACCES, measured).
func ProvisioningCaps(fs, group string) (string, string) {
	return provisioningCaps(fs, group, provisioningCommands)
}

// ProvisioningCapsBeforeRemoval is the caps an identity was granted before a home could be
// removed (#1465): ProvisioningCapsBeforeGuard without `fs subvolume rm`. The host role accepts an
// identity holding exactly these, which still makes and revokes homes, and says how to add
// the caps; it never sets an identity's caps itself.
func ProvisioningCapsBeforeRemoval(fs, group string) (string, string) {
	return provisioningCaps(fs, group, slices.DeleteFunc(slices.Clone(provisioningCommands), func(c string) bool {
		return c == "fs subvolume rm" || slices.Contains(guardCommands, c)
	}))
}

// ProvisioningCapsBeforeGuard is the caps an identity was granted before homes were guarded
// (#2244): ProvisioningCaps without the guard's and the generation's commands. The host role
// accepts an identity holding exactly these, whose homes are made unguarded and none removed,
// and says how to add the caps.
func ProvisioningCapsBeforeGuard(fs, group string) (string, string) {
	return provisioningCaps(fs, group, slices.DeleteFunc(slices.Clone(provisioningCommands), func(c string) bool {
		return slices.Contains(guardCommands, c)
	}))
}

func provisioningCaps(fs, group string, commands []string) (string, string) {
	mon := `allow r, allow command "auth get" with entity prefix client.` + EntityPrefix(fs, group)

	grants := make([]string, 0, len(commands)+len(volumeCommands))
	for _, c := range commands {
		grant := `allow command "` + c + `" with vol_name=` + fs + ` group_name=` + group
		if c == "fs subvolume authorize" {
			grant += ` auth_id prefix ` + EntityPrefix(fs, group)
		}

		grants = append(grants, grant)
	}

	for _, c := range volumeCommands {
		grants = append(grants, `allow command "`+c+`" with vol_name=`+fs)
	}

	return mon, strings.Join(grants, ", ")
}
