// Package httpsign signs HTTP requests and responses as defined in RFC 9421, formerly draft-ietf-httpbis-message-signatures.
//
// For client-side message signing and verification, use the Client wrapper.
// Alternatively you can use SignRequest, VerifyResponse etc. directly, but this is more complicated.
// For server-side operation,
// WrapHandler installs a wrapper around a normal HTTP message handler: incoming requests are
// verified (the body is fully read and its Content-Digest validated before the handler runs),
// responses are signed over the exact bytes sent to the client, and optional replay protection
// (ReplayCache, enabled via HandlerConfig.SetReplayCache) ensures each verified signature is
// processed at most once within its validity window.
// Digest functionality (creation and validation of the Content-Digest header) is available automatically
// through the Client and WrapHandler interfaces, otherwise it is available separately.
// Use Message and its Verify method if you need more flexibility such as in a non-HTTP context.
package httpsign
