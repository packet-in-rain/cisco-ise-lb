package sim

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"iselb/internal/balancer"
	"iselb/internal/cluster"
	"iselb/internal/config"
	"iselb/internal/proxy"
	"iselb/internal/radius"
	"iselb/internal/web"
)

// MockISENode emulates a single Cisco ISE PSN handling RADIUS Auth (RFC 3579),
// RADIUS Acct (RFC 2866), and TACACS+ TCP sessions.
type MockISENode struct {
	ID     string
	Secret string

	authConn *net.UDPConn
	acctConn *net.UDPConn
	tacLn    net.Listener

	AuthPort   int
	AcctPort   int
	TacacsPort int

	radiusDown atomic.Bool
	tacacsDown atomic.Bool

	AuthCount   atomic.Uint64
	AcctCount   atomic.Uint64
	TacacsCount atomic.Uint64

	closeOnce sync.Once
}

func StartMockISENode(ctx context.Context, id, secret string, authPort, acctPort, tacPort int) (*MockISENode, error) {
	authConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: authPort})
	if err != nil {
		return nil, fmt.Errorf("mock %s auth listen: %w", id, err)
	}
	acctConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: acctPort})
	if err != nil {
		_ = authConn.Close()
		return nil, fmt.Errorf("mock %s acct listen: %w", id, err)
	}
	tacLn, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", tacPort))
	if err != nil {
		_ = authConn.Close()
		_ = acctConn.Close()
		return nil, fmt.Errorf("mock %s tacacs listen: %w", id, err)
	}

	node := &MockISENode{
		ID:         id,
		Secret:     secret,
		authConn:   authConn,
		acctConn:   acctConn,
		tacLn:      tacLn,
		AuthPort:   authConn.LocalAddr().(*net.UDPAddr).Port,
		AcctPort:   acctConn.LocalAddr().(*net.UDPAddr).Port,
		TacacsPort: tacLn.Addr().(*net.TCPAddr).Port,
	}

	go node.serveAuth(ctx)
	go node.serveAcct(ctx)
	go node.serveTacacs(ctx)
	go func() {
		<-ctx.Done()
		node.Close()
	}()
	return node, nil
}

func (m *MockISENode) SetRadiusDown(down bool) {
	m.radiusDown.Store(down)
}

func (m *MockISENode) SetTacacsDown(down bool) {
	m.tacacsDown.Store(down)
}

func (m *MockISENode) Close() {
	m.closeOnce.Do(func() {
		_ = m.authConn.Close()
		_ = m.acctConn.Close()
		_ = m.tacLn.Close()
	})
}

func (m *MockISENode) serveAuth(ctx context.Context) {
	buf := make([]byte, radius.MaxPacketLen)
	for {
		n, addr, err := m.authConn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if m.radiusDown.Load() {
			continue // Simulate hung ISE RADIUS runtime (silent drop)
		}
		pkt := buf[:n]
		meta, err := radius.ParseMetadata(pkt)
		if err != nil {
			continue
		}
		if m.Secret != "" {
			if err := radius.VerifyRequestMessageAuthenticator(pkt, m.Secret); err != nil {
				continue // Enforce BLAST-RADIUS CVE-2024-3596 just like modern Cisco ISE!
			}
		}
		m.AuthCount.Add(1)
		code := radius.CodeAccessAccept
		if meta.UserName == "ise-lb-healthcheck" {
			// Real ISE health-check policy often returns Access-Reject to avoid AD load!
			code = radius.CodeAccessReject
		}
		resp := radius.BuildSignedResponse(code, meta.Identifier, meta.Authenticator, m.Secret, "ISE:"+m.ID)
		_, _ = m.authConn.WriteToUDP(resp, addr)
	}
}

func (m *MockISENode) serveAcct(ctx context.Context) {
	buf := make([]byte, radius.MaxPacketLen)
	for {
		n, addr, err := m.acctConn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if m.radiusDown.Load() {
			continue
		}
		meta, err := radius.ParseMetadata(buf[:n])
		if err != nil {
			continue
		}
		m.AcctCount.Add(1)
		resp := radius.BuildSignedResponse(radius.CodeAccountingResponse, meta.Identifier, meta.Authenticator, m.Secret, "ISE:"+m.ID)
		_, _ = m.acctConn.WriteToUDP(resp, addr)
	}
}

func (m *MockISENode) serveTacacs(ctx context.Context) {
	for {
		conn, err := m.tacLn.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if m.tacacsDown.Load() {
			_ = conn.Close()
			continue
		}
		m.TacacsCount.Add(1)
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			rd := bufio.NewReader(c)
			line, err := rd.ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return
			}
			_, _ = fmt.Fprintf(c, "TACACS-OK:%s:%s\n", m.ID, strings.TrimSpace(line))
		}(conn)
	}
}

type SelfTestResult struct {
	Name   string
	Passed bool
	Detail string
}

// RunSelfTest spins up an end-to-end local 2-LB + 2-ISE cluster on ephemeral localhost ports
// and validates RADIUS RFC 3579 health probes, Calling-Station-Id Auth+Acct stickiness,
// TACACS+ balancing, Peer Sync replication, independent service failover, Maintenance mode,
// and HTTPS Web API/Prometheus metrics.
func RunSelfTest(ctx context.Context) ([]SelfTestResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	secret := "SelfTestISESecret!2026"
	peerSecret := "SelfTestPeerToken!2026"
	adminPass := "SelfTestAdmin123"

	ise1, err := StartMockISENode(ctx, "ise-1", secret, 0, 0, 0)
	if err != nil {
		return nil, err
	}
	ise2, err := StartMockISENode(ctx, "ise-2", secret, 0, 0, 0)
	if err != nil {
		return nil, err
	}

	lb1AuthPort, lb1AcctPort, lb1TacPort, lb1PeerPort, lb1AdminPort := allocPorts()
	lb2AuthPort, lb2AcctPort, lb2TacPort, lb2PeerPort, lb2AdminPort := allocPorts()

	makeCfg := func(id string, authP, acctP, tacP, peerListenP, peerRemoteP, adminP int) *config.Config {
		cfg := &config.Config{
			Node: config.NodeConfig{
				ID:                  id,
				Interface:           "lo",
				LocalIP:             "127.0.0.1",
				VIP:                 "127.0.0.1",
				TransparentSourceIP: false,
			},
			Listeners: config.ListenersConfig{
				BindIP:            "127.0.0.1",
				RadiusAuthPort:    authP,
				RadiusAcctPort:    acctP,
				TacacsPort:        tacP,
				UDPSessionTimeout: config.Duration{Duration: 5 * time.Second},
				TCPConnectTimeout: config.Duration{Duration: 2 * time.Second},
				TCPIdleTimeout:    config.Duration{Duration: 30 * time.Second},
			},
			HealthCheck: config.HealthCheckConfig{
				Enabled:           config.BoolPtr(true),
				Interval:          config.Duration{Duration: 500 * time.Millisecond},
				Timeout:           config.Duration{Duration: 300 * time.Millisecond},
				FailThreshold:     2,
				RiseThreshold:     2,
				FailOpenOnAllDown: config.BoolPtr(true),
				RadiusUsername:    "ise-lb-healthcheck",
				RadiusPassword:    "healthcheck",
				RadiusSecret:      secret,
			},
			Backends: []config.BackendConfig{
				{ID: "ise-1", Name: "Cisco ISE Primary", IP: "127.0.0.1", RadiusAuthPort: ise1.AuthPort, RadiusAcctPort: ise1.AcctPort, TacacsPort: ise1.TacacsPort, Weight: 100},
				{ID: "ise-2", Name: "Cisco ISE Secondary", IP: "127.0.0.1", RadiusAuthPort: ise2.AuthPort, RadiusAcctPort: ise2.AcctPort, TacacsPort: ise2.TacacsPort, Weight: 100},
			},
			Peer: config.PeerConfig{
				Enabled:      true,
				ListenAddr:   fmt.Sprintf("127.0.0.1:%d", peerListenP),
				RemoteAddr:   fmt.Sprintf("127.0.0.1:%d", peerRemoteP),
				Secret:       peerSecret,
				SyncInterval: config.Duration{Duration: 250 * time.Millisecond},
			},
			Admin: config.AdminConfig{
				ListenAddr:         fmt.Sprintf("127.0.0.1:%d", adminP),
				TLSEnabled:         config.BoolPtr(true),
				Username:           "admin",
				Password:           adminPass,
				MetricsWithoutAuth: config.BoolPtr(true),
			},
		}
		cfg.ApplyDefaults()
		return cfg
	}

	cfg1 := makeCfg("lb-1", lb1AuthPort, lb1AcctPort, lb1TacPort, lb1PeerPort, lb2PeerPort, lb1AdminPort)
	cfg2 := makeCfg("lb-2", lb2AuthPort, lb2AcctPort, lb2TacPort, lb2PeerPort, lb1PeerPort, lb2AdminPort)

	reg1 := balancer.NewRegistry(cfg1)
	reg2 := balancer.NewRegistry(cfg2)
	reg2.SetVRRPMaster(false)

	peer1 := cluster.NewPeerSync(cfg1, reg1, reg1.StartedAt())
	peer2 := cluster.NewPeerSync(cfg2, reg2, reg2.StartedAt())
	if err := peer1.Start(ctx); err != nil {
		return nil, err
	}
	if err := peer2.Start(ctx); err != nil {
		return nil, err
	}

	authProxy1 := proxy.NewRadiusProxy(cfg1, reg1, false)
	acctProxy1 := proxy.NewRadiusProxy(cfg1, reg1, true)
	tacProxy1 := proxy.NewTacacsProxy(cfg1, reg1)
	web1 := web.NewServer(cfg1, reg1)

	if err := authProxy1.Start(ctx); err != nil {
		return nil, err
	}
	if err := acctProxy1.Start(ctx); err != nil {
		return nil, err
	}
	if err := tacProxy1.Start(ctx); err != nil {
		return nil, err
	}
	if err := web1.Start(ctx); err != nil {
		return nil, err
	}

	reg1.StartHealthChecks(ctx)
	reg2.StartHealthChecks(ctx)

	var results []SelfTestResult
	add := func(name string, ok bool, detail string) {
		results = append(results, SelfTestResult{Name: name, Passed: ok, Detail: detail})
	}

	// 1. Verify active RADIUS (RFC 3579) + TACACS+ Health Checks
	reg1.CheckAllOnce(ctx)
	b1 := reg1.GetBackend("ise-1")
	b2 := reg1.GetBackend("ise-2")
	hcOK := b1.RadiusHealth().Up && b1.TacacsHealth().Up && b2.RadiusHealth().Up && b2.TacacsHealth().Up &&
		!b1.RadiusHealth().LastCheck.IsZero() && !b2.RadiusHealth().LastCheck.IsZero()
	add("1. Active RADIUS (RFC 3579) & TACACS+ Health-Checks", hcOK,
		fmt.Sprintf("ise-1(R=%.1fms,T=%.1fms) ise-2(R=%.1fms,T=%.1fms)",
			b1.RadiusHealth().LatencyMS, b1.TacacsHealth().LatencyMS, b2.RadiusHealth().LatencyMS, b2.TacacsHealth().LatencyMS))

	// 2. Verify RADIUS Calling-Station-Id 50/50 split + Auth/Acct stickiness across mixed Cisco MAC formats
	split := map[string]int{}
	stickinessOK := true
	for i := 0; i < 20; i++ {
		macDash := fmt.Sprintf("00-50-56-AA-BB-%02X", i)
		macDot := fmt.Sprintf("0050.56aa.bb%02x", i)
		macColon := fmt.Sprintf("00:50:56:aa:bb:%02x", i)

		nodeAuth1, err := sendTestRadiusAuth(authProxy1.BoundAddr(), uint8(i+1), secret, fmt.Sprintf("wifi-user-%d", i), macDash)
		if err != nil {
			stickinessOK = false
			break
		}
		// EAP Round 2 with Cisco dot notation MUST hit same ISE node!
		nodeAuth2, err := sendTestRadiusAuth(authProxy1.BoundAddr(), uint8(i+50), secret, fmt.Sprintf("wifi-user-%d", i), macDot)
		if err != nil || nodeAuth2 != nodeAuth1 {
			stickinessOK = false
			break
		}
		// Accounting (UDP 1813) with colon notation MUST hit exact same ISE node!
		nodeAcct, err := sendTestRadiusAcct(acctProxy1.BoundAddr(), uint8(i+100), secret, fmt.Sprintf("wifi-user-%d", i), macColon)
		if err != nil || nodeAcct != nodeAuth1 {
			stickinessOK = false
			break
		}
		split[nodeAuth1]++
	}
	balancedOK := stickinessOK && split["ISE:ise-1"] >= 4 && split["ISE:ise-2"] >= 4
	add("2. RADIUS Calling-Station-Id Distribution & Auth+Acct Stickiness", balancedOK,
		fmt.Sprintf("20 WLC clients -> ise-1=%d, ise-2=%d, 100%% Auth+Acct correlation=%v", split["ISE:ise-1"], split["ISE:ise-2"], stickinessOK))

	// 3. Verify TACACS+ TCP 49 Proxy
	tacReply1, err1 := sendTestTacacs(tacProxy1.BoundAddr(), "show running-config")
	tacReply2, err2 := sendTestTacacs(tacProxy1.BoundAddr(), "configure terminal")
	tacOK := err1 == nil && err2 == nil && strings.HasPrefix(tacReply1, "TACACS-OK:") &&
		strings.Split(tacReply1, ":")[1] == strings.Split(tacReply2, ":")[1]
	add("3. TACACS+ (TCP 49) Proxy & Source-IP Stickiness", tacOK,
		fmt.Sprintf("reply1=%q reply2=%q", tacReply1, tacReply2))

	// 4. Verify HA Peer Sync (LB-1 -> LB-2 sticky table replication)
	_ = peer1.PushDelta(ctx)
	time.Sleep(150 * time.Millisecond)
	rc2, tc2 := reg2.Sticky().CountsByProtocol()
	peerSyncOK := rc2 >= 20 && tc2 >= 1 && reg1.PeerStatus().Alive
	add("4. HA Peer Sync (LB-1 <-> LB-2 Sticky Replication)", peerSyncOK,
		fmt.Sprintf("lb-2 replicated sessions: radius=%d tacacs=%d, peer_alive=%v", rc2, tc2, reg1.PeerStatus().Alive))

	// 5. Independent Service Failover (RADIUS fails on ise-1 -> shifts to ise-2 while TACACS stays UP)
	ise1.SetRadiusDown(true)
	reg1.CheckAllOnce(ctx)
	reg1.CheckAllOnce(ctx)
	failoverNode, errFO := sendTestRadiusAuth(authProxy1.BoundAddr(), 200, secret, "failover-user", "00:50:56:aa:bb:00")
	foOK := errFO == nil && !b1.RadiusHealth().Up && b1.TacacsHealth().Up && failoverNode == "ISE:ise-2"
	add("5. Independent Service Failover (RADIUS down on ise-1, TACACS up)", foOK,
		fmt.Sprintf("ise-1 RADIUS_UP=%v TACACS_UP=%v -> rerouted client to %s", b1.RadiusHealth().Up, b1.TacacsHealth().Up, failoverNode))
	ise1.SetRadiusDown(false)
	reg1.CheckAllOnce(ctx)
	reg1.CheckAllOnce(ctx)

	// 6. Maintenance Mode Evacuation + Peer Sync Propagation
	httpClient := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	baseURL := "https://" + web1.BoundAddr()
	reqM, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/backends/ise-1/maintenance", strings.NewReader(`{"maintenance":true}`))
	reqM.SetBasicAuth("admin", adminPass)
	respM, errM := httpClient.Do(reqM)
	if respM != nil {
		_ = respM.Body.Close()
	}
	time.Sleep(250 * time.Millisecond)
	maintNode, errMR := sendTestRadiusAuth(authProxy1.BoundAddr(), 201, secret, "maint-user", "aa:bb:cc:dd:ee:ff")
	maintTac, errMT := sendTestTacacs(tacProxy1.BoundAddr(), "show version")
	maintOK := errM == nil && respM != nil && respM.StatusCode == 200 &&
		errMR == nil && maintNode == "ISE:ise-2" &&
		errMT == nil && strings.Contains(maintTac, "ise-2") &&
		reg2.GetBackend("ise-1").IsMaintenance()
	add("6. Maintenance Mode Evacuation & Peer Sync", maintOK,
		fmt.Sprintf("radius->%s, tacacs->%s, lb-2 mirrored maintenance=%v", maintNode, maintTac, reg2.GetBackend("ise-1").IsMaintenance()))

	// 7. HTTPS Web API, MAC Search & Prometheus /metrics
	reqSt, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/status", nil)
	reqSt.SetBasicAuth("admin", adminPass)
	respSt, errSt := httpClient.Do(reqSt)
	var stBody web.StatusResponse
	if errSt == nil {
		_ = json.NewDecoder(respSt.Body).Decode(&stBody)
		_ = respSt.Body.Close()
	}
	reqMet, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/metrics", nil)
	respMet, errMet := httpClient.Do(reqMet)
	var metText string
	if errMet == nil {
		raw, _ := io.ReadAll(respMet.Body)
		metText = string(raw)
		_ = respMet.Body.Close()
	}
	apiOK := errSt == nil && respSt.StatusCode == 200 && stBody.NodeID == "lb-1" &&
		errMet == nil && respMet.StatusCode == 200 && strings.Contains(metText, "iselb_backend_up")
	add("7. HTTPS Admin API & Prometheus /metrics", apiOK,
		fmt.Sprintf("status_node=%s backends=%d metrics_bytes=%d", stBody.NodeID, len(stBody.Backends), len(metText)))

	for _, r := range results {
		if !r.Passed {
			return results, fmt.Errorf("selftest failed at %q: %s", r.Name, r.Detail)
		}
	}
	return results, nil
}

func sendTestRadiusAuth(addr string, id uint8, secret, user, callingStationID string) (string, error) {
	conn, err := net.DialTimeout("udp4", addr, 2*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	var reqAuth [16]byte
	reqAuth[0] = id
	pkt, _, err := radius.BuildAccessRequest(id, reqAuth, secret, user, "pass123", callingStationID, net.ParseIP("10.50.0.10"))
	if err != nil {
		return "", err
	}
	if _, err := conn.Write(pkt); err != nil {
		return "", err
	}
	buf := make([]byte, radius.MaxPacketLen)
	n, err := conn.Read(buf)
	if err != nil {
		return "", err
	}
	if _, err := radius.VerifyHealthProbeResponse(buf[:n], id, reqAuth, secret); err != nil {
		return "", err
	}
	meta, err := radius.ParseMetadata(buf[:n])
	if err != nil {
		return "", err
	}
	return meta.ReplyMessage, nil
}

func sendTestRadiusAcct(addr string, id uint8, secret, user, callingStationID string) (string, error) {
	conn, err := net.DialTimeout("udp4", addr, 2*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	pkt, _, err := radius.BuildAccountingRequest(id, secret, user, callingStationID, net.ParseIP("10.50.0.10"))
	if err != nil {
		return "", err
	}
	if _, err := conn.Write(pkt); err != nil {
		return "", err
	}
	buf := make([]byte, radius.MaxPacketLen)
	n, err := conn.Read(buf)
	if err != nil {
		return "", err
	}
	meta, err := radius.ParseMetadata(buf[:n])
	if err != nil {
		return "", err
	}
	if meta.Code != radius.CodeAccountingResponse {
		return "", fmt.Errorf("expected Accounting-Response, got code %d", meta.Code)
	}
	return meta.ReplyMessage, nil
}

func sendTestTacacs(addr, payload string) (string, error) {
	conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintf(conn, "%s\n", payload); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func allocPorts() (int, int, int, int, int) {
	return freeUDPPort(), freeUDPPort(), freeTCPPort(), freeTCPPort(), freeTCPPort()
}

func freeUDPPort() int {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		panic(err)
	}
	p := c.LocalAddr().(*net.UDPAddr).Port
	_ = c.Close()
	return p
}

func freeTCPPort() int {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}
