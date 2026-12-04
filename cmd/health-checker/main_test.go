/*
 * +-------------------------------------------------------------------+
 * | (C) Copyright IBM Corp. 2025, 2026                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package main

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"

	reporter "github.com/ibm-aiu/spyre-health-checker/internal/reporter"
	types "github.com/ibm-aiu/spyre-health-checker/pkg/types"
)

var _ = Describe("buildReporters", func() {
	var logReporter *reporter.FailedPodLogReporter

	build := func(names string) []types.Reporter {
		return buildReporters(context.Background(), zap.NewNop().Sugar(), names, logReporter, nil)
	}

	BeforeEach(func() {
		logReporter = reporter.NewFailedPodLogReporter()
	})

	Context("when the pod watcher cannot start (not in a cluster)", func() {
		BeforeEach(func() {
			GinkgoT().Setenv("PSEUDO_DEVICE_MODE", "")
		})

		DescribeTable("leaves the log reporter out",
			func(names string) {
				got := build(names)
				Expect(got).To(HaveLen(1))
				Expect(got[0]).NotTo(BeIdenticalTo(types.Reporter(logReporter)))
			},
			Entry("log not listed", "lspci"),
			Entry("log listed", "lspci,log"),
		)
	})

	Context("when PSEUDO_DEVICE_MODE=1", func() {
		BeforeEach(func() {
			GinkgoT().Setenv("PSEUDO_DEVICE_MODE", "1")
		})

		DescribeTable("returns the pseudo reporter only",
			func(names string) {
				Expect(build(names)).To(HaveLen(1))
			},
			Entry("hardware reporters", "lspci,cardmgmt"),
			Entry("log reporter", "lspci,log"),
		)
	})
})
