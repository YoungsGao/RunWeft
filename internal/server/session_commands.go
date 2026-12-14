package server

import (
	"strings"

	"github.com/gin-gonic/gin"
)

// The list is session-specific. Re-read it before executing so stale clients
// cannot call disabled commands or turn raw input into a different command.
func (s *Server) executeSessionCommand(c *gin.Context) {
	var in struct {
		Command, Raw string
		Args         []string
	}
	if !jsonInputLimit(c, &in, '{', 64<<10) {
		return
	}
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	peer := s.hub.OnlinePeer(row.ConnectorID)
	if !s.requireCapability(c, row, peer, "session.commands") {
		return
	}
	name := strings.TrimPrefix(in.Command, "/")
	if name == "" || len(name) > 128 || len(in.Args) > 128 || strings.ContainsAny(name, " /\t\r\n") {
		fail(c, 422, "invalid command")
		return
	}
	params := sessionParams(row)
	params["limit"] = 1000
	catalog, err := s.sessionRPC(c.Request.Context(), row, peer, "session.commands", params)
	if err != nil {
		rpcFailure(c, err, "commands")
		return
	}
	commands, _ := catalog["commands"].([]any)
	for _, item := range commands {
		command := objectValue(item)
		id := jsonText(command["id"])
		aliases, _ := command["aliases"].([]any)
		matches := func(value string) bool {
			if id == value {
				return true
			}
			for _, alias := range aliases {
				if jsonText(alias) == value {
					return true
				}
			}
			return false
		}
		if !matches(name) || command["enabled"] != true || id == "kill-chatgpt" {
			continue
		}
		parts := strings.Fields(in.Raw)
		if len(parts) > 0 && !matches(strings.TrimPrefix(parts[0], "/")) || command["acceptsArgs"] != true && (len(parts) > 1 || len(in.Args) > 0) {
			fail(c, 422, "invalid command arguments")
			return
		}
		params = sessionParams(row)
		params["command"] = id
		if len(in.Args) > 0 {
			params["args"] = in.Args
		}
		if in.Raw != "" {
			params["raw"] = in.Raw
		}
		result, err := s.sessionRPC(c.Request.Context(), row, peer, "session.command.execute", params)
		if err != nil {
			rpcFailure(c, err, "command")
			return
		}
		if _, ok := result["ok"].(bool); !ok || result["command"] != id {
			fail(c, 502, "invalid command response")
			return
		}
		result["serverTime"] = nowISO()
		result["session"] = s.presentSession(row)
		c.JSON(200, result)
		return
	}
	fail(c, 409, "command is unavailable")
}
