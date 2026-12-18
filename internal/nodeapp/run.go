package nodeapp

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/NetSepio/erebrus/internal/api"
	"github.com/NetSepio/erebrus/internal/apitls"
	"github.com/NetSepio/erebrus/internal/config"
	dnspkg "github.com/NetSepio/erebrus/internal/dns"
	"github.com/NetSepio/erebrus/internal/drop"
	"github.com/NetSepio/erebrus/internal/firewall"
	"github.com/NetSepio/erebrus/internal/gatewayclient"
	"github.com/NetSepio/erebrus/internal/netenv"
	"github.com/NetSepio/erebrus/internal/node"
	"github.com/NetSepio/erebrus/internal/p2p"
	"github.com/NetSepio/erebrus/internal/pq"
	"github.com/NetSepio/erebrus/internal/readiness"
	"github.com/NetSepio/erebrus/internal/registrar"
	"github.com/NetSepio/erebrus/internal/serviceagent"
	"github.com/NetSepio/erebrus/internal/services"
	"github.com/NetSepio/erebrus/internal/speedtest"
	"github.com/NetSepio/erebrus/internal/stealth"
	"github.com/NetSepio/erebrus/internal/store"
	"github.com/NetSepio/erebrus/internal/telemetry"
	"github.com/NetSepio/erebrus/internal/transport/probe"
	"github.com/NetSepio/erebrus/internal/wallet"
	"github.com/NetSepio/erebrus/internal/wg"
)

// Run starts the VPN node until SIGINT/SIGTERM.
func Run(cfg *config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if best, ok := probe.Select(ctx, &probe.LocalProber{
		StealthEnabled: cfg.EnableStealth,
		WGPort:         cfg.WGEndpointPortInt(),
		VLESSPort:      cfg.VLESSPortInt(),
		Hysteria2Port:  cfg.Hysteria2PortInt(),
	}, cfg.EnableStealth); ok {
		slog.Info("transport ladder", "preferred", best.Kind, "score", best.Score)
	}

	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	peerID, did, err := p2p.PeerIDFromMnemonic(cfg.Mnemonic)
	if err != nil {
		return fmt.Errorf("derive identity: %w", err)
	}
	slog.Info("node identity", "peer_id", peerID, "did", did, "node", cfg.NodeName)
	// The same libp2p key signs the PQ recipient (capabilities.pq).
	identityKey, err := p2p.DeriveIdentity(cfg.Mnemonic)
	if err != nil {
		return fmt.Errorf("derive identity: %w", err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	// Work out what the operator left unset (ND-19): the public address,
	// region and name from the gateway, and the Hysteria2 password.
	if err := deriveSettings(ctx, cfg, st, peerID); err != nil {
		return fmt.Errorf("derive settings: %w", err)
	}

	// A missing pin makes the gateway treat this as a legacy node. Require
	// the certificate before starting services or advertising capabilities.
	apiCert, apiPin, err := apitls.LoadOrCreate(ctx, st, cfg.WGEndpointHost)
	if err != nil {
		return fmt.Errorf("initialize node API TLS: %w", err)
	}

	// The uplink, IPv6, tunnel subnet and NAT rules come from the host's
	// routes (ND-18). A tunnel subnet that clashes with a host route stops
	// startup here. The hooks always bring the interface up with members
	// isolated from each other; the peer policy below opens what the
	// gateway allows once the interface is up.
	hostNet := netenv.Host()
	if err := netenv.Apply(cfg, hostNet); err != nil {
		return fmt.Errorf("network setup: %w", err)
	}
	logDerived(cfg)

	metrics := telemetry.NewMetrics()
	dropService := drop.NewService(cfg, metrics)
	if err := dropService.Start(ctx); err != nil {
		slog.Warn("Drop initialization failed; VPN remains available", "err", err)
	}

	// Credentials from the previous process become usable after this boot's
	// interface setup succeeds. Stop startup if we cannot invalidate them.
	if err := st.SetPeersSynced(ctx, false); err != nil {
		return fmt.Errorf("reset WireGuard peer confirmations: %w", err)
	}
	// Keys stored with whitespace before 7f5d0e4 fail every sync (ND-05).
	if trimmed, err := st.TrimPeerKeys(ctx); err != nil {
		slog.Warn("trim stored peer keys failed", "err", err)
	} else if len(trimmed) > 0 {
		slog.Info("trimmed whitespace from stored peer keys", "peers", len(trimmed))
	}
	wgm := wg.New(cfg, st, wg.NewController())
	egress := netenv.NewChecker(cfg, hostNet, wgm.Up)
	// Member-to-member traffic: the gateway's stored statement and the
	// stored private networks are applied each time the interface comes up,
	// and again whenever the gateway changes them.
	policy, err := newPeerPolicy(cfg, st, peerID, wgm.Up)
	if err != nil {
		return fmt.Errorf("member policy: %w", err)
	}
	policy.Load(ctx)
	wgm.SetOnUp(func() {
		if err := policy.Reconcile(ctx, true); err != nil {
			slog.Warn("apply member policy failed; members stay isolated until it succeeds", "err", err)
		}
		egress.Kick()
	})
	go policy.Run(ctx)
	wgm.SetQuarantineHook(func(n int) { metrics.PeersQuarantined.Add(float64(n)) })
	// A failed bring-up is retried in the background (ND-01); readiness,
	// /healthz and services.vpn follow the live state.
	if err := wgm.Init(ctx); err != nil {
		slog.Warn("wireguard interface not up yet; retrying in the background", "err", err)
	}
	go wgm.Run(ctx)
	go egress.Run(ctx)

	stealthMgr := stealth.New(cfg, st)
	stealthOK := false
	if err := stealthMgr.Init(ctx); err != nil {
		slog.Warn("stealth init failed; carriers unavailable", "err", err)
	} else if err := stealthMgr.Start(ctx); err != nil {
		slog.Warn("stealth carriers failed to start", "err", err)
	} else {
		stealthOK = cfg.EnableStealth
		if cfg.EnableStealth {
			slog.Info("stealth carriers listening", "vless_port", cfg.VLESSPort, "hysteria2_port", cfg.Hysteria2Port)
		}
		defer stealthMgr.Close()
	}

	// libp2p and the DHT are opt-in (ND-14, D6); the PeerID above is
	// derived from the mnemonic either way.
	if cfg.P2PEnabled {
		p2pNode, err := p2p.Start(ctx, cfg.Mnemonic, cfg.P2PListenPort, cfg.WGEndpointHost, cfg.GatewayPeerMultiaddr)
		if err != nil {
			slog.Warn("libp2p host failed to start", "err", err)
		} else {
			defer p2pNode.Close()
		}
	}

	reg := registrar.New(cfg.ChainRegistration)
	if err := reg.Register(ctx, registrar.NodeIdentity{
		PeerID: peerID, DID: did, IPHash: registrar.HashIP(cfg.WGEndpointHost),
		Region: cfg.Region, Version: cfg.Version,
	}); err != nil {
		slog.Warn("registrar register failed", "err", err)
	}

	svcReg := &services.Registry{St: st}
	tunnelDNS := dnspkg.DefaultListenAddr(cfg.WGIPv4Subnet, cfg.PrivateDNSAddr)
	// Names under erebrus.internal, for whichever tunnel DNS server runs.
	privateNames := &dnspkg.PrivateNames{}
	policy.SetNamesHook(privateNames.Set)

	fwClient := firewall.New(cfg, st)
	setupShield := cfg.FirewallProvider == config.FirewallAdGuardHome && cfg.ShieldAdminPassword != ""
	if setupShield {
		go configureShield(ctx, fwClient)
	}
	if cfg.HasFirewallService() && cfg.FirewallProvider == config.FirewallUnboundErebrus {
		if licensed, err := fwClient.CheckLicense(ctx); err != nil {
			slog.Warn("sentinel license check failed", "err", err)
			cfg.SentinelLicensed = false
		} else {
			cfg.SentinelLicensed = licensed
		}
	} else {
		cfg.SentinelLicensed = true
	}

	if cfg.PrivateDNSEnabled {
		upstream := cfg.UpstreamDNS
		if cfg.HasFirewallService() {
			upstream = cfg.FirewallDNSAddr
		}
		dnsCfg := dnspkg.Config{
			Enabled: true, Domain: cfg.PrivateDNSDomain, ListenAddr: tunnelDNS,
			Upstream: upstream, QueryLogs: cfg.DNSQueryLogs, Private: privateNames,
		}
		if err := dnsCfg.Validate(); err != nil {
			slog.Warn("private DNS disabled", "err", err)
		} else {
			go func() {
				if err := dnspkg.New(dnsCfg, svcReg).Start(ctx); err != nil {
					slog.Warn("private DNS stopped", "err", err)
				}
			}()
		}
	} else if cfg.HasFirewallService() && cfg.SentinelLicensed {
		fwd := dnspkg.ForwarderConfig{
			ListenAddr: tunnelDNS,
			Upstream:   cfg.FirewallDNSAddr,
			Private:    privateNames,
		}
		dnsForwarder := dnspkg.NewForwarder(fwd)
		go func() {
			if err := dnsForwarder.Start(ctx); err != nil {
				slog.Warn("firewall DNS forwarder stopped", "err", err)
			}
		}()
		slog.Info("firewall DNS forwarder listening", "addr", tunnelDNS, "upstream", cfg.FirewallDNSAddr)
	} else if cfg.HasFirewallService() && !cfg.SentinelLicensed {
		slog.Warn("sentinel unlicensed — VPN DNS forwarding disabled")
	}

	agent := serviceagent.New(cfg)
	agent.Start(ctx)

	pqKeys, err := pq.Load(ctx, st)
	if err != nil {
		slog.Warn("PQ PSK delivery disabled", "err", err)
		pqKeys = nil
	}
	pqAdvertiser := &pq.Advertiser{
		Keys: pqKeys, Priv: identityKey, NodeID: peerID,
		WGPublicKey: wgm.ServerPublicKey, SPKISHA256: apiPin,
	}

	svc := node.New(cfg, st, wgm, stealthMgr, metrics)
	svc.SetEgress(egress)
	if pqKeys != nil {
		svc.SetPQ(pqKeys, peerID)
	}
	apiServer := api.NewServer(cfg, svc, api.Identity{PeerID: peerID, DID: did})
	apiServer.SetDropService(dropService)
	apiServer.SetWireGuardPublicKeyProvider(wgm.ServerPublicKey)
	apiServer.SetPQCapability(func() any {
		if c := pqAdvertiser.Capability(); c != nil {
			return c
		}
		return nil
	})
	svc.SetAPIStatusHook(apiServer.SetStatus)
	apiServer.SetVPNState(svc.VPNState)
	// A drained node stays drained across restarts (ND-13).
	drainState := node.LoadStatus(ctx, st)
	apiServer.SetStatus(drainState)

	// Registration and the control channel run in the background and retry
	// until the gateway answers (ND-02); the API serves meanwhile.
	var gw *gatewayRuntime
	if cfg.GatewayEnabled() {
		speedtestCache := speedtest.NewCache()
		speedtestCache.Start(ctx)
		bridge := node.NewGatewayBridge(svc, peerID, did, peerID, speedtestCache, agent, fwClient, dropService)
		bridge.SetPQ(pqAdvertiser)
		bridge.RestoreStatus(drainState)
		bridge.SetPeerPolicy(policy)
		gw = &gatewayRuntime{cfg: cfg, st: st, peerID: peerID, did: did, bridge: bridge, policy: policy}
		gw.setup = func(client *gatewayclient.Client) {
			// Opt-in on-chain registry: the node signs a consent proof and the
			// gateway submits and pays for the write. A node that is off, or
			// whose identity is incomplete, simply never registers.
			if attester, err := node.NewAttester(cfg, st, peerID, did); err != nil {
				slog.Warn("chain registration disabled", "err", err)
			} else if attester != nil {
				client.SetAttester(attester)
				slog.Info("chain registration enabled", "operator", attester.Operator(), "chain", wallet.CanonicalChain(cfg.WalletChain))
			}
		}
		if setupShield {
			// Report the Shield login to the gateway for org paid seats.
			gw.onRegistered = func(ctx context.Context, nodeToken string) {
				go func() {
					user, pass, url := fwClient.AdminCredentials()
					if err := gatewayclient.PostFirewallCredentials(ctx, cfg.GatewayURL, peerID, nodeToken, user, pass, url); err != nil {
						slog.Warn("report firewall credentials failed", "err", err)
					}
				}()
			}
		}
		go gw.Run(ctx)
		apiServer.SetProbeResult(gw.Probe)
	}

	// Readiness reads in-memory state only: /api/v2/status is public (ND-10).
	apiServer.SetReadinessProvider(func() readiness.Input {
		fwOK, fwDetail := true, ""
		if cfg.HasFirewallService() {
			fwOK, fwDetail = agent.FirewallOK()
		}
		egressResult, egressChecked := egress.Last()
		return readiness.Input{
			Cfg: cfg, IdentityConfigured: true, GatewayRegistered: gw.Registered(), GatewayConnected: gw.Connected(),
			WireGuardOK: wgm.Up(), EgressChecked: egressChecked, EgressOK: egressResult.OK, EgressDetail: egressResult.Detail,
			StealthListening: stealthOK, FirewallOK: fwOK, FirewallDetail: fwDetail,
			DropState: dropService.Snapshot().State,
		}
	})
	apiServer.SetServiceSnapshot(agent.Snapshot)

	// Rotate the PQ identity weekly; a fresh hello carries the new recipient.
	if pqKeys != nil {
		go pqKeys.Run(ctx, time.Hour, gw.RequestHello)
	}

	srv := &http.Server{
		Addr: fmt.Sprintf("%s:%s", cfg.BindAddr, cfg.HTTPPort), Handler: apiServer.Router(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
		// Internet scanners fail TLS handshakes all day; keep them out of the
		// default log level.
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", srv.Addr, err)
	}
	// One socket: loopback callers (healthcheck, `erebrus status`) stay on
	// plain HTTP, every other connection is TLS 1.3.
	ln = apitls.Split(ln, apitls.ServerConfig(apiCert))

	go func() {
		slog.Info("node API listening with TLS for non-loopback connections", "addr", srv.Addr)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Error("http server error", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutCtx)
}

// The AdGuard HTTP listener and its filter downloads may become available
// after node startup. Setup can resume without blocking the VPN or the gateway.
func configureShield(ctx context.Context, client *firewall.Client) {
	for delay := time.Second; ctx.Err() == nil; delay = min(2*delay, 5*time.Minute) {
		if err := client.ConfigureAdmin(ctx); err != nil {
			slog.Warn("AdGuard setup failed", "err", err, "retry_in", delay)
		} else {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
