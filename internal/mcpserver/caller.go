package mcpserver

import "context"

// MetaUserID is the tools/call _meta key in which stoa sends the user a call
// acts for. It is set only for servers configured with pass_user_id.
const MetaUserID = "stoa/user_id"

type callerUserKey struct{}

// WithCallerUser returns ctx marked as acting for userID.
func WithCallerUser(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, callerUserKey{}, userID)
}

// CallerUser returns the user a tool call acts for, as stoa sent it in the
// call's _meta, or "" when the call carried none.
func CallerUser(ctx context.Context) string {
	v, _ := ctx.Value(callerUserKey{}).(string)
	return v
}
