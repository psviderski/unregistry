package unregistry

// Config represents the registry configuration.
type Config struct {
	// Addr is the address on which the registry server will listen.
	Addr string
	// ContainerdSock is the path to the containerd.sock socket.
	ContainerdSock string
	// ContainerdNamespace is the containerd namespace to use for storing images.
	ContainerdNamespace string
	// LogLevel is one of "debug", "info", "warn", "error".
	LogLevel string
	// LogFormatter to use for the logs. Either "text" or "json".
	LogFormatter string
	// WebhookURL receives a CloudEvents message for every pushed tag. Empty disables it.
	WebhookURL string
	// WebhookSecret is sent to WebhookURL in the X-Webhook-Secret header unless it's empty.
	WebhookSecret string
}
