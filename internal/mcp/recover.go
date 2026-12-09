package mcp

import (
	"net/http"

	"github.com/junioryono/billet/internal/api"
)

// refuseRecoverUnacknowledged is a recovery asked through MCP without its owner's acknowledgement of
// what it gives up (#1770): a tool call may be an agent's own, reading what someone else wrote, and a
// recovery's loss of the workspace's memory, system disk and suspensions cannot be undone.
var refuseRecoverUnacknowledged = &api.Refusal{Status: http.StatusBadRequest, Code: api.CodeBadRequest,
	Message: "a recovery gives up the workspace's memory, its system disk and its suspensions for good, starting " +
		"it again on its old checkout; it needs acknowledge_loss, which only the person whose workspace it is " +
		"should give"}

// recoverArgs are recover_workspace's arguments.
type recoverArgs struct {
	ID  string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
	Ack bool   `json:"acknowledge_loss,omitempty" jsonschema:"true, and required: the owner acknowledges the recovery gives up the workspace's memory, its system disk and its suspensions for good, keeping only its checkout"`
}
