package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gopm/internal/client"
	"gopm/internal/common"
	"gopm/internal/server"
)

func main() {
	mode := flag.String("mode", "", "server or client")
	port := flag.Int("port", 0, "server control port (server mode)")
	serverAddr := flag.String("server", "", "server control address (client mode)")
	local := flag.String("local", "", "local address or port (client mode)")
	mapPort := flag.Int("map", 0, "server exposed port (client mode)")
	token := flag.String("token", "", "authentication token")
	name := flag.String("name", "", "client name (client mode)")
	retry := flag.Bool("retry", false, "auto reconnect (client mode)")
	configPath := flag.String("config", "", "client config file with several mappings (client mode)")
	verbose := flag.Bool("verbose", false, "verbose logging")
	timeout := flag.Int("timeout", 0, "auto shutdown after N seconds (0=forever)")
	maxFails := flag.Int("max-fails", server.DefaultMaxAuthFails, "auth failures per source IP before ban (server mode)")
	banDuration := flag.Duration("ban-duration", server.DefaultBanDuration, "base ban duration for banned IPs, doubling per repeat (server mode)")
	allow := flag.String("allow", "", "comma-separated IPs/CIDRs allowed on the control port, e.g. 1.2.3.4,10.0.0.0/8 (server mode, empty=all)")
	allowPorts := flag.String("allow-ports", "", "map ports clients may register, comma-separated ports/ranges, e.g. 8000-9000,3000 (server mode, empty=all)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("gopm", common.Version)
		return
	}

	common.SetVerbose(*verbose)

	// Set up signal handling for graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	// onSignal runs f on the first signal. Afterwards the default handler is
	// restored, so a second Ctrl+C terminates the process immediately should
	// the graceful shutdown ever hang.
	onSignal := func(f func()) {
		go func() {
			<-sigCh
			signal.Stop(sigCh)
			f()
		}()
	}

	switch *mode {
	case "server":
		if *port <= 0 {
			fmt.Fprintln(os.Stderr, "error: -port is required in server mode")
			flag.Usage()
			os.Exit(1)
		}
		s, err := server.NewServer(server.Config{
			ControlPort:  *port,
			Token:        *token,
			MaxAuthFails: *maxFails,
			BanDuration:  *banDuration,
			AllowList:    *allow,
			AllowPorts:   *allowPorts,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}

		onSignal(func() {
			common.Info("received shutdown signal, shutting down...")
			s.Shutdown()
		})
		if *timeout > 0 {
			common.Info("auto shutdown in %d seconds", *timeout)
			time.AfterFunc(time.Duration(*timeout)*time.Second, func() {
				common.Info("timeout reached, shutting down...")
				s.Shutdown()
			})
		}

		if err := s.Run(); err != nil {
			common.Fatal("server error: %v", err)
		}
		common.Info("server stopped")

	case "client":
		var cfg *client.FileConfig
		if *configPath != "" {
			if *local != "" || *mapPort != 0 || *name != "" {
				fmt.Fprintln(os.Stderr, "error: -config cannot be combined with -local, -map or -name; mappings come from the file")
				os.Exit(1)
			}
			var err error
			if cfg, err = client.LoadConfig(*configPath); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			// Flags given explicitly on the command line override the file.
			flag.Visit(func(f *flag.Flag) {
				switch f.Name {
				case "server":
					cfg.Server = *serverAddr
				case "token":
					cfg.Token = *token
				case "retry":
					cfg.Retry = *retry
				}
			})
		} else {
			if *serverAddr == "" || *local == "" || *mapPort <= 0 {
				fmt.Fprintln(os.Stderr, "error: -server, -local, and -map are required in client mode")
				flag.Usage()
				os.Exit(1)
			}
			cfg = &client.FileConfig{
				Server: *serverAddr,
				Token:  *token,
				Retry:  *retry,
				Mappings: []client.MapEntry{{
					Name:  *name,
					Local: *local,
					Map:   *mapPort,
				}},
			}
		}
		m := client.NewMulti(cfg)

		onSignal(func() {
			common.Info("received shutdown signal, stopping client...")
			m.Stop()
		})
		if *timeout > 0 {
			common.Info("auto shutdown in %d seconds", *timeout)
			time.AfterFunc(time.Duration(*timeout)*time.Second, func() {
				common.Info("timeout reached, stopping client...")
				m.Stop()
			})
		}

		if err := m.Run(); err != nil {
			common.Fatal("client error: %v", err)
		}
		common.Info("client stopped")

	default:
		fmt.Fprintln(os.Stderr, "error: -mode must be 'server' or 'client'")
		flag.Usage()
		os.Exit(1)
	}
}
