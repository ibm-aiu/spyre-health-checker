/*
 * +-------------------------------------------------------------------+
 * | (C) Copyright IBM Corp. 2025, 2026                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package reporter

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8swatch "k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	pb "github.com/ibm-aiu/spyre-health-checker/pkg/health/spyre"
	types "github.com/ibm-aiu/spyre-health-checker/pkg/types"
)

const (
	WorkerContainerName = "worker"
	testNamespace       = "default"
	testClaimName       = "claim-a"
)

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// spyrePod builds a minimal pod that requests an ibm.com/spyre_gpu resource.
func spyrePod(phase corev1.PodPhase, containerStatuses []corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: WorkerContainerName,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"ibm.com/spyre_gpu": resource.MustParse("1"),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase:             phase,
			ContainerStatuses: containerStatuses,
		},
	}
}

// spyrePodNamed wraps spyrePod with name, namespace and node assignment.
func spyrePodNamed(name string, phase corev1.PodPhase, statuses []corev1.ContainerStatus) *corev1.Pod {
	p := spyrePod(phase, statuses)
	p.Name = name
	p.Namespace = testNamespace
	p.Spec.NodeName = nodeName
	return p
}

// crashStatus returns a ContainerStatus for a container in CrashLoopBackOff.
func crashStatus(name string) corev1.ContainerStatus {
	return corev1.ContainerStatus{
		Name: name,
		State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
		},
	}
}

const (
	nodeName  = "test-node"
	senLine   = `[unspecified]  INFO 02.08.2026 09:44:46.739465 [pf_interface.cpp: 208] Reusing PfInterface forSEN:VFIO:TYPE1:0000:1a:00.0, usage = 2` // nolint: lll
	rasLine   = `ERRR 03.08.2026 22:12:26.750593 [ ras_base.hpp: 95] {"BAR":"PFBAR01","name":"RAS::PCI::PCIeFailure","severity":"ERROR"}`              // nolint: lll
	otherLine = `INFO 03.08.2026 22:12:20.000000 [ somewhere.cpp: 1] normal log line`
)

// ---------------------------------------------------------------------------
// containsRASError
// ---------------------------------------------------------------------------

var _ = Describe("containsRASError", func() {
	DescribeTable("line matching",
		func(line string, want bool) {
			Expect(containsRASError(line)).To(Equal(want))
		},
		Entry("full RAS error line matches",
			rasLine, true),
		Entry("only RAS name present -> no match",
			`{"name":"RAS::PCI::PCIeFailure"}`, false),
		Entry("only ERROR severity present -> no match",
			`{"severity":"ERROR"}`, false),
		Entry("neither present -> no match",
			`INFO normal log line`, false),
		Entry("empty string -> no match",
			``, false),
	)
})

// ---------------------------------------------------------------------------
// extractSENPCIAddress
// ---------------------------------------------------------------------------

var _ = Describe("extractSENPCIAddress", func() {
	DescribeTable("PCI address extraction",
		func(line, wantAddr string) {
			Expect(extractSENPCIAddress(line)).To(Equal(wantAddr))
		},
		Entry("full-domain address extracted",
			senLine, TestPCIAddress),
		Entry("short-form address normalised to full domain",
			`Reusing PfInterface forSEN:VFIO:TYPE1:1a:00.0, usage = 2`, TestPCIAddress),
		Entry("line without SEN pattern returns empty",
			rasLine, ""),
		Entry("empty string returns empty",
			``, ""),
	)
})

// ---------------------------------------------------------------------------
// requestsSpyreResource
// ---------------------------------------------------------------------------

var _ = Describe("requestsSpyreResource", func() {
	DescribeTable("pod resource filter",
		func(pod *corev1.Pod, want bool) {
			Expect(requestsSpyreResource(pod)).To(Equal(want))
		},
		Entry("pod with ibm.com/spyre_gpu -> accepted",
			spyrePod(corev1.PodRunning, nil), true),
		Entry("pod with no ibm.com/spyre_* resource -> rejected",
			&corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: WorkerContainerName, Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{"cpu": resource.MustParse("1")},
						}},
					},
				},
			}, false),
		Entry("pod with no resource requests -> rejected",
			&corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: WorkerContainerName}}}}, false),
	)
})

// ---------------------------------------------------------------------------
// skipPod with DRA claims
// ---------------------------------------------------------------------------

var _ = Describe("skipPod with DRA claims", func() {
	claim := func(driver string) *resourcev1.ResourceClaim {
		return &resourcev1.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: testClaimName, Namespace: testNamespace},
			Status: resourcev1.ResourceClaimStatus{
				Allocation: &resourcev1.AllocationResult{
					Devices: resourcev1.DeviceAllocationResult{
						Results: []resourcev1.DeviceRequestAllocationResult{{Driver: driver}},
					},
				},
			},
		}
	}
	directClaimPod := func() *corev1.Pod {
		p := spyrePodNamed("p", corev1.PodFailed, nil)
		n := testClaimName
		p.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "c", ResourceClaimName: &n}}
		return p
	}
	templateClaimPod := func() *corev1.Pod {
		p := spyrePodNamed("p", corev1.PodFailed, nil)
		n := testClaimName
		p.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "c"}}
		p.Status.ResourceClaimStatuses = []corev1.PodResourceClaimStatus{{Name: "c", ResourceClaimName: &n}}
		return p
	}
	extendedClaimPod := func() *corev1.Pod {
		p := spyrePodNamed("p", corev1.PodFailed, nil)
		p.Status.ExtendedResourceClaimStatus = &corev1.PodExtendedResourceClaimStatus{ResourceClaimName: testClaimName}
		return p
	}

	// noResource strips the ibm.com/spyre_* request so only a DRA claim can qualify the pod.
	noResource := func(p *corev1.Pod) *corev1.Pod {
		p.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
		return p
	}
	emptyClaim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: testClaimName, Namespace: testNamespace},
	}
	runningPod := func() *corev1.Pod {
		p := noResource(directClaimPod())
		p.Status.Phase = corev1.PodRunning
		return p
	}

	DescribeTable("skipPod",
		func(pod *corev1.Pod, claims []runtime.Object, want bool) {
			client := fake.NewSimpleClientset(claims...)
			Expect(NewFailedPodLogReporter().skipPod(context.Background(), client, pod)).To(Equal(want))
		},
		// Scanned: spyre resource prefix OR spyre.ibm.com claim.
		Entry("spyre resource request, no claims -> not skipped",
			spyrePodNamed("p", corev1.PodFailed, nil), nil, false),
		Entry("spyre resource request, claim from another driver -> not skipped",
			directClaimPod(), []runtime.Object{claim("other.example.com")}, false),
		Entry("spyre resource request and spyre.ibm.com claim -> not skipped",
			directClaimPod(), []runtime.Object{claim("spyre.ibm.com")}, false),
		Entry("no spyre resource, direct spyre.ibm.com claim -> not skipped",
			noResource(directClaimPod()), []runtime.Object{claim("spyre.ibm.com")}, false),
		Entry("no spyre resource, template-generated spyre.ibm.com claim -> not skipped",
			noResource(templateClaimPod()), []runtime.Object{claim("spyre.ibm.com")}, false),
		Entry("no spyre resource, extended-resource spyre.ibm.com claim -> not skipped",
			noResource(extendedClaimPod()), []runtime.Object{claim("spyre.ibm.com")}, false),
		// Skipped: neither condition holds, or the pod is not failed/crash-looping.
		Entry("no spyre resource, claim from another driver -> skipped",
			noResource(directClaimPod()), []runtime.Object{claim("other.example.com")}, true),
		Entry("no spyre resource, claim not found -> skipped",
			noResource(directClaimPod()), nil, true),
		Entry("no spyre resource, claim without allocation -> skipped",
			noResource(directClaimPod()), []runtime.Object{emptyClaim}, true),
		Entry("no spyre resource and no claims -> skipped",
			noResource(spyrePodNamed("p", corev1.PodFailed, nil)), nil, true),
		Entry("spyre.ibm.com claim but pod running -> skipped",
			runningPod(), []runtime.Object{claim("spyre.ibm.com")}, true),
	)
})

// ---------------------------------------------------------------------------
// isFailedOrCrashLooping
// ---------------------------------------------------------------------------

var _ = Describe("isFailedOrCrashLooping", func() {
	DescribeTable("pod qualification",
		func(pod *corev1.Pod, want bool) {
			Expect(isFailedOrCrashLooping(pod)).To(Equal(want))
		},
		Entry("Failed phase -> accepted",
			spyrePod(corev1.PodFailed, nil), true),
		Entry("CrashLoopBackOff container -> accepted",
			spyrePod(corev1.PodRunning, []corev1.ContainerStatus{crashStatus(WorkerContainerName)}), true),
		Entry("Running phase, no crash -> rejected",
			spyrePod(corev1.PodRunning, nil), false),
		Entry("Pending phase, no crash -> rejected",
			spyrePod(corev1.PodPending, nil), false),
		Entry("Succeeded phase -> rejected",
			spyrePod(corev1.PodSucceeded, nil), false),
	)
})

// ---------------------------------------------------------------------------
// addRASError / Collect
// ---------------------------------------------------------------------------

var _ = Describe("FailedPodLogReporter.addRASError and Collect", func() {
	It("empty reporter returns no states", func() {
		r := NewFailedPodLogReporter()
		states, err := r.Collect()
		Expect(err).To(BeNil())
		Expect(states).To(BeEmpty())
	})

	It("addRASError followed by Collect returns IN_ERROR with correct metadata", func() {
		r := NewFailedPodLogReporter()
		r.addRASError(TestPCIAddress)

		states, err := r.Collect()
		Expect(err).To(BeNil())
		Expect(states).To(HaveLen(1))
		Expect(states[0].PciAddress).To(Equal(TestPCIAddress))
		Expect(states[0].State).To(Equal(pb.DEVICE_STATE_IN_ERROR))
		Expect(states[0].Source).To(Equal(LogSource))
		Expect(states[0].Priority).To(Equal(types.PriorityLog))
	})

	It("addRASError twice for the same address is idempotent", func() {
		r := NewFailedPodLogReporter()
		r.addRASError(TestPCIAddress)
		r.addRASError(TestPCIAddress)

		states, err := r.Collect()
		Expect(err).To(BeNil())
		Expect(states).To(HaveLen(1))
	})

	It("addRASError for two different addresses yields two entries", func() {
		r := NewFailedPodLogReporter()
		r.addRASError(TestPCIAddress)
		r.addRASError("0000:3f:00.0")

		states, err := r.Collect()
		Expect(err).To(BeNil())
		Expect(states).To(HaveLen(2))
	})
})

// ---------------------------------------------------------------------------
// scanLines (log scanning without a kube client)
// ---------------------------------------------------------------------------

// scanLinesContent resolves log content: reads a file when the string starts
// with "file:", otherwise returns the string as-is. Evaluated inside the
// table function body so Gomega's fail handler is registered.
func scanLinesContent(s string) string {
	const filePrefix = "file:"
	if strings.HasPrefix(s, filePrefix) {
		data, err := os.ReadFile(strings.TrimPrefix(s, filePrefix))
		Expect(err).To(BeNil())
		return string(data)
	}
	return s
}

var _ = DescribeTable("FailedPodLogReporter.scanLines",
	func(logContent string, wantAddrs []string) {
		r := NewFailedPodLogReporter()
		r.scanLines(strings.NewReader(scanLinesContent(logContent)))

		states, err := r.Collect()
		Expect(err).To(BeNil())

		gotAddrs := make([]string, 0, len(states))
		for _, s := range states {
			gotAddrs = append(gotAddrs, s.PciAddress)
		}
		Expect(gotAddrs).To(ConsistOf(wantAddrs))
	},

	Entry("SEN line then RAS error -> error recorded",
		strings.Join([]string{senLine, rasLine}, "\n"),
		[]string{TestPCIAddress},
	),
	Entry("RAS error with no prior SEN line -> nothing recorded",
		rasLine,
		[]string{},
	),
	Entry("SEN line then non-RAS line -> nothing recorded",
		strings.Join([]string{senLine, otherLine}, "\n"),
		[]string{},
	),
	Entry("two SEN+RAS pairs -> both addresses recorded",
		strings.Join([]string{
			senLine,
			rasLine,
			`Reusing PfInterface forSEN:VFIO:TYPE1:0000:3f:00.0, usage = 1`,
			rasLine,
		}, "\n"),
		[]string{TestPCIAddress, "0000:3f:00.0"},
	),
	Entry("empty log -> nothing recorded",
		"",
		[]string{},
	),
	Entry("failed_pod_timeout_log.txt -- real crash log -> 0000:1a:00.0 recorded",
		"file:testdata/failed_pod_timeout_log.txt",
		[]string{TestPCIAddress},
	),
)

// ---------------------------------------------------------------------------
// Merge integration -- FailedPodLogReporter priority behaviour
// ---------------------------------------------------------------------------

var _ = DescribeTable("Merge with FailedPodLogReporter",
	func(tc mergeTC) {
		result, err := Merge(tc.reporters)

		if tc.wantErr {
			Expect(err).NotTo(BeNil())
		} else {
			Expect(err).To(BeNil())
		}
		Expect(result).To(HaveLen(tc.wantLen))

		if tc.wantSource != "" {
			Expect(result[0].Source).To(Equal(tc.wantSource))
			Expect(result[0].State).To(Equal(tc.wantState))
		}

		if len(tc.wantByAddr) > 0 {
			byAddr := make(map[string]types.DeviceState, len(result))
			for _, s := range result {
				byAddr[s.PciAddress] = s
			}
			for addr, want := range tc.wantByAddr {
				got, ok := byAddr[addr]
				Expect(ok).To(BeTrue(), "expected PCI address %s in result", addr)
				Expect(got.Source).To(Equal(want.Source), "source mismatch for %s", addr)
				Expect(got.State).To(Equal(want.State), "state mismatch for %s", addr)
			}
		}
	},

	Entry("empty FailedPodLogReporter + lspci ONLINE -> ONLINE from lspci",
		mergeTC{
			reporters: []types.Reporter{
				&stubReporter{name: LsPCISource, priority: types.PriorityLSPCI, states: []types.DeviceState{
					{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: LsPCISource, Priority: types.PriorityLSPCI},
				}},
				NewFailedPodLogReporter(),
			},
			wantLen:    1,
			wantSource: LsPCISource,
			wantState:  pb.DEVICE_STATE_ONLINE,
		},
	),
	Entry("FailedPodLogReporter IN_ERROR + lspci ONLINE for same address -> log reporter wins",
		func() mergeTC {
			r := NewFailedPodLogReporter()
			r.addRASError(TestPCIAddress)
			return mergeTC{
				reporters: []types.Reporter{
					&stubReporter{name: LsPCISource, priority: types.PriorityLSPCI, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: LsPCISource, Priority: types.PriorityLSPCI},
					}},
					r,
				},
				wantLen: 1,
				wantByAddr: map[string]types.DeviceState{
					TestPCIAddress: {Source: LogSource, State: pb.DEVICE_STATE_IN_ERROR},
				},
			}
		}(),
	),
	Entry("FailedPodLogReporter IN_ERROR + cardmgmt IN_ERROR for same address -> log reporter wins (higher priority)",
		func() mergeTC {
			r := NewFailedPodLogReporter()
			r.addRASError(TestPCIAddress)
			return mergeTC{
				reporters: []types.Reporter{
					&stubReporter{name: "cardmgmt", priority: types.PriorityCardmgmt, states: []types.DeviceState{
						{
							PciAddress: TestPCIAddress,
							State:      pb.DEVICE_STATE_IN_ERROR,
							Source:     "cardmgmt",
							Priority:   types.PriorityCardmgmt,
						},
					}},
					r,
				},
				wantLen: 1,
				wantByAddr: map[string]types.DeviceState{
					TestPCIAddress: {Source: LogSource, State: pb.DEVICE_STATE_IN_ERROR},
				},
			}
		}(),
	),
	Entry("FailedPodLogReporter IN_ERROR for different address than lspci -> both present",
		func() mergeTC {
			r := NewFailedPodLogReporter()
			r.addRASError("0000:3f:00.0")
			return mergeTC{
				reporters: []types.Reporter{
					&stubReporter{name: LsPCISource, priority: types.PriorityLSPCI, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: LsPCISource, Priority: types.PriorityLSPCI},
					}},
					r,
				},
				wantLen: 2,
				wantByAddr: map[string]types.DeviceState{
					TestPCIAddress: {Source: LsPCISource, State: pb.DEVICE_STATE_ONLINE},
					"0000:3f:00.0": {Source: LogSource, State: pb.DEVICE_STATE_IN_ERROR},
				},
			}
		}(),
	),

	// ---------------------------------------------------------------------------
	// Three-source Merge entries: lspci (1) + cardmgmt (5) + log reporter (10) together
	// ---------------------------------------------------------------------------

	// the log reporter must beat both lspci and cardmgmt when all three report the same address.
	Entry("all three sources: log reporter IN_ERROR overrides lspci ONLINE and cardmgmt ONLINE",
		func() mergeTC {
			r := NewFailedPodLogReporter()
			r.addRASError(TestPCIAddress)
			return mergeTC{
				reporters: []types.Reporter{
					&stubReporter{name: LsPCISource, priority: types.PriorityLSPCI, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: LsPCISource, Priority: types.PriorityLSPCI},
					}},
					&stubReporter{name: CardmgmtSource, priority: types.PriorityCardmgmt, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: CardmgmtSource, Priority: types.PriorityCardmgmt}, // nolint:lll
					}},
					r,
				},
				wantLen: 1,
				wantByAddr: map[string]types.DeviceState{
					TestPCIAddress: {Source: LogSource, State: pb.DEVICE_STATE_IN_ERROR},
				},
			}
		}(),
	),

	// cardmgmt must beat lspci for addresses the log reporter does not know about.
	Entry("all three sources: cardmgmt IN_ERROR overrides lspci ONLINE (no log entry for address)",
		func() mergeTC {
			r := NewFailedPodLogReporter() // no errors recorded — the log reporter contributes nothing
			return mergeTC{
				reporters: []types.Reporter{
					&stubReporter{name: LsPCISource, priority: types.PriorityLSPCI, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: LsPCISource, Priority: types.PriorityLSPCI},
					}},
					&stubReporter{name: CardmgmtSource, priority: types.PriorityCardmgmt, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_IN_ERROR, Source: CardmgmtSource, Priority: types.PriorityCardmgmt}, // nolint:lll
					}},
					r,
				},
				wantLen: 1,
				wantByAddr: map[string]types.DeviceState{
					TestPCIAddress: {Source: CardmgmtSource, State: pb.DEVICE_STATE_IN_ERROR},
				},
			}
		}(),
	),

	// All three sources report on non-overlapping addresses; all must appear.
	Entry("all three sources: non-overlapping addresses — all three entries present",
		func() mergeTC {
			r := NewFailedPodLogReporter()
			r.addRASError(TestPCIAddress3)
			return mergeTC{
				reporters: []types.Reporter{
					&stubReporter{name: LsPCISource, priority: types.PriorityLSPCI, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: LsPCISource, Priority: types.PriorityLSPCI},
					}},
					&stubReporter{name: CardmgmtSource, priority: types.PriorityCardmgmt, states: []types.DeviceState{
						{PciAddress: TestPCIAddress2, State: pb.DEVICE_STATE_IN_ERROR, Source: CardmgmtSource, Priority: types.PriorityCardmgmt}, // nolint:lll
					}},
					r,
				},
				wantLen: 3,
				wantByAddr: map[string]types.DeviceState{
					TestPCIAddress:  {Source: LsPCISource, State: pb.DEVICE_STATE_ONLINE},
					TestPCIAddress2: {Source: CardmgmtSource, State: pb.DEVICE_STATE_IN_ERROR},
					TestPCIAddress3: {Source: LogSource, State: pb.DEVICE_STATE_IN_ERROR},
				},
			}
		}(),
	),

	// lspci marks a device IN_ERROR; cardmgmt and the log reporter both say ONLINE (hypothetically).
	// The sticky-unhealthy rule means lspci's ERROR must be preserved regardless of the
	// higher-priority sources attempting to promote it to ONLINE.
	Entry("all three sources: sticky-unhealthy — lspci ERROR cannot be promoted by cardmgmt or log reporter ONLINE",
		func() mergeTC {
			// the log reporter carries no errors, so it contributes an ONLINE state for the same address.
			// We inject the log reporter online state via a stub to simulate a reporter that knows
			// the device is healthy — the merge rule must still keep the ERROR.
			return mergeTC{
				reporters: []types.Reporter{
					&stubReporter{name: LsPCISource, priority: types.PriorityLSPCI, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_IN_ERROR, Source: LsPCISource, Priority: types.PriorityLSPCI},
					}},
					&stubReporter{name: CardmgmtSource, priority: types.PriorityCardmgmt, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: CardmgmtSource, Priority: types.PriorityCardmgmt}, // nolint:lll
					}},
					&stubReporter{name: LogSource, priority: types.PriorityLog, states: []types.DeviceState{
						{PciAddress: TestPCIAddress, State: pb.DEVICE_STATE_ONLINE, Source: LogSource, Priority: types.PriorityLog},
					}},
				},
				wantLen: 1,
				wantByAddr: map[string]types.DeviceState{
					TestPCIAddress: {Source: LsPCISource, State: pb.DEVICE_STATE_IN_ERROR},
				},
			}
		}(),
	),
)

// ---------------------------------------------------------------------------
// Pod watcher lifecycle -- DescribeTable (uses fake kube client)
// ---------------------------------------------------------------------------

// watcherTC is the input/output shape for a single watchPods lifecycle entry.
type watcherTC struct {
	// setupWatch drives the FakeWatcher while watchPods is running (goroutine).
	// Only called when watchErr is nil.
	setupWatch func(fw *k8swatch.FakeWatcher)
	// watchErr, if set, is returned by the Watch reactor instead of a watcher.
	watchErr error
	// wantDisabled is the expected r.disabled value after watchPods returns.
	wantDisabled bool
	// wantAddrs are the PCI addresses expected in r.errors after watchPods.
	wantAddrs []string
}

var _ = DescribeTable("FailedPodLogReporter.watchPods lifecycle",
	func(tc watcherTC) {
		fw := k8swatch.NewFake()
		client := fake.NewSimpleClientset()

		if tc.watchErr != nil {
			client.PrependWatchReactor("pods", func(_ k8stesting.Action) (bool, k8swatch.Interface, error) {
				return true, nil, tc.watchErr
			})
		} else {
			client.PrependWatchReactor("pods", func(_ k8stesting.Action) (bool, k8swatch.Interface, error) {
				return true, fw, nil
			})
		}

		r := NewFailedPodLogReporter()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if tc.setupWatch != nil {
			go tc.setupWatch(fw)
		}

		r.watchPods(ctx, client, nodeName)

		Expect(r.disabled.Load()).To(Equal(tc.wantDisabled), "disabled flag")
		states, err := r.Collect()
		Expect(err).To(BeNil())
		gotAddrs := make([]string, 0, len(states))
		for _, s := range states {
			gotAddrs = append(gotAddrs, s.PciAddress)
		}
		Expect(gotAddrs).To(ConsistOf(tc.wantAddrs), "recorded PCI addresses")
	},

	// Event-type filtering
	Entry("DELETED event -> nothing recorded, not disabled",
		watcherTC{
			setupWatch: func(fw *k8swatch.FakeWatcher) {
				fw.Delete(spyrePodNamed("pod-deleted", corev1.PodFailed, nil))
				time.Sleep(50 * time.Millisecond)
				fw.Stop()
			},
			wantDisabled: false,
			wantAddrs:    []string{},
		},
	),
	Entry("MODIFIED Running pod (no crash) -> nothing recorded",
		watcherTC{
			setupWatch: func(fw *k8swatch.FakeWatcher) {
				fw.Modify(spyrePodNamed("pod-modified", corev1.PodRunning, nil))
				time.Sleep(50 * time.Millisecond)
				fw.Stop()
			},
			wantDisabled: false,
			wantAddrs:    []string{},
		},
	),
	Entry("ADDED pod without ibm.com/spyre_* resource -> nothing recorded",
		watcherTC{
			setupWatch: func(fw *k8swatch.FakeWatcher) {
				plain := &corev1.Pod{}
				plain.Name = "plain-pod"
				plain.Namespace = testNamespace
				plain.Spec.NodeName = nodeName
				plain.Status.Phase = corev1.PodFailed
				fw.Add(plain)
				time.Sleep(50 * time.Millisecond)
				fw.Stop()
			},
			wantDisabled: false,
			wantAddrs:    []string{},
		},
	),
	Entry("ADDED Failed spyre pod -> GetLogs called (fake stub has no SEN/RAS -> nothing recorded)",
		watcherTC{
			setupWatch: func(fw *k8swatch.FakeWatcher) {
				fw.Add(spyrePodNamed("pod-added-failed", corev1.PodFailed, nil))
				time.Sleep(50 * time.Millisecond)
				fw.Stop()
			},
			wantDisabled: false,
			wantAddrs:    []string{},
		},
	),
	Entry("ADDED CrashLoopBackOff spyre pod -> GetLogs called (fake stub, nothing recorded)",
		watcherTC{
			setupWatch: func(fw *k8swatch.FakeWatcher) {
				fw.Add(spyrePodNamed("pod-added-crash", corev1.PodRunning,
					[]corev1.ContainerStatus{crashStatus(WorkerContainerName)}))
				time.Sleep(50 * time.Millisecond)
				fw.Stop()
			},
			wantDisabled: false,
			wantAddrs:    []string{},
		},
	),

	// Watch-level permission errors
	Entry("Watch returns 403 Forbidden -> disabled=true",
		watcherTC{
			watchErr:     k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil),
			wantDisabled: true,
			wantAddrs:    []string{},
		},
	),
	Entry("Watch returns 401 Unauthorized -> disabled=true",
		watcherTC{
			watchErr:     k8serrors.NewUnauthorized("not authorised"),
			wantDisabled: true,
			wantAddrs:    []string{},
		},
	),
	Entry("Watch returns generic error -> not disabled, watchPods returns",
		watcherTC{
			watchErr:     fmt.Errorf("connection refused"),
			wantDisabled: false,
			wantAddrs:    []string{},
		},
	),

	// Context cancellation -- cancel is called before watcher emits anything;
	// close the FakeWatcher so the select unblocks and sees ctx.Done.
	Entry("ctx cancelled -> watchPods exits cleanly, nothing recorded",
		watcherTC{
			setupWatch: func(fw *k8swatch.FakeWatcher) {
				// Don't send events; the test's defer cancel() will fire,
				// but watchPods blocks on the select. Close the watcher so
				// the !ok branch returns immediately.
				time.Sleep(10 * time.Millisecond)
				fw.Stop()
			},
			wantDisabled: false,
			wantAddrs:    []string{},
		},
	),
)

// ---------------------------------------------------------------------------
// Start retry-loop lifecycle
// ---------------------------------------------------------------------------

var _ = DescribeTable("FailedPodLogReporter.Start retry loop",
	func(
		makeWatchReactor func(calls *atomic.Int64) k8stesting.WatchReactionFunc,
		wantDisabled bool,
		wantMinCalls int,
		wantMaxCalls int,
	) {
		client := fake.NewSimpleClientset()
		var calls atomic.Int64
		client.PrependWatchReactor("pods", makeWatchReactor(&calls))

		r := NewFailedPodLogReporter()
		ctx, cancel := context.WithTimeout(context.Background(), watchRetryDelay+200*time.Millisecond)
		defer cancel()

		r.Start(ctx, client, nodeName)

		if wantDisabled {
			Eventually(r.disabled.Load, 500*time.Millisecond, 10*time.Millisecond).Should(BeTrue())
			// Wait past one retry delay to confirm no further calls.
			time.Sleep(watchRetryDelay + 50*time.Millisecond)
		} else {
			<-ctx.Done()
		}

		Expect(r.disabled.Load()).To(Equal(wantDisabled), "disabled flag")
		Expect(calls.Load()).To(BeNumerically(">=", wantMinCalls), "min Watch calls")
		Expect(calls.Load()).To(BeNumerically("<=", wantMaxCalls), "max Watch calls")
	},

	Entry("Watch 403 -> disabled after first call, no retries",
		func(calls *atomic.Int64) k8stesting.WatchReactionFunc {
			return func(_ k8stesting.Action) (bool, k8swatch.Interface, error) {
				calls.Add(1)
				return true, nil, k8serrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil)
			}
		},
		true, 1, 1,
	),
	Entry("Watch 401 -> disabled after first call, no retries",
		func(calls *atomic.Int64) k8stesting.WatchReactionFunc {
			return func(_ k8stesting.Action) (bool, k8swatch.Interface, error) {
				calls.Add(1)
				return true, nil, k8serrors.NewUnauthorized("not authorised")
			}
		},
		true, 1, 1,
	),
	Entry("Watch channel immediately closed -> retries multiple times until ctx expires",
		func(calls *atomic.Int64) k8stesting.WatchReactionFunc {
			return func(_ k8stesting.Action) (bool, k8swatch.Interface, error) {
				calls.Add(1)
				fw := k8swatch.NewFake()
				fw.Stop()
				return true, fw, nil
			}
		},
		false, 2, 100,
	),
)

// ---------------------------------------------------------------------------
// SetAllowedNamespaces
// ---------------------------------------------------------------------------

var _ = Describe("FailedPodLogReporter.SetAllowedNamespaces", func() {
	It("nil allowedNamespaces by default (watch all)", func() {
		r := NewFailedPodLogReporter()
		Expect(r.allowedNamespaces).To(BeNil())
	})

	It("setting a list populates the map", func() {
		r := NewFailedPodLogReporter()
		r.SetAllowedNamespaces([]string{"ns1", "ns2"})
		Expect(r.allowedNamespaces).To(HaveLen(2))
		_, ok1 := r.allowedNamespaces["ns1"]
		_, ok2 := r.allowedNamespaces["ns2"]
		Expect(ok1).To(BeTrue())
		Expect(ok2).To(BeTrue())
	})

	It("setting an empty slice resets to nil (watch all)", func() {
		r := NewFailedPodLogReporter()
		r.SetAllowedNamespaces([]string{"ns1"})
		r.SetAllowedNamespaces([]string{})
		Expect(r.allowedNamespaces).To(BeNil())
	})

	It("entries are trimmed of surrounding whitespace", func() {
		r := NewFailedPodLogReporter()
		r.SetAllowedNamespaces([]string{" ns1 ", "ns2"})
		_, ok := r.allowedNamespaces["ns1"]
		Expect(ok).To(BeTrue())
	})
})

// ---------------------------------------------------------------------------
// watchPods -- namespace filter
// ---------------------------------------------------------------------------

var _ = DescribeTable("FailedPodLogReporter.watchPods namespace filter",
	func(allowedNS []string, podNS string, wantScanned bool) {
		fw := k8swatch.NewFake()
		client := fake.NewSimpleClientset()
		client.PrependWatchReactor("pods", func(_ k8stesting.Action) (bool, k8swatch.Interface, error) {
			return true, fw, nil
		})

		r := NewFailedPodLogReporter()
		r.SetAllowedNamespaces(allowedNS)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Build a failed spyre pod in the target namespace.
		pod := spyrePod(corev1.PodFailed, nil)
		pod.Name = "test-pod"
		pod.Namespace = podNS
		pod.Spec.NodeName = nodeName

		// Track whether GetLogs was called -- that proves fetchAndScanLogs ran.
		var logsCalled atomic.Bool
		client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			logsCalled.Store(true)
			return false, nil, nil // let default handling continue
		})

		go func() {
			fw.Add(pod)
			time.Sleep(50 * time.Millisecond)
			fw.Stop()
		}()

		r.watchPods(ctx, client, nodeName)

		Expect(logsCalled.Load()).To(Equal(wantScanned), "GetLogs called")
	},

	Entry("no allowlist -> pod in any namespace is scanned",
		[]string{}, "other-ns", true,
	),
	Entry("allowlist set, pod namespace matches -> scanned",
		[]string{"trusted"}, "trusted", true,
	),
	Entry("allowlist set, pod namespace does not match -> skipped",
		[]string{"trusted"}, "untrusted", false,
	),
	Entry("allowlist with multiple namespaces, pod in second -> scanned",
		[]string{"ns-a", "ns-b"}, "ns-b", true,
	),
)
