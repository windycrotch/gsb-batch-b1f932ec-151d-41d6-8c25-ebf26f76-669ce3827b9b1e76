package auth

import "context"

type credentialsKeyType struct{}

var credentialsKey = credentialsKeyType{}

// WithCredentials stores the authenticated username and password on the context.
func WithCredentials(ctx context.Context, username, password string) context.Context {
	return context.WithValue(ctx, credentialsKey, credentials{User: username, Pass: password})
}

// CredentialsFrom returns the credentials installed by WithCredentials.
func CredentialsFrom(ctx context.Context) (credentials, bool) {
	c, ok := ctx.Value(credentialsKey).(credentials)
	return c, ok
}
