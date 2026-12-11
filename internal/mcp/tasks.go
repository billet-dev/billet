package mcp

import (
	"net/http"

	"github.com/billet-dev/billet/internal/api"
)

// refuseTaskBypass is a task MCP is asked to record in bypassPermissions (#1623), which, as a
// schedule's (#1321), is named only by its owner's own hand: from the API or billet ws, never here.
var refuseTaskBypass = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
	Message: "a task's bypassPermissions mode is given only from billet's app, the API or billet ws, never here; " +
		"record it in auto or acceptEdits"}

// taskModeHere refuses, through MCP, a task in bypassPermissions; every other check is the API's.
func taskModeHere(prompt, mode string) *api.Refusal {
	if prompt != "" && mode == "bypassPermissions" {
		return refuseTaskBypass
	}

	return nil
}
