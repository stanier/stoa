package mcp

import "context"

// MetaUserID is the tools/call _meta key that carries the stoa user a call is
// made for. Only servers configured with pass_user_id receive it.
const MetaUserID = "stoa/user_id"

type callerUserKey struct{}

// WithCallerUser returns ctx marked as acting for userID. MCP tool calls made
// with it tell servers that opt in which user they act for.
func WithCallerUser(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, callerUserKey{}, userID)
}

// CallerUser returns the user ctx acts for, or "" if none.
func CallerUser(ctx context.Context) string {
	v, _ := ctx.Value(callerUserKey{}).(string)
	return v
}
