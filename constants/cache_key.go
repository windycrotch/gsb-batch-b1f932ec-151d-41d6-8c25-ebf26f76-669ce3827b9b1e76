package constants

const (
	// CacheKeyHibpClient is the legacy go-hibp client cache key.
	CacheKeyHibpClient = "hibp.client"
	// CacheKeyHibpUpstreamClient caches the resilient upstream.Client
	// (retry + bounded LRU + singleflight) for the lifetime of a connection.
	CacheKeyHibpUpstreamClient = "hibp.upstream.client"
)
