package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/devopsmitch/linode-lke-vlan-controller/internal/act"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/config"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/controller"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/k8s"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/leader"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/linode"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/observe"
	"github.com/devopsmitch/linode-lke-vlan-controller/internal/plan"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	code := run(ctx, log)
	if code != 0 {
		os.Exit(code)
	}
}

// Exit codes. Any non-zero exit makes Kubernetes restart the container.
const (
	exitOK = iota
	exitConfig
	exitStartup
	exitWorkDidNotStop // a step ignored cancellation; exiting is the only way to stop it
	exitRuntime
)

func run(ctx context.Context, log *slog.Logger) int {
	cfg, err := config.FromEnv()
	if err != nil {
		log.Error("invalid configuration", "err", err)
		return exitConfig
	}
	log = log.With("pod", cfg.PodName)
	log.Info("starting", "version", version, "vlan", cfg.VLANName, "cidr", cfg.VLANCIDR.String(),
		"apply_changes", cfg.ApplyChanges, "namespace", cfg.Namespace, "lease", cfg.LeaseName)
	if !cfg.ApplyChanges {
		log.Warn("APPLY_CHANGES=false: observe only, nothing will be changed")
	}

	cs, err := k8s.Connect()
	if err != nil {
		log.Error("kubernetes", "err", err)
		return exitStartup
	}
	kube := k8s.New(cs, k8s.Options{Holder: cfg.PodName, PodNamespace: cfg.Namespace, PodName: cfg.PodName})
	lin, err := linode.New(cfg.LinodeToken.Reveal(), cfg.VLANName)
	if err != nil {
		log.Error("linode", "err", err)
		return exitStartup
	}

	health := &controller.Health{MaxAge: 3 * cfg.PollInterval}
	srv, err := serveHealth(health, log)
	if err != nil {
		log.Error("health server", "err", err)
		return exitStartup
	}
	defer shutdownServer(srv)

	opts := observe.Options{
		NodeSelector: cfg.NodeSelector, ExcludeLabelKey: cfg.ExcludeLabelKey,
		ExcludedIPs: cfg.ExcludedIPs, CIDR: cfg.VLANCIDR, ControllerNode: cfg.NodeName,
	}
	for _, a := range cfg.ExcludedIPs {
		if !cfg.VLANCIDR.Contains(a) {
			log.Warn("excluded IP is outside VLAN_CIDR", "ip", a.String(), "cidr", cfg.VLANCIDR.String())
		}
	}
	if cfg.NodeName == "" {
		log.Warn("MY_NODE_NAME not set: the node running this controller cannot be recognised and handed off safely")
	}

	loop := &controller.Loop{
		Observe: func(ctx context.Context, now time.Time) (*observe.Pass, error) {
			return observe.Observe(ctx, kube, lin, opts, now)
		},
		Act:      &act.Actor{Kube: kube, Linode: lin, Apply: cfg.ApplyChanges, Logger: log},
		Policy:   plan.Policy{CIDR: cfg.VLANCIDR, DrainEnabled: cfg.DrainEnabled, DrainTimeout: cfg.DrainTimeout},
		Interval: cfg.PollInterval,
		// A stuck node still shows in the log, without a line every pass.
		RepeatEvery: 10 * cfg.PollInterval,
		Logger:      log,
		Health:      health,
	}

	lcfg := leader.Config{
		Namespace: cfg.Namespace, Name: cfg.LeaseName, Identity: cfg.PodName,
		LeaseDuration: cfg.LeaseDuration, RetryPeriod: cfg.RenewInterval, Logger: log,
	}
	err = leader.Run(ctx, cs, lcfg, func(lctx context.Context) {
		health.Leading(true)
		defer health.Leading(false)
		if err := loop.Run(lctx); errors.Is(err, act.ErrHandOff) {
			// Returning with lctx still live tells leader.Run this is a
			// hand-off: it releases the lease and returns.
			log.Info("handed off, exiting so the pod is rescheduled")
		}
	})
	switch {
	case errors.Is(err, leader.ErrWorkDidNotStop):
		log.Error("a step did not stop after losing the lease, exiting", "err", err)
		return exitWorkDidNotStop
	case err != nil:
		log.Error("leader election", "err", err)
		return exitRuntime
	}
	log.Info("stopped")
	return exitOK
}

const healthAddr = ":8080"

func serveHealth(h http.Handler, log *slog.Logger) (*http.Server, error) {
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", h)
	ln, err := net.Listen("tcp", healthAddr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", healthAddr, err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health server stopped", "err", err)
		}
	}()
	return srv, nil
}

func shutdownServer(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
}
