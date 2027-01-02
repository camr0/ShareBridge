package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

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
	healthcheckCmd = &cobra.Command{
		Use:   "healthcheck",
		Short: "Check whether the local agent HTTP health endpoint responds 200 OK",
		RunE:  runHealthcheck,
	}
)

func init() {
	rootCmd.AddCommand(shareCmd, daemonCmd, healthcheckCmd)

	daemonCmd.Flags().StringVarP(&password, "password", "p", "", "Password for web UI (optional)")
	_ = daemonCmd.Flags().MarkDeprecated("password", "use UI_PASSWORD_FILE to keep the password out of process arguments")
}

func healthProbeURL(addr string, port int) string {
	host := addr
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/health"
}

func resolveHealthProbeURL() (string, error) {
	// Match docker-entrypoint.sh's legacy /root/.sharebridge mount behavior
	// when Docker executes HEALTHCHECK with the image's default HOME.
	if home := os.Getenv("HOME"); home != "/root" {
		legacyCfg := "/root/.sharebridge/config.json"
		currentCfg := filepath.Join(home, ".sharebridge", "config.json")
		if _, err := os.Stat(legacyCfg); err == nil {
			if _, err := os.Stat(currentCfg); os.IsNotExist(err) {
				if err := os.Setenv("HOME", "/root"); err != nil {
					return "", err
				}
			}
		}
	}

	cfg, err := config.LoadReadOnly()
	if err != nil {
		return "", fmt.Errorf("load config: %w", err)
	}
	return healthProbeURL(cfg.UIAddr, cfg.UIPort), nil
}

func runHealthcheck(cmd *cobra.Command, args []string) error {
	probeURL, err := resolveHealthProbeURL()
	if err != nil {
		return err
	}

	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(probeURL)
	if err != nil {
		return fmt.Errorf("healthcheck %s: %w", probeURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck %s: unexpected status %s", probeURL, resp.Status)
	}
	return nil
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
