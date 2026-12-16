package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/awss3"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// codeAccessDenied is S3's refusal of a request its caller is not granted.
const codeAccessDenied = "AccessDenied"

// contextBucketRead is what reportContextBucket asks of the context store's bucket:
// app.ContextBucketRetention, or a test's.
type contextBucketRead func(ctx context.Context, block *config.BrowserContextsConfig, deployment string) (
	kept bool, versioning string, bucket bool, err error)

// readContextBucket is the bucket's own answer, through internal/app.
func readContextBucket(ctx context.Context, block *config.BrowserContextsConfig, deployment string,
) (bool, string, bool, error) {
	r, bucket, err := app.ContextBucketRetention(ctx, block, deployment)

	return r.Kept(), r.Versioning, bucket, err
}

// reportContextBucket says whether server.browsers.contexts' bucket keeps the objects of
// the versions billet deletes (#1185): a bucket that was ever versioned keeps each deleted
// object's noncurrent version unless a lifecycle rule expires them. Each is ciphertext under
// its context's data key, shredded with the context, so none opens; but each is stored for
// good, and an operator reading the bucket sees versions billet holds gone.
//
// ADVISORY: it reports and decides nothing. Could-not-tell is said as that, never as a
// bucket that keeps nothing. The deployment's own versions are judged where its identity is
// read; where it is not, every deployment's under the prefix, which only a rule over the
// whole prefix expires, so a missing identity can warn and never passes.
func reportContextBucket(ctx context.Context, env cli.Env, cfg *config.Config, skipNetwork bool,
	read contextBucketRead,
) {
	if cfg.Server == nil || cfg.Server.Browsers == nil || cfg.Server.Browsers.Contexts == nil {
		return
	}

	block := cfg.Server.Browsers.Contexts

	s3 := block.ContextStoreS3()
	if s3 == nil {
		return
	}

	if skipNetwork {
		fmt.Fprintf(env.Stdout, "contexts %s (what it keeps of a deleted version not checked during maintenance)\n",
			s3.Bucket)

		return
	}

	scope := s3.Prefix + "/"

	deployment, found, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
	if err != nil || !found {
		deployment = ""
	} else {
		scope += deployment + "/browser-contexts/"
	}

	kept, versioning, bucket, err := read(ctx, block, deployment)

	refusal, refused := errors.AsType[*awss3.Refusal](err)

	switch {
	case !bucket:
		return
	case err != nil:
		fmt.Fprintf(env.Stdout, "contexts UNCHECKED: whether %s keeps the versions billet deletes: %v\n", s3.Bucket,
			err)

		switch {
		case !refused || refusal.Code != codeAccessDenied:
		case s3.Endpoint != "":
			fmt.Fprintf(env.Stdout, "         (they are read with s3:GetBucketVersioning and "+
				"s3:GetLifecycleConfiguration on the bucket,\n")
			fmt.Fprintf(env.Stdout, "         which a store behind a named endpoint is granted separately)\n")
		default:
			fmt.Fprintf(env.Stdout, "         (the control plane's role reads them with s3:GetBucketVersioning and "+
				"s3:GetLifecycleConfiguration on the bucket; `billet init iam` renders both)\n")
		}
	case kept:
		fmt.Fprintf(env.Stdout, "contexts warning: %s is versioned (%s) and no enabled lifecycle rule expires the "+
			"noncurrent versions\n", s3.Bucket, versioning)
		fmt.Fprintf(env.Stdout, "         under %s: a version billet deletes, once written while versioning was "+
			"enabled,\n", scope)
		fmt.Fprintf(env.Stdout, "         stays as a noncurrent object for good, unopenable once its context's key "+
			"is shredded but\n")
		fmt.Fprintf(env.Stdout, "         stored and listed. Add a rule over the prefix expiring noncurrent "+
			"versions\n")
		fmt.Fprintf(env.Stdout, "         (NoncurrentVersionExpiration, with no NewerNoncurrentVersions), or keep "+
			"the bucket unversioned\n")
	case versioning == "":
		fmt.Fprintf(env.Stdout, "contexts %s is not versioned: a version billet deletes leaves nothing\n", s3.Bucket)
	default:
		fmt.Fprintf(env.Stdout, "contexts %s is versioned (%s) and a lifecycle rule expires the noncurrent "+
			"versions under %s\n", s3.Bucket, versioning, scope)
	}
}
