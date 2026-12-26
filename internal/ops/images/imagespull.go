package images

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs" // aliased: `fs` in this package is the flag set every command builds
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/imagesource"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// DefaultStagingDir is where a pull unpacks before it imports.
//
// /var/tmp RATHER THAN /tmp, AND THIS IS NOT PEDANTRY. /tmp is tmpfs on most
// modern distributions — it is RAM — and a guest image decompresses to four
// gigabytes. Staging there on a machine with 8GB would either exhaust memory or
// push the box into swap partway through an import that holds a cluster-wide
// lock. /var/tmp is disk-backed by convention and survives across reboots, which
// is also what the FHS says it is for.
const DefaultStagingDir = "/var/tmp/billet-images"

// DefaultKernelDir is kept as the CLI package's name for the shared config
// default. Image pull, verification, and provider launch must resolve one place.
//
// DURABLE, UNLIKE THE STAGING DIRECTORY. The kernel and the root filesystem are a
// matched pair -- a generation booted with a different kernel fails in the middle
// of somebody's job -- so the kernel has to outlive the pull that fetched it, for
// as long as any generation built against it can still be booted.
//
// The first version of this reported the kernel's path inside the staging
// directory, which is removed when the pull finishes. It told the operator to
// point node.firecracker.kernel_image at a file it had just deleted. Found by
// running it against a real cluster; nothing in the code could have said so.
const DefaultKernelDir = config.DefaultKernelDir

// generationPublisher is what a pull needs from the cluster: the one call that makes
// this machine's work visible to every other node.
//
// AN INTERFACE SO THE BOUNDARY IS TESTABLE. The property that matters is not what
// ImportGeneration does but WHEN the pull is allowed to reach it — never before the
// kernel it will name is durable on this disk — and that is only observable if a
// test can fail a local step and then ask whether anything remote was attempted.
type generationPublisher interface {
	ImportCompletedGeneration(
		ctx context.Context,
		image, rawPath, machine, runnerVersion, kernel, guestContract string,
		components *ceph.GenerationComponents,
		owedBy string,
		now time.Time,
	) (string, error)
	ImportCompletionRoot(
		ctx context.Context,
		image, rawPath, machine, runnerVersion, kernel, guestContract, owner string,
		now time.Time,
	) (string, error)
	SweepGenerationMaps(ctx context.Context) error
	// RemoveDeadPublishLock removes a publish lock a process proved gone left held (#1536).
	RemoveDeadPublishLock(ctx context.Context, cookie, store string, wrote []string) (bool, error)
	LearnArchitectures(ctx context.Context, image string) ([]ceph.ArchLearned, error)
	CheckImportArch(ctx context.Context, image, machine string) error
}

// openGenerationPublisher builds the cluster client this config names, holding
// the host's generation-map lock the node's own read-only maps are taken under.
var openGenerationPublisher = func(cfg *config.Config) (generationPublisher, error) {
	return ceph.New(*cfg.Node.Ceph, app.GenerationMapLock(cfg)...)
}

// kernelInstaller is the durable install the pull performs before it publishes.
//
// A PACKAGE VARIABLE SO A TEST CAN BREAK ONE STEP OF THE REAL COMMAND. Every failure
// it stands in for — a full disk, a read-only remount, an I/O error on fsync — is
// real and none can be provoked from a test otherwise, and the thing being proved is
// what cmdImagesPull does NEXT when one happens.
var kernelInstaller = durablefile.Installer{}

// importJudgement is whether a pull may import its image: the components this node
// accepts, or why it installs the kernel alone.
type importJudgement struct {
	accepted []config.ImageComponent
	refused  error
}

// kernelAlone says the pull imports no generation.
func (j importJudgement) kernelAlone() bool {
	return j.refused != nil
}

// cmdImagesPull fetches a published guest image and publishes it as a generation.
//
// THE STAGES ARE SEPARATE ON PURPOSE: fetch, verify, unpack, import. The obvious
// shape — streaming the download straight into `rbd import` — imports unverified
// bytes into shared storage, where undoing it is a cluster operation rather than
// deleting a file. Staging costs one disk write and makes every failure before
// the import a no-op.
func cmdImagesPull(ctx context.Context, env cli.Env, args []string) error {
	// THE PULL'S BUDGET ENDS IT WITH A CAUSE (#1577), armed once its manifest says how much
	// it publishes, so what it was doing when the budget ran out is said beside why.
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)

	err := pullImage(ctx, env, args, end)
	for _, bound := range []error{errPullBudget, errNoManifest} {
		if err != nil && errors.Is(context.Cause(ctx), bound) && !errors.Is(err, bound) {
			return fmt.Errorf("%w: %w", bound, err)
		}
	}

	return err
}

// refuseBesideDownloadOnly refuses the flags that say what to do with an image a
// --download-only pull never imports, or whose files are on this disk already.
func refuseBesideDownloadOnly(fs *flag.FlagSet) error {
	var named []string

	fs.Visit(func(f *flag.Flag) {
		if slices.Contains([]string{"from", "verify", "result-file", "keep-staging",
			"allow-stale", "completion-wait"}, f.Name) {
			named = append(named, "--"+f.Name)
		}
	})

	if len(named) == 0 {
		return nil
	}

	return fmt.Errorf("billet images pull: --download-only imports nothing, so it goes with none of %s",
		strings.Join(named, ", "))
}

// pullImage is cmdImagesPull, ended by end with errPullBudget once its budget runs out.
func pullImage(ctx context.Context, env cli.Env, args []string, end context.CancelCauseFunc) error {
	fs := cli.NewFlagSet("billet images pull", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	from := fs.String("from", "",
		"pull from a directory holding manifest.json and its assets, instead of over the network")
	source := fs.String("source", "",
		"where to fetch from, overriding the config and the built-in default")
	staging := fs.String("staging-dir", DefaultStagingDir,
		"where to unpack before importing; needs room for the decompressed image")
	keep := fs.Bool("keep-staging", false,
		"leave the downloaded and decompressed files behind for inspection")
	kernelDir := fs.String("kernel-dir", "",
		"where to keep the kernel this image is paired with (default: the node config)")
	allowStale := fs.Bool("allow-stale", false,
		"import even when github is refusing the baked runner; also skips asking github at all")
	verify := fs.Bool("verify", false,
		"boot the imported generation and promote it only after the guest proves it works")
	resultFile := fs.String("result-file", "",
		"write the exact imported generation here after every requested verification succeeds")
	signingIdentity := fs.String("signing-identity", "",
		"certificate SAN pattern a valid signature must carry (for a non-default source)")
	signingIssuer := fs.String("signing-issuer", "",
		"OIDC issuer that certificate must come from")
	skipSignature := fs.Bool("skip-signature-verification", false,
		"import without proving who published the manifest; for a source trusted by other means")
	completionWait := fs.Duration("completion-wait", defaultCompletionWait,
		"how long to give the microVM that installs the image's accepted components")
	downloadOnly := fs.Bool("download-only", false,
		"fetch and verify what the next pull of this image needs, keep it in the staging directory, and import nothing")
	budget := fs.Duration("budget", 0,
		"how long the whole pull may run; 0 sizes it from what the image publishes, a negative value sets none")

	rest, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	if *downloadOnly {
		if err := refuseBesideDownloadOnly(fs); err != nil {
			return err
		}
	}

	if *resultFile != "" {
		if err := os.Remove(*resultFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("billet images pull: cannot clear stale result file %s: %w",
				*resultFile, err)
		}
	}

	ctx, cfg, err := loadHeldConfig(ctx, *cfgPath)
	if err != nil {
		return err
	}

	// THE TART BACKEND ANSWERS THE SAME QUESTION DIFFERENTLY, and it is checked
	// before the Ceph requirement below — a tart node has no cluster, so without
	// this it was told to configure storage it must not have.
	if cfg.Node != nil && cfg.Node.Provider == config.ProviderTart {
		if *downloadOnly {
			return errors.New("billet images pull: --download-only is for a firecracker node; a tart node's pull " +
				"imports nothing beside what it downloads")
		}

		budgetSet := false
		fs.Visit(func(f *flag.Flag) { budgetSet = budgetSet || f.Name == "budget" })
		if budgetSet {
			return errors.New("billet images pull: --budget bounds a firecracker node's pull; a tart node's is tart's own")
		}

		return PullTartImages(ctx, env, cfg, rest)
	}

	// A DOCKER NODE MAKES A CONTAINER OF THE SAME IMAGE (ADR-037), and has no cluster
	// either.
	if cfg.Node != nil && cfg.Node.Provider == config.ProviderDocker {
		var set []string

		fs.Visit(func(f *flag.Flag) { set = append(set, f.Name) })

		if err := refuseFirecrackerFlags(set); err != nil {
			return err
		}

		return pullDockerImages(ctx, env, cfg, rest, dockerPullOptions{
			stage: stageOptions{
				from: *from, source: *source, staging: *staging,
				identity: *signingIdentity, issuer: *signingIssuer, skipSig: *skipSignature,
			},
			keep:           *keep,
			allowStale:     *allowStale,
			completionWait: *completionWait,
		})
	}

	if cfg.Node == nil || cfg.Node.Ceph == nil {
		return errors.New("billet images pull: this config names no ceph cluster, so there is " +
			"nowhere to import an image to")
	}

	// RESOLVED FROM THE NODE CONFIG, NOT FROM THE CONSTANT, and this used to default
	// straight to DefaultKernelDir -- which ignored node.firecracker.kernel_dir while
	// the reaper, configuredKernelName and the LAUNCH all honour it. A host that set
	// that key had its kernels installed where the launch does not look, so every
	// microVM on the new generation failed to start, and where the reaper does not
	// look either, so they accumulated forever. The ansible host role runs this
	// command with no --kernel-dir, so the packaged upgrade path reached it.
	//
	// nodeKernelDir is the one answer for the whole process, and it says so.
	//
	// CLEANED, since a launch joins a kernel's name onto it, and a join resolves ".." by name.
	launchDir := filepath.Clean(nodeKernelDir(cfg))

	if *kernelDir == "" {
		*kernelDir = launchDir
	} else if *kernelDir, err = overrideKernelDir(*kernelDir); err != nil {
		return err
	}

	// ELSEWHERE THAN THE NODE LAUNCHES FROM, a verification would fail once the image was downloaded and
	// imported, and one that did not would promote what this node cannot start (#2476).
	elsewhere := !sameDirectory(*kernelDir, launchDir)
	if elsewhere && *verify {
		return fmt.Errorf("billet images pull: --verify boots the image as this node would, with its kernel "+
			"from %s (node.firecracker.kernel_dir), and --kernel-dir puts it in %s; leave out one of the two",
			launchDir, *kernelDir)
	}

	// THE NODE'S OWN NAME FOR ITS OWN DIRECTORY from here, so a link given for it and moved during the pull
	// does not send the kernel where the node does not look.
	if !elsewhere {
		*kernelDir = launchDir
	}

	image := rest
	if image == "" {
		configured, err := FirecrackerTierImages(cfg)
		if err != nil {
			return err
		}
		if len(configured) > 1 {
			return fmt.Errorf("billet images pull: this deployment names %d distinct firecracker images; give the bare image name to refresh explicitly",
				len(configured))
		}
		if len(configured) == 1 {
			image = configured[0]
		}
		if name, generation, found := strings.Cut(image, "@"); found && generation == ceph.Verified {
			// A TIER NAMING @verified IS THE ORDINARY AUTOMATIC-UPDATE SHAPE. The pull
			// publishes a new generation of that image and verification advances the
			// alias; requiring an operator to repeat the bare name defeats the role's
			// ability to prepare an upgrade without deployment-specific knowledge.
			image = name
		}
	}

	if image == "" {
		if only, err := onlyOtherMachinesTiers(cfg); err == nil && only {
			return fmt.Errorf("billet images pull: no image name given, and every firecracker tier on "+
				"this node is another machine's than this %s host's, so it boots no image here", hostArch())
		}

		return errors.New("billet images pull: no image name given and no firecracker tier " +
			"names one")
	}

	// A GENERATION IS ASSIGNED BY THE IMPORT, never accepted from the caller: it
	// records when this cluster published the image, and a caller-chosen name would
	// let two different images share one.
	if strings.Contains(image, "@") {
		return fmt.Errorf("billet images pull: %q names a generation, and a pull assigns its "+
			"own; give the image name alone", image)
	}

	if err := refuseImageOfAnotherMachine(cfg, image); err != nil {
		return err
	}

	// BOUNDED FROM HERE, before the cluster is asked anything, by manifestBound (or a
	// smaller --budget) until the manifest sizes it; an explicit --budget counts from here.
	start := time.Now()
	var budgetTimer *time.Timer
	if *budget >= 0 {
		bound, cause := manifestBound, errNoManifest
		if *budget > 0 && *budget <= bound {
			bound, cause = *budget, errPullBudget
		}
		budgetTimer = time.AfterFunc(bound, func() { end(cause) })
	}
	defer func() {
		if budgetTimer != nil {
			budgetTimer.Stop()
		}
	}()

	store, err := openGenerationPublisher(cfg)
	if err != nil {
		return err
	}

	// ONE CLUSTER FOR THE WHOLE PULL (#2397), bound through its publisher before anything of the store is read or
	// removed: the dead locks it sweeps, its completion's cleanup and boot, its import and its verification all hold
	// to it, through every client they open. Could-not-tell, judged with the architectures' read below: a node that
	// has not registered goes on to its kernel, unbound.
	pinned, bindErr := pinStore(ctx, store)
	if bindErr == nil {
		ctx = pinned
	}

	// EVERY PUBLISH LOCK THIS PROCESS TAKES IS RECORDED, from its first (the architectures'
	// below), and one a killed process left is removed by its record before this one asks for
	// it, rather than every publisher refusing for six hours (#1536).
	releaseRecords := holdPublishLockRecords(env, publishLockRecordsDir(cfg))
	defer releaseRecords()

	// ONLY BOUND (#2397): a sweep of a store the pull could not bind to removes nothing, and forgets no record of
	// a lock it would have asked of another cluster.
	if bindErr == nil {
		sweepDeadPublishLocks(ctx, env, publishLockRecordsDir(cfg), store)
	}

	// BEFORE ANYTHING IS DOWNLOADED: an import the image's generations refuse is
	// known now, and a refresh that would meet it every day costs a gigabytes-long
	// download each time otherwise. The import judges again under the publish lock.
	//
	// EXCEPT ON A NODE THAT HAS NOT REGISTERED, whose first pull must still install
	// the kernel it needs to start, which imports nothing: there it is said, and the
	// pull goes on to the kernel alone, whatever this node accepts (#730).
	var unlearned error

	err = bindErr
	if err == nil {
		err = learnImageArchitectures(ctx, env, store, image)
	}

	if err != nil {
		registered, regErr := registeredWithItsControlPlane(cfg)
		if regErr != nil || registered {
			return err
		}

		unlearned = err
		fmt.Fprintf(env.Stdout, "warning: %v; this node has not registered, so the pull goes on to "+
			"install the kernel it needs to start, and any import judges again\n", err)
	}

	// REFUSED ONLY FOR A REASON THE KERNEL SURVIVES: a store the pull could not bind to,
	// whatever the schema (#2397); and for an image that leaves components out, an
	// acceptance this node has not recorded, or architectures it could not learn, even
	// though it accepts every component.
	unbound := importJudgement{refused: bindErr}
	judge := func(m *imagesource.Manifest) (importJudgement, error) {
		if unbound.kernelAlone() {
			return unbound, nil
		}

		if m.Schema != imagesource.SchemaV3 {
			return importJudgement{}, nil
		}

		accepted, err := acceptedComponents(cfg)

		switch {
		case errors.Is(err, errAcceptanceUnknown):
			return importJudgement{refused: err}, nil
		case err != nil:
			return importJudgement{}, fmt.Errorf("billet images pull: %w", err)
		}

		return importJudgement{accepted: accepted, refused: unlearned}, nil
	}

	var judged importJudgement

	manifest, dir, cleanup, forget, err := stageImage(ctx, env, cfg, stageOptions{
		from:     *from,
		source:   *source,
		staging:  *staging,
		identity: *signingIdentity,
		issuer:   *signingIssuer,
		skipSig:  *skipSignature,
		keepOnly: *downloadOnly,
		// JUDGED BEFORE THE DOWNLOAD, since the kernel is some fifty megabytes of an
		// image of many gigabytes, which a pull that imports nothing would fetch and
		// throw away.
		wanted: func(m *imagesource.Manifest) ([]imagesource.Asset, error) {
			var err error
			if judged, err = judge(m); err != nil {
				return nil, err
			}

			if judged.kernelAlone() {
				fmt.Fprintln(env.Stdout, "this pull imports no generation, so it fetches the image's kernel alone")

				return []imagesource.Asset{m.Kernel}, nil
			}

			return m.Downloads(), nil
		},
		onManifest: func(m *imagesource.Manifest) {
			if budgetTimer != nil {
				budgetTimer.Stop()
				budgetTimer = nil
			}
			switch {
			case *budget < 0:
			case *budget == 0:
				completion := *completionWait
				if *downloadOnly {
					completion = 0
				}
				b, what := pullBudget(m, completion), "what the image publishes"
				if judged.kernelAlone() {
					b, what = pullBudgetBase, "the kernel alone"
				}
				fmt.Fprintf(env.Stdout, "this pull may run %s, for %s\n", b.Round(time.Minute), what)
				budgetTimer = time.AfterFunc(b, func() { end(errPullBudget) })
			default:
				// WHAT IS LEFT OF IT, which may be nothing.
				budgetTimer = time.AfterFunc(max(*budget-time.Since(start), 0), func() { end(errPullBudget) })
			}
		},
	})
	if err != nil {
		return err
	}

	// EVERY PART IS IN THE STORE BY NOW, and this pull's own staging goes: the next pull
	// takes them from there, each only once its bytes hash to its digest again.
	if *downloadOnly {
		cleanup()
		fmt.Fprintf(env.Stdout, "%s: what its next pull needs is downloaded and verified; nothing was imported\n", image)

		return nil
	}

	// KEPT AFTER A COMPLETION WHOSE MICROVM WAS NOT PROVED GONE, because the file
	// it was given is still attached to it and may still be being written.
	keepStaging := *keep

	defer func() {
		if !keepStaging {
			cleanup()

			return
		}
		// AND MARKED KEPT, so no later pull's sweep removes what a microVM may still be
		// writing, or what an operator asked to inspect.
		if _, err := keepPullDir(dir); err != nil {
			fmt.Fprintf(env.Stderr, "warning: could not mark %s kept, so a later pull may remove it: %v\n", dir, err)
		}
	}()

	// REFUSED ONLY ON EVIDENCE THIS CAN ACTUALLY ESTABLISH. An image whose runner is
	// past github's window produces microVMs that register and are never given work,
	// which is a confusing failure to debug and a pointless one to import — so the
	// baked version is resolved against the release history, and a proved expiry is
	// a refusal. The override exists because a deployment recovering from an outage
	// may genuinely want the newest thing that exists, expired or not.
	//
	// THIS USED TO REFUSE AT built_at + 30 DAYS, which is not evidence about github
	// in either direction: the window opens when a NEWER release appears, so an
	// image built the day a release shipped is still current a year later if nothing
	// else shipped, and one built yesterday around a runner three releases behind is
	// already refused. It rejected images that worked and accepted images that could
	// not.
	if err := refuseExpiredRunner(ctx, env, manifest.RunnerVersion, *allowStale); err != nil {
		return err
	}

	// AGE IS MAINTENANCE INFORMATION AND SAYS SO. It is a fact about the artifact and
	// about billet's weekly build, not about whether github will queue to it.
	if manifest.Aging(time.Now()) {
		fmt.Fprintf(env.Stdout, "note: this image was built %d days ago; a newer one is probably "+
			"published\n\n", int(manifest.Age(time.Now()).Hours()/24))
	}

	// A NODE THAT HAS NOT REGISTERED INSTALLS THE KERNEL AND IMPORTS NOTHING, for why.
	// Its first pull is what puts the kernel its configuration names on the
	// host, and the node cannot start, so cannot register, without one; a
	// generation imported without what the deployment accepts, or into a store the
	// pull could not bind to (#2397), could be booted by a tier pinning it, so none is.
	kernelOnly := func(why error) error {
		lock, lerr := takeKernelDirLock(ctx, env, *kernelDir,
			"install the kernel a node that has not registered starts with")
		if lerr != nil {
			return lerr
		}

		kernel, kerr := installKernel(kernelInstaller, manifest, dir, *kernelDir)
		if rerr := lock.release(); rerr != nil {
			fmt.Fprintf(env.Stdout, "warning: the kernel directory lock was not released: %v\n", rerr)
		}

		if kerr != nil {
			return fmt.Errorf("billet images pull: the kernel could not be kept: %w", kerr)
		}

		// AN ANSWER, NOT A FAILURE (#730): this is what a first pull on a node that
		// has not registered is for, and the converge that runs it must go on to
		// start the node, which cannot register otherwise. Exit 2 tells it from a
		// pull that failed, which a script or a monitor must still see.
		return &cli.ExitError{Code: 2, Err: why, Msg: fmt.Sprintf("billet images pull: installed the "+
			"kernel %s, and imported no generation: %v; point node.firecracker.kernel_image at that "+
			"kernel unless the path it names already holds one, so the node can start and register; "+
			"once it has, `billet images pull --verify %s` imports a generation (with automatic "+
			"updates on, its daily refresh timer does too)", kernel, why, image)}
	}

	// NOTHING ELSE WAS STAGED, so this is decided by what was judged then, not asked again.
	if judged.kernelAlone() {
		return kernelOnly(judged.refused)
	}

	raw, err := unpackRootfs(ctx, env, manifest, dir, forget)
	if err != nil {
		return err
	}

	// WHAT THE IMAGE LEAVES OUT IS INSTALLED BEFORE IT IS PUBLISHED, and only what
	// this deployment accepts (#584), so no tier is ever moved onto an image without
	// what its deployment accepted. A completion that fails imports nothing, and the
	// generation every tier boots is unchanged.
	//
	// OUTSIDE THE KERNEL LOCK, because a completion runs for as long as its
	// downloads take, and every reap and pull on this host would wait that long. A
	// node with no verified generation to boot the completion from imports the
	// image as published first, as a completion root, which names the kernel, so
	// that is the one part done under the lock.
	var (
		components *ceph.GenerationComponents
		plan       completionPlan
	)

	if manifest.Schema == imagesource.SchemaV3 {
		// ASKED AGAIN after the download, during which a record may have gone.
		again, err := judge(manifest)
		if err != nil {
			return err
		}

		if again.kernelAlone() {
			return kernelOnly(again.refused)
		}

		plan = planCompletion(manifest, again.accepted)

		asPublished := func(ctx context.Context) (string, error) {
			lock, err := takeKernelDirLock(ctx, env, *kernelDir,
				"install the kernel the image as published will name")
			if err != nil {
				return "", err
			}

			defer func() {
				if err := lock.release(); err != nil {
					fmt.Fprintf(env.Stdout, "warning: the kernel directory lock was not released: %v\n", err)
				}
			}()

			if _, err := installKernel(kernelInstaller, manifest, dir, *kernelDir); err != nil {
				return "", fmt.Errorf("billet images pull: the kernel could not be kept: %w", err)
			}

			// IN THE STORE THE COMPLETION IS BOUND TO (#2397), through the pull's own client.
			ctx, err = pinTo(ctx, store)
			if err != nil {
				return "", fmt.Errorf("billet images pull: %w", err)
			}

			return store.ImportCompletionRoot(ctx, image, raw, manifest.Arch, manifest.RunnerVersion,
				kernelFileName(manifest), manifest.GuestContract, cfg.Node.Name, time.Now())
		}

		installed, err := completeImage(ctx, env, launchingFrom(cfg, *kernelDir), image, raw, *kernelDir, elsewhere, plan,
			*completionWait,
			asPublished)
		if errors.Is(err, errCompletionLeftRunning) || errors.Is(err, errCompletionLeftAttached) {
			keepStaging = true
		}
		if err != nil {
			return err
		}

		components = &ceph.GenerationComponents{LeftOut: plan.LeftOut, Installed: installed.Installed,
			Chrome: installed.Chrome, ChromeRefused: installed.ChromeRefused}
	}

	// THE KERNEL DIRECTORY IS HELD FROM BEFORE THE INSTALL THROUGH THE PUBLISH, and
	// the span is the whole point rather than the lock.
	//
	// A concurrent `billet images reap` decides what to delete from the generations
	// that exist AT THE MOMENT IT LOOKS, and until ImportGeneration returns, nothing
	// names the kernel this is about to install -- so the reap correctly concludes it
	// is an orphan and unlinks it, and the generation is then published naming a file
	// that is gone. Taking the lock only around the install would not close that: the
	// window runs to the publish, because that is when the pairing becomes visible.
	// See kernelLock for why the Ceph publish lock could not be used instead and
	// why re-checking the file just before the import is not a fix.
	//
	// IT WAITS. Contention here is another billet doing ordinary maintenance on this
	// directory, not a mistake -- and the ansible host role runs this command as a
	// required step of a transactional upgrade, where a refusal rolls the upgrade
	// back.
	kernelLock, err := takeKernelDirLock(ctx, env, *kernelDir,
		"install the kernel this generation will name")
	if err != nil {
		return err
	}

	// RELEASED EARLY BELOW AND DEFERRED HERE, which needs no flag of its own because
	// kernelLock.release is idempotent -- the second call finds nothing to give back.
	//
	// WARNED, NOT RETURNED, and the reason is the early release site rather than this
	// one: by then the generation is published, so failing the command would send an
	// operator to re-run a pull that succeeded. The flock is gone with the process
	// either way, so nothing is left held.
	release := func() {
		if err := kernelLock.release(); err != nil {
			fmt.Fprintf(env.Stdout, "warning: the kernel directory lock was not released: %v\n", err)
		}
	}

	defer release()

	// INSTALLED BEFORE THE IMPORT, so its name can be recorded inside the lock the
	// import holds. Done afterwards, as it was, the pairing is written while a reap
	// is free to run -- and a generation published without one is taken up by every
	// node and booted against whatever each is configured with.
	//
	// AND THE ORDER IS A DURABILITY BOUNDARY AS WELL AS A LOCKING ONE. Everything
	// below this line is REMOTE and outlives this machine; the kernel is local and
	// must be committed to disk first, because a generation naming a kernel a crash
	// can take away is a cluster-wide record of a pair that does not exist. Nothing
	// between here and ImportGeneration may publish anything.
	kernel, err := installKernel(kernelInstaller, manifest, dir, *kernelDir)
	if err != nil {
		return fmt.Errorf("billet images pull: the kernel could not be kept: %w", err)
	}

	// ASKED AGAIN IMMEDIATELY BEFORE THE IMPORT, after the completion, which runs
	// for as long as its downloads take, and the wait for the kernel directory,
	// which another pull may hold for half an hour: in either a registration may
	// have recorded a different list or the record been withdrawn.
	if components != nil {
		now, err := acceptedComponents(cfg)
		if err != nil {
			return fmt.Errorf("billet images pull: nothing was imported: %w", err)
		}

		if completed, wanted := plan.names(), planCompletion(manifest, now).names(); !slices.Equal(completed, wanted) {
			return fmt.Errorf("billet images pull: what this deployment accepts changed while %s was "+
				"completed, from %v to %v, so nothing was imported; the next `billet images refresh` "+
				"completes it with what is accepted now", image, completed, wanted)
		}
	}

	fmt.Fprintf(env.Stdout, "importing %s into %s/%s\n", filepath.Base(raw), cfg.Node.Ceph.ImagePool, image)

	// A VERIFICATION OWED FROM BEFORE THE GENERATION EXISTS (#2416): one that ends here without
	// the image's own verdict is run by this node's next refresh.
	owedBy := ""
	if *verify {
		// ITS NAME IS ITS CERTIFICATE'S where the configuration gives none, and one that cannot be
		// told would import a generation nothing owes.
		if cfg.Node.Name == "" {
			if _, err := app.NodeBundle(cfg); err != nil {
				return fmt.Errorf("billet images pull: nothing was imported, since which node is to verify it "+
					"cannot be told: %w", err)
			}
		}

		if owedBy = cfg.Node.Name; owedBy == "" {
			return errors.New("billet images pull: nothing was imported, since this node has no name to be " +
				"recorded as the one that is to verify it; set node.name")
		}
	}

	generation, err := store.ImportCompletedGeneration(ctx, image, raw, manifest.Arch,
		manifest.RunnerVersion, kernelFileName(manifest), manifest.GuestContract, components, owedBy, time.Now())
	if err != nil {
		return err
	}

	// RELEASED AS SOON AS THE GENERATION NAMES THE KERNEL, rather than on the way out
	// of this function. From here the kernel is in every reap's needed set, so nothing
	// can collect it -- and what follows is a verification that boots a microVM for
	// minutes and takes the Ceph publish lock, neither of which this may be held
	// across.
	release()

	fmt.Fprintf(env.Stdout, "\npublished %s@%s (runner %s, kernel %s)\n",
		image, generation, manifest.RunnerVersion, manifest.Kernel.Version)
	exact := image + "@" + generation

	if *verify {
		fmt.Fprintf(env.Stdout, "\nboot-verifying %s before promotion\n", exact)

		if err := verifyImage(ctx, env, []string{"--config", *cfgPath, exact}, refuseUnpromoted, owedBy); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Nothing boots it yet. Verify it, which marks it so `@verified` resolves to it:")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintf(env.Stdout, "    billet images verify %s\n", exact)
	}

	if *resultFile != "" {
		if err := writeImageResult(*resultFile, exact); err != nil {
			return err
		}
	}

	sayKernelPairing(env.Stdout, exact, kernel)

	if elsewhere {
		fmt.Fprintf(env.Stdout, "\nThis node launches with kernels from %s (node.firecracker.kernel_dir), so it neither\n"+
			"verifies nor starts %s until that kernel is there too.\n", launchDir, exact)
	}

	return nil
}

// overrideKernelDir is --kernel-dir's value as the pull installs under it, absolute and clean, refused where a launch,
// which trims the name it is given, would look in another directory.
func overrideKernelDir(given string) (string, error) {
	dir, err := filepath.Abs(given)
	if err != nil {
		return "", fmt.Errorf("billet images pull: --kernel-dir: %w", err)
	}

	if given != strings.TrimSpace(given) || dir != strings.TrimSpace(dir) {
		return "", fmt.Errorf("billet images pull: --kernel-dir %q has leading or trailing whitespace, and the "+
			"guest that completes an image would look for its kernel without it", given)
	}

	return dir, nil
}

// sameDirectory says whether a and b, both absolute and clean, are one directory, a link to it included. One that is not
// there yet is judged by its name.
func sameDirectory(a, b string) bool {
	if a == b {
		return true
	}

	x, err := os.Stat(a)
	if err != nil {
		return false
	}

	y, err := os.Stat(b)

	return err == nil && os.SameFile(x, y)
}

// launchingFrom is cfg with its node's kernels in dir: a pull's completion boots with the kernel the pull
// installed there (#2476), and everything else of it is the node's.
func launchingFrom(cfg *config.Config, dir string) *config.Config {
	if cfg.Node == nil || cfg.Node.Firecracker == nil {
		return cfg
	}

	moved, node, fc := *cfg, *cfg.Node, *cfg.Node.Firecracker
	fc.KernelDir = dir
	node.Firecracker = &fc
	moved.Node = &node

	return &moved
}

// sayKernelPairing says which kernel the generation exact, just published, boots with: the one it
// records as its pair, which a launch takes in preference to the node's configuration
// (kernelForGeneration in internal/provider/firecracker), on each node once its own pull has
// installed it. node.firecracker.kernel_image is only the kernel a generation that records none
// boots with, and the one `billet check` requires to be readable (#1883).
func sayKernelPairing(w io.Writer, exact, kernel string) {
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%s boots with the kernel it records as its pair, kept on this host at:\n\n    %s\n\n",
		exact, kernel)
	fmt.Fprintln(w, "and on another node once its own pull installs it, whatever node.firecracker.kernel_image")
	fmt.Fprintln(w, "names: that setting is only the kernel a generation recording none boots with, and the")
	fmt.Fprintln(w, "kernel `billet check` requires to be readable.")
}

// refuseImageOfAnotherMachine refuses to pull image on this host unless every
// Firecracker tier that names it in this node's image pool runs on this host's
// machine (ADR-022): a pull imports this host's architecture, so an x64 refresh at
// a site with arm64 tiers never seeds ubuntu-2404-arm64 with x64 bytes, the first
// import included, which no generation of the image is there yet to refuse. Tiers
// naming one image with two architectures are refused on every host, since one
// image holds one. A tier of another site is another pool's; one pinned to
// another node of this site shares this one.
func refuseImageOfAnotherMachine(cfg *config.Config, image string) error {
	var machines []string

	for i := range cfg.Tiers {
		tier := &cfg.Tiers[i]
		if !tier.AcceptsProvider(config.ProviderFirecracker) || tier.Arch == "" {
			continue
		}

		if cfg.Node != nil && !tier.AllowsSite(cfg.Node.Site) {
			continue
		}

		if name, _, _ := strings.Cut(tier.ImageFor(config.ProviderFirecracker), "@"); name != image {
			continue
		}

		if machine := tier.Arch.Machine(); !slices.Contains(machines, machine) {
			machines = append(machines, machine)
		}
	}

	switch {
	case len(machines) > 1:
		return fmt.Errorf("billet images pull: the tiers that name %s run on %s, and one image holds "+
			"one architecture; give the tiers of each architecture an image of their own, such as "+
			"ubuntu-2404-arm64", image, strings.Join(machines, " and "))
	case len(machines) == 1 && machines[0] != hostArch():
		return fmt.Errorf("billet images pull: the tiers that name %s run on %s, and this host is %s, "+
			"so it imports nothing into it; pull it on a node of that architecture, or name an image "+
			"of this one's", image, machines[0], hostArch())
	default:
		return nil
	}
}

// learnImageArchitectures sweeps the read-only generation maps a crash left on this
// host, reads the architecture of each generation of image that records none
// (ADR-022), and refuses the pull when the import it would make is one the
// image's generations refuse: an import is refused unless every generation the
// image holds is known to be of its own machine, which is this host's.
//
// A GENERATION THAT CANNOT BE READ IS SAID HERE, with why, and the refusal that
// follows names the remedies. A sweep that could not unmap is a warning, since what
// it leaves is a mapping, not a decision.
func learnImageArchitectures(ctx context.Context, env cli.Env, store generationPublisher, image string) error {
	if err := store.SweepGenerationMaps(ctx); err != nil {
		fmt.Fprintf(env.Stdout, "warning: the read-only generation maps a crash may have left on this "+
			"host were not swept: %v\n", err)
	}

	learned, learnErr := store.LearnArchitectures(ctx, image)

	for _, l := range learned {
		switch {
		case l.Err != nil:
			fmt.Fprintf(env.Stdout, "%s@%s records no architecture, and it could not be read from it: %v\n",
				image, l.Generation, l.Err)
		case l.Recorded:
			fmt.Fprintf(env.Stdout, "%s@%s recorded no architecture; read %s from it and recorded it\n",
				image, l.Generation, l.Machine)
		default:
			fmt.Fprintf(env.Stdout, "%s@%s records no architecture; read %s from it and did not record "+
				"it: %v\n", image, l.Generation, l.Machine, l.NotRecorded)
		}
	}

	if learnErr != nil {
		return fmt.Errorf("billet images pull: learning the architectures of %s's generations failed, "+
			"so nothing was downloaded: %w", image, learnErr)
	}

	if err := store.CheckImportArch(ctx, image, hostArch()); err != nil {
		return fmt.Errorf("billet images pull: nothing was downloaded, because an import into %s "+
			"would be refused: %w", image, err)
	}

	return nil
}

// refuseExpiredRunner decides whether the runner baked into an image is one GitHub
// will still hand jobs to.
//
// THREE ANSWERS, AND ONLY ONE OF THEM REFUSES. Proved past the ordinary window is a
// refusal; inside it is a note; and "could not find out" — no egress, a rate limit,
// a version older than the history billet reads — is said out loud and lets the
// import proceed. A machine with no route to github must not have its image refused
// on the strength of a question nobody could answer, and the previous rule, which
// refused from the image's own build date, was exactly that dressed up as evidence.
//
// AND IT IS THE ORDINARY WINDOW. GitHub may enforce a critical security release at
// once, so a pass here is the best mechanical estimate rather than a promise.
func refuseExpiredRunner(ctx context.Context, env cli.Env, version string, allowStale bool) error {
	if allowStale {
		// NOT ASKED AT ALL. The answer could not change anything, and an air-gapped
		// host should not pay a timeout to be told what it already said it accepts.
		fmt.Fprintln(env.Stdout, "note: --allow-stale, so this did not ask github whether the baked "+
			"runner is still accepted")
		fmt.Fprintln(env.Stdout)

		return nil
	}

	fresh, err := resolveRunnerFreshness(ctx, nil, version)
	if err != nil {
		fmt.Fprintf(env.Stdout, "note: cannot determine whether runner %s is still accepted by github, "+
			"so this import is not judging it: %v\n\n", version, err)

		return nil
	}

	// THE MODEL'S SPELLING, for the reason Freshness.Installed gives: it answered
	// about the version it normalized, and a message naming a different one
	// attributes the verdict to something else.
	if fresh.Installed != "" {
		version = fresh.Installed
	}

	now := time.Now()

	switch {
	case fresh.Expired(now):
		bound := ""
		if !fresh.InstalledKnown {
			bound = fmt.Sprintf(" (%s is older than the history billet reads, so that is the "+
				"latest the window could have closed)", version)
		}

		return fmt.Errorf("this image bakes runner %s, and github stopped queueing jobs to "+
			"it on %s%s: %s was published %s and started the ordinary 30-day window. "+
			"Importing it would produce microVMs that register and are never given work"+
			"\n\nPass --allow-stale to import it anyway",
			version, fresh.Deadline().Format(time.DateOnly), bound,
			fresh.FirstNewer, fresh.FirstNewerPublished.Format(time.DateOnly))

	// BEHIND WITH NO WINDOW TO COUNT, which is not a refusal: nothing says github has
	// stopped queueing to it, only that a higher release exists and predates it.
	case fresh.BehindWithoutAWindow():
		fmt.Fprintf(env.Stdout, "note: runner %s is behind %s, which was published before it — so it "+
			"was already available when this runner shipped and there is no ordinary "+
			"window to count\n\n", version, fresh.Latest)

	// SAME TWO NON-VERDICTS AS `runner check`, and here they are a NOTE rather than a
	// refusal: the expiry above is the only thing this proves, and an import must not
	// be refused by a question billet could not finish asking.
	case !fresh.InstalledKnown:
		fmt.Fprintf(env.Stdout, "note: cannot determine whether runner %s is still accepted: github's "+
			"release history does not name it. The newest release is %s\n\n",
			version, fresh.Latest)

	case !fresh.HistoryComplete:
		fmt.Fprintf(env.Stdout, "note: cannot determine whether runner %s is still accepted: billet "+
			"reached the end of the history it reads before the end of github's. The "+
			"newest release is %s\n\n", version, fresh.Latest)

	case fresh.Due(now):
		fmt.Fprintf(env.Stdout, "warning: runner %s is inside github's ordinary window until %s (%d days); "+
			"%s is the newest release\n\n",
			version, fresh.Deadline().Format(time.DateOnly),
			int(fresh.Remaining(now).Hours()/24), fresh.Latest)

	case !fresh.Current():
		fmt.Fprintf(env.Stdout, "runner %s; %s was published %s, and there are %d days to take it up\n\n",
			version, fresh.FirstNewer, fresh.FirstNewerPublished.Format(time.DateOnly),
			int(fresh.Remaining(now).Hours()/24))
	}

	return nil
}

func writeImageResult(path, image string) error {
	return writeImageResults(path, []string{image})
}

func writeImageResults(path string, images []string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("billet images pull: cannot create the result directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".image-result-*")
	if err != nil {
		return fmt.Errorf("billet images pull: cannot stage the result in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()

		return fmt.Errorf("billet images pull: cannot protect the staged result: %w", err)
	}
	for _, image := range images {
		if _, err := fmt.Fprintln(tmp, image); err != nil {
			_ = tmp.Close()

			return fmt.Errorf("billet images pull: cannot write the staged result: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("billet images pull: cannot close the staged result: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("billet images pull: cannot install the result at %s: %w", path, err)
	}

	return nil
}

// stageImage puts the manifest and its assets on local disk, verified.
// stageOptions is what stageImage needs, as a struct because the list had reached
// the length where a caller can transpose two strings and get a working call that
// does the wrong thing.
type stageOptions struct {
	from     string
	source   string
	staging  string
	identity string
	issuer   string
	skipSig  bool
	// keepOnly refuses a pull that could not keep the parts it is only run to keep.
	keepOnly bool
	// wanted is which of the manifest's assets to stage, asked as soon as it is judged
	// usable; an error refuses the pull before anything is downloaded or copied. Nil
	// stages every one.
	wanted func(*imagesource.Manifest) ([]imagesource.Asset, error)
	// onManifest is told the manifest, of a network pull or a sideload, as soon as it is
	// read and judged usable, before anything is downloaded or copied.
	onManifest func(*imagesource.Manifest)
}

// assets is what of m to stage.
func (o stageOptions) assets(m *imagesource.Manifest) ([]imagesource.Asset, error) {
	if o.wanted == nil {
		return m.Downloads(), nil
	}

	return o.wanted(m)
}

func stageImage(
	ctx context.Context, env cli.Env,
	cfg *config.Config,
	opts stageOptions,
) (*imagesource.Manifest, string, func(), func(), error) {
	from, staging := opts.from, opts.staging

	if err := os.MkdirAll(staging, 0o700); err != nil {
		return nil, "", nil, nil, fmt.Errorf("billet images pull: cannot use %s: %w", staging, err)
	}

	// FROM A DIRECTORY, FOR A DEPLOYMENT WITH NO ROUTE TO THE INTERNET. The same
	// manifest, the same digests, the same refusals — only the fetch is skipped.
	// Present from the first release rather than added later, because the seam it
	// needs is the one being built right now.
	if from != "" {
		// THE MANIFEST NAMED FOR THIS MACHINE, as a release names it, or else the
		// one manifest.json a directory of an operator's own may hold, which Usable
		// then judges (ADR-022).
		manifestName, bundleName := imagesource.ManifestNamesFor(hostArch())

		data, err := os.ReadFile(filepath.Join(from, manifestName))
		if errors.Is(err, os.ErrNotExist) && manifestName != imagesource.ManifestName {
			manifestName, bundleName = imagesource.ManifestName, imagesource.BundleName
			data, err = os.ReadFile(filepath.Join(from, manifestName))
		}

		if err != nil {
			return nil, "", nil, nil, fmt.Errorf("billet images pull: cannot read a manifest in %s: %w",
				from, err)
		}

		// THE SIGNATURE IS CHECKED HERE TOO, AND THIS WAS MISSING.
		//
		// A sideloaded directory is not more trustworthy than a download -- it is
		// less, because nothing about how it arrived is even in principle
		// observable. And the digests inside a manifest prove nothing about the
		// manifest: whoever supplied the directory chose them. Skipping the
		// signature here left the whole verification chain bypassable by putting
		// files in a folder.
		policy, err := sideloadPolicy(cfg, opts)
		if err != nil {
			return nil, "", nil, nil, err
		}

		var signature []byte

		if policy.Required {
			signature, err = os.ReadFile(filepath.Join(from, bundleName))
			if err != nil {
				return nil, "", nil, nil, fmt.Errorf("billet images pull: %s holds no %s, and this "+
					"source requires a signature. Copy it from the release alongside the "+
					"manifest, or pass --skip-signature-verification if this directory is "+
					"trusted by other means: %w", from, bundleName, err)
			}
		}

		if err := imagesource.VerifySignature(data, signature, policy); err != nil {
			return nil, "", nil, nil, err
		}

		manifest, err := imagesource.ParseManifest(data)
		if err != nil {
			return nil, "", nil, nil, err
		}

		if err := manifest.Usable(firecracker.GuestContract, hostArch()); err != nil {
			return nil, "", nil, nil, err
		}

		assets, err := opts.assets(manifest)
		if err != nil {
			return nil, "", nil, nil, err
		}

		if opts.onManifest != nil {
			opts.onManifest(manifest)
		}

		// COPIED INTO PRIVATE STAGING WHILE BEING HASHED, rather than verified where
		// they sit and read again later.
		//
		// The old verifier hashed each asset BY PATH, and the import reopened it BY
		// PATH some minutes later -- so whoever owns the directory could swap a file,
		// or retarget a symlink, in between. The bytes that reached the cluster would
		// then be bytes nothing checked, without anybody forging a signature. That is
		// the same shape as verifying a download after renaming it, which the network
		// path is careful not to do.
		//
		// The copy is what makes the digest binding, so it is not an optimisation to
		// remove later.
		staged, cleanup, err := copyStagedAssets(from, staging, assets)
		if err != nil {
			return nil, "", nil, nil, err
		}

		return manifest, staged, cleanup, func() {}, nil
	}

	manifest, client, err := resolveImageManifest(ctx, env, cfg, opts)
	if err != nil {
		return nil, "", nil, nil, err
	}

	// REFUSED BEFORE A BYTE IS DOWNLOADED. An image this build cannot import --
	// another guest contract, another architecture, components it cannot install
	// -- is otherwise found out only after gigabytes, every day the timer runs.
	if err := manifest.Usable(firecracker.GuestContract, hostArch()); err != nil {
		return nil, "", nil, nil, err
	}

	assets, err := opts.assets(manifest)
	if err != nil {
		return nil, "", nil, nil, err
	}

	if opts.onManifest != nil {
		opts.onManifest(manifest)
	}

	// WHAT A KILLED PULL LEFT BEHIND IS REMOVED FIRST, or its gigabytes leave this one no
	// room to stage (#1577).
	sweepPullDirs(env, staging)

	dir, release, err := holdPullDir(staging)
	if err != nil {
		return nil, "", nil, nil, err
	}

	// THE PARTS AN EARLIER PULL VERIFIED (#1866), so a pull that gave up resumes at the first it had
	// not; one that cannot be held is only no resume.
	parts, err := openPartStore(staging)
	if err != nil && opts.keepOnly {
		_ = os.RemoveAll(dir)
		release()

		return nil, "", nil, nil, fmt.Errorf("billet images pull: nothing it downloads could be kept: %w", err)
	}

	if err != nil && !errors.Is(err, errPartsHeld) {
		fmt.Fprintf(env.Stderr, "warning: %v; every part is downloaded\n", err)
	}

	cleanup := func() {
		_ = os.RemoveAll(dir)
		release()

		if parts != nil {
			parts.release()
		}
	}

	forget := func() {
		if parts != nil {
			parts.forget()
		}
	}

	// OF THE WHOLE IMAGE, whatever this pull stages of it: one that takes the kernel alone
	// keeps the parts an earlier pull verified, for the pull that imports.
	if parts != nil {
		parts.prune(manifest.Downloads())
	}

	// EVERY ASSET ASKED FOR, whichever schema published it. A schema 2
	// image arrives as several parts and is joined by unpackRootfs, which is the
	// only thing that produces a usable root filesystem path -- and which checks
	// the digest of the assembled file, not merely of the pieces.
	if opts.keepOnly {
		if err := parts.roomFor(assets); err != nil {
			cleanup()

			return nil, "", nil, nil, err
		}
	}

	if err := downloadInto(ctx, env, parts, assets, dir, func(ctx context.Context,
		asset imagesource.Asset,
	) error {
		// ASKED AGAIN FOR EACH, since the host goes on writing while one downloads, and a
		// kept part that no longer verifies was counted as needing nothing.
		if opts.keepOnly {
			if err := parts.roomFor([]imagesource.Asset{asset}); err != nil {
				return err
			}
		}

		_, err := client.Download(ctx, asset, dir)

		return err
	}); err != nil {
		cleanup()

		return nil, "", nil, nil, err
	}

	// KEEPING A PART MAY FAIL QUIETLY, as it costs an ordinary pull nothing; here it is
	// all the pull is for.
	if opts.keepOnly {
		if err := parts.holds(assets); err != nil {
			cleanup()

			return nil, "", nil, nil, fmt.Errorf("billet images pull: not everything it downloaded was kept: %w", err)
		}
	}

	return manifest, dir, cleanup, forget, nil
}

// downloadInto places every one of downloads in dir: from parts, where an earlier pull verified
// it and its bytes still hash to its digest, or else by download, each kept in parts once it is
// verified (#1866). parts nil downloads each.
func downloadInto(ctx context.Context, env cli.Env, parts *partStore, downloads []imagesource.Asset, dir string,
	download func(context.Context, imagesource.Asset) error,
) error {
	kept := 0

	for _, asset := range downloads {
		if parts != nil && parts.take(asset, dir) {
			fmt.Fprintf(env.Stdout, "taking %s (%s), verified by an earlier pull\n", asset.Name,
				cli.HumanBytes(asset.Size))

			kept++

			continue
		}

		fmt.Fprintf(env.Stdout, "downloading %s (%s)\n", asset.Name, cli.HumanBytes(asset.Size))

		if err := downloadAsset(ctx, env, func(ctx context.Context) error {
			return download(ctx, asset)
		}, asset.Name, downloadBackoff); err != nil {
			return err
		}

		if parts != nil {
			parts.keep(asset, filepath.Join(dir, asset.Name))
		}
	}

	if kept > 0 {
		fmt.Fprintf(env.Stdout, "%d of %d assets were taken from an earlier pull's download\n", kept,
			len(downloads))
	}

	return nil
}

// resolveImageManifest fetches and verifies the manifest the configured source
// currently publishes, and hands back the client positioned to download from it.
//
// THE NETWORK HALF OF A PULL ON ITS OWN, because `images refresh` needs the
// answer to "is there a newer image" without paying for the download, and a
// second copy of the source, policy and signature steps is a second place for
// them to disagree. Everything a pull verifies about a manifest is verified here.
func resolveImageManifest(
	ctx context.Context, env cli.Env,
	cfg *config.Config,
	opts stageOptions,
) (*imagesource.Manifest, *imagesource.Client, error) {
	src, err := resolveSource(cfg, opts.source)
	if err != nil {
		return nil, nil, err
	}

	client := imageClient(src)
	if err := client.Resolve(ctx); err != nil {
		return nil, nil, err
	}

	src = client.Source

	identity, issuer := opts.identity, opts.issuer

	if cfg.Images != nil {
		if identity == "" {
			identity = cfg.Images.SigningIdentity
		}

		if issuer == "" {
			issuer = cfg.Images.SigningIssuer
		}
	}

	policy, err := imagesource.PolicyFor(src, identity, issuer, opts.skipSig)
	if err != nil {
		return nil, nil, err
	}

	fmt.Fprintf(env.Stdout, "fetching the %s guest image's manifest from %s\n", hostArch(), src.BaseURL)

	if policy.Required {
		fmt.Fprintf(env.Stdout, "requiring a signature from %s\n", policy.Accepted())
	} else {
		fmt.Fprintln(env.Stdout, "WARNING: importing without verifying who published this manifest")
	}

	manifest, err := client.Manifest(ctx, policy)
	if err != nil {
		return nil, nil, err
	}

	return manifest, client, nil
}

// imageHTTP is what a pull fetches through, a variable so a test can serve it; nil is
// imagesource's own bounded client.
var imageHTTP *http.Client

// imageClient is the client a pull fetches src's image through: the image named
// for this host's machine (ADR-022).
func imageClient(src imagesource.Source) *imagesource.Client {
	return &imagesource.Client{HTTP: imageHTTP, Source: src, Machine: hostArch()}
}

// sideloadPolicy decides what a directory on disk must prove.
//
// THE SAME POLICY THE NETWORK PATH USES, resolved against the source the operator
// would otherwise have pulled from -- because a sideloaded copy of billet's own
// image is still billet's own image, and should have to prove it. An operator
// distributing their own builds says so the same way they would for a mirror.
func sideloadPolicy(cfg *config.Config, opts stageOptions) (imagesource.Policy, error) {
	src, err := resolveSource(cfg, opts.source)
	if err != nil {
		return imagesource.Policy{}, err
	}

	identity, issuer := opts.identity, opts.issuer

	if cfg.Images != nil {
		if identity == "" {
			identity = cfg.Images.SigningIdentity
		}

		if issuer == "" {
			issuer = cfg.Images.SigningIssuer
		}
	}

	return imagesource.PolicyFor(src, identity, issuer, opts.skipSig)
}

// resolveSource decides where to fetch from.
//
// THE ORDER IS FLAG, THEN CONFIG, THEN THE BUILT-IN. A deployment that mirrors
// internally says so once in its config; the flag is for a one-off.
func resolveSource(cfg *config.Config, flagValue string) (imagesource.Source, error) {
	if strings.TrimSpace(flagValue) != "" {
		return imagesource.ParseSource(flagValue)
	}

	if cfg.Images != nil && strings.TrimSpace(cfg.Images.Source) != "" {
		return imagesource.ParseSource(cfg.Images.Source)
	}

	return imagesource.DefaultSource(), nil
}

// unpackRootfs joins the published root filesystem and decompresses it if packed.
//
// THE JOIN COMES FIRST AND IS NOT OPTIONAL. A schema 2 image is published as
// parts because GitHub caps a release asset at 2 GiB, and AssembleRootfs is what
// puts them back together AND checks the digest of the result. A schema 1 image
// goes through the same call, which verifies it in place -- so the whole-file
// check runs for both layouts and there is no path here that decompresses bytes
// nothing has vouched for as a complete image.
func unpackRootfs(ctx context.Context, env cli.Env, manifest *imagesource.Manifest, dir string,
	assembled func(),
) (string, error) {
	img := manifest.RootfsImage()

	if img.Assembled() {
		fmt.Fprintf(env.Stdout, "assembling %s from %d parts\n", img.Name, len(img.Parts))
	}

	packed, err := imagesource.AssembleRootfs(dir, img)
	if err != nil {
		return "", fmt.Errorf("billet images pull: %w", err)
	}

	// THE PARTS KEPT FOR A RESUME GO ONCE THE WHOLE THEY MAKE IS VERIFIED (#1866): they resume a
	// download, and kept past it they hold their gigabytes beside the image's decompression, which
	// a staging disk sized for it has no room for (#1536).
	assembled()

	if img.Compression == "" {
		return packed, nil
	}

	// SHELLED OUT, LIKE rbd. This codebase already runs the cluster through the rbd
	// binary rather than a bound library, and the same reasoning applies: a
	// dependency-free binary is easier to reason about than a compression library
	// linked into a control-plane process, and zstd's own tool decompresses in
	// parallel.
	if _, err := exec.LookPath("zstd"); err != nil {
		return "", fmt.Errorf("billet images pull: this image is packed with zstd and the zstd "+
			"command is not installed: %w", err)
	}

	raw := strings.TrimSuffix(packed, ".zst")
	if raw == packed {
		raw = packed + ".raw"
	}

	fmt.Fprintf(env.Stdout, "decompressing %s\n", img.Name)

	// -f BECAUSE A RETRY MUST NOT PROMPT. An interrupted pull leaves a partial
	// output, and zstd would otherwise stop to ask about it on a machine nobody is
	// watching.
	cmd := exec.CommandContext(ctx, "zstd", "-d", "-f", "-o", raw, packed)
	cmd.Stderr = env.Stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("billet images pull: could not decompress %s: %w",
			img.Name, err)
	}

	return raw, nil
}

// hostArch is the machine this is running on, spelled as a manifest spells it.
//
// TRANSLATED FROM GO'S NAMES, which are not uname's: Go calls x86-64 "amd64" and
// aarch64 "arm64". A manifest records what `uname -m` says, because that is what
// the build recorded. A variable so a test can stand on either machine.
var hostArch = func() string {
	return config.HostMachine(runtime.GOARCH)
}

// installKernel copies the pulled kernel somewhere it will outlive the pull.
//
// NAMED BY VERSION AND DIGEST. Version alone is not enough: two builds can produce
// the same kernel version from different sources, and silently overwriting one
// with the other would repoint every generation that was verified against the
// first. The digest makes re-pulling the same image idempotent and makes two
// genuinely different kernels two files.
//
// DURABLE BEFORE IT RETURNS, AND THE CALLER DEPENDS ON THAT. What happens next is
// ImportGeneration, which commits Ceph metadata naming this file — so a return here
// is a promise that the name exists on the other side of a power loss. It did not
// used to be one: the mode was set after the sync that would have committed it, and
// nothing flushed the directory at all, which fsync(2) says plainly is required for
// the entry rather than the contents. The sequence lives in durablefile now, so no
// future call site has to remember it.
func installKernel(
	installer durablefile.Installer,
	manifest *imagesource.Manifest,
	from, dir string,
) (string, error) {
	// THE DIRECTORY'S OWN NAME IS COMMITTED TOO. Flushing this directory is what
	// makes the kernel inside it durable and says nothing about the entry naming the
	// directory in its parent -- and on a fresh host nothing else creates it, so a
	// crash could take the whole thing away and leave a published generation naming
	// a kernel that is gone. Same failure, one level up.
	if err := installer.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("cannot use %s: %w", dir, err)
	}

	final := filepath.Join(dir, kernelFileName(manifest))

	// ALREADY THERE IS SUCCESS ONLY IF IT IS ACTUALLY THAT KERNEL.
	//
	// The name carries the digest, so re-pulling the same image or pulling two
	// images that share a kernel must not copy again. But the name is proof of
	// content only if something checks it, and the first version of this checked
	// nothing: a truncated copy from an interrupted run, or a file an operator
	// dropped in, would then be booted by every generation paired with that digest
	// -- silently, because putting the digest in the name is precisely the claim
	// that it identifies the bytes.
	//
	// AND WHAT IT FINDS IS REPAIRED RATHER THAN CERTIFIED, which is three things
	// rather than one. This branch is exactly what a retry after an interrupted
	// install reaches, and the state it left behind can be wrong in ways the content
	// check cannot see: the OLD implementation set the mode after the sync that
	// would have committed it, so a recovered kernel can hold the right bytes at
	// 0600 -- unreadable by whatever boots it -- and nothing had flushed the
	// directory at all, so the name may not be committed either. Returning success
	// here would make the retry that is supposed to fix that the thing that hides
	// it.
	if kept, err := reuseInstalledKernel(installer, final, manifest.Kernel.SHA256); kept || err != nil {
		if err != nil {
			return "", err
		}

		if err := installer.SyncDirectory(dir); err != nil {
			return "", err
		}

		return final, nil
	}

	staged := filepath.Join(from, manifest.Kernel.Name)

	src, err := os.Open(staged)
	if err != nil {
		return "", fmt.Errorf("cannot read the staged kernel: %w", err)
	}

	defer func() { _ = src.Close() }()

	// RE-HASHED ON THE WAY IN, THOUGH THE DOWNLOAD ALREADY CHECKED IT.
	//
	// The kernel was verified when it was fetched, and this reads it from the same
	// staging directory a moment later -- so on the happy path the check is
	// redundant. It is here because "a moment later" is where a bug lives: the
	// decompression step writes into that directory under a name it derives, and
	// when that name collided with the kernel's, `zstd -f` overwrote an
	// already-verified file with root filesystem bytes and this function installed
	// them under a kernel name. The collision is refused now, in the manifest
	// validation that owns every staged name. This is the second line: it costs
	// one pass over fifty megabytes and makes "the kernel is what the manifest
	// says" true at the moment it is installed rather than only at the moment it
	// was downloaded.
	//
	// CHECKED INSIDE THE WRITE, so a mismatch aborts before the file is given the
	// name that says which kernel it is.
	return installer.Install(dir, kernelFileName(manifest), kernelMode, func(w io.Writer) error {
		sum := sha256.New()

		if _, err := io.Copy(io.MultiWriter(w, sum), src); err != nil {
			return fmt.Errorf("cannot copy the kernel: %w", err)
		}

		if got := hex.EncodeToString(sum.Sum(nil)); got != manifest.Kernel.SHA256 {
			return fmt.Errorf("the staged kernel hashes to %s and the manifest publishes %s; "+
				"it was verified when it was downloaded, so something in the staging directory "+
				"overwrote it between then and now", got, manifest.Kernel.SHA256)
		}

		return nil
	})
}

// kernelMode is what an installed kernel must be readable as.
//
// ONE CONSTANT, BECAUSE TWO PLACES DECIDE IT: the install writes it and the repair
// path restores it. Held apart, a repair that "fixed" a kernel to a mode the install
// does not produce would make every retry change the file back and forth.
// TYPED, so it renders as `-rw-r--r--` in a diagnostic rather than as 420.
const kernelMode iofs.FileMode = 0o644

// reuseInstalledKernel decides whether a kernel already on disk is that kernel, and
// leaves it durable if it is.
//
// EVERYTHING IS DONE THROUGH ONE DESCRIPTOR, opened O_NOFOLLOW. Statting a path,
// hashing the path again and then chmod'ing the path is three lookups of a name
// something else may be changing, and this runs as root in a directory a generation
// will name; a symlink under that name would have the check pass against one file
// and the mode applied to another.
//
// It answers false only when there is nothing there at all. Anything else that is
// not a verifiable regular file is an error, because the name is the claim that
// these bytes are that kernel and a caller cannot re-establish it by writing
// another file beside it.
func reuseInstalledKernel(
	installer durablefile.Installer,
	path, want string,
) (bool, error) {
	// O_RDONLY, WHICH IS ENOUGH FOR ALL THREE THINGS THIS DOES. MEASURED on Linux:
	// chmod and fsync both succeed through a read-only descriptor -- a chmod needs
	// ownership rather than write permission -- while O_RDWR FAILS with permission
	// denied on a kernel an operator has left at 0444. Asking for write access billet
	// does not need would refuse a correct artifact, which is the failure ADR-005
	// names, because the next thing anybody does is delete the check.
	// O_NONBLOCK, BECAUSE THE OPEN ITSELF CAN BLOCK FOREVER. MEASURED: opening a
	// FIFO for reading with no writer never returns, so the IsRegular check below --
	// the thing that would reject it -- is never reached, and a pull hangs with
	// nothing able to cancel it, since a filesystem open does not take a context. On
	// a regular file the flag does nothing at all.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, fmt.Errorf("%s exists and cannot be opened as an ordinary file; a "+
			"generation would name it as its kernel: %w", path, err)
	}

	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("cannot inspect %s: %w", path, err)
	}

	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file, and a generation would name it "+
			"as its kernel", path)
	}

	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return false, fmt.Errorf("cannot read %s: %w", path, err)
	}

	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		return false, fmt.Errorf("%s already exists and hashes to %s, which is not the "+
			"digest its own name carries; refusing to boot generations against it. Remove "+
			"it if it is a partial copy from an interrupted pull", path, got)
	}

	// THE MODE AND THE FLUSH, IN THAT ORDER, for the reason durablefile gives: a
	// mode set after the sync is a metadata change nothing committed, which is how a
	// kernel installed by the previous implementation can be sitting here at 0600.
	//
	// AND ONLY WHEN IT IS WRONG. A chmod to the mode a file already has changes
	// nothing, so its failure proves nothing about the artifact -- and it CAN fail:
	// MEASURED on a read-only bind mount, chmod to the identical mode returns EROFS
	// while both fsyncs succeed. Attempting it unconditionally would refuse a correct
	// kernel on a read-only kernel directory over an operation that was a no-op,
	// which is the failure ADR-005 names.
	if info.Mode().Perm() != kernelMode {
		if err := installer.SetModeOn(f, kernelMode); err != nil {
			return false, fmt.Errorf("%s is %v and a guest must be able to read it as %v: %w",
				path, info.Mode().Perm(), kernelMode, err)
		}
	}

	if err := installer.SyncFileHandle(f); err != nil {
		return false, fmt.Errorf("cannot flush %s: %w", path, err)
	}

	return true, nil
}

// kernelFileName is what a pulled kernel is called on disk.
//
// ONE FUNCTION, BECAUSE TWO THINGS DEPEND ON THE ANSWER AGREEING: installKernel
// writes this name, and the generation records it so the reaper can decide what is
// still needed. Computed separately, the reaper would compare a value nothing on
// disk is called -- and a reaper that matches nothing either deletes everything or
// nothing, depending on which way it fails.
//
// VERSION AND DIGEST, because the version alone does not identify a file: two
// builds can produce the same kernel version from different sources, and reaping
// on version alone removes a kernel some generation is verified against.
func kernelFileName(manifest *imagesource.Manifest) string {
	return fmt.Sprintf("vmlinux-%s-%s", manifest.Kernel.Version, manifest.Kernel.SHA256[:12])
}

// copyStagedAssets copies a sideloaded directory's assets into private staging,
// verifying each as it goes.
//
// HASHED FROM THE COPY, NOT FROM THE SOURCE. Hashing the operator's file and then
// reading it again later leaves a window in which it can be replaced; hashing what
// was actually written closes it, because that copy is what the import reads and
// nothing else can reach it.
func copyStagedAssets(
	from, staging string,
	assets []imagesource.Asset,
) (string, func(), error) {
	dir, err := os.MkdirTemp(staging, "sideload-*")
	if err != nil {
		return "", nil, fmt.Errorf("billet images pull: cannot stage in %s: %w", staging, err)
	}

	cleanup := func() { _ = os.RemoveAll(dir) }

	// THE SAME ASSET SET THE NETWORK PATH FETCHES. A sideloaded schema 2 image is
	// several parts in the operator's directory, and taking only a "rootfs" here
	// would copy nothing and leave the assembly to fail on missing files.
	for _, asset := range assets {
		if err := copyVerified(filepath.Join(from, asset.Name),
			filepath.Join(dir, asset.Name), asset); err != nil {
			cleanup()

			return "", nil, err
		}
	}

	return dir, cleanup, nil
}

// copyVerified copies one asset and proves the copy is what the manifest named.
func copyVerified(src, dst string, asset imagesource.Asset) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("billet images pull: the manifest names %s and it cannot be read: %w",
			asset.Name, err)
	}

	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("billet images pull: cannot stage %s: %w", asset.Name, err)
	}

	defer func() { _ = out.Close() }()

	sum := sha256.New()

	// SIZE+1 SO A LONGER FILE IS AN ERROR rather than a truncation to the promised
	// length, which would let a digest match a prefix of something larger.
	written, err := io.Copy(io.MultiWriter(out, sum), io.LimitReader(in, asset.Size+1))
	if err != nil {
		return fmt.Errorf("billet images pull: cannot copy %s: %w", asset.Name, err)
	}

	if written != asset.Size {
		return fmt.Errorf("billet images pull: %s is %d bytes and the manifest says %d",
			asset.Name, written, asset.Size)
	}

	if got := hex.EncodeToString(sum.Sum(nil)); got != asset.SHA256 {
		return fmt.Errorf("billet images pull: %s hashes to %s and the manifest published %s; "+
			"it is not the file that was signed", asset.Name, got, asset.SHA256)
	}

	return out.Close()
}
