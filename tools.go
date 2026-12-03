//go:build tools

// pins modules the build needs so go mod vendor keeps them.
package veganizer

import (
	_ "github.com/gorilla/websocket"
	_ "github.com/modelcontextprotocol/go-sdk/jsonrpc"
	_ "github.com/modelcontextprotocol/go-sdk/mcp"
	_ "github.com/slack-go/slack"
	_ "github.com/slack-go/slack/slackevents"
	_ "github.com/slack-go/slack/socketmode"
)
