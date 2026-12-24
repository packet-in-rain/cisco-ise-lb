package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"

	"iselb/internal/balancer"
	"iselb/internal/cluster"
	"iselb/internal/config"
	"iselb/internal/proxy"
	"iselb/internal/sim"
	"iselb/internal/sysapply"
	"iselb/internal/web"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "run":
		err = cmdRun(args)
	case "validate":
		err = cmdValidate(args)
	case "status":
		err = cmdStatus(args)
	case "sessions":
		err = cmdSessions(args)
	case "maintenance":
		err = cmdMaintenance(args)
	case "sim":
		err = cmdSim(args)
	case "selftest":
		err = cmdSelfTest()
	case "version", "--version", "-v":
		fmt.Printf("iselb v%s (Cisco ISE HA AAA Load Balancer)\n", web.AppVersion)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`iselb — Custom HA Load Balancer for Cisco ISE (RADIUS 1812/1813 + TACACS+ 49)

Usage:
  iselb run --config /etc/iselb/config.yaml         Start the load balancer daemon
  iselb validate --config /etc/iselb/config.yaml    Validate YAML configuration
  iselb status [--url https://127.0.0.1:8443]       Show live cluster & ISE health
  iselb sessions [--search <mac-or-ip>]             Search active sticky sessions
  iselb maintenance <backend-id> <on|off>           Toggle ISE node Maintenance mode
  iselb sim [--secret TestSecret123]                Run local 2-node Cisco ISE lab simulator
  iselb selftest                                    Run full automated end-to-end cluster self-test
  iselb version                                     Print version`)
}

func cmdValidate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/iselb/config.yaml", "path to YAML config")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	fmt.Printf("OK: configuration %q is valid (node=%s, vip=%s, backends=%d, transparent=%v, coa_snat=%v)\n",
		*cfgPath, cfg.Node.ID, cfg.Node.VIP, len(cfg.Backends), cfg.Node.TransparentSourceIP, cfg.CoA.IsSNATToVIP())
	return nil
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/iselb/config.yaml", "path to YAML config")
	_ = fs.Parse(args)

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for {
		reload, err := runOnce(sigCtx, *cfgPath)
		if err != nil {
			return err
		}
		if !reload || sigCtx.Err() != nil {
			return nil
		}
		log.Printf("[ISE-LB] reloading configuration from %s...", *cfgPath)
		time.Sleep(250 * time.Millisecond)
	}
}

func runOnce(parentCtx context.Context, cfgPath string) (bool, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return false, err
	}

	runCtx, cancelRun := context.WithCancel(parentCtx)
	defer cancelRun()

	var reloadFlag atomic.Bool
	var applyMu sync.Mutex

	triggerReload := func() {
		if reloadFlag.CompareAndSwap(false, true) {
			cancelRun()
		}
	}

	reg := balancer.NewRegistry(cfg)
	reg.StartVRRPWatcher(runCtx)
	reg.Sticky().StartJanitor(runCtx)
	reg.StartHealthChecks(runCtx)

	peerSync := cluster.NewPeerSync(cfg, reg, reg.StartedAt())

	applyLocal := func(settings config.ClusterSettings, actor string) (*config.Config, error) {
		newCfg, err := cfg.CloneWithClusterSettings(settings)
		if err != nil {
			return nil, err
		}
		if err := config.SaveAtomic(cfgPath, newCfg); err != nil {
			return nil, err
		}
		if err := sysapply.ApplySystemNetworking(cfg, newCfg); err != nil {
			// Roll back YAML if system networking apply failed so disk & kernel stay consistent.
			_ = config.SaveAtomic(cfgPath, cfg)
			return nil, err
		}
		reg.AddEvent("warn", "config", fmt.Sprintf("Cluster configuration updated by %s (VIP=%s, transparent=%v) — reloading",
			actor, newCfg.Node.VIP, newCfg.Node.TransparentSourceIP))
		time.AfterFunc(300*time.Millisecond, triggerReload)
		return newCfg, nil
	}

	peerSync.SetConfigApplier(func(settings config.ClusterSettings) error {
		applyMu.Lock()
		defer applyMu.Unlock()
		_, err := applyLocal(settings, "PeerSync")
		return err
	})

	if err := peerSync.Start(runCtx); err != nil {
		return false, err
	}

	var authProxy, acctProxy *proxy.RadiusProxy
	if cfg.Listeners.IsRadiusEnabled() {
		authProxy = proxy.NewRadiusProxy(cfg, reg, false)
		if err := authProxy.Start(runCtx); err != nil {
			return false, err
		}
		acctProxy = proxy.NewRadiusProxy(cfg, reg, true)
		if err := acctProxy.Start(runCtx); err != nil {
			return false, err
		}
	} else {
		log.Printf("[RADIUS] disabled by configuration (ports %d/%d not bound)", cfg.Listeners.RadiusAuthPort, cfg.Listeners.RadiusAcctPort)
	}

	var tacProxy *proxy.TacacsProxy
	if cfg.Listeners.IsTacacsEnabled() {
		tacProxy = proxy.NewTacacsProxy(cfg, reg)
		if err := tacProxy.Start(runCtx); err != nil {
			return false, err
		}
	} else {
		log.Printf("[TACACS+] disabled by configuration (port %d not bound)", cfg.Listeners.TacacsPort)
	}

	adminSrv := web.NewServer(cfg, reg)
	adminSrv.SetConfigSaveHandler(func(ctx context.Context, settings config.ClusterSettings, actor string) (web.ConfigSaveResult, error) {
		applyMu.Lock()
		defer applyMu.Unlock()

		// Validate locally first before touching peer or disk.
		newCfg, err := cfg.CloneWithClusterSettings(settings)
		if err != nil {
			return web.ConfigSaveResult{}, err
		}

		res := web.ConfigSaveResult{
			OldVIP: cfg.Node.VIP,
			NewVIP: newCfg.Node.VIP,
		}

		if cfg.Peer.Enabled {
			if err := peerSync.PushConfig(ctx, settings); err != nil {
				res.PeerError = err.Error()
				log.Printf("[CONFIG] peer sync warning: %v", err)
			} else {
				res.PeerSynced = true
			}
		}

		if _, err := applyLocal(settings, actor); err != nil {
			return res, err
		}
		return res, nil
	})
	if err := adminSrv.Start(runCtx); err != nil {
		return false, err
	}

	log.Printf("[ISE-LB] node=%s started cleanly (VIP=%s, MASTER=%v, transparent=%v)",
		cfg.Node.ID, cfg.Node.VIP, reg.IsVRRPMaster(), cfg.Node.TransparentSourceIP)

	<-runCtx.Done()

	// Synchronously close all listeners so reload can immediately re-bind ports with zero conflict.
	shutCtx, cancelShut := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShut()
	if authProxy != nil {
		_ = authProxy.Close()
	}
	if acctProxy != nil {
		_ = acctProxy.Close()
	}
	if tacProxy != nil {
		_ = tacProxy.Close()
	}
	_ = peerSync.Close(shutCtx)
	_ = adminSrv.Close(shutCtx)

	if reloadFlag.Load() && parentCtx.Err() == nil {
		return true, nil
	}
	log.Printf("[ISE-LB] shutdown signal received, exiting.")
	return false, nil
}

func newAdminClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
}

func adminFlags(fs *flag.FlagSet) (baseURL, user, pass *string) {
	baseURL = fs.String("url", "https://127.0.0.1:8443", "ISE-LB admin URL")
	user = fs.String("user", "admin", "Admin username")
	pass = fs.String("pass", os.Getenv("ISELB_ADMIN_PASS"), "Admin password (or env ISELB_ADMIN_PASS)")
	return
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	baseURL, user, pass := adminFlags(fs)
	_ = fs.Parse(args)

	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(*baseURL, "/")+"/api/v1/status", nil)
	if err != nil {
		return err
	}
	if *pass != "" {
		req.SetBasicAuth(*user, *pass)
	}
	resp, err := newAdminClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var st web.StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return err
	}

	role := "BACKUP"
	if st.VRRPMaster {
		role = "MASTER"
	}
	fmt.Printf("ISE-LB v%s | Node: %s (%s) | VIP: %s | VRRP: %s | CoA->VIP: %v\n",
		st.Version, st.NodeID, st.LocalIP, st.VIP, role, st.CoASNATToVIP)
	if st.Peer.Enabled {
		fmt.Printf("Peer LB: %s (%s) | Alive: %v | PeerMaster: %v\n",
			st.Peer.PeerID, st.Peer.RemoteAddr, st.Peer.Alive, st.Peer.PeerIsMaster)
	}
	fmt.Printf("Sticky Sessions: RADIUS=%d | TACACS+=%d\n\n", st.StickyRadiusCount, st.StickyTacacsCount)

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tIP\tMAINT\tRADIUS\tTACACS+\tAUTH\tACCT\tTAC_CONNS\tSTICKY\tERR")
	for _, b := range st.Backends {
		rState := fmt.Sprintf("UP (%.1fms)", b.RadiusHealth.LatencyMS)
		if !b.RadiusHealth.Enabled {
			rState = "DISABLED"
		} else if !b.RadiusHealth.Up {
			rState = "DOWN"
		}
		tState := fmt.Sprintf("UP (%.1fms)", b.TacacsHealth.LatencyMS)
		if !b.TacacsHealth.Enabled {
			tState = "DISABLED"
		} else if !b.TacacsHealth.Up {
			tState = "DOWN"
		}
		maint := "no"
		if b.Maintenance {
			maint = "YES"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\n",
			b.ID, b.IP, maint, rState, tState, b.RadiusAuthPackets, b.RadiusAcctPackets, b.TacacsConns, b.ActiveStickySessions, b.Errors)
	}
	_ = tw.Flush()
	return nil
}

func cmdSessions(args []string) error {
	fs := flag.NewFlagSet("sessions", flag.ExitOnError)
	baseURL, user, pass := adminFlags(fs)
	search := fs.String("search", "", "filter by MAC, IP, username or ISE node")
	limit := fs.Int("limit", 100, "max sessions to display")
	_ = fs.Parse(args)

	endpoint := fmt.Sprintf("%s/api/v1/sessions?q=%s&limit=%d",
		strings.TrimRight(*baseURL, "/"), url.QueryEscape(*search), *limit)
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if *pass != "" {
		req.SetBasicAuth(*user, *pass)
	}
	resp, err := newAdminClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Count    int                     `json:"count"`
		Sessions []balancer.SessionEntry `json:"sessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROTOCOL\tKEY\tCLIENT_IP\tUSERNAME\tBACKEND\tPACKETS\tTTL")
	for _, s := range payload.Sessions {
		ttl := time.Until(s.ExpiresAt).Truncate(time.Second)
		if ttl < 0 {
			ttl = 0
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			strings.ToUpper(s.Protocol), s.Key, s.ClientIP, s.Username, s.BackendID, s.Packets, ttl)
	}
	_ = tw.Flush()
	return nil
}

func cmdMaintenance(args []string) error {
	fs := flag.NewFlagSet("maintenance", flag.ExitOnError)
	baseURL, user, pass := adminFlags(fs)
	_ = fs.Parse(args)

	rest := fs.Args()
	if len(rest) != 2 || (rest[1] != "on" && rest[1] != "off") {
		return fmt.Errorf("usage: iselb maintenance [--url ...] [--user ...] [--pass ...] <backend-id> <on|off>")
	}
	backendID := rest[0]
	enable := rest[1] == "on"

	endpoint := fmt.Sprintf("%s/api/v1/backends/%s/maintenance",
		strings.TrimRight(*baseURL, "/"), url.PathEscape(backendID))
	body := fmt.Sprintf(`{"maintenance":%v}`, enable)
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if *pass != "" {
		req.SetBasicAuth(*user, *pass)
	}
	resp, err := newAdminClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	fmt.Printf("OK: backend %s maintenance=%v\n", backendID, enable)
	return nil
}

func cmdSim(args []string) error {
	fs := flag.NewFlagSet("sim", flag.ExitOnError)
	secret := fs.String("secret", "TestSecret123", "shared RADIUS secret for simulated ISE nodes")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ise1, err := sim.StartMockISENode(ctx, "ise-1", *secret, 18121, 18131, 4901)
	if err != nil {
		return err
	}
	ise2, err := sim.StartMockISENode(ctx, "ise-2", *secret, 18122, 18132, 4902)
	if err != nil {
		return err
	}

	fmt.Printf("Cisco ISE 2-Node Simulator running (Press Ctrl+C to stop):\n")
	fmt.Printf("  ISE-1 -> 127.0.0.1 | RADIUS Auth=%d, Acct=%d | TACACS+=%d | Secret=%s\n", ise1.AuthPort, ise1.AcctPort, ise1.TacacsPort, *secret)
	fmt.Printf("  ISE-2 -> 127.0.0.1 | RADIUS Auth=%d, Acct=%d | TACACS+=%d | Secret=%s\n", ise2.AuthPort, ise2.AcctPort, ise2.TacacsPort, *secret)
	<-ctx.Done()
	return nil
}

func cmdSelfTest() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	fmt.Println("=== ISE-LB End-to-End Cluster Self-Test ===")
	results, err := sim.RunSelfTest(ctx)
	for _, r := range results {
		badge := "PASS"
		if !r.Passed {
			badge = "FAIL"
		}
		fmt.Printf("[%s] %s\n       %s\n", badge, r.Name, r.Detail)
	}
	if err != nil {
		return err
	}
	fmt.Println("=== ALL 7 SELF-TEST CHECKS PASSED ===")
	return nil
}
