package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/server"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

var (
	version = "v1.11.0" // Default version, overridden by -ldflags during build
	commit  = "develop"
	date    = "20260421"
)

func main() {
	var rootCmd = &cobra.Command{
		Use:   "maxiofs",
		Short: "MaxIOFS - High-Performance S3-Compatible Object Storage",
		Long: `MaxIOFS is a high-performance, S3-compatible object storage system
built in Go with an embedded React web interface.`,
		Version: fmt.Sprintf("%s (commit: %s, built: %s)", version, commit, date),
		RunE:    runServer,
	}

	// Add configuration flags
	rootCmd.PersistentFlags().StringP("config", "c", "", "Configuration file path")
	rootCmd.PersistentFlags().StringP("data-dir", "d", "", "Data directory path")
	rootCmd.PersistentFlags().StringP("listen", "l", ":8080", "API server listen address")
	rootCmd.PersistentFlags().StringP("console-listen", "", ":8081", "Web console listen address")
	// The log level is set in the console (Settings > Logging). The flag stays,
	// so a service started with it still starts, and changes nothing.
	rootCmd.PersistentFlags().StringP("log-level", "", "info", "Ignored: set the log level in the console, Settings > Logging")
	_ = rootCmd.PersistentFlags().MarkDeprecated("log-level", "set the log level in the console, Settings > Logging")
	rootCmd.PersistentFlags().StringP("tls-cert", "", "", "TLS certificate file (enables TLS if provided with --tls-key)")
	rootCmd.PersistentFlags().StringP("tls-key", "", "", "TLS private key file (enables TLS if provided with --tls-cert)")

	// Offline disaster-recovery subcommand (run with the server stopped)
	rootCmd.AddCommand(newRecoverCmd())
	rootCmd.AddCommand(newRepairPointersCmd())
	rootCmd.AddCommand(newMigrateLayoutCmd())
	rootCmd.AddCommand(newReconcileCmd())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func runServer(cmd *cobra.Command, args []string) error {
	return serve(context.Background(), cmd)
}

// serve runs the server until a shutdown signal or until parent is done.
func serve(parent context.Context, cmd *cobra.Command) error {
	// Get TLS flags
	tlsCert, _ := cmd.Flags().GetString("tls-cert")
	tlsKey, _ := cmd.Flags().GetString("tls-key")

	// Validate TLS configuration
	if (tlsCert != "" && tlsKey == "") || (tlsCert == "" && tlsKey != "") {
		return fmt.Errorf("both --tls-cert and --tls-key must be provided together")
	}

	// Load configuration
	cfg, err := config.Load(cmd)
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	// Setup logging
	// Info until the console's log settings are loaded, a moment later.
	setupLogging("info")

	logrus.WithFields(logrus.Fields{
		"version": version,
		"commit":  commit,
		"date":    date,
	}).Info("Starting MaxIOFS")

	if tlsCert != "" && tlsKey != "" {
		cfg.EnableTLS = true
		cfg.CertFile = tlsCert
		cfg.KeyFile = tlsKey
	}
	if cfg.EnableTLS {
		logrus.WithFields(logrus.Fields{
			"cert_file": cfg.CertFile,
			"key_file":  cfg.KeyFile,
		}).Info("TLS enabled - servers will use HTTPS")
	} else {
		logrus.Info("TLS disabled - servers will use HTTP")
	}

	// Create server
	srv, err := server.New(cfg)
	if err != nil {
		return fmt.Errorf("failed to create server: %w", err)
	}

	// Set version information
	srv.SetVersion(version, commit, date)

	// Start server
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	// Handle graceful shutdown
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		<-c
		logrus.Info("Received shutdown signal")
		cancel()
	}()

	if err := srv.Start(ctx); err != nil {
		return fmt.Errorf("server error: %w", err)
	}

	logrus.Info("MaxIOFS stopped")
	return nil
}

func setupLogging(level string) {
	logrus.SetFormatter(&logrus.JSONFormatter{
		TimestampFormat:   time.RFC3339,
		DisableHTMLEscape: true,
	})

	switch level {
	case "debug":
		logrus.SetLevel(logrus.DebugLevel)
	case "info":
		logrus.SetLevel(logrus.InfoLevel)
	case "warn":
		logrus.SetLevel(logrus.WarnLevel)
	case "error":
		logrus.SetLevel(logrus.ErrorLevel)
	default:
		logrus.SetLevel(logrus.InfoLevel)
	}
}
