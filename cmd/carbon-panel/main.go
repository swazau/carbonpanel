// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/athNdev/carbon-panel/internal/blueprint"
	"github.com/athNdev/carbon-panel/internal/buildinfo"
	"github.com/athNdev/carbon-panel/internal/command"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/events"
	"github.com/athNdev/carbon-panel/internal/hostmount"
	"github.com/athNdev/carbon-panel/internal/kuberuntime"
	"github.com/athNdev/carbon-panel/internal/metrics"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/proxy"
	"github.com/athNdev/carbon-panel/internal/reconciler"
	"github.com/athNdev/carbon-panel/internal/rpc"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/internal/snapshot"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// commandSaver sends save-on through the panel command path. It does not
// start a stopped server.
type commandSaver struct {
	sender snapshot.CommandSender
}

func (c commandSaver) ResumeWorldSaves(ctx context.Context, serverID string) error {
	return snapshot.ResumeWorldSaves(ctx, c.sender, serverID)
}

// shouldAutoStartOnBoot reports whether a persisted server should be started
// when the panel boots.
//
// A deeply-asleep server is excluded here even though it also looks "stopped":
// its container is stopped on purpose to release RAM, and auto-start would
// resurrect it on every panel restart, silently undoing deep sleep. The
// DeepSleepManager, not auto-start, owns that lifecycle (MINE-172).
func shouldAutoStartOnBoot(server *storage.Server) bool {
	if server == nil {
		return false
	}
	if server.Status == storage.StatusDeepSleep {
		return false
	}
	// A create still in progress has no container yet. Boot must not treat
	// that row as a failed start.
	if server.Status == storage.StatusCreating {
		return false
	}
	return server.AutoStart && !server.Detached
}

func main() {
	showVersion := flag.Bool("version", false, "Print version and build information, then exit")
	configPath := flag.String("config", "",
		"Configuration file, or a directory containing config.yaml. When omitted, config.yaml is searched for in ., ./config and /etc/carbon-panel; when given, the panel refuses to start if it is not found")
	restorePanelBackup := flag.String("restore-panel-backup", "",
		"Restore the panel database from a snapshot and exit; the panel must be stopped")
	printRecoveryKey := flag.Bool("print-recovery-key", false,
		"Print the recovery key to stderr on startup (off by default: the key bypasses authentication)")
	operationsCommand := flag.String("operations", "",
		"Maintenance command, then exit: list, resolve, ports, or release-port. resolve releases a lifecycle lock and does not change containers; an active staged discard is refused unless -force is given. release-port frees host ports left by a detached server and does not stop containers or delete files")
	operationID := flag.String("operation-id", "", "Operation id for -operations resolve")
	operationNote := flag.String("operation-note", "", "Note stored when -operations resolve releases a lock")
	operationsForce := flag.Bool("force", false, "With -operations resolve, release an active staged discard without reconciling its batch; startup reconciliation will then not run for it")
	healthcheckProbe := flag.Bool("healthcheck", false,
		"Request /healthz from the panel running with this configuration, then exit: 0 when it answers 200, 1 otherwise. For container health checks; the image has no shell or wget")
	serverID := flag.String("server-id", "", "Server id for -operations release-port")
	flag.Parse()
	if *showVersion {
		fmt.Println(buildinfo.String("carbon-panel"))
		return
	}

	// Load configuration. An explicit -config must resolve to a file; only an
	// omitted flag searches the default locations (see config.Load).
	configExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			configExplicit = true
		}
	})
	if configExplicit && strings.TrimSpace(*configPath) == "" {
		fmt.Fprintln(os.Stderr, "Failed to load configuration: -config was given an empty path")
		os.Exit(1)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "Configuration validation failed: %v\n", err)
		os.Exit(1)
	}

	if *healthcheckProbe {
		if err := runHealthcheck(cfg.Server.Host, cfg.Server.Port); err != nil {
			fmt.Fprintf(os.Stderr, "Health check failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Init logger
	logConfig := &logger.Config{
		Enabled:    cfg.Logging.Enabled,
		FilePath:   cfg.Logging.FilePath,
		MaxSize:    cfg.Logging.MaxSize,
		MaxBackups: cfg.Logging.MaxBackups,
		MaxAge:     cfg.Logging.MaxAge,
		Compress:   cfg.Logging.Compress,
	}
	log := logger.NewWithConfig(logConfig)
	defer log.Close()
	docker.SetTransitionWarner(log.Warn)
	if src := cfg.Source(); src != "" {
		log.Info("Configuration loaded from %s", src)
	} else {
		log.Warn("No config.yaml found in %s; using defaults and CARBONPANEL_* environment variables", strings.Join(config.DefaultSearchPaths, ", "))
	}

	// Offline maintenance: restore the panel database from a snapshot and exit.
	if *restorePanelBackup != "" {
		if err := storage.RestorePanelDatabase(cfg.Database.Path, *restorePanelBackup); err != nil {
			log.Fatal("Panel database restore failed: %v", err)
		}
		log.Info("Panel database restored from %s (previous database kept at %s.pre-restore)", *restorePanelBackup, cfg.Database.Path)
		return
	}

	// Refuse to start with no authentication provider unless the operator
	// explicitly opted in. Without this guard the panel would synthesise an
	// admin identity for every caller (fail-open). Maintenance commands do
	// not serve the API, so they may run against a database whose auth
	// providers are unset.
	maintenance := strings.TrimSpace(*operationsCommand) != ""
	if !maintenance && !cfg.Auth.Local.Enabled && !cfg.Auth.OIDC.Enabled && !cfg.Auth.AllowNoAuth {
		log.Fatal("No authentication provider is enabled (auth.local.enabled=false, auth.oidc.enabled=false). " +
			"Enable local auth or OIDC, or set auth.allow_no_auth=true if this panel is intentionally unauthenticated.")
	}

	// Create required directories
	dirs := []string{
		cfg.Storage.DataDir,
		cfg.Storage.BackupDir,
		cfg.Storage.TempDir,
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			log.Fatal("Failed to create directory %s: %v", dir, err)
		}
	}

	// A directory that cannot be written is a volume mapping problem, and it
	// must be reported as one before the database or a world is created in the
	// wrong place. This is the compose-time check: an absolute mount path that
	// the container user cannot write is refused here rather than failing later
	// inside a Docker operation.
	if err := hostmount.ValidateDirs(hostmount.Dirs{
		DataDir:   cfg.Storage.DataDir,
		BackupDir: cfg.Storage.BackupDir,
		TempDir:   cfg.Storage.TempDir,
	}); err != nil {
		log.Fatal("Storage directory check failed: %v", err)
	}

	// Before the database is created, refuse a directory that is not on a
	// persistent mount. This runs from the container's own mount table, so a
	// compose file with a missing volume fails here instead of writing worlds
	// into a layer that is discarded with the container. The daemon-backed
	// check below covers the case this cannot see.
	if err := hostmount.CheckMounted(hostmount.Dirs{
		DataDir:   cfg.Storage.DataDir,
		BackupDir: cfg.Storage.BackupDir,
		TempDir:   cfg.Storage.TempDir,
	}); err != nil {
		log.Fatal("Volume mapping check failed: %v", err)
	}

	// Backups and scratch space are allowed to live outside a volume (an
	// S3-only deployment keeps a local scratch directory), but the operator
	// should know when their contents will not survive a recreate.
	for _, warning := range hostmount.UnmountedWarnings(hostmount.Dirs{
		DataDir:   cfg.Storage.DataDir,
		BackupDir: cfg.Storage.BackupDir,
		TempDir:   cfg.Storage.TempDir,
	}) {
		log.Warn("%s is not on a volume mount, so its contents are lost when this container is recreated", warning)
	}

	// A deprecated override still has to be a real path. Checked here, before
	// the database exists, so a typo is reported as a mapping error rather than
	// surfacing later as a missing mount.
	if err := hostmount.CheckOverride(); err != nil {
		log.Fatal("Volume mapping check failed: %v", err)
	}

	// Initialize storage w/ migrations and seeding
	store, err := storage.NewSQLiteStore(cfg)
	if err != nil {
		log.Fatal("Failed to initialize storage: %v", err)
	}
	defer store.Close()

	ctx := context.Background()

	// Report legacy deterministic/blank RCON passwords. Existing values are
	// deliberately not rewritten: a blank password means RCON is disabled in
	// Minecraft, and rotating a live server's credential silently would break
	// operators and automation. Operators rotate through server configuration.
	if servers, listErr := store.ListServers(ctx); listErr == nil {
		for _, srv := range servers {
			serverCfg, cfgErr := store.GetServerConfig(ctx, srv.ID)
			if cfgErr != nil || serverCfg == nil || serverCfg.RCONPassword == nil {
				continue
			}
			if serverCfg.EnableRCON != nil && !*serverCfg.EnableRCON {
				continue
			}
			if !storage.IsWeakRCONPassword(*serverCfg.RCONPassword) {
				continue
			}
			if *serverCfg.RCONPassword == "" {
				log.Warn("Server %s has an empty RCON password; RCON is disabled by Minecraft. Set a password in server configuration to enable it.", srv.ID)
			} else {
				log.Warn("Server %s still uses a predictable default RCON password; set a new password in server configuration.", srv.ID)
			}
		}
	}

	if maintenance {
		if err := runOperationsCommand(ctx, store, *operationsCommand, *operationID, *operationNote, *serverID, *operationsForce, os.Stdout); err != nil {
			log.Fatal("%v", err)
		}
		return
	}

	if pruned, pruneErr := store.PruneServerOperations(ctx, time.Now().UTC().Add(-storage.ServerOperationRetention)); pruneErr != nil {
		log.Error("Failed to prune terminal server operations: %v", pruneErr)
	} else if pruned > 0 {
		log.Info("Pruned %d terminal server operations older than 30 days", pruned)
	}

	// Load or create this controller installation's stable identity. It scopes
	// container ownership: another panel sharing the same Docker daemon is
	// recognised as foreign and never adopted or purged, while restarts and
	// database restores of this installation keep ownership of their containers.
	installationID, err := docker.LoadOrCreateInstallationID(cfg.Storage.DataDir)
	if err != nil {
		log.Fatal("Failed to initialize controller installation identity: %v", err)
	}
	log.Info("Controller installation identity: %s", installationID)

	// On Kubernetes the Docker API is answered in this process and containers
	// run as pods. Everything below keeps using an ordinary Docker client.
	if kuberuntime.Enabled(cfg.Docker.Host) {
		kube, err := kuberuntime.Start(ctx, kuberuntime.Options{
			DataDir: cfg.Storage.DataDir, NetworkName: cfg.Docker.NetworkName, Log: log,
		})
		if err != nil {
			log.Fatal("Failed to start the Kubernetes runtime: %v", err)
		}
		defer kube.Close()
		cfg.Docker.Host = kuberuntime.Host
		log.Info("Containers run as Kubernetes pods: %s", kube.Describe())
	}

	// Initialize Docker client with configuration
	dockerClient, err := docker.NewClient(cfg.Docker.Host, log, docker.ClientConfig{
		APIVersion:      cfg.Docker.Version,
		NetworkName:     cfg.Docker.NetworkName,
		NetworkMTU:      cfg.Docker.NetworkMTU,
		RegistryURL:     cfg.Docker.RegistryURL,
		DNS:             cfg.Docker.DNS,
		Labels:          cfg.Docker.Labels,
		EnableRateLimit: cfg.Docker.EnableRateLimit,
		RateLimitPerMin: cfg.Docker.RateLimitPerMin,
		RateLimitBurst:  cfg.Docker.RateLimitBurst,
		ProxyEnabled:    cfg.Proxy.Enabled,
		InstallationID:  installationID,
		// A writable-layer cap only helps a writable root; the container
		// constructor decides whether it applies.
		ContainerWritableMB: cfg.Storage.ContainerWritableMB,
		WorldQuotaMB:        cfg.Storage.WorldQuotaMB,
		// B-09: opt-in strict image provenance. Off by default so existing
		// tag-based version selection keeps working.
		RequirePinnedImages: cfg.Docker.RequirePinnedDigests,
	})
	if err != nil {
		log.Fatal("Failed to initialize Docker client: %v", err)
	}
	defer dockerClient.Close()

	// Work out where the daemon sees this process's data directory. When the
	// panel runs in a container the answer comes from its own mount table, so
	// no environment variable has to restate the volume mapping. A data
	// directory that is not mounted is refused: worlds written there would be
	// discarded with the container.
	mapping, err := hostmount.Resolve(ctx, dockerClient, hostmount.Dirs{
		DataDir:   cfg.Storage.DataDir,
		BackupDir: cfg.Storage.BackupDir,
		TempDir:   cfg.Storage.TempDir,
	})
	if err != nil {
		log.Fatal("Volume mapping check failed: %v", err)
	}
	hostmount.Configure(mapping)
	if mapping.Translated {
		log.Info("Server data directory %s maps to %s on the Docker host (%s)", mapping.ContainerDir, mapping.HostDir, mapping.Origin)
	} else {
		log.Info("Server data directory %s is used as-is by the Docker host (%s)", mapping.ContainerDir, mapping.Origin)
	}
	if mapping.Mismatch {
		log.Warn("CARBONPANEL_HOST_DATA_PATH=%s disagrees with the volume the daemon reports (%s); the mount is used and the variable can be removed",
			mapping.OverrideDir, mapping.HostDir)
	}

	// Resolve operations interrupted by a crash or restart before reconciliation:
	// each one is observed against the daemon so an unknown Docker outcome is never
	// treated as if the mutation never happened. Locks that cannot be observed yet
	// are retried until the daemon answers; the operator can also release one
	// with -operations resolve, which does not delete containers.
	//
	// The pool is created before recovery because an operation may belong to a
	// remote node. Observing it through the controller's local daemon would
	// report the container absent and incorrectly release the lock.
	clientPool := docker.NewClientPool(store, dockerClient, log)
	nodeLocator := docker.NewLocator(clientPool, dockerClient, store)
	nodeObserver := operation.NewNodeDockerObserver(func(ctx context.Context, serverID string) (*docker.Client, error) {
		server, err := store.GetServer(ctx, serverID)
		if err != nil {
			return nil, fmt.Errorf("load server %s for operation recovery: %w", serverID, err)
		}
		if server == nil {
			return nil, fmt.Errorf("server %s is not configured", serverID)
		}
		return nodeLocator.For(ctx, server.NodeID)
	})
	reviewCtx, stopReview := context.WithCancel(context.Background())
	defer stopReview()
	if summary, recErr := operation.RecoverInterrupted(ctx, store, nodeObserver, log); recErr != nil {
		log.Error("Failed to recover interrupted server operations: %v", recErr)
	} else {
		if summary.Scanned > 0 {
			log.Warn("Interrupted server operations: %d scanned, %d recovered, %d require review", summary.Scanned, summary.Recovered, summary.NeedsReview)
		}
		if len(summary.ReviewIDs) > 0 {
			go operation.RetryReview(reviewCtx, store, nodeObserver, log, summary.ReviewIDs, 15*time.Second)
		}
	}

	// Ensure Docker network exists
	if err := dockerClient.EnsureNetwork(); err != nil {
		log.Error("Failed to ensure Docker network: %v", err)
	}

	// Reconcile and clean up containers on startup. This is a two-phase, adopt-then-purge
	// process: containers that match a live DB record (even with a drifted/empty ContainerID)
	// are adopted (DB updated to match reality) and never touched further. Containers created
	// by another installation are ignored. Orphans owned by this installation are quarantined
	// (reported, left running) unless docker.reconcile_purge_orphans is explicitly enabled;
	// before any removal their ownership is revalidated against the daemon. If the DB can't
	// be read, ReconcileAndCleanupContainers aborts before any deletion happens.
	log.Info("Reconciling containers with database state...")
	if err := docker.ReconcileAndCleanupContainers(ctx, store, dockerClient, log, docker.ReconcileOptions{
		PurgeOrphans: cfg.Docker.ReconcilePurgeOrphans,
	}); err != nil {
		log.Error("Failed to reconcile/cleanup containers: %v", err)
	}

	// Load proxy configuration from database
	proxyConfig, isNew, err := store.GetProxyConfig(ctx)
	if err != nil {
		log.Warn("Failed to load proxy config from database, using file config: %v", err)
	} else {
		if isNew {
			proxyConfig.Enabled = cfg.Proxy.Enabled
			proxyConfig.BaseURL = cfg.Proxy.BaseURL
			err = store.SaveProxyConfig(ctx, proxyConfig)
			if err != nil {
				log.Error("Failed to set proxy configs from startup configuration values: %v", err)
			}
		} else {
			cfg.Proxy.Enabled = proxyConfig.Enabled
			cfg.Proxy.BaseURL = proxyConfig.BaseURL
		}
		dockerClient.SetProxyEnabled(cfg.Proxy.Enabled)

		// Load listeners and build ports array
		listeners, err := store.GetProxyListeners(ctx)
		if err == nil && len(listeners) > 0 {
			listenPorts := make([]int, 0, len(listeners))
			for _, l := range listeners {
				if l.Enabled {
					listenPorts = append(listenPorts, l.Port)
				}
			}
			if len(listenPorts) > 0 {
				cfg.Proxy.ListenPorts = listenPorts
				cfg.Proxy.ListenPort = listenPorts[0]
			}
		}

		log.Info("Loaded proxy configuration from database: enabled=%v, base_url=%v, listeners=%d",
			cfg.Proxy.Enabled, cfg.Proxy.BaseURL, len(cfg.Proxy.ListenPorts))
	}

	// Initialize proxy manager (started after wake/activity handlers are wired
	// so every listener and direct-knock route is born with a valid wake handler).
	proxyManager := proxy.NewManager(store, cfg, log, dockerClient.GetDockerClient())

	// Initialize Docker client pool settings for multi-node support. The pool
	// itself was created before operation recovery so boot can observe remote
	// nodes; downstream components resolve per-node clients from it rather than
	// always targeting the local daemon.
	clientPool.SetProxyEnabled(cfg.Proxy.Enabled)
	clientPool.StartHealthChecker(30 * time.Second)
	defer clientPool.StopHealthChecker()
	var storageTransport nodestorage.Transport
	if cfg.Storage.WorkerImage != "" {
		storageTransport = docker.NewStorageTransport(clientPool, log, cfg.Storage.WorkerImage)
	}
	// The resolver is owned by this controller instance and injected into every
	// consumer. No process-global transport means one instance cannot change
	// another instance's storage selection.
	storageResolver := nodestorage.NewResolver(storageTransport)

	// A staged discard replaces its batch rows before it deletes staged bytes.
	// Operation recovery above kept the lock because container observation
	// cannot prove the batch state; finish the idempotent discard now so a
	// discarded DELETE item is never left staged for a later apply.
	if summary, recErr := staging.RecoverInterruptedDiscards(ctx, store, log, storageResolver); recErr != nil {
		log.Error("Failed to reconcile interrupted staged discards: %v", recErr)
	} else if summary.Scanned > 0 {
		log.Warn("Interrupted staged discards: %d scanned, %d reconciled, %d still locked", summary.Scanned, summary.Reconciled, summary.NeedsReview)
	}

	// A byte removal that failed after the batch rows were replaced leaves a
	// discarded row with its stage_path and no journal row to retry it. The row
	// is the durable marker, so sweep what it recorded now.
	if _, sweepErr := staging.SweepDiscardedStageBytes(ctx, store, log, storageResolver); sweepErr != nil {
		log.Error("Failed to sweep discarded staged bytes: %v", sweepErr)
	}

	// Initialize command sender
	sender := command.NewSender(store, cfg, dockerClient, clientPool)

	// A backup interrupted while its JVM is still running may have left saves
	// off. Turn them back on before idle managers or boot can use that world,
	// and keep the lock when the command fails. This does not start a stopped
	// server.
	if summary, recErr := operation.ResumeInterruptedBackups(ctx, store, nodeObserver, commandSaver{sender}, log); recErr != nil {
		log.Error("Failed to resume saves after an interrupted backup: %v", recErr)
	} else if summary.Scanned > 0 {
		log.Warn("Interrupted backups: %d scanned, %d recovered after save-on, %d still locked", summary.Scanned, summary.Recovered, summary.NeedsReview)
	}

	// Initialize the central event bus
	eventBus := events.NewBus(log)

	// Initialize metrics collector
	metricsCollector := metrics.NewCollectorWithPool(store, dockerClient, clientPool, sender, cfg, eventBus, log)
	metricsCollector.SetStorageResolver(storageResolver)

	// MINE-120: hibernation lifecycle — idle freeze plus proxy-gated
	// wake/activity. Only acts on servers with AutoHibernate enabled; the
	// player count comes from the metrics collector (the DB row field is
	// never persisted), and login intent via the proxy resets idle timing
	// while status pings never do. Pause/unpause runs on the server's own
	// node through the locator, not on the controller's local daemon.
	hibernationMgr := docker.NewHibernationManager(dockerClient, store, log)
	freezerLocator := docker.NewLocator(clientPool, dockerClient, store)
	hibernationMgr.SetFreezerResolver(func(nodeID string) docker.ContainerFreezer {
		freezer, err := freezerLocator.For(context.Background(), nodeID)
		if err != nil {
			log.Warn("No docker freezer for node %q: %v", nodeID, err)
			return nil
		}
		return freezer
	})
	hibernationMgr.SetPlayerCountProvider(func(serverID string) int {
		if m := metricsCollector.GetMetrics(serverID); m != nil {
			return m.PlayersOnline
		}
		return 0
	})
	proxyManager.SetWakeHandler(func(wakeCtx context.Context, serverID string) error {
		return hibernationMgr.WakeServer(wakeCtx, serverID)
	})
	// Activity (login intent resets both idle trackers) is registered below
	// with the deep-sleep manager so one handler covers both lifecycles.
	hibernateCtx, hibernateCancel := context.WithCancel(ctx)
	defer hibernateCancel()
	hibernationMgr.Start(hibernateCtx, 30*time.Second)
	defer hibernationMgr.Stop()

	// One instance-owned admission gate is shared by RPC and scheduled starts.
	// It serializes same-node admission in this controller process; persisted
	// running/starting counts remain the source of truth on the next check.
	admission := serverruntime.NewAdmissionCoordinator()

	// Initialize task scheduler before exposing login-triggered wake handlers so
	// staged configuration preparation is installed before any cold wake can run.
	taskScheduler := scheduler.NewScheduler(store, dockerClient, sender, cfg, metricsCollector, log, scheduler.Config{
		CheckInterval:   time.Duration(cfg.Docker.SyncInterval) * time.Second, // Use same interval as container status monitor
		Admission:       admission,
		StorageResolver: storageResolver,
	})
	taskScheduler.SetClientPool(clientPool)
	taskScheduler.SetPlayerCountProvider(func(serverID string) int {
		if m := metricsCollector.GetMetrics(serverID); m != nil {
			return m.PlayersOnline
		}
		return 0
	})

	// MINE-121: deep sleep — full container stop on idle (zero RAM/CPU),
	// boot on login intent via the proxy. Only acts on servers with
	// AutoDeepSleep enabled. The proxy serves cached MOTDs for down routes,
	// holds joining clients through boot, and relays once the SLP health
	// gate passes; the reconciler treats deepsleep as stable (see decide).
	deepSleepMgr := docker.NewDeepSleepManager(dockerClient, store, sender, func(serverID string) {
		srv, err := store.GetServer(ctx, serverID)
		if err != nil {
			log.Error("Failed to get server %s for proxy route update: %v", serverID, err)
			return
		}
		if err := proxyManager.UpdateServerRoute(srv); err != nil {
			log.Error("Failed to update proxy route for server %s: %v", serverID, err)
		}
	}, log)
	deepSleepMgr.SetControllerResolver(func(nodeID string) docker.SleepController {
		if nodeID == "" {
			return dockerClient
		}
		// Fail closed: an unknown remote node must not fall back to the local
		// daemon, otherwise sleep/wake would act on the wrong host's containers.
		cli, err := clientPool.GetClientStrict(nodeID)
		if err != nil || cli == nil {
			return nil
		}
		return cli
	})
	deepSleepMgr.SetWakePreparer(taskScheduler.PrepareDeepSleepWake)
	// The wake preparation checks capacity, but the actual StartContainer and
	// running-status persistence happen here in WakeServer. Hold the same node
	// gate across that whole bounded sequence.
	deepSleepMgr.SetAdmissionGate(admission)
	deepSleepMgr.SetPlayerCountProvider(func(serverID string) int {
		if m := metricsCollector.GetMetrics(serverID); m != nil {
			return m.PlayersOnline
		}
		return 0
	})
	proxyManager.SetSleepWakeHandler(func(wakeCtx context.Context, serverID string) error {
		return deepSleepMgr.WakeServer(wakeCtx, serverID)
	})
	proxyManager.SetActivityHandler(func(serverID string) {
		hibernationMgr.RecordActivity(serverID)
		deepSleepMgr.RecordActivity(serverID)
	})

	// Start proxy now that wake and activity handlers are installed
	if err := proxyManager.Start(); err != nil {
		log.Error("Failed to start proxy manager: %v", err)
	}
	defer func() { _ = proxyManager.Stop() }()

	// A scheduled batch that claimed routing must update the live listener
	// before the scheduler reports the batch as applied.
	taskScheduler.SetRouteRefresher(func(refreshCtx context.Context, serverID string) error {
		srv, err := store.GetServer(refreshCtx, serverID)
		if err != nil {
			return err
		}
		return proxyManager.UpdateServerRoute(srv)
	})

	deepSleepCtx, deepSleepCancel := context.WithCancel(ctx)
	defer deepSleepCancel()
	deepSleepMgr.Start(deepSleepCtx, 60*time.Second)
	defer deepSleepMgr.Stop()

	// Start the scheduler
	if err := taskScheduler.Start(); err != nil {
		log.Error("Failed to start task scheduler: %v", err)
	}
	defer taskScheduler.Stop()

	backupCtx, backupCancel := context.WithCancel(context.Background())
	defer backupCancel()
	startPanelDBBackup(backupCtx, store, cfg, log)

	// Initialize builtin module templates
	if err := module.InitBuiltinTemplates(store); err != nil {
		log.Error("Failed to initialize builtin module templates: %v", err)
	}
	// Grandfather modules that were already provisioned with the named
	// host-extension profile before the persisted approval gate existed. This
	// writes system-attributed markers only; it never creates a container.
	if err := module.MigrateHostExtensionApprovals(context.Background(), store, log); err != nil {
		log.Error("Failed to migrate host-extension module approvals: %v", err)
	}

	// Initialize builtin server blueprints (MINE-143)
	if err := blueprint.InitBuiltinBlueprints(store); err != nil {
		log.Error("Failed to initialize builtin server blueprints: %v", err)
	}

	// Initialize module manager
	moduleManager := module.NewManagerWithPool(store, dockerClient, clientPool, sender, cfg, proxyManager, log)
	if err := moduleManager.Start(); err != nil {
		log.Error("Failed to start module manager: %v", err)
	}
	defer moduleManager.Stop()
	taskScheduler.SetModuleRecreator(moduleManager.RecreateModule)

	// Register event consumers on the event bus - EVENT CONSUMERS REGISTER HERE...
	eventBus.Subscribe(moduleManager.HandleServerEvent)
	eventBus.Subscribe(taskScheduler.HandleServerEvent)

	// Start the metrics collector now that consumers are subscribed
	if err := metricsCollector.Start(); err != nil {
		log.Error("Failed to start metrics collector: %v", err)
	}
	defer metricsCollector.Stop()

	// Initialize placement engine for multi-node support
	placementEngine := docker.NewPlacementEngine(store)

	// Initialize RPC server with full configuration
	rpcServer := rpc.NewServer(store, dockerClient, sender, cfg, proxyManager, taskScheduler, metricsCollector, moduleManager, eventBus, log, clientPool, placementEngine, storageResolver)
	rpcServer.SetAdmissionCoordinator(admission)
	rpcServer.SetHibernationManager(hibernationMgr)
	rpcServer.SetDeepSleepManager(deepSleepMgr)

	// The auth manager persists the recovery key. Announce the secret only
	// when this process generated it; later starts log the path alone so a
	// restart does not copy the key into the log stream (MINE-209).
	keyPath := recoveryKeyPath(cfg.Storage.DataDir)
	if rpcServer.RecoveryKeyCreated() {
		announceRecoveryKey(os.Stderr, rpcServer.RecoveryKey(), keyPath, recoveryKeyPrintAllowed(*printRecoveryKey, os.LookupEnv))
	} else if rpcServer.RecoveryKey() != "" {
		announceExistingRecoveryKey(os.Stderr, keyPath)
	}

	// Auto-start servers that have auto_start enabled
	log.Info("Checking for servers with auto-start enabled...")
	autoStartServers, err := store.ListServers(ctx)
	if err != nil {
		log.Warn("Failed to auto-start server instances due to error: %v\n", err)
	}

	for i := range autoStartServers {
		if autoStartServers[i].Status == storage.StatusDeepSleep {
			log.Info("Skipping auto-start for deeply-asleep server: %s", autoStartServers[i].Name)
			continue
		}
		if shouldAutoStartOnBoot(autoStartServers[i]) {
			server := autoStartServers[i]
			log.Info("Auto-starting server: %s", server.Name)
			go func() {
				// Wait a moment for everything to initialize
				time.Sleep(2 * time.Second)

				if err := taskScheduler.StartServerForBoot(ctx, server); err != nil {
					log.Error("Failed to auto-start server %s: %v", server.Name, err)
					return
				}

				// Start log streaming for this container (whether it was just started or already running)
				if err := rpcServer.StartLogStreaming(server.ContainerID); err != nil {
					log.Error("Failed to start log streaming for auto-started server %s: %v", server.Name, err)
				}

				// Update proxy route if enabled
				if server.ProxyHostname != "" {
					if err := proxyManager.UpdateServerRoute(server); err != nil {
						log.Error("Failed to update proxy route for auto-started server %s: %v", server.Name, err)
					}
				}

				log.Info("Successfully auto-started server: %s", server.Name)
			}()
		}
	}

	// Clean expired sessions on startup, then periodically
	if err := store.CleanExpiredSessions(ctx); err != nil {
		log.Error("Failed to clean expired sessions on startup: %v", err)
	}
	stopSessionCleanup := make(chan struct{})
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := store.CleanExpiredSessions(context.Background()); err != nil {
					log.Error("Failed to clean expired sessions: %v", err)
				}
			case <-stopSessionCleanup:
				return
			}
		}
	}()

	// Start the level-triggered, self-healing reconciler (MINE-107). It replaces
	// the legacy fixed-interval polling monitor: Docker lifecycle events from the
	// multi-node watcher schedule per-server convergence passes (coalesced into a
	// quiet window), backed by a periodic sweep so a dropped event cannot leave a
	// server permanently divergent.
	reconcileCtx, stopReconciler := context.WithCancel(context.Background())

	eventSupervisor, err := reconciler.NewSupervisorFromNodeStore(reconcileCtx, clientPool, store, log)
	if err != nil {
		log.Error("Failed to initialize Docker events supervisor; reconciler will run on sweep only: %v", err)
	}

	var reconcileEvents <-chan reconciler.ContainerEvent
	if eventSupervisor != nil {
		if err := eventSupervisor.Start(reconcileCtx); err != nil {
			log.Error("Failed to start Docker events supervisor: %v", err)
		}
		reconcileEvents = eventSupervisor.Events()
		go eventSupervisor.WatchGenerations(reconcileCtx, 15*time.Second, func(ctx context.Context) ([]reconciler.WatchedNode, error) {
			nodes, err := store.ListNodes(ctx)
			if err != nil {
				return nil, err
			}
			watched := make([]reconciler.WatchedNode, 0, len(nodes))
			for _, n := range nodes {
				if n != nil && n.Enabled {
					watched = append(watched, reconciler.WatchedNode{ID: n.ID, Generation: n.EndpointGeneration})
				}
			}
			return watched, nil
		})
	}

	reconcilerEngine := reconciler.New(
		store,
		reconciler.PoolResolver{Pool: clientPool},
		proxyManager,
		eventBus,
		// The RPC server owns both the log streamer and the WebSocket hub, so it
		// is the concrete LogMigrator that keeps console subscriptions attached
		// across a container recreation (MINE-108).
		rpcServer,
		log,
		reconciler.Config{},
	)
	// Self-heal can start a replacement container, so it shares the same
	// in-process node gate as RPC and scheduler starts (OSS-405).
	reconcilerEngine.SetAdmissionCoordinator(admission)
	// A released lifecycle transition ends the reconciler's blind window:
	// converge the server's stored status immediately instead of waiting for
	// the next sweep, so rapid start/stop cycles never read stale.
	docker.SetTransitionEndNotifier(reconciler.NotifyTransitionEnded)
	// Module containers get the same level-triggered convergence as server
	// containers: an externally removed or recreated sidecar is adopted or
	// recorded as stopped instead of drifting away from its row.
	reconcilerEngine.SetModuleReconciler(moduleReconcilerAdapter{manager: moduleManager})
	// The health endpoint asks the reconciler how old the stored statuses are:
	// a row is not rewritten when its status is unchanged, so its own update
	// time alone would make a healthy server look stale.
	rpcServer.SetLastObservation(reconcilerEngine.LastSweepAt)
	// Releasing a stale lifecycle lock does not touch Docker, so nothing emits
	// an event for it; nudge the reconciler so the server recovers at once.
	rpcServer.SetReconcilerNudge(reconcilerEngine.Nudge)
	reconcilerEngine.Start(reconcileCtx, reconcileEvents)
	defer func() {
		stopReconciler()
		reconcilerEngine.Stop()
		reconcilerEngine.Wait()
	}()

	// Setup HTTP server (unencrypted HTTP/2 via Protocols; h2c handler removed, SA1019)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := applyPanelRequestLimits(&http.Server{
		Addr:         fmt.Sprintf("%s:%s", cfg.Server.Host, cfg.Server.Port),
		Handler:      rpcServer.Handler(),
		ReadTimeout:  time.Duration(cfg.Server.ReadTimeout) * time.Second,
		WriteTimeout: time.Duration(cfg.Server.WriteTimeout) * time.Second,
		IdleTimeout:  time.Duration(cfg.Server.IdleTimeout) * time.Second,
		Protocols:    protocols,
	})

	// Start server in goroutine
	go func() {
		log.Info("Starting Carbon Panel on %s:%s", cfg.Server.Host, cfg.Server.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("Failed to start server: %v", err)
		}
	}()

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit

	log.Info("Shutting down server...")
	stopReview()
	close(stopSessionCleanup)

	// Halt reconciliation before we start stopping containers, so the reconciler
	// cannot fight the deliberate shutdown sequence below.
	reconcilerEngine.Stop()
	stopReconciler()

	// Graceful shutdown with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Stop managed containers if auto-stop is enabled
	log.Info("Checking for managed containers...")
	managedServers, lsErr := store.ListServers(ctx)
	if lsErr != nil {
		log.Error("Unable to list managed containers prior to shutdown: %v", lsErr)
	}

	for _, server := range managedServers {
		if server.Detached {
			log.Info("Skipping shutdown of detached server: %s", server.Name)
		} else if server.Status == storage.StatusRunning {
			log.Info("Stopping managed container for server: %s", server.Name)
			if _, err := dockerClient.StopContainer(ctx, server.ContainerID); err != nil {
				log.Error("Failed to stop container %s: %v", server.ContainerID, err)
			}
		}
	}

	// Close WebSocket clients first. http.Server.Shutdown does not wait for
	// hijacked connections, so the hub and its client pumps would otherwise stay
	// alive until the process exits.
	rpcServer.Shutdown()

	if err := srv.Shutdown(ctx); err != nil {
		log.Error("Server forced to shutdown: %v", err)
	}

	log.Info("Server stopped\n")
}

// moduleReconcilerAdapter keeps the reconciler free of the module package: the
// engine schedules a module pass and the manager decides what it means.
type moduleReconcilerAdapter struct {
	manager *module.Manager
}

func (a moduleReconcilerAdapter) ReconcileModule(ctx context.Context, moduleID string) (string, error) {
	outcome, err := a.manager.ReconcileModule(ctx, moduleID)
	return string(outcome), err
}
