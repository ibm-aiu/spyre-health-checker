/*
 * +-------------------------------------------------------------------+
 * | (C) Copyright IBM Corp. 2025, 2026                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	healthcheck "github.com/ibm-aiu/spyre-health-checker/internal/healthcheck"
	reporter "github.com/ibm-aiu/spyre-health-checker/internal/reporter"
	utils "github.com/ibm-aiu/spyre-health-checker/internal/utils"
	server "github.com/ibm-aiu/spyre-health-checker/pkg/server"
	types "github.com/ibm-aiu/spyre-health-checker/pkg/types"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func getEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// pseudoModeSupportReporters are the reporters that still run when PSEUDO_DEVICE_MODE=1.
var pseudoModeSupportReporters = []string{"log"}

// buildReporters creates a slice of reporters from a comma-separated string.
// logReporter and cardHealthClient must be fully configured before this call.
// When PSEUDO_DEVICE_MODE=1, hardware reporters are replaced by PseudoReporter.
// logReporter is started and added only when "log" is listed in reporterNames and its pod watcher starts.
func buildReporters(ctx context.Context, logger *zap.SugaredLogger, reporterNames string,
	logReporter *reporter.FailedPodLogReporter, cardHealthClient *reporter.CardHealthClient) []types.Reporter {
	names := strings.Split(strings.TrimSpace(reporterNames), ",")
	pseudoMode := utils.IsPseudoDeviceMode()
	var reporters []types.Reporter
	if pseudoMode {
		reporters = append(reporters, &reporter.PseudoReporter{})
	}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if pseudoMode && !slices.Contains(pseudoModeSupportReporters, name) {
			continue
		}
		switch name {
		case "lspci":
			reporters = append(reporters, &reporter.LSPCIReporter{})
		case "cardmgmt":
			// Discover the slots via lspci, then query the sidecar for them.
			reporters = append(reporters, reporter.NewCardmgmtReporter(&reporter.LSPCIReporter{}, cardHealthClient))
		case "log":
			if err := startFailedPodWatcher(ctx, logger, logReporter); err != nil {
				logger.Warnf("Failed pod watcher disabled: %v", err)
				continue
			}
			reporters = append(reporters, logReporter)
		}
	}
	if len(reporters) == 0 {
		// Default to lspci if no valid reporters were found
		reporters = append(reporters, &reporter.LSPCIReporter{})
	}
	return reporters
}

var (
	debug  = flag.Bool("debug", false, "Enable per-slot gRPC call logging for the cardmgmt reporter (stdout)")
	socket = flag.String("socket", "/usr/local/etc/device-plugins/health/checker.sock", "The server unix socket")
	timer  = flag.String(
		"timer",
		"1h",
		"Run all tests periodically on each node. Time set in interval format. Defaults to 1h",
	)
	enabledReporters = flag.String(
		"enabled-reporters",
		"lspci",
		"Comma-separated list of enabled reporters (lspci, cardmgmt, log)",
	)
	healthPort  = flag.Int("health-port", 8080, "HTTP port for server health check endpoints (plain, for k8s probes)")
	metricsPort = flag.Int("metrics-port", 8081, "HTTP port for Prometheus compatible card metrics")
	tlsCert     = flag.String(
		"tls-cert",
		getEnvOrDefault("SPYRE_TLS_CERT", "/etc/spyre-health-checker/certs/tls.crt"),
		"Path to TLS certificate file (can be set via SPYRE_TLS_CERT env var)",
	)
	tlsKey = flag.String(
		"tls-key",
		getEnvOrDefault("SPYRE_TLS_KEY", "/etc/spyre-health-checker/certs/tls.key"),
		"Path to TLS private key file (can be set via SPYRE_TLS_KEY env var)",
	)
	tlsCA = flag.String(
		"tls-ca",
		getEnvOrDefault("SPYRE_TLS_CA", "/etc/spyre-health-checker/certs/ca.crt"),
		"Path to CA certificate file (can be set via SPYRE_TLS_CA env var)",
	)
	failedLogWatcherNamespaces = flag.String(
		"failed-log-watcher-limit-namespaces",
		"",
		"Comma-separated list of namespaces the Failed pod watcher trusts. Empty (default) watches all namespaces.",
	)
	cardHealthSocket = flag.String(
		"cardhealth-socket",
		getEnvOrDefault("CARDHEALTH_GRPC_SOCKET", "/var/run/cardmgmt-health-check-api/health-check-api.sock"),
		"UNIX socket path for the aiu-cardmgmt-health-api sidecar (can be set via CARDHEALTH_GRPC_SOCKET env var)",
	)
	cardHealthServerName = flag.String(
		"cardhealth-server-name",
		getEnvOrDefault("CARDHEALTH_TLS_SERVER_NAME", "spyre-components"),
		"TLS server name for the cardmgmt sidecar certificate (can be set via CARDHEALTH_TLS_SERVER_NAME env var)",
	)
	cardHealthStrictNA = flag.Bool(
		reporter.StrictNAFlag,
		false,
		"Report a slot for which card management answers na (no entry for it) as UNSPECIFIED, so that it is not offered; "+
			"by default the other reporters decide for it. If the flag is not given, the "+reporter.StrictNAEnvKey+
			" environment variable decides. Write --"+reporter.StrictNAFlag+"=true or =false as one argument",
	)
	healthOverrideDir = flag.String(
		"health-override-dir",
		getEnvOrDefault("HEALTH_OVERRIDE_DIR", "/etc/spyre-health-checker/override"),
		"Directory of the optional node health override: the ConfigMap spyre-health-override, one file per node name "+
			"holding healthy or unhealthy; empty turns it off (can be set via HEALTH_OVERRIDE_DIR env var)",
	)
)

func main() {
	flag.Parse()

	logger := zap.Must(zap.NewDevelopment()).Sugar()
	defer logger.Sync() //nolint:errcheck

	server.SetLogger(logger)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	logReporter := reporter.NewFailedPodLogReporter()
	logReporter.SetLogger(logger)
	if *failedLogWatcherNamespaces != "" {
		nsList := strings.Split(*failedLogWatcherNamespaces, ",")
		logReporter.SetAllowedNamespaces(nsList)
		logger.Infof("Failed pod watcher namespace allowlist: %v", nsList)
	}

	cardHealthClient := reporter.NewCardHealthClient(*cardHealthSocket, *tlsCert, *tlsKey, *tlsCA, *cardHealthServerName)
	strictNAGiven := false
	flag.Visit(func(f *flag.Flag) { strictNAGiven = strictNAGiven || f.Name == reporter.StrictNAFlag })
	if err := reporter.CheckStrayArgs(reporter.StrictNAFlag, strictNAGiven, flag.Args()); err != nil {
		logger.Fatalf("--%s: %v", reporter.StrictNAFlag, err)
	}
	strictNA, strictNASource, err := reporter.ResolveStrictNA(
		strictNAGiven, *cardHealthStrictNA, os.Getenv(reporter.StrictNAEnvKey))
	if err != nil {
		logger.Fatalf("%s: %v", reporter.StrictNAEnvKey, err)
	}
	cardHealthClient.SetStrictNA(strictNA)
	if strictNA {
		logger.Infof("cardmgmt reporter: strict na (from the %s): "+
			"a slot with status na is reported UNSPECIFIED and not offered", strictNASource)
	} else {
		logger.Infof("cardmgmt reporter: strict na is off (%s): a slot with status na is left to the other reporters",
			strictNASource)
	}
	if *debug {
		cardHealthClient.SetDebug(true)
		logger.Infof("cardmgmt reporter: per-slot debug logging enabled")
	}

	reporters := buildReporters(ctx, logger, *enabledReporters, logReporter, cardHealthClient)
	logger.Infof("Enabled reporters: %v", *enabledReporters)
	vitals := healthcheck.NewVitals(reporters)

	// The override must be attached before server.NewServer, which runs the first check.
	override := healthcheck.NewOverride(*healthOverrideDir, utils.NodeName)
	override.SetLogger(logger)
	vitals.SetOverride(override)
	logger.Infof("node health override: reading %s/%s", *healthOverrideDir, utils.NodeName)

	s := server.NewServer(vitals)
	logger.Infof("Starting secure gRPC server with mTLS")
	if err := s.StartSecureGRPCServer(*socket, *tlsCert, *tlsKey, *tlsCA); err != nil {
		logger.Fatalf("Error starting secure gRPC Server: %v", err)
	}

	logger.Infof("Starting HTTP server for server health on port %d", *healthPort)
	if err := s.StartHealthHTTPServer(*healthPort); err != nil {
		logger.Fatal(err)
	}

	logger.Infof("Starting HTTP for Prometheus compatible card metrics on port %d", *metricsPort)
	if err := s.StartMetricsHTTPServer(*metricsPort); err != nil {
		logger.Fatal(err)
	}

	logger.Infof("Starting timer for periodic checks")
	// Parse the timer interval to a duration.
	timer, err := utils.ParseInterval(*timer)
	if err != nil {
		logger.Errorf("Error parsing repeat interval: %v", err)
		s.Stop()
		_ = logger.Sync()
		os.Exit(1) //nolint:gocritic
	}
	defer s.Stop()

	utils.InitMetrics(prometheus.DefaultRegisterer)

	updateErr := vitals.UpdateStates()
	if updateErr != nil {
		logger.Warnf("Error calling initial UpdateState(): %v", updateErr)
	}
	// UpdateStates publishes what it can even when a reporter failed, so an error alone does not mean
	// that there is nothing to send. With no devices at all and an error, nothing is sent.
	if states := vitals.GetVitalStates(); updateErr == nil || len(states) > 0 {
		s.UpdateHealths(states)
		utils.UpdateDeviceMetrics(states)
	}
	updateOverrideMetric(vitals)

	periodicChecksTicker := time.NewTicker(timer)
	defer periodicChecksTicker.Stop()
	for range periodicChecksTicker.C {
		err := vitals.UpdateStates()
		if err != nil {
			logger.Warnf("Error calling UpdateState(): %v", err)
		}
		states := vitals.GetVitalStates()
		s.UpdateHealths(states)
		utils.UpdateDeviceMetrics(states)
		updateOverrideMetric(vitals)
	}
}

// startFailedPodWatcher starts the pod watcher of logReporter. It returns an error, and starts nothing,
// when the health checker is not running in-cluster or the kube client cannot be built.
func startFailedPodWatcher(ctx context.Context, logger *zap.SugaredLogger,
	logReporter *reporter.FailedPodLogReporter) error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("not running in-cluster: %w", err)
	}
	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("failed to build kube client: %w", err)
	}
	logger.Infof("Starting Failed pod watcher for node %q", utils.NodeName)
	logReporter.Start(ctx, kubeClient, utils.NodeName)
	return nil
}

// updateOverrideMetric publishes what the node health override did in the last check.
func updateOverrideMetric(vitals *healthcheck.Vitals) {
	o := vitals.OverrideSummary()
	utils.UpdateOverrideMetric(o.Healthy, o.Unhealthy, o.Ignored)
}
