package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsinstance"
	"github.com/billet-dev/billet/internal/awsscheduler"
	"github.com/billet-dev/billet/internal/idlestopmark"
)

// idleStopHost is this EC2 host as its idle stop asks it (#2256): its instance id and region,
// read once from its own identity document, and the Scheduler and EC2 clients of that region,
// signed with the host's own credentials. One loop uses it, so it holds no lock.
type idleStopHost struct {
	identity  func(ctx context.Context) ([]byte, error)
	instance  string
	scheduler *awsscheduler.Client
	ec2       *awsinstance.Client
}

// newIdleStopHost is the host its identity document names.
func newIdleStopHost() *idleStopHost {
	return &idleStopHost{identity: func(ctx context.Context) ([]byte, error) {
		doc, _, err := awscreds.InstanceIdentity(ctx, "")

		return doc, err
	}}
}

// ready reads the identity document the first time it is asked, and builds the clients.
func (h *idleStopHost) ready(ctx context.Context) error {
	if h.instance != "" {
		return nil
	}

	doc, err := h.identity(ctx)
	if err != nil {
		return fmt.Errorf("read this instance's identity document: %w", err)
	}

	var id struct {
		InstanceID string `json:"instanceId"`
		Region     string `json:"region"`
	}

	if err := json.Unmarshal(doc, &id); err != nil {
		return fmt.Errorf("read this instance's identity document: %w", err)
	}

	if id.InstanceID == "" || id.Region == "" {
		return errors.New("this instance's identity document names no instance or no region")
	}

	creds := awscreds.Default()
	h.scheduler = awsscheduler.New(id.Region, "", creds, nil)
	h.ec2 = awsinstance.New(id.Region, "", creds, nil)
	h.instance = id.InstanceID

	return nil
}

// Instance answers this host's instance id.
func (h *idleStopHost) Instance(ctx context.Context) (string, error) {
	if err := h.ready(ctx); err != nil {
		return "", err
	}

	return h.instance, nil
}

// Create, Get and Delete are Scheduler's, and Stop EC2's, each once the host is read.
func (h *idleStopHost) Create(ctx context.Context, w awsscheduler.Wake) (string, error) {
	if err := h.ready(ctx); err != nil {
		return "", err
	}

	return h.scheduler.Create(ctx, w)
}

// Get reads a schedule.
func (h *idleStopHost) Get(ctx context.Context, name, group string) (awsscheduler.Schedule, error) {
	if err := h.ready(ctx); err != nil {
		return awsscheduler.Schedule{}, err
	}

	return h.scheduler.Get(ctx, name, group)
}

// Delete deletes a schedule.
func (h *idleStopHost) Delete(ctx context.Context, name, group string) error {
	if err := h.ready(ctx); err != nil {
		return err
	}

	return h.scheduler.Delete(ctx, name, group)
}

// Stop stops this host's instance.
func (h *idleStopHost) Stop(ctx context.Context, instance string) (string, error) {
	if err := h.ready(ctx); err != nil {
		return "", err
	}

	return h.ec2.Stop(ctx, instance)
}

// bootIDPath is this boot's id, as the kernel says it.
const bootIDPath = "/proc/sys/kernel/random/boot_id"

// thisBootID reads this boot's id: a host that stops and starts again boots anew.
func thisBootID() (string, error) { return bootIDAt(bootIDPath) }

// bootIDAt reads the boot id in the file at path. One the kernel would not write is unread, as the
// converge guard has it, and never a name for a record, which would then not be written at all.
func bootIDAt(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read this boot's id: %w", err)
	}

	id := strings.TrimSpace(string(raw))
	if !idlestopmark.IsBoot(id) {
		return "", fmt.Errorf("%s holds no boot id", path)
	}

	return id, nil
}
