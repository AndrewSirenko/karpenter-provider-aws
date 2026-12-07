/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package performancev2

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/test/suites/performancev2/perf"
	"sigs.k8s.io/karpenter/test/suites/performancev2/perf/scenarios"

	kwokec2 "github.com/aws/karpenter-provider-aws/kwok/ec2"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

const (
	modifyAction = "ModifyInstanceCapacityReservationAttributes"
	kwokCalls    = "kwok_ec2_calls_total"
	migrated     = "karpenter_capacity_reservation_migration_completed_total"
	coverage     = "karpenter_capacity_reservation_migration_coverage_duration_seconds"
	// reservedTag is the tag on the run's synthetic reservations that the run's EC2NodeClass selects.
	reservedTag = "perf.karpenter.sh/reserved"
)

func kwokCount(r *perf.Result, action string, dryRun bool) float64 {
	return float64(r.Counter(kwokCalls, map[string]string{"action": action, "dry_run": strconv.FormatBool(dryRun)}))
}

func perMove(r *perf.Result, n float64) float64 {
	moves := float64(r.Counter(migrated, nil))
	if moves == 0 {
		return 0
	}
	return n / moves
}

var (
	ModifyCalls = perf.Metric{Name: "modify_calls", Kind: perf.KindResource, Unit: "calls", Upper: true,
		Measures: "ModifyInstanceCapacityReservationAttributes calls (not dry runs) answered by KWOK during the phase (kwok_ec2_calls_total delta).",
		OnBreach: "Migration retried or re-sent moves. Compare with karpenter_capacity_reservation_migration_attempts_total by result in the report.",
		Value:    func(r *perf.Result) float64 { return kwokCount(r, modifyAction, false) }}
	ModifyCallsPerMove = perf.Metric{Name: "modify_calls_per_move", Kind: perf.KindResource, Unit: "calls", Upper: true,
		Measures: "Modify calls per node moved (karpenter_capacity_reservation_migration_completed_total). 1 means no wasted calls.",
		OnBreach: "Moves needed more than one call: retries after errors, a call per requeue, or moves EC2 didn't cover.",
		Value:    func(r *perf.Result) float64 { return perMove(r, kwokCount(r, modifyAction, false)) }}
	ModifyDryRuns = perf.Metric{Name: "modify_dry_runs", Kind: perf.KindResource, Unit: "calls", Upper: true,
		Measures: "Modify dry runs (the permission check before a relabel) answered by KWOK during the phase.",
		OnBreach: "The permission check ran more often than once per 5 minutes: its cache broke or it moved onto a per-node path.",
		Value:    func(r *perf.Result) float64 { return kwokCount(r, modifyAction, true) }}
	ModifyMaxPerSecond = perf.Metric{Name: "modify_max_per_second", Kind: perf.KindResource, Unit: "calls/s", Upper: true,
		Measures: "The most Modify calls KWOK answered in any one-second window since it started (kwok_ec2_max_calls_per_second).",
		OnBreach: "The client-side limit CAPACITY_RESERVATION_MIGRATION_MAX_MODIFY_PER_SECOND isn't holding.",
		Value: func(r *perf.Result) float64 {
			return r.Gauge("kwok_ec2_max_calls_per_second", map[string]string{"action": modifyAction})
		}}
	DescribeInstancesCalls = perf.Metric{Name: "describe_instances_calls", Kind: perf.KindResource, Unit: "calls", Upper: true,
		Measures: "DescribeInstances calls answered by KWOK during the phase.",
		OnBreach: "A controller started calling DescribeInstances per node or per requeue; the capacitytype pass and its coverage poll should batch.",
		Value:    func(r *perf.Result) float64 { return kwokCount(r, "DescribeInstances", false) }}
	DescribeCapacityReservationsCalls = perf.Metric{Name: "describe_capacity_reservations_calls", Kind: perf.KindResource, Unit: "calls", Upper: true,
		Measures: "DescribeCapacityReservations calls answered by KWOK during the phase.",
		OnBreach: "The reservation cache stopped holding for CAPACITY_RESERVATION_REFRESH_INTERVAL, or a lookup moved onto a per-node path.",
		Value:    func(r *perf.Result) float64 { return kwokCount(r, "DescribeCapacityReservations", false) }}
	KubePatchesPerMove = perf.Metric{Name: "kube_patches_per_move", Kind: perf.KindResource, Unit: "patches", Upper: true,
		Measures: "PATCH requests from the controller (rest_client_requests_total) per node moved. It counts every controller's patches in the phase, so it's an upper bound.",
		OnBreach: "A move writes the NodeClaim or Node more often, for example labels and annotations in separate patches, or relabels that flap.",
		Value: func(r *perf.Result) float64 {
			return perMove(r, float64(r.Counter("rest_client_requests_total", map[string]string{"method": "PATCH"})))
		}}
	MigrationCoverageP50 = perf.Metric{Name: "migration_coverage_p50_seconds", Kind: perf.KindDuration, Unit: "s", Upper: true,
		Measures: "Median time from a slot being usable by a node to the node being covered and labeled reserved (karpenter_capacity_reservation_migration_coverage_duration_seconds).",
		OnBreach: "Moves wait longer: the reservation refresh, the Modify rate limit, or the coverage poll got slower.",
		Value:    func(r *perf.Result) float64 { return r.Histogram(coverage, nil).P50 }}
	MigrationCoverageP99 = perf.Metric{Name: "migration_coverage_p99_seconds", Kind: perf.KindDuration, Unit: "s", Upper: true,
		Measures: "P99 of the same coverage latency, what the last nodes of a large fill see.",
		OnBreach: "The tail of a fill got longer, usually the rate limit or per-pass work at scale.",
		Value:    func(r *perf.Result) float64 { return r.Histogram(coverage, nil).P99 }}
	CapacityTypePassSeconds = perf.Metric{Name: "capacitytype_pass_p99_seconds", Kind: perf.KindDuration, Unit: "s", Upper: true,
		Measures: "P99 duration of one capacitytype reconcile pass (controller_runtime_reconcile_time_seconds), including its rate-limit waits and coverage poll.",
		OnBreach: "A pass does more work per node (pod listing, patches) or waits longer on the Modify rate limit.",
		Value: func(r *perf.Result) float64 {
			return r.Histogram("controller_runtime_reconcile_time_seconds", map[string]string{"controller": "capacityreservation.capacitytype"}).P99
		}}
	ReservationCapacityExceeded = perf.Metric{Name: "reservation_capacity_exceeded", Kind: perf.KindOutcome, Unit: "errors", Upper: true,
		Measures: "CreateFleet ReservationCapacityExceeded errors KWOK returned during the phase: launches Karpenter sent to a full reservation.",
		OnBreach: "Karpenter's reservation availability went stale and it launched into full reservations, then fell back.",
		Value: func(r *perf.Result) float64 {
			return float64(r.Counter("kwok_ec2_fleet_errors_total", map[string]string{"code": "ReservationCapacityExceeded"}))
		}}

	ReservedMetrics = []perf.Metric{ModifyCalls, ModifyCallsPerMove, ModifyDryRuns, ModifyMaxPerSecond, DescribeInstancesCalls,
		DescribeCapacityReservationsCalls, KubePatchesPerMove, MigrationCoverageP50, MigrationCoverageP99, CapacityTypePassSeconds, ReservationCapacityExceeded}
)

// Scenarios are core's scenarios plus the AWS-only ones.
var Scenarios = append(append([]perf.Scenario(nil), scenarios.All...), Reserved)

// Reserved needs the ReservedCapacity and ReservedCapacityMigration feature gates, and KWOK's synthetic reservations.
var Reserved = perf.Scenario{
	Name: "reserved",
	Summary: "N one-node pods on a NodePool that allows reserved and on-demand, with synthetic ODCRs (KWOK) for 40% of them across 3 zones, " +
		"then ODCRs for every remaining on-demand node: reserved launches, then in-place migration at fleet scale.",
	Vectors: map[perf.Vector]int{perf.VectorPods: 500},
	Phases: []perf.PhaseSpec{
		{Name: "scaleOut", Summary: "Pending pods onto reserved offerings first, then on-demand: reserved offering accounting, ReservationCapacityExceeded fallbacks, DescribeCapacityReservations cost."},
		{Name: "migrate", Summary: "New ODCRs for every on-demand node: the capacitytype controller moves them in place. Modify calls, rate limit, dry runs, DescribeInstances, Kube writes and coverage latency."},
	},
	Run: runReserved,
}

// reservedInstanceType is the one type the run's nodes use, so every on-demand node fits the reservations.
func reservedInstanceType() string {
	return lo.CoalesceOrEmpty(os.Getenv("PERF_RESERVED_INSTANCE_TYPE"), "m5.large")
}

//nolint:gocyclo
func runReserved(r *perf.Run) {
	GinkgoHelper()
	ctx := context.Background()
	c := r.Provider.Client
	requireFeatureGates(ctx, r)
	n := r.Size(perf.VectorPods)
	instanceType := reservedInstanceType()
	runTag := fmt.Sprintf("%s-%d", r.NodePool.Name, time.Now().Unix())

	nodeClass := r.NodeClass.(*v1.EC2NodeClass)
	nodeClass.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{Tags: map[string]string{reservedTag: runTag}}}
	coretest.ReplaceRequirements(r.NodePool,
		karpv1.NodeSelectorRequirementWithMinValues{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeReserved, karpv1.CapacityTypeOnDemand}},
		karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{instanceType}},
	)
	// Consolidation would replace on-demand nodes with reserved ones once slots appear; turn it off to measure migration.
	r.NodePool.Spec.Disruption.Budgets = []karpv1.Budget{{Nodes: "0"}}
	r.Create(r.NodeClass, r.NodePool)
	r.AwaitNodePoolsReady(5 * time.Minute)
	zones := nodeClassZones(ctx, c, nodeClass.Name)
	Expect(zones).ToNot(BeEmpty(), "the EC2NodeClass resolved no subnets")
	zones = lo.Subset(zones, 0, 3)

	// A pod per node: one CPU on a two-vCPU instance.
	own := coretest.WithNodeSelector(map[string]string{karpv1.NodePoolLabelKey: r.NodePool.Name})
	app := r.Deployment("app", n, "1", "1Gi", own)

	slots := n * 2 / 5
	launchReservations := spread(fmt.Sprintf("cr-%s-launch", runTag), instanceType, zones, slots, runTag)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: kwokec2.CapacityReservationsConfigMapName, Namespace: r.Provider.Controller.Namespace}}
	cm.Data = map[string]string{kwokec2.CapacityReservationsConfigMapKey: string(lo.Must(json.Marshal(launchReservations)))}
	r.Create(cm)
	awaitNodeClassReservations(ctx, c, nodeClass.Name, len(launchReservations))

	scaleOut := r.StartPhase("scaleOut")
	r.Create(app)
	if rep := scaleOut.AwaitScaleOut(n, 15*time.Minute); rep != nil {
		nodes := runNodes(ctx, c, r.NodePool.Name)
		reserved := lo.Filter(nodes, func(n corev1.Node, _ int) bool {
			return n.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved
		})
		By(fmt.Sprintf("scaleOut: %d nodes, %d reserved of %d slots, %v ReservationCapacityExceeded", len(nodes), len(reserved), slots, ReservationCapacityExceeded.Value(rep)))
		Expect(len(reserved)).To(BeNumerically("<=", slots), "more reserved nodes than slots")
		Expect(reserved).ToNot(BeEmpty(), "no reserved nodes: is FEATURE_GATES ReservedCapacity=true set and is KWOK serving the synthetic reservations?")
		byReservation := lo.CountValuesBy(reserved, func(n corev1.Node) string { return n.Labels[v1.LabelCapacityReservationID] })
		for _, cr := range launchReservations {
			Expect(byReservation[cr.ID]).To(BeNumerically("<=", cr.TotalInstanceCount), "nodes labeled into %s", cr.ID)
		}
	}

	// ODCRs for every remaining on-demand node, in its zone, so a full fill is exactly one move per node.
	nodes := runNodes(ctx, c, r.NodePool.Name)
	onDemand := lo.Filter(nodes, func(n corev1.Node, _ int) bool {
		return n.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeOnDemand
	})
	if len(onDemand) == 0 {
		By("migrate: no on-demand nodes left to move")
		return
	}
	byZone := lo.CountValuesBy(onDemand, func(n corev1.Node) string { return n.Labels[corev1.LabelTopologyZone] })
	migrateReservations := lo.Map(lo.Keys(byZone), func(zone string, i int) kwokec2.CapacityReservation {
		return kwokec2.CapacityReservation{ID: reservationID(fmt.Sprintf("%s-migrate", runTag), i), InstanceType: instanceType, AvailabilityZone: zone,
			TotalInstanceCount: int32(byZone[zone]), Tags: map[string]string{reservedTag: runTag}} //nolint:gosec // node counts are far below MaxInt32
	})
	initial := lo.SliceToMap(nodes, func(n corev1.Node) (string, string) { return n.Name, n.Labels[karpv1.CapacityTypeLabelKey] })
	watch := watchNodes(ctx, c, r.NodePool.Name, initial)

	migrate := r.StartPhase("migrate")
	start := time.Now()
	Expect(c.Get(ctx, client.ObjectKeyFromObject(cm), cm)).To(Succeed())
	cm.Data[kwokec2.CapacityReservationsConfigMapKey] = string(lo.Must(json.Marshal(append(launchReservations, migrateReservations...))))
	Expect(c.Update(ctx, cm)).To(Succeed())
	var first time.Duration
	Eventually(func(g Gomega) {
		left := 0
		for _, n := range runNodes(ctx, c, r.NodePool.Name) {
			if n.Labels[karpv1.CapacityTypeLabelKey] != karpv1.CapacityTypeReserved {
				left++
			}
		}
		if first == 0 && left < len(onDemand) {
			first = time.Since(start)
		}
		g.Expect(left).To(BeZero(), "nodes still on-demand")
	}).WithTimeout(time.Duration(float64(30*time.Minute) * lo.Ternary(r.Provider.TimeoutScale > 0, r.Provider.TimeoutScale, 1))).WithPolling(2 * time.Second).Should(Succeed())
	fill := time.Since(start)
	// Labels go first, so every node reads reserved before its Modify call. A move is done once the controller has seen
	// EC2 cover it and cleared the NodeClaim's migration target.
	Eventually(func(g Gomega) {
		nodeClaims := &karpv1.NodeClaimList{}
		g.Expect(c.List(ctx, nodeClaims, client.MatchingLabels{karpv1.NodePoolLabelKey: r.NodePool.Name})).To(Succeed())
		g.Expect(lo.CountBy(nodeClaims.Items, func(nc karpv1.NodeClaim) bool {
			_, ok := nc.Annotations[v1.AnnotationCapacityReservationMigrationTarget]
			return ok
		})).To(BeZero(), "moves not yet confirmed covered")
	}).WithTimeout(10 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
	covered := time.Since(start)
	flaps, replaced := watch()
	rep := migrate.AwaitScaleOut(n, 5*time.Minute)
	if rep == nil {
		return
	}
	modify, moves := ModifyCalls.Value(rep), float64(rep.Counter(migrated, nil))
	By(fmt.Sprintf("migrate: %d nodes moved, first label after %s, all labeled after %s, all covered after %s; %v Modify calls, %v dry runs, max %v per second, %v DescribeInstances; flaps %d, replaced %d",
		len(onDemand), first.Round(time.Second), fill.Round(time.Second), covered.Round(time.Second), modify, ModifyDryRuns.Value(rep), ModifyMaxPerSecond.Value(rep), DescribeInstancesCalls.Value(rep), flaps, replaced))
	Expect(flaps).To(BeZero(), "nodes went reserved -> on-demand during the fill")
	Expect(replaced).To(BeZero(), "nodes were replaced instead of moved")
	Expect(moves).To(BeNumerically(">=", float64(len(onDemand))), "completed moves")
	Expect(modify).To(Equal(moves), "Modify calls per completed move")
	Expect(ModifyMaxPerSecond.Value(rep)).To(BeNumerically("<=", modifyLimit()), "Modify calls in any one-second window")
	Expect(ModifyDryRuns.Value(rep)).To(BeNumerically("<=", math.Ceil(rep.Total.Minutes()/5)+1), "dry runs, at most one per 5 minutes")
}

// modifyLimit is the controller's per-second limit the run expects; PERF_MODIFY_PER_SECOND overrides the default 10.
func modifyLimit() float64 {
	if n, err := strconv.Atoi(os.Getenv("PERF_MODIFY_PER_SECOND")); err == nil {
		return float64(n)
	}
	return 10
}

// reservationID builds a synthetic ODCR ID the EC2NodeClass status accepts (^cr-[0-9a-z]+$) from a prefix and an index.
func reservationID(prefix string, i int) string {
	return "cr-" + strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') {
			return r
		}
		return -1
	}, strings.TrimPrefix(strings.ToLower(prefix), "cr-")) + strconv.Itoa(i)
}

// spread splits slots across zones into one reservation per zone.
func spread(prefix, instanceType string, zones []string, slots int, runTag string) []kwokec2.CapacityReservation {
	return lo.FilterMap(zones, func(zone string, i int) (kwokec2.CapacityReservation, bool) {
		count := slots / len(zones)
		if i < slots%len(zones) {
			count++
		}
		return kwokec2.CapacityReservation{ID: reservationID(prefix, i), InstanceType: instanceType, AvailabilityZone: zone,
			TotalInstanceCount: int32(count), Tags: map[string]string{reservedTag: runTag}}, count > 0 //nolint:gosec // slot counts are far below MaxInt32
	})
}

func nodeClassZones(ctx context.Context, c client.Client, name string) []string {
	GinkgoHelper()
	nc := &v1.EC2NodeClass{}
	Expect(c.Get(ctx, client.ObjectKey{Name: name}, nc)).To(Succeed())
	zones := lo.Uniq(lo.Map(nc.Status.Subnets, func(s v1.Subnet, _ int) string { return s.Zone }))
	sort.Strings(zones)
	return zones
}

func awaitNodeClassReservations(ctx context.Context, c client.Client, name string, n int) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		nc := &v1.EC2NodeClass{}
		g.Expect(c.Get(ctx, client.ObjectKey{Name: name}, nc)).To(Succeed())
		g.Expect(nc.Status.CapacityReservations).To(HaveLen(n), "reservations in the EC2NodeClass status")
	}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
}

func runNodes(ctx context.Context, c client.Client, nodePool string) []corev1.Node {
	GinkgoHelper()
	nodes := &corev1.NodeList{}
	Expect(c.List(ctx, nodes, client.MatchingLabels{karpv1.NodePoolLabelKey: nodePool})).To(Succeed())
	return lo.Filter(nodes.Items, func(n corev1.Node, _ int) bool { return n.DeletionTimestamp.IsZero() })
}

// watchNodes polls the run's nodes every second until the returned stop is called, which reports how many went
// reserved -> on-demand and how many of the initial nodes disappeared or were joined by new ones.
func watchNodes(ctx context.Context, c client.Client, nodePool string, initial map[string]string) func() (flaps, replaced int) {
	var mu sync.Mutex
	last := lo.Assign(initial)
	seen := map[string]bool{}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		for {
			nodes := &corev1.NodeList{}
			if err := c.List(ctx, nodes, client.MatchingLabels{karpv1.NodePoolLabelKey: nodePool}); err == nil {
				mu.Lock()
				for _, n := range nodes.Items {
					ct := n.Labels[karpv1.CapacityTypeLabelKey]
					if last[n.Name] == karpv1.CapacityTypeReserved && ct == karpv1.CapacityTypeOnDemand {
						seen["flap/"+n.Name] = true
					}
					if _, ok := initial[n.Name]; !ok || !n.DeletionTimestamp.IsZero() {
						seen["replaced/"+n.Name] = true
					}
					last[n.Name] = ct
				}
				for name := range initial {
					if !lo.ContainsBy(nodes.Items, func(n corev1.Node) bool { return n.Name == name }) {
						seen["replaced/"+name] = true
					}
				}
				mu.Unlock()
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
			}
		}
	}()
	return func() (int, int) {
		close(stop)
		<-done
		mu.Lock()
		defer mu.Unlock()
		keys := lo.Keys(seen)
		return lo.CountBy(keys, func(k string) bool { return strings.HasPrefix(k, "flap/") }),
			lo.CountBy(keys, func(k string) bool { return strings.HasPrefix(k, "replaced/") })
	}
}

// requireFeatureGates fails early, with the fix, when the controller doesn't run with the gates the scenario needs.
// ReservedCapacity is on by default in core; ReservedCapacityMigration is off by default in AWS_FEATURE_GATES.
func requireFeatureGates(ctx context.Context, r *perf.Run) {
	GinkgoHelper()
	deployments := &appsv1.DeploymentList{}
	Expect(r.Provider.Client.List(ctx, deployments, client.InNamespace(r.Provider.Controller.Namespace),
		client.MatchingLabelsSelector{Selector: r.Provider.Controller.Selector})).To(Succeed())
	Expect(deployments.Items).ToNot(BeEmpty(), "no Karpenter deployment in %s", r.Provider.Controller.Namespace)
	env := lo.FlatMap(deployments.Items[0].Spec.Template.Spec.Containers, func(c corev1.Container, _ int) []corev1.EnvVar { return c.Env })
	value := func(name string) string {
		e, _ := lo.Find(env, func(e corev1.EnvVar) bool { return e.Name == name })
		return e.Value
	}
	Expect(value("FEATURE_GATES")).ToNot(ContainSubstring("ReservedCapacity=false"), "the %s scenario needs FEATURE_GATES ReservedCapacity=true", r.Scenario.Name)
	Expect(value("AWS_FEATURE_GATES")).To(ContainSubstring("ReservedCapacityMigration=true"), "the %s scenario needs AWS_FEATURE_GATES ReservedCapacityMigration=true", r.Scenario.Name)
}
