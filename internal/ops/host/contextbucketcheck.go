package host

import (
	"context"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// contextBucketRead is what reportContextBucket asks of the context store's bucket:
// app.ContextBucketRetention, or a test's.
type contextBucketRead func(ctx context.Context, block *config.BrowserContextsConfig) (kept bool, versioning string,
	bucket bool, err error)

// readContextBucket is the bucket's own answer, through internal/app.
func readContextBucket(ctx context.Context, block *config.BrowserContextsConfig) (bool, string, bool, error) {
	r, bucket, err := app.ContextBucketRetention(ctx, block)

	return r.Kept(), r.Versioning, bucket, err
}

// reportContextBucket says whether server.browsers.contexts' bucket keeps the objects of
// the versions billet deletes (#1185): a bucket that was ever versioned keeps each deleted
// object's noncurrent version unless a lifecycle rule expires them. Each is ciphertext under
// its context's data key, shredded with the context, so none opens; but each is stored for
// good, and an operator reading the bucket sees versions billet holds gone.
//
// ADVISORY: it reports and decides nothing. Could-not-tell is said as that, never as a
// bucket that keeps nothing.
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

	kept, versioning, bucket, err := read(ctx, block)

	switch {
	case !bucket:
		return
	case err != nil:
		fmt.Fprintf(env.Stdout, "contexts UNCHECKED: whether %s keeps the versions billet deletes: %v\n", s3.Bucket,
			err)

		if strings.Contains(err.Error(), "AccessDenied") {
			fmt.Fprintf(env.Stdout, "         (the control plane's role reads them with s3:GetBucketVersioning and "+
				"s3:GetLifecycleConfiguration on the bucket; `billet init iam` renders both)\n")
		}
	case kept:
		fmt.Fprintf(env.Stdout, "contexts warning: %s is versioned (%s) and no enabled lifecycle rule expires its "+
			"noncurrent versions\n", s3.Bucket, versioning)
		fmt.Fprintf(env.Stdout, "         under %s/: every version billet deletes stays as a noncurrent object for "+
			"good,\n", s3.Prefix)
		fmt.Fprintf(env.Stdout, "         unopenable once its context's key is shredded but stored and listed. "+
			"Add a rule\n")
		fmt.Fprintf(env.Stdout, "         expiring noncurrent versions (NoncurrentVersionExpiration, with no "+
			"NewerNoncurrentVersions)\n")
		fmt.Fprintf(env.Stdout, "         and expired delete markers over the prefix, or keep the bucket unversioned\n")
	case versioning == "":
		fmt.Fprintf(env.Stdout, "contexts %s is not versioned: a version billet deletes leaves nothing\n", s3.Bucket)
	default:
		fmt.Fprintf(env.Stdout, "contexts %s is versioned (%s) and a lifecycle rule expires its noncurrent "+
			"versions under %s/\n", s3.Bucket, versioning, s3.Prefix)
	}
}
