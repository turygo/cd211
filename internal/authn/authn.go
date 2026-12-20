// Package authn carries the verified authentication result across HTTP
// boundaries without exposing credentials to downstream handlers or logging.
package authn

import "context"

type PrincipalKind string

const (
	OperatorPrincipal     PrincipalKind = "operator"
	RPCClientPrincipal    PrincipalKind = "aria2_client"
	NativeClientPrincipal PrincipalKind = "native_client"
)

type Method string

const (
	RPCSecretMethod   Method = "rpc_secret"
	SessionMethod     Method = "session"
	NativeTokenMethod Method = "native_token"
)

type Principal struct {
	Kind   PrincipalKind
	Method Method
}

type contextKey struct{}

func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, principal)
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(contextKey{}).(Principal)
	return principal, ok
}
