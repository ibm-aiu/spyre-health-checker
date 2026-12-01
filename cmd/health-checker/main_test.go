/*
 * +-------------------------------------------------------------------+
 * | (C) Copyright IBM Corp. 2025, 2026                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package main

import (
	"context"
	"testing"

	"go.uber.org/zap"

	reporter "github.com/ibm-aiu/spyre-health-checker/internal/reporter"
	types "github.com/ibm-aiu/spyre-health-checker/pkg/types"
)

// build calls buildReporters with a no-op logger.
func build(names string, logReporter *reporter.FailedPodLogReporter) []types.Reporter {
	return buildReporters(context.Background(), zap.NewNop().Sugar(), names, logReporter, nil)
}

// The tests do not run in a cluster, so the pod watcher of the log reporter cannot start. The log
// reporter must then be left out of the list, listed or not.
func TestBuildReportersLogReporterNeedsWatcher(t *testing.T) {
	t.Setenv("PSEUDO_DEVICE_MODE", "")
	logReporter := reporter.NewFailedPodLogReporter()
	for _, names := range []string{"lspci", "lspci,log"} {
		got := build(names, logReporter)
		if len(got) != 1 || got[0] == types.Reporter(logReporter) {
			t.Errorf("%q: got %d reporters, want lspci only", names, len(got))
		}
	}
}

func TestBuildReportersPseudoMode(t *testing.T) {
	t.Setenv("PSEUDO_DEVICE_MODE", "1")
	logReporter := reporter.NewFailedPodLogReporter()
	for _, names := range []string{"lspci,cardmgmt", "lspci,log"} {
		got := build(names, logReporter)
		if len(got) != 1 {
			t.Errorf("%q: got %d reporters, want the pseudo reporter only", names, len(got))
		}
	}
}
