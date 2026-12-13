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

package capacitytype_test

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/capacityreservation/capacitytype"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

// Fixed seeds always run. CAPACITYTYPE_FUZZ_SEEDS=N adds N random seeds, and CAPACITYTYPE_FUZZ_STEPS sets the steps per seed.
var fuzzSeeds = func() []int64 {
	seeds := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	if n, err := strconv.Atoi(os.Getenv("CAPACITYTYPE_FUZZ_SEEDS")); err == nil {
		r := rand.New(rand.NewSource(time.Now().UnixNano())) //nolint:gosec // seeds for a test fuzzer, not secrets
		for range n {
			seeds = append(seeds, r.Int63())
		}
	}
	return seeds
}()

func fuzzSteps() int {
	if n, err := strconv.Atoi(os.Getenv("CAPACITYTYPE_FUZZ_STEPS")); err == nil && n > 0 {
		return n
	}
	return 60
}

type fuzzReservation struct {
	total   int
	endTime *time.Time
}

// fuzzWorld is EC2 and the cluster as the controller sees them, mutated by random steps.
type fuzzWorld struct {
	r        *rand.Rand
	seed     int64
	step     int
	log      []string
	ctrl     *capacitytype.Controller
	crs      map[string]*fuzzReservation // active reservations
	nextCR   int
	nodes    map[string]string // instance ID -> NodeClaim name
	pinned   sets.Set[string]  // Node names running a pod that requires on-demand
	modifies int
}

func (w *fuzzWorld) logf(format string, args ...any) {
	w.log = append(w.log, fmt.Sprintf("step %d: ", w.step)+fmt.Sprintf(format, args...))
}

func (w *fuzzWorld) why() string {
	return fmt.Sprintf("seed %d, step %d (rerun with this seed)\n%s", w.seed, w.step, strings.Join(lo.Slice(w.log, max(0, len(w.log)-25), len(w.log)), "\n"))
}

func (w *fuzzWorld) instances() []ec2types.Instance {
	var out []ec2types.Instance
	awsEnv.EC2API.Instances.Range(func(_, v any) bool {
		out = append(out, v.(ec2types.Instance))
		return true
	})
	sort.Slice(out, func(i, j int) bool { return *out[i].InstanceId < *out[j].InstanceId })
	return out
}

func target(i ec2types.Instance) string {
	if i.CapacityReservationSpecification == nil || i.CapacityReservationSpecification.CapacityReservationTarget == nil {
		return ""
	}
	return lo.FromPtr(i.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)
}

func (w *fuzzWorld) covered(id string) int {
	return lo.CountBy(w.instances(), func(i ec2types.Instance) bool { return lo.FromPtr(i.CapacityReservationId) == id })
}

func (w *fuzzWorld) targeting(id string) int {
	return lo.CountBy(w.instances(), func(i ec2types.Instance) bool { return target(i) == id })
}

func (w *fuzzWorld) ids() []string {
	ids := lo.Keys(w.crs)
	sort.Strings(ids)
	return ids
}

// publish writes the reservations to EC2 and the EC2NodeClass status, like the nodeclass controller would.
func (w *fuzzWorld) publish() {
	GinkgoHelper()
	var crs []ec2types.CapacityReservation
	nodeClass = ExpectExists(ctx, env.Client, nodeClass)
	nodeClass.Spec.CapacityReservationSelectorTerms = nil
	nodeClass.Status.CapacityReservations = nil
	for _, id := range w.ids() {
		cr := reservation(id, int32(w.crs[id].total-w.covered(id)), func(cr *ec2types.CapacityReservation) { //nolint:gosec // small test counts
			cr.TotalInstanceCount = lo.ToPtr(int32(w.crs[id].total)) //nolint:gosec // small test counts
			cr.EndDate = w.crs[id].endTime
		})
		crs = append(crs, cr)
		status := statusFor(cr)
		if w.crs[id].endTime != nil {
			status.EndTime = lo.ToPtr(metav1.NewTime(*w.crs[id].endTime))
		}
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{ID: id})
		nodeClass.Status.CapacityReservations = append(nodeClass.Status.CapacityReservations, status)
	}
	awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{CapacityReservations: crs})
	ExpectApplied(ctx, env.Client, nodeClass)
}

// refresh drops the cached reservation reads, as their 1m TTL would.
func (w *fuzzWorld) refresh() {
	awsEnv.CapacityReservationCache.Flush()
}

func (w *fuzzWorld) createReservation() {
	GinkgoHelper()
	w.nextCR++
	id := fmt.Sprintf("cr-%d", w.nextCR)
	w.crs[id] = &fuzzReservation{total: 1 + w.r.Intn(4)}
	w.logf("create %s with %d slots", id, w.crs[id].total)
	w.publish()
	w.refresh()
}

// end cancels or expires a reservation: EC2 drops its coverage and it leaves the EC2NodeClass status.
func (w *fuzzWorld) end(id string) {
	GinkgoHelper()
	delete(w.crs, id)
	for _, i := range w.instances() {
		if lo.FromPtr(i.CapacityReservationId) == id {
			i.CapacityReservationId = nil
			awsEnv.EC2API.Instances.Store(*i.InstanceId, i)
		}
	}
	w.publish()
	w.refresh()
}

// landCoverage covers queued instances, oldest instance ID first, while their reservation has free slots.
func (w *fuzzWorld) landCoverage() {
	for _, i := range w.instances() {
		t := target(i)
		if i.CapacityReservationId != nil || w.crs[t] == nil || w.covered(t) >= w.crs[t].total {
			continue
		}
		i.CapacityReservationId = lo.ToPtr(t)
		awsEnv.EC2API.Instances.Store(*i.InstanceId, i)
		w.logf("EC2 covers %s in %s", *i.InstanceId, t)
	}
}

func (w *fuzzWorld) launch() {
	GinkgoHelper()
	free := lo.Filter(w.ids(), func(id string, _ int) bool { return w.targeting(id) < w.crs[id].total })
	if len(free) != 0 && w.r.Intn(2) == 0 {
		id := free[w.r.Intn(len(free))]
		nc, _, instanceID := makeNode(targeted(id, true), labeledReserved(id))
		w.nodes[instanceID] = nc.Name
		// The launch path debits the cached count, as CreateFleet does.
		awsEnv.CapacityReservationProvider.MarkLaunched(id)
		w.logf("launch reserved %s in %s", instanceID, id)
		return
	}
	nc, _, instanceID := makeNode()
	w.nodes[instanceID] = nc.Name
	w.logf("launch on-demand %s", instanceID)
}

func (w *fuzzWorld) nodeClaims() []*karpv1.NodeClaim {
	GinkgoHelper()
	ncs := &karpv1.NodeClaimList{}
	Expect(env.Client.List(ctx, ncs)).To(Succeed())
	sort.Slice(ncs.Items, func(i, j int) bool { return ncs.Items[i].Name < ncs.Items[j].Name })
	return lo.ToSlicePtr(ncs.Items)
}

func (w *fuzzWorld) deleteNode() {
	GinkgoHelper()
	ncs := w.nodeClaims()
	if len(ncs) == 0 {
		return
	}
	nc := ncs[w.r.Intn(len(ncs))]
	id := lo.Must(utils.ParseInstanceID(nc.Status.ProviderID))
	node, err := nodeForClaim(nc)
	Expect(err).ToNot(HaveOccurred())
	ExpectDeleted(ctx, env.Client, nc, node)
	awsEnv.EC2API.Instances.Delete(id)
	delete(w.nodes, id)
	w.pinned.Delete(node.Name)
	w.logf("delete NodeClaim %s (%s)", nc.Name, id)
}

func nodeForClaim(nc *karpv1.NodeClaim) (*corev1.Node, error) {
	nodes := &corev1.NodeList{}
	if err := env.Client.List(ctx, nodes); err != nil {
		return nil, err
	}
	node, ok := lo.Find(nodes.Items, func(n corev1.Node) bool { return n.Spec.ProviderID == nc.Status.ProviderID })
	if !ok {
		return nil, fmt.Errorf("no node for %s", nc.Name)
	}
	return &node, nil
}

func (w *fuzzWorld) pinOnDemand() {
	GinkgoHelper()
	nodes := &corev1.NodeList{}
	Expect(env.Client.List(ctx, nodes)).To(Succeed())
	onDemand := lo.Filter(nodes.Items, func(n corev1.Node, _ int) bool {
		return n.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeOnDemand && !w.pinned.Has(n.Name)
	})
	if len(onDemand) == 0 {
		return
	}
	node := onDemand[w.r.Intn(len(onDemand))]
	ExpectApplied(ctx, env.Client, coretest.Pod(coretest.PodOptions{NodeName: node.Name, NodeSelector: map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand}}))
	w.pinned.Insert(node.Name)
	w.logf("pod requiring on-demand lands on %s", node.Name)
}

func (w *fuzzWorld) restart() {
	// A new process: fresh controller memory and fresh provider caches. The ledger is rebuilt from annotations and EC2.
	w.ctrl = newController(env.Client)
	awsEnv.CapacityReservationProvider.ResetMigrations()
	awsEnv.CapacityReservationAvailabilityCache.Flush()
	awsEnv.CapacityReservationCache.Flush()
	awsEnv.InstanceCache.Flush()
	w.logf("controller restart")
}

// reconcile runs one pass, optionally with a failing or slow EC2, and checks every Modify it made.
//
//nolint:gocyclo
func (w *fuzzWorld) reconcile() {
	GinkgoHelper()
	before := lo.KeyBy(w.instances(), func(i ec2types.Instance) string { return *i.InstanceId })
	active := sets.New(w.ids()...)
	var injected string
	applied := false
	switch w.r.Intn(6) {
	case 0:
		injected, applied = "InternalError", w.r.Intn(2) == 0
		awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(&smithy.GenericAPIError{Code: "InternalError"}, fake.MaxCalls(1))
	case 1:
		injected, applied = "timeout", w.r.Intn(2) == 0
		awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(errors.New("context deadline exceeded"), fake.MaxCalls(1))
	}
	// EC2 usually covers a re-target within the coverage poll, but not always.
	cover := w.r.Intn(3) != 0
	coverFunc := func(_, id string) bool { return cover && w.crs[id] != nil && w.covered(id) < w.crs[id].total }
	awsEnv.EC2API.ModifyInstanceCapacityReservationCoverageFunc.Store(&coverFunc)
	failedBefore := awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.FailedCalls()
	ledger := func(nc *karpv1.NodeClaim) string {
		return nc.Annotations[v1.AnnotationCapacityReservationMigrationTarget] + "@" + nc.Annotations[v1.AnnotationCapacityReservationMigrationRequestedAt]
	}
	ledgerBefore := lo.SliceToMap(w.nodeClaims(), func(nc *karpv1.NodeClaim) (string, string) { return nc.Name, ledger(nc) })

	_, err := w.ctrl.Reconcile(ctx)
	Expect(err).ToNot(HaveOccurred(), w.why())
	awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Reset()
	awsEnv.EC2API.ModifyInstanceCapacityReservationCoverageFunc.Store(nil)

	failed := awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.FailedCalls() - failedBefore
	if injected != "" && failed != 0 && applied {
		// EC2 applied the call the client saw fail: find the NodeClaim annotated in this pass whose instance doesn't show it.
		for _, nc := range w.nodeClaims() {
			if ledgerBefore[nc.Name] == ledger(nc) {
				continue
			}
			t := nc.Annotations[v1.AnnotationCapacityReservationMigrationTarget]
			id := lo.Must(utils.ParseInstanceID(nc.Status.ProviderID))
			raw, ok := awsEnv.EC2API.Instances.Load(id)
			if t == "" || !ok || target(raw.(ec2types.Instance)) == t {
				continue
			}
			i := raw.(ec2types.Instance)
			i.CapacityReservationSpecification = &ec2types.CapacityReservationSpecificationResponse{
				CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
				CapacityReservationTarget:     &ec2types.CapacityReservationTargetResponse{CapacityReservationId: lo.ToPtr(t)},
			}
			awsEnv.EC2API.Instances.Store(id, i)
			w.logf("EC2 applied the failed Modify of %s to %s", id, t)
		}
	}
	for awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.CalledWithInput.Len() != 0 {
		input := awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.CalledWithInput.Pop()
		w.modifies++
		spec := input.CapacityReservationSpecification
		Expect(spec.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceCapacityReservationsOnly), w.why())
		Expect(spec.CapacityReservationTarget).ToNot(BeNil(), w.why())
		t := lo.FromPtr(spec.CapacityReservationTarget.CapacityReservationId)
		Expect(t).ToNot(BeEmpty(), w.why())
		Expect(active.Has(t)).To(BeTrue(), "Modify into %s, which isn't selected and active\n%s", t, w.why())
		Expect(before[*input.InstanceId].CapacityReservationId).To(BeNil(), "Modify of %s, which was already covered\n%s", *input.InstanceId, w.why())
		w.logf("Modify %s -> %s", *input.InstanceId, t)
	}
	w.logf("reconcile (inject %q, applied %t, cover %t)", injected, applied, cover)
	w.expectHonestLabels()
}

// expectHonestLabels checks that after a pass every NodeClaim and Node labeled reserved is covered by that reservation,
// and that no node running a pod that requires on-demand is labeled reserved.
func (w *fuzzWorld) expectHonestLabels() {
	GinkgoHelper()
	for _, nc := range w.nodeClaims() {
		id := lo.Must(utils.ParseInstanceID(nc.Status.ProviderID))
		raw, ok := awsEnv.EC2API.Instances.Load(id)
		Expect(ok).To(BeTrue(), w.why())
		covering := lo.FromPtr(raw.(ec2types.Instance).CapacityReservationId)
		node, err := nodeForClaim(nc)
		Expect(err).ToNot(HaveOccurred(), w.why())
		for kind, labels := range map[string]map[string]string{"NodeClaim": nc.Labels, "Node": node.Labels} {
			if labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved {
				Expect(labels[corecloudprovider.ReservationIDLabel]).To(Equal(covering), "%s %s labeled reserved but EC2 covers it with %q\n%s", kind, nc.Name, covering, w.why())
			}
		}
		Expect(node.Labels[karpv1.CapacityTypeLabelKey]).To(Equal(nc.Labels[karpv1.CapacityTypeLabelKey]), "Node and NodeClaim %s disagree\n%s", nc.Name, w.why())
		if w.pinned.Has(node.Name) && node.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved {
			// Labels follow EC2, so a pod that requires on-demand and landed during a move can end up on a reserved node;
			// the customer must then be told which pods.
			warned := false
			recorder.ForEachEvent(func(e events.Event) {
				if e.Reason == capacitytype.EventReasonPodsRejectReserved && e.InvolvedObject.(*karpv1.NodeClaim).Name == nc.Name {
					warned = true
				}
			})
			Expect(warned).To(BeTrue(), "node %s runs a pod requiring on-demand, is labeled reserved, and no warning names the pod\n%s", node.Name, w.why())
		}
	}
}

// expectInvariants holds after every step.
func (w *fuzzWorld) expectInvariants() {
	GinkgoHelper()
	// Nothing is ever deleted or replaced by this controller.
	ncs := w.nodeClaims()
	Expect(lo.Map(ncs, func(nc *karpv1.NodeClaim, _ int) string { return nc.Name })).To(ConsistOf(lo.Values(w.nodes)), w.why())
	for _, nc := range ncs {
		Expect(nc.DeletionTimestamp.IsZero()).To(BeTrue(), w.why())
	}
	nodes := &corev1.NodeList{}
	Expect(env.Client.List(ctx, nodes)).To(Succeed())
	Expect(nodes.Items).To(HaveLen(len(w.nodes)), w.why())
	for _, node := range nodes.Items {
		Expect(node.DeletionTimestamp.IsZero()).To(BeTrue(), w.why())
		Expect(node.Spec.Taints).ToNot(ContainElement(HaveField("Key", migrationTaintKey)), "node %s has a migration taint\n%s", node.Name, w.why())
	}
	Expect(awsEnv.EC2API.TerminateInstancesBehavior.Calls()).To(Equal(0), w.why())
	Expect(awsEnv.EC2API.CreateFleetBehavior.Calls()).To(Equal(0), w.why())
	// No reservation is ever promised to more instances than it has slots: covered plus queued.
	for _, id := range w.ids() {
		Expect(w.targeting(id)).To(BeNumerically("<=", w.crs[id].total), "%s has %d slots but %d instances target it\n%s", id, w.crs[id].total, w.targeting(id), w.why())
	}
}

var _ = Describe("Fuzz", func() {
	for _, seed := range fuzzSeeds {
		It(fmt.Sprintf("should keep the invariants across random interleavings, seed %d", seed), func() {
			w := &fuzzWorld{r: rand.New(rand.NewSource(seed)), seed: seed, crs: map[string]*fuzzReservation{}, nodes: map[string]string{}, pinned: sets.New[string]()} //nolint:gosec // seeded test fuzzer
			w.ctrl = controller
			DeferCleanup(func() {
				if CurrentSpecReport().Failed() {
					GinkgoWriter.Printf("FUZZ FAILURE seed=%d step=%d\n", w.seed, w.step)
				}
			})
			for range 2 {
				w.createReservation()
			}
			for range 4 + w.r.Intn(5) {
				w.launch()
			}
			w.publish()
			for w.step = 1; w.step <= fuzzSteps(); w.step++ {
				switch n := w.r.Intn(100); {
				case n < 40:
					w.reconcile()
				case n < 50:
					w.landCoverage()
				case n < 58:
					d := []time.Duration{5 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 6 * time.Minute}[w.r.Intn(5)]
					awsEnv.Clock.Step(d)
					for _, id := range w.ids() {
						if e := w.crs[id].endTime; e != nil && !awsEnv.Clock.Now().Before(*e) {
							w.logf("%s expires", id)
							w.end(id)
						}
					}
					w.publish()
					w.refresh()
					w.logf("time +%s", d)
				case n < 63:
					w.createReservation()
				case n < 68:
					if ids := w.ids(); len(ids) != 0 {
						id := ids[w.r.Intn(len(ids))]
						w.logf("cancel %s", id)
						w.end(id)
					}
				case n < 71:
					if ids := w.ids(); len(ids) != 0 {
						id := ids[w.r.Intn(len(ids))]
						if w.crs[id].endTime == nil {
							w.crs[id].endTime = lo.ToPtr(awsEnv.Clock.Now().Add(time.Duration(10+w.r.Intn(80)) * time.Minute))
							w.logf("%s gets end date %s", id, w.crs[id].endTime)
							w.publish()
							w.refresh()
						}
					}
				case n < 78:
					w.pinOnDemand()
				case n < 84:
					w.deleteNode()
				case n < 91:
					w.launch()
				default:
					w.restart()
				}
				// EC2's own counts are always current; only Karpenter's cached reads go stale.
				w.publish()
				w.expectInvariants()
			}
			GinkgoWriter.Printf("seed %d: %d steps, %d Modify calls, %d NodeClaims left\n", seed, fuzzSteps(), w.modifies, len(w.nodes))
		})
	}
})
