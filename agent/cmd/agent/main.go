package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/daemon"
	"sharebridge/agent/internal/store"
	"sharebridge/agent/internal/web"
)

var password string

var (
	rootCmd = &cobra.Command{
		Use:   "sharebridge",
		Short: "ShareBridge agent for secure file sharing",
	}
	shareCmd = &cobra.Command{
		Use:                "share",
		Short:              "Share a local file (not available yet)",
		DisableFlagParsing: true,
		SilenceErrors:      true,
		SilenceUsage:       true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// TODO(#26): Share a local file using the daemon code.
			return fmt.Errorf("sharebridge share is not available yet. Run the agent and create shares from its dashboard.")
		},
	}
	daemonCmd = &cobra.Command{
		Use:   "daemon",
		Short: "Start the persistent daemon with web UI",
		RunE:  runDaemon,
	}
)

func init() {
	rootCmd.AddCommand(shareCmd, daemonCmd)

	daemonCmd.Flags().StringVarP(&password, "password", "p", "", "Password for web UI (optional)")
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runDaemon(cmd *cobra.Command, args []string) error {
	cfgMgr, err := config.NewManager()
	if err != nil {
		return fmt.Errorf("create config manager: %w", err)
	}
	cfg := cfgMgr.Get()
	if cfg.APIKey == "" {
		return fmt.Errorf("API key required — set in config.json or SHAREBRIDGE_API_KEY env var")
	}

	st, err := store.New()
	if err != nil {
		return fmt.Errorf("session store: %w", err)
	}
	d, err := daemon.New(cfgMgr, st)
	if err != nil {
		return fmt.Errorf("create daemon: %w", err)
	}

	uiPassword := cfg.UIPassword
	if uiPassword == "" {
		uiPassword = password
	}
	webServer, err := web.NewWebServer(nil, cfg.UIAddr, cfg.UIPort, uiPassword, cfg.UIAllowedHosts)
	if err != nil {
		return fmt.Errorf("create web server: %w", err)
	}
	d.SetWebServer(webServer)
	webServer.SetDaemon(d)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	errChan := d.Start(ctx)
	log.Printf("daemon started — web UI at http://%s:%d", cfg.UIAddr, cfg.UIPort)

	var runErr error
	select {
	case <-ctx.Done():
		log.Println("shutting down...")
	case err := <-errChan:
		if ctx.Err() != nil {
			log.Println("shutting down...")
		} else {
			log.Printf("daemon error: %v", err)
			runErr = err
			cancel()
		}
	}

	if err := d.Stop(); err != nil {
		log.Printf("stop error: %v", err)
	}
	return runErr
}
