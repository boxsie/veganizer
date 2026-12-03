// Package seatmcp is the MCP server the seat gives its claude over http: the
// room tools, and the permission prompt tool that decides what claude may do.
package seatmcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"veganizer/internal/channel"
)

// NewServer builds the server. The room tools are run by call; while it is nil
// they answer that there is no room. p decides the permission asks; nil is
// NewPermission().
func NewServer(call channel.CallFunc, p *Permission) *mcp.Server {
	if call == nil {
		call = noRoom
	}
	if p == nil {
		p = NewPermission()
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "veganizer", Version: "0.0.1"}, nil)
	channel.AddSeatTools(s, call)
	p.addTool(s)
	return s
}

// Handler serves srv over streamable http. It checks no credentials and knows
// nobody: whoever mounts it checks them, and names the caller with Identified.
func Handler(srv *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
}

// ErrNoRoom is what the room tools answer while there is no room.
var ErrNoRoom = errors.New("the room isn't connected")

func noRoom(context.Context, string, json.RawMessage) (string, error) {
	return "", ErrNoRoom
}
