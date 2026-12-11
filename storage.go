package ipam

import "context"

// Closer is implemented by storages that hold resources which must be released
// on shutdown, e.g. to flush buffered writes to disk.
type Closer interface {
	// Close flushes pending state and releases resources. After Close the
	// storage must not be used anymore.
	Close() error
}

// Durable is implemented by storages which buffer writes. The Ipamer calls
// WaitDurable before reporting a mutating operation as successful, so that a
// successful allocation survives a restart of the service.
type Durable interface {
	// WaitDurable blocks until all mutations accepted so far are persisted.
	WaitDurable(ctx context.Context) error
}

// Storage is a interface to store ipam objects.
type Storage interface {
	Name() string
	CreatePrefix(ctx context.Context, prefix Prefix, namespace string) (Prefix, error)
	ReadPrefix(ctx context.Context, prefix string, namespace string) (Prefix, error)
	DeleteAllPrefixes(ctx context.Context, namespace string) error
	ReadAllPrefixes(ctx context.Context, namespace string) (Prefixes, error)
	ReadAllPrefixCidrs(ctx context.Context, namespace string) ([]string, error)
	UpdatePrefix(ctx context.Context, prefix Prefix, namespace string) (Prefix, error)
	DeletePrefix(ctx context.Context, prefix Prefix, namespace string) (Prefix, error)
	CreateNamespace(ctx context.Context, namespace string) error
	ListNamespaces(ctx context.Context) ([]string, error)
	DeleteNamespace(ctx context.Context, namespace string) error
}
