package mcp

// recoverArgs are recover_workspace's arguments: its acknowledgement is the API's
// (api.RecoverWorkspaceRequest), which every client but the owner's own hand gives (#1770).
type recoverArgs struct {
	ID  string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
	Ack bool   `json:"acknowledge_loss,omitempty" jsonschema:"true, and required: the owner acknowledges the recovery gives up the workspace's memory, its system disk and its suspensions for good, keeping its checkout and their home"`
}
