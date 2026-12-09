package mcp

import (
	"net/http"

	"github.com/junioryono/billet/internal/api"
)

// recoverArgs are recover_workspace's arguments: its acknowledgement is the API's
// (api.RecoverWorkspaceRequest), which every client but the owner's own hand gives, and MCP always
// (#1770).
type recoverArgs struct {
	ID  string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
	Ack bool   `json:"acknowledge_loss,omitempty" jsonschema:"true, and required: the owner acknowledges the recovery gives up the workspace's memory, its system disk and its suspensions for good, keeping its checkout and their home"`
}

// refuseRecoverUnacknowledged is a recovery asked through MCP without acknowledge_loss, whatever
// client its token was minted to: billet's command line can mint one for MCP, which the API takes as
// its owner's own hand, and a call through MCP may be an agent's.
var refuseRecoverUnacknowledged = &api.Refusal{Status: http.StatusBadRequest, Code: api.CodeBadRequest,
	Message: "a recovery gives up the workspace's memory, its system disk and its suspensions for good, starting " +
		"it again on its old checkout and its owner's home; through MCP it needs acknowledge_loss, which only the " +
		"person whose workspace it is should give"}
