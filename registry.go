package unregistry

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/registry/handlers"
	// Register filesystem storage driver.
	_ "github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/psviderski/unregistry/internal/storage/containerd"
	"github.com/psviderski/unregistry/internal/webhook"
	"github.com/sirupsen/logrus"
)

// Registry represents a complete instance of the registry.
type Registry struct {
	app    *handlers.App
	server *http.Server
	// webhook is nil if not configured.
	webhook *webhook.Webhook
}

// NewRegistry creates a new registry from the given configuration.
func NewRegistry(cfg Config) (*Registry, error) {
	// Configure logging.
	level, err := logrus.ParseLevel(cfg.LogLevel)
	if err != nil {
		return nil, fmt.Errorf("invalid log level: %w", err)
	}
	logrus.SetLevel(level)

	switch cfg.LogFormatter {
	case "json":
		logrus.SetFormatter(&logrus.JSONFormatter{})
	case "text":
		logrus.SetFormatter(&logrus.TextFormatter{})
	default:
		return nil, fmt.Errorf("invalid log formatter: '%s'; expected 'json' or 'text'", cfg.LogFormatter)
	}

	options := configuration.Parameters{
		"namespace": cfg.ContainerdNamespace,
		"sock":      cfg.ContainerdSock,
	}
	var hook *webhook.Webhook
	if cfg.WebhookURL != "" {
		hook, err = webhook.New(cfg.WebhookURL, cfg.WebhookSecret)
		if err != nil {
			return nil, err
		}
		options["webhook"] = hook
	}

	distConfig := &configuration.Configuration{
		Storage: configuration.Storage{
			"filesystem": configuration.Parameters{
				"rootdirectory": "/tmp/registry", // Dummy storage driver
			},
			"maintenance": configuration.Parameters{
				"uploadpurging": map[interface{}]interface{}{
					"enabled": false,
				},
			},
		},
		Middleware: map[string][]configuration.Middleware{
			"registry": {
				{
					Name:    containerd.MiddlewareName,
					Options: options,
				},
			},
		},
	}
	app := handlers.NewApp(context.Background(), distConfig)
	server := &http.Server{
		Addr:    cfg.Addr,
		Handler: app,
	}

	return &Registry{
		app:     app,
		server:  server,
		webhook: hook,
	}, nil
}

// ListenAndServe starts the HTTP server for the registry.
func (r *Registry) ListenAndServe() error {
	logrus.WithField("addr", r.server.Addr).Info("Starting registry server.")
	if err := r.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Shutdown gracefully shuts down the registry's HTTP server and application object.
func (r *Registry) Shutdown(ctx context.Context) error {
	err := r.server.Shutdown(ctx)
	if appErr := r.app.Shutdown(); appErr != nil {
		err = errors.Join(err, appErr)
	}
	if r.webhook != nil {
		err = errors.Join(err, r.webhook.Shutdown(ctx))
	}
	return err
}
