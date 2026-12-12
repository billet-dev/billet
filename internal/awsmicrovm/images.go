package awsmicrovm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The actions an image's build asks, beside a run's (IAMActions): a node that builds a
// browser golden holds them; one that only runs sessions does not.
const (
	ActionCreateImage        = "lambda:CreateMicrovmImage"
	ActionUpdateImage        = "lambda:UpdateMicrovmImage"
	ActionGetImageVersion    = "lambda:GetMicrovmImageVersion"
	ActionDeleteImageVersion = "lambda:DeleteMicrovmImageVersion"
	ActionDeleteImage        = "lambda:DeleteMicrovmImage"
	ActionListImages         = "lambda:ListMicrovmImages"
	ActionGetImage           = "lambda:GetMicrovmImage"
	// ActionTagImage is asked of a create that names tags, as its dependent action (AWS's
	// Service Authorization Reference for Lambda, read 2026-12-12), never on its own.
	ActionTagImage = "lambda:TagResource"
)

// ImageIAMActions is every image action a golden's build and its reclaim ask: never an
// image's update or a version's delete, which the client offers and billet does not ask.
func ImageIAMActions() []string {
	return []string{ActionCreateImage, ActionTagImage, ActionGetImageVersion, ActionDeleteImage, ActionListImages,
		ActionGetImage}
}

// ImageReadIAMActions are the image reads, which IAM authorizes on the image; ImageListIAMActions
// the listing, on no resource; ImageCreateIAMActions the create, on no resource and under its
// request's tags, with the tagging it asks; ImageDeleteIAMActions the delete, on the image under
// its tags (AWS's Service Authorization Reference for Lambda, read 2026-12-12; not measured).
func ImageReadIAMActions() []string { return []string{ActionGetImage, ActionGetImageVersion} }

// ImageListIAMActions is the images' listing.
func ImageListIAMActions() []string { return []string{ActionListImages} }

// ImageCreateIAMActions is an image's create.
func ImageCreateIAMActions() []string { return []string{ActionCreateImage} }

// ImageTagIAMActions is the tagging an image's create asks.
func ImageTagIAMActions() []string { return []string{ActionTagImage} }

// ImageDeleteIAMActions is an image's delete.
func ImageDeleteIAMActions() []string { return []string{ActionDeleteImage} }

// ImageState is an image's state, as the service's model names it (GetMicrovmImage, read
// 2026-12-12): its own, beside each version's.
type ImageState string

// The states.
const (
	ImageCreating     ImageState = "CREATING"
	ImageCreated      ImageState = "CREATED"
	ImageCreateFailed ImageState = "CREATE_FAILED"
	ImageUpdating     ImageState = "UPDATING"
	ImageUpdated      ImageState = "UPDATED"
	ImageUpdateFailed ImageState = "UPDATE_FAILED"
	ImageDeleting     ImageState = "DELETING"
	ImageDeleteFailed ImageState = "DELETE_FAILED"
	ImageDeleted      ImageState = "DELETED"
)

func (s ImageState) known() bool {
	switch s {
	case ImageCreating, ImageCreated, ImageCreateFailed, ImageUpdating, ImageUpdated, ImageUpdateFailed,
		ImageDeleting, ImageDeleteFailed, ImageDeleted:
		return true
	}

	return false
}

// Building says whether an image is still building a version: CREATING or UPDATING.
func (s ImageState) Building() bool { return s == ImageCreating || s == ImageUpdating }

// Image is an image as Lambda answers it: its ARN and name, its state, its latest active and
// failed versions (empty for none), and its tags, which only GetImage answers.
type Image struct {
	ARN, Name      string
	State          ImageState
	Active, Failed string
	Tags           map[string]string
}

// ImageVersionState is a version's build state, as the service's model names it.
type ImageVersionState string

// The states.
const (
	VersionPending      ImageVersionState = "PENDING"
	VersionInProgress   ImageVersionState = "IN_PROGRESS"
	VersionSuccessful   ImageVersionState = "SUCCESSFUL"
	VersionFailed       ImageVersionState = "FAILED"
	VersionDeleting     ImageVersionState = "DELETING"
	VersionDeleted      ImageVersionState = "DELETED"
	VersionDeleteFailed ImageVersionState = "DELETE_FAILED"
)

func (s ImageVersionState) known() bool {
	switch s {
	case VersionPending, VersionInProgress, VersionSuccessful, VersionFailed, VersionDeleting, VersionDeleted,
		VersionDeleteFailed:
		return true
	}

	return false
}

// ImageVersion is one version of an image as Lambda answered it. Its state is AWS's word; its
// reason, when it failed, is never quoted by billet (it may carry what a build printed).
type ImageVersion struct {
	Image   string
	Version string
	State   ImageVersionState
	// Artifact is the code artifact's S3 URI the version was built from, as its read answers it:
	// what proves which request built it.
	Artifact string
}

// ImageInput is one build of an image: its first version (CreateImage) or another
// (UpdateImage). Every field is required but Description.
type ImageInput struct {
	// Name is the image's, for its first version: billet names one per golden.
	Name string
	// BaseImage is AWS's managed base image's ARN.
	BaseImage string
	// BuildRole is the role Lambda builds with, which reads Artifact.
	BuildRole string
	// Artifact is the code artifact's S3 URI.
	Artifact string
	// Architecture is X86_64 or ARM64.
	Architecture string
	// MinimumMemoryMiB is a run's smallest baseline.
	MinimumMemoryMiB int
	// AllCapabilities builds the image with every OS capability, which billet's agent narrows.
	AllCapabilities bool
	// HooksPort and the hooks' bounds: a run's, an image's ready and its validate.
	HooksPort       int
	RunTimeout      time.Duration
	ReadyTimeout    time.Duration
	ValidateTimeout time.Duration
	// Description names the build, so a lost answer is found by it.
	Description string
	// ClientToken names the build to Lambda; it is recorded before the build is asked.
	ClientToken string
	// Tags are the image's, on its first version alone: at most 50, each key 1 to 128 and each
	// value at most 256 of the model's characters.
	Tags map[string]string
}

// maxTags bounds an image's tags, as AWS bounds a resource's.
const maxTags = 50

// tagRe is a tag key's or value's characters, as the model gives them.
var tagRe = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)

// validTags says whether tags are what the model takes.
func validTags(tags map[string]string) bool {
	if len(tags) > maxTags {
		return false
	}

	for k, v := range tags {
		if k == "" || utf8.RuneCountInString(k) > 128 || utf8.RuneCountInString(v) > 256 ||
			!tagRe.MatchString(k) || !tagRe.MatchString(v) {
			return false
		}
	}

	return true
}

var imageNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// Check refuses an image's first version CreateImage would refuse before sending it, so a caller
// recording the request before it is sent records only one that can be.
func (in ImageInput) Check() error { return in.check(true) }

func (in ImageInput) check(first bool) error {
	switch {
	case first && !imageNameRe.MatchString(in.Name):
		return errors.New("awsmicrovm: an image's name is 1 to 64 letters, digits, hyphens and underscores")
	case !strings.HasPrefix(in.BaseImage, "arn:aws") || !printable(in.BaseImage):
		return errors.New("awsmicrovm: an image names its base by its ARN")
	case !strings.HasPrefix(in.BuildRole, "arn:aws") || !strings.Contains(in.BuildRole, ":role/") || !printable(in.BuildRole):
		return errors.New("awsmicrovm: an image names its build role by its ARN")
	case !strings.HasPrefix(in.Artifact, "s3://") || !printable(in.Artifact):
		return errors.New("awsmicrovm: an image's code artifact is an s3:// URI")
	case in.Architecture != "X86_64" && in.Architecture != "ARM64":
		return errors.New("awsmicrovm: an image's architecture is X86_64 or ARM64")
	case in.MinimumMemoryMiB < 512:
		return errors.New("awsmicrovm: an image's minimum memory is at least 512 MiB")
	case in.HooksPort <= 0 || in.HooksPort > 65535:
		return errors.New("awsmicrovm: an image's hooks listen on a port")
	case in.RunTimeout < time.Second || in.RunTimeout > time.Minute || in.ReadyTimeout < time.Second ||
		in.ValidateTimeout < time.Second:
		// LAMBDA REFUSES A RUN HOOK'S BOUND PAST A MINUTE (measured 2026-12-12).
		return errors.New("awsmicrovm: an image's hooks are bounded, a run's at most a minute")
	case in.ClientToken == "" || len(in.ClientToken) > MaxClientToken || !printable(in.ClientToken):
		return fmt.Errorf("awsmicrovm: an image's build carries a client token of 1 to %d bytes", MaxClientToken)
	case !describable(in.Description) || len(in.Description) > 256:
		return errors.New("awsmicrovm: an image's description is at most 256 bytes of text, with no control character")
	case !validTags(in.Tags), !first && len(in.Tags) > 0:
		return errors.New("awsmicrovm: an image's tags are its first version's, at most 50 of the model's")
	}

	return nil
}

func (in ImageInput) body(first bool) map[string]any {
	const enabled = "ENABLED"

	b := map[string]any{
		"baseImageArn":      in.BaseImage,
		"buildRoleArn":      in.BuildRole,
		"codeArtifact":      map[string]any{"uri": in.Artifact},
		"cpuConfigurations": []any{map[string]any{"architecture": in.Architecture}},
		"resources":         []any{map[string]any{"minimumMemoryInMiB": in.MinimumMemoryMiB}},
		"hooks": map[string]any{
			"port": in.HooksPort,
			// EVERY HOOK OF A RUN, so a suspend or a resume reaches the agent, which refuses it
			// and is terminated for it (ADR-057), rather than Lambda's own.
			"microvmHooks": map[string]any{
				"run": enabled, "runTimeoutInSeconds": int64(in.RunTimeout / time.Second),
				"suspend": enabled, "suspendTimeoutInSeconds": int64(in.RunTimeout / time.Second),
				"resume": enabled, "resumeTimeoutInSeconds": int64(in.RunTimeout / time.Second),
				"terminate": enabled, "terminateTimeoutInSeconds": 30,
			},
			"microvmImageHooks": map[string]any{
				"ready": enabled, "readyTimeoutInSeconds": int64(in.ReadyTimeout / time.Second),
				"validate": enabled, "validateTimeoutInSeconds": int64(in.ValidateTimeout / time.Second),
			},
		},
		"clientToken": in.ClientToken,
	}

	if in.AllCapabilities {
		b["additionalOsCapabilities"] = []any{"ALL"}
	}

	if in.Description != "" {
		b["description"] = in.Description
	}

	if first {
		b["name"] = in.Name

		if len(in.Tags) > 0 {
			b["tags"] = in.Tags
		}
	}

	return b
}

// imageAnswer is a create's or an update's answer: the image and the version it began.
func (c *Client) imageAnswer(w wireVM) (ImageVersion, error) {
	arn, ok := w.text("imageArn")
	if !ok || !validImageARN(arn) {
		return ImageVersion{}, ErrBadAnswer
	}

	version, ok := w.text("imageVersion")
	if !ok || !validImageVersion(version) {
		return ImageVersion{Image: arn}, ErrBadAnswer
	}

	return ImageVersion{Image: arn, Version: version, State: VersionPending}, nil
}

// CreateImage asks for an image's first version. As Run, its client token makes asking again
// after a lost answer the same build (AWS's documentation; not measured for images), and any
// error once it was sent is could-not-tell; ErrInvalidRun is the one that says it was never sent.
// The version's state is read with GetImageVersion, never from this answer.
func (c *Client) CreateImage(ctx context.Context, in ImageInput) (ImageVersion, error) {
	if err := in.check(true); err != nil {
		return ImageVersion{}, fmt.Errorf("%w: %w", ErrInvalidRun, err)
	}

	var w wireVM
	if err := c.call(ctx, http.MethodPost, "/microvm-images", nil, in.body(true), &w); err != nil {
		return ImageVersion{}, err
	}

	return c.imageAnswer(w)
}

// UpdateImage asks for another version of image, as CreateImage asks its first.
func (c *Client) UpdateImage(ctx context.Context, image string, in ImageInput) (ImageVersion, error) {
	if !validImageARN(image) {
		return ImageVersion{}, fmt.Errorf("%w: an update names its image by its ARN", ErrInvalidRun)
	}

	if err := in.check(false); err != nil {
		return ImageVersion{}, fmt.Errorf("%w: %w", ErrInvalidRun, err)
	}

	var w wireVM
	if err := c.call(ctx, http.MethodPut, imagePath(image), nil, in.body(false), &w); err != nil {
		return ImageVersion{}, err
	}

	v, err := c.imageAnswer(w)
	if err == nil && v.Image != image {
		return ImageVersion{}, ErrBadAnswer
	}

	return v, err
}

// GetImageVersion reads one version of image. ErrNotFound is AWS's answer, never proof it is
// gone; a state the model does not name is ErrBadAnswer.
func (c *Client) GetImageVersion(ctx context.Context, image, version string) (ImageVersion, error) {
	if !ValidImage(image, version) {
		return ImageVersion{}, errors.New("awsmicrovm: a version is read by its image's ARN and its version")
	}

	var w wireVM
	if err := c.call(ctx, http.MethodGet, imageVersionPath(image, version), nil, nil, &w); err != nil {
		return ImageVersion{}, err
	}

	arn, _ := w.text("imageArn")
	got, _ := w.text("imageVersion")
	state, _ := w.text("state")

	if arn != image || got != version || !ImageVersionState(state).known() {
		return ImageVersion{}, ErrBadAnswer
	}

	// ITS CODE ARTIFACT, which the version's read answers (measured 2026-12-12); one absent is
	// empty, and one not the model's shape refuses the read.
	var artifact struct {
		URI string `json:"uri"`
	}

	if present, ok := w.field("codeArtifact", &artifact); present && !ok {
		return ImageVersion{}, ErrBadAnswer
	}

	return ImageVersion{Image: arn, Version: got, State: ImageVersionState(state), Artifact: artifact.URI}, nil
}

// DeleteImageVersion asks that one version of image be deleted; Lambda refuses an image's last
// version (measured 2026-12-12), which DeleteImage deletes with its image.
func (c *Client) DeleteImageVersion(ctx context.Context, image, version string) error {
	if !ValidImage(image, version) {
		return errors.New("awsmicrovm: a version is deleted by its image's ARN and its version")
	}

	return c.call(ctx, http.MethodDelete, imageVersionPath(image, version), nil, nil, nil)
}

// DeleteImage asks that image, and every version of it, be deleted.
func (c *Client) DeleteImage(ctx context.Context, image string) error {
	if !validImageARN(image) {
		return errors.New("awsmicrovm: an image is deleted by its ARN")
	}

	return c.call(ctx, http.MethodDelete, imagePath(image), nil, nil, nil)
}

func imageVersionPath(image, version string) string {
	return imagePath(image) + "/versions/" + pathSegment(version)
}

// imagePath is image's path: its ARN, as AWS's own client sends it (measured 2026-12-12:
// GetMicrovmImage answers an image's name ValidationException, "Invalid ARN format", and its ARN
// sent as arn%3Aaws%3Alambda%3A... the image).
func imagePath(image string) string {
	return "/microvm-images/" + pathSegment(image)
}

// pathSegment is s as one path segment, as AWS's own client encodes a path parameter: every byte
// but an unreserved one escaped, so nothing in it is read as anything but itself.
func pathSegment(s string) string {
	var b strings.Builder

	for i := range len(s) {
		c := s[i]

		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}

	return b.String()
}

// describable says whether s is text a description may hold: UTF-8 with no control character.
func describable(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// image reads one image as the list and the read answer it, held to the model: a name, an ARN of
// that name, a known state, and versions that are versions where they are given.
func readImage(w wireVM) (Image, error) {
	name, nameOK := w.text("name")
	arn, arnOK := w.text("imageArn")
	state, stateOK := w.text("state")
	active, activeOK := w.text("latestActiveImageVersion")
	failed, failedOK := w.text("latestFailedImageVersion")

	switch {
	case !nameOK || !arnOK || !stateOK || !activeOK || !failedOK, !imageNameRe.MatchString(name),
		!validImageARN(arn), !strings.HasSuffix(arn, ":microvm-image:"+name), !ImageState(state).known(),
		active != "" && !validImageVersion(active), failed != "" && !validImageVersion(failed):
		return Image{}, ErrBadAnswer
	}

	return Image{ARN: arn, Name: name, State: ImageState(state), Active: active, Failed: failed}, nil
}

// ListImages lists the account's images whose name begins with prefix, in pages, as Lambda's
// nameFilter (which matches a name containing it) then narrowed here, each by its name and ARN
// alone: its state, versions and tags are GetImage's. As List, it errors rather than answers short,
// and an image listed twice is kept once.
func (c *Client) ListImages(ctx context.Context, prefix string) ([]Image, error) {
	if prefix == "" || len(prefix) > 64 || strings.ContainsFunc(prefix, unicode.IsSpace) || !printable(prefix) {
		return nil, errors.New("awsmicrovm: images are listed by a name's prefix")
	}

	var all []Image

	// LISTED IS EVERY ITEM ANY PAGE NAMED, its prefix or not, keyed by its name and ARN together, so
	// a stranger carrying another's ARN never shadows it: what says whether a page advanced.
	listed := map[string]bool{}
	tokens := map[string]bool{}
	next := ""

	for range maxPages {
		q := url.Values{"nameFilter": {prefix}, "maxResults": {strconv.Itoa(pageSize)}}
		if next != "" {
			q.Set("nextToken", next)
		}

		var raw wireVM
		if err := c.call(ctx, http.MethodGet, "/microvm-images", q, nil, &raw); err != nil {
			return nil, err
		}

		var items []wireVM
		if present, ok := raw.field("items", &items); !present || !ok || len(items) > pageSize {
			return nil, ErrBadAnswer
		}

		token, ok := raw.text("nextToken")
		if !ok {
			return nil, ErrBadAnswer
		}

		onPage := map[string]bool{}
		fresh := 0

		for _, w := range items {
			// EVERY ITEM IS A NAME AND AN ARN, and one not beginning with the prefix, a stranger's in
			// any shape the account holds it, is counted for the pager and asked nothing else. One
			// kept is an ARN of an image that ends in its name, and nothing more: its state, versions
			// and tags are GetImage's, read again, so an image in a shape billet does not know never
			// stops a listing.
			name, nameOK := w.text("name")
			arn, arnOK := w.text("imageArn")
			key := name + "\x00" + arn

			if !nameOK || !arnOK || name == "" || arn == "" || onPage[key] {
				return nil, ErrBadAnswer
			}

			onPage[key] = true

			if listed[key] {
				continue
			}

			listed[key] = true
			fresh++

			if !strings.HasPrefix(name, prefix) {
				continue
			}

			if !strings.HasSuffix(arn, ":microvm-image:"+name) || !validImageARN(arn) {
				return nil, ErrBadAnswer
			}

			all = append(all, Image{ARN: arn, Name: name})
		}

		if token == "" {
			return all, nil
		}

		// A PAGER THAT DOES NOT ADVANCE: a page of only what was listed already, with more to come.
		if tokens[token] || (len(items) > 0 && fresh == 0) {
			return nil, ErrBadAnswer
		}

		tokens[token] = true
		next = token
	}

	return nil, fmt.Errorf("%w: images named %s* list past %d pages", ErrListingTooLong, prefix, maxPages)
}

// GetImage reads one image by its ARN, its tags with it. ErrNotFound is AWS's answer, never
// proof it is gone.
func (c *Client) GetImage(ctx context.Context, image string) (Image, error) {
	if !validImageARN(image) {
		return Image{}, errors.New("awsmicrovm: an image is read by its ARN")
	}

	var w wireVM
	if err := c.call(ctx, http.MethodGet, imagePath(image), nil, nil, &w); err != nil {
		return Image{}, err
	}

	img, err := readImage(w)
	if err != nil || img.ARN != image {
		return Image{}, ErrBadAnswer
	}

	var tags map[string]string
	if present, ok := w.field("tags", &tags); present && (!ok || !validTags(tags)) {
		return Image{}, ErrBadAnswer
	}

	img.Tags = tags

	return img, nil
}
