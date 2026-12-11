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
	"context"
	"errors"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/capacityreservation/capacitytype"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

const coverageMetric = "karpenter_capacity_reservation_migration_coverage_duration_seconds"

// labelRecorder records the capacity-type label of every NodeClaim and Node the controller patches.
type labelRecorder struct {
	client.Client
	mu     sync.Mutex
	labels []string
	after  func(client.Object)
}

func (r *labelRecorder) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := r.Client.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	switch obj.(type) {
	case *karpv1.NodeClaim, *corev1.Node:
		r.mu.Lock()
		r.labels = append(r.labels, obj.GetLabels()[karpv1.CapacityTypeLabelKey])
		r.mu.Unlock()
	}
	if r.after != nil {
		r.after(obj)
	}
	return nil
}

// conflictOnce returns a Conflict for the first NodeClaim patch that labels it reserved, like another writer updating
// the NodeClaim between the controller's annotate and relabel patches.
type conflictOnce struct {
	*labelRecorder
	done bool
}

func (c *conflictOnce) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*karpv1.NodeClaim); ok && !c.done && obj.GetLabels()[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved {
		c.done = true
		return apierrors.NewConflict(schema.GroupResource{Resource: "nodeclaims"}, obj.GetName(), errors.New("the object has been modified"))
	}
	return c.labelRecorder.Patch(ctx, obj, patch, opts...)
}

func histogram() (uint64, float64) {
	if m, ok := FindMetricWithLabelValues(coverageMetric, map[string]string{}); ok {
		return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
	}
	return 0, 0
}

var _ = Describe("Unified reservation state", func() {
	reservedOnly := func() {
		nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeReserved}}}
		ExpectApplied(ctx, env.Client, nodePool)
	}

	Context("Same-pass relabel", func() {
		It("should relabel a node reserved in the pass that moved it when EC2 covers it within the poll", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, _ := makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			result, err := controller.Reconcile(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Minute))
			Expect(modifyCalls()).To(Equal(1))
			expectReserved(nc, node, "cr-1")
			expectUntainted(node)
			Expect(ExpectExists(ctx, env.Client, nc).Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrationTarget))
			Expect(recorder.Calls(capacitytype.EventReasonCompleted)).To(Equal(1))
			ExpectMetricCounterValue(capacitytype.MigrationCompletedTotal, 1, map[string]string{"case": "on_demand"})
		})
		It("should requeue in a few seconds when EC2 hasn't covered the node by the poll", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, id := makeNode()
			result, err := controller.Reconcile(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("<", 10*time.Second))
			expectOnDemand(nc, node)
			expectUntainted(node)
			cover(id)
			result, err = controller.Reconcile(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Minute))
			expectReserved(nc, node, "cr-1")
		})
	})

	Context("Orphans", func() {
		It("should re-target an orphaned reserved node in one pass, reserved to reserved, without drifting a reserved-only NodePool", func() {
			cr1, cr2 := reservation("cr-1", 0), reservation("cr-2", 1)
			reservedOnly()
			nc, node, id := makeNode(targeted("cr-1", true), labeledReserved("cr-1"))
			setReservations([]ec2types.CapacityReservation{cr1}, cr1)
			ExpectSingletonReconciled(ctx, controller)
			expectReserved(nc, node, "cr-1")

			// cr-1 is canceled and cr-2 is selected.
			uncover(id)
			setReservations([]ec2types.CapacityReservation{cr2}, cr2)
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			rec := &labelRecorder{Client: env.Client}
			ExpectSingletonReconciled(ctx, newController(rec))
			Expect(modifyCalls()).To(Equal(1))
			expectReserved(nc, node, "cr-2")
			expectUntainted(node)
			Expect(rec.labels).ToNot(BeEmpty())
			Expect(rec.labels).ToNot(ContainElement(karpv1.CapacityTypeOnDemand))

			nc = ExpectExists(ctx, env.Client, nc)
			reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodePool.Spec.Template.Spec.Requirements...)
			Expect(scheduling.NewLabelRequirements(nc.Labels).Compatible(reqs)).To(Succeed())
			reason, err := cloudProvider.IsDrifted(ctx, nc)
			Expect(err).ToNot(HaveOccurred())
			Expect(reason).To(BeEmpty())
			ExpectMetricCounterValue(capacitytype.MigrationCompletedTotal, 1, map[string]string{"case": "orphaned"})
		})
		It("should demote an orphaned reserved node in the same pass when its re-target isn't covered yet, then relabel it", func() {
			cr2 := reservation("cr-2", 1)
			nc, node, id := makeNode(targeted("cr-1", false), labeledReserved("cr-1"))
			setReservations([]ec2types.CapacityReservation{cr2}, cr2)
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(1))
			expectOnDemand(nc, node)
			Expect(ExpectExists(ctx, env.Client, nc).Annotations).To(HaveKeyWithValue(v1.AnnotationCapacityReservationMigrationTarget, "cr-2"))
			cover(id)
			ExpectSingletonReconciled(ctx, controller)
			expectReserved(nc, node, "cr-2")
		})
		It("should demote an orphaned reserved node in the same pass when no reservation fits", func() {
			full := reservation("cr-2", 0)
			nc, node, _ := makeNode(targeted("cr-1", false), labeledReserved("cr-1"))
			setReservations([]ec2types.CapacityReservation{full}, full)
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(0))
			expectOnDemand(nc, node)
		})
	})

	Context("Failed and queued moves", func() {
		It("BB1 should not leave a node labeled reserved while its move is queued behind a full reservation", func() {
			cr := reservation("cr-1", 1)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, _ := makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(1))
			// EC2 accepted the target but another launch took the slot, so the instance stays uncovered (queued).
			for range 31 {
				awsEnv.Clock.Step(time.Minute)
				ExpectSingletonReconciled(ctx, controller)
			}
			Expect(recorder.Calls(capacitytype.EventReasonStalled)).To(BeNumerically(">=", 1))
			expectOnDemand(nc, node)
		})
		It("BB3-10 should retry the relabel after a NodeClaim conflict instead of flipping back and backing off", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, _ := makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			rec := &conflictOnce{labelRecorder: &labelRecorder{Client: env.Client}}
			ExpectSingletonReconciled(ctx, newController(rec))
			Expect(rec.done).To(BeTrue())
			Expect(modifyCalls()).To(Equal(1))
			expectReserved(nc, node, "cr-1")
			// The first patch is the annotation, while still on-demand; nothing may flip back after the relabel.
			first := lo.IndexOf(rec.labels, karpv1.CapacityTypeReserved)
			Expect(first).To(BeNumerically(">=", 0))
			Expect(rec.labels[first:]).ToNot(ContainElement(karpv1.CapacityTypeOnDemand))
		})
		It("should keep the node on-demand while EC2 decides an ambiguous Modify failure, then retry after the grace", func() {
			cr := reservation("cr-1", 1)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, _ := makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(&smithy.GenericAPIError{Code: "InternalError"}, fake.MaxCalls(1))
			rec := &labelRecorder{Client: env.Client}
			ctrl := newController(rec)
			ExpectSingletonReconciled(ctx, ctrl)
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.FailedCalls()).To(Equal(1))
			expectOnDemand(nc, node)
			Expect(ExpectExists(ctx, env.Client, nc).Annotations).To(HaveKeyWithValue(v1.AnnotationCapacityReservationMigrationTarget, "cr-1"))
			expectUntainted(node)
			// The call never landed, so once the grace passes the move is retried.
			awsEnv.Clock.Step(6 * time.Minute)
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			ExpectSingletonReconciled(ctx, ctrl)
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.SuccessfulCalls()).To(Equal(1))
			expectReserved(nc, node, "cr-1")
			first := lo.IndexOf(rec.labels, karpv1.CapacityTypeReserved)
			Expect(rec.labels[:first]).ToNot(ContainElement(karpv1.CapacityTypeReserved))
		})
		It("should clear the move and change no label when Modify fails with a client error", func() {
			cr := reservation("cr-1", 1)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, _ := makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(&smithy.GenericAPIError{Code: "InvalidParameterCombination", Fault: smithy.FaultClient}, fake.MaxCalls(1))
			spy := &modifySpy{Provider: awsEnv.InstanceProvider}
			rec := &labelRecorder{Client: env.Client}
			ExpectSingletonReconciled(ctx, capacitytype.NewController(awsEnv.Clock, rec, cloudProvider, spy, awsEnv.CapacityReservationProvider, recorder))
			Expect(spy.labeledDuringCall).To(Equal([]bool{false}))
			Expect(rec.labels).ToNot(ContainElement(karpv1.CapacityTypeReserved))
			expectOnDemand(nc, node)
			Expect(ExpectExists(ctx, env.Client, nc).Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrationTarget))
		})
	})

	Context("Migration gate off", func() {
		It("should clean up a leftover annotation, still hold the slot, and relabel once EC2 covers the node", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			// A move left mid-flight by a gate flip or rollback.
			nc, node, id := makeNode(targeted("cr-1", false), nodeOpts{nodeClaim: func(nc *karpv1.NodeClaim) {
				nc.Annotations = map[string]string{
					v1.AnnotationCapacityReservationMigrationTarget:      "cr-1",
					v1.AnnotationCapacityReservationMigrationRequestedAt: awsEnv.Clock.Now().UTC().Format(time.RFC3339),
				}
			}})
			_, err := awsEnv.CapacityReservationProvider.List(ctx, v1.CapacityReservationSelectorTerm{ID: "cr-1"})
			Expect(err).ToNot(HaveOccurred())

			off := withMigration(false)
			Expect(capacitytype.MigrationEnabled(off)).To(BeFalse())
			ExpectSingletonReconciled(off, controller)
			Expect(modifyCalls()).To(Equal(0))
			expectUntainted(node)
			nc = ExpectExists(ctx, env.Client, nc)
			Expect(nc.Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrationTarget))
			Expect(nc.Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrationRequestedAt))
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount("cr-1")).To(Equal(1))
			expectOnDemand(nc, node)

			cover(id)
			ExpectSingletonReconciled(off, controller)
			expectReserved(nc, node, "cr-1")
			Expect(modifyCalls()).To(Equal(0))
		})
		It("should not move on-demand nodes", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, _ := makeNode()
			ExpectSingletonReconciled(withMigration(false), controller)
			Expect(modifyCalls()).To(Equal(0))
			expectOnDemand(nc, node)
		})
	})

	Context("Per-node errors", func() {
		It("BB5 should keep its 1m cadence when one Node can't be patched", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			_, bad, _ := makeNode()
			makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			res, err := newController(patchForbidden{Client: env.Client, names: []string{bad.Name}}).Reconcile(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(time.Minute))
			// Both move; only the relabel of the bad Node fails, after EC2 covers it, and a later pass retries it.
			Expect(modifyCalls()).To(Equal(2))
			Expect(ExpectExists(ctx, env.Client, bad).Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
		})
		It("should migrate and demote other nodes when some NodeClaims and Nodes can't be patched", func() {
			cr := reservation("cr-1", 3)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			badClaim, _, _ := makeNode()
			_, badNode, _ := makeNode()
			goodNC, goodNode, _ := makeNode()
			// Two reserved nodes whose reservation is gone, one of which can't be demoted.
			stuck, _, _ := makeNode(targeted("cr-dead", false), labeledReserved("cr-dead"))
			orphanNC, orphanNode, _ := makeNode(targeted("cr-dead", false), labeledReserved("cr-dead"))
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			c := newController(patchForbidden{Client: env.Client, names: []string{badClaim.Name, badNode.Name, stuck.Name}})
			res, err := c.Reconcile(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(time.Minute))
			expectReserved(goodNC, goodNode, "cr-1")
			expectReserved(orphanNC, orphanNode, "cr-1")
			Expect(ExpectExists(ctx, env.Client, badClaim).Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
			// The objects that couldn't be patched are backed off rather than re-annotated every pass.
			awsEnv.Clock.Step(time.Minute)
			before := modifyCalls()
			res, err = c.Reconcile(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(time.Minute))
			Expect(modifyCalls() - before).To(Equal(0))
			Expect(ExpectExists(ctx, env.Client, badClaim).Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrationTarget))
		})
	})

	Context("UnauthorizedOperation", func() {
		It("should back off each denied node for 10 minutes and tell the customer on the EC2NodeClass", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, _ := makeNode()
			nc2, node2, _ := makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Fault: smithy.FaultClient}, fake.MaxCalls(0))
			ExpectSingletonReconciled(ctx, controller)
			// Each denied node backs off on its own; fewer than 3 denials in a pass don't pause everything.
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.FailedCalls()).To(Equal(2))
			var kinds []string
			recorder.ForEachEvent(func(evt events.Event) {
				if evt.Reason == capacitytype.EventReasonUnauthorized {
					Expect(evt.Type).To(Equal(corev1.EventTypeWarning))
					Expect(evt.Message).To(Equal("Missing permission ec2:ModifyInstanceCapacityReservationAttributes, pausing in-place capacity reservation migration for 10m0s"))
					switch evt.InvolvedObject.(type) {
					case *v1.EC2NodeClass:
						kinds = append(kinds, "EC2NodeClass")
					case *karpv1.NodeClaim:
						kinds = append(kinds, "NodeClaim")
					}
				}
			})
			Expect(kinds).To(ContainElement("EC2NodeClass"))
			Expect(lo.Count(kinds, "NodeClaim")).To(Equal(2))
			ExpectMetricCounterValue(capacitytype.MigrationAttemptsTotal, 2, map[string]string{"result": "unauthorized", "case": "on_demand"})
			Expect(ExpectExists(ctx, env.Client, nc).Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrationTarget))

			for range 9 {
				awsEnv.Clock.Step(time.Minute)
				ExpectSingletonReconciled(ctx, controller)
			}
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.FailedCalls()).To(Equal(2))
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.SuccessfulCalls()).To(Equal(0))
			expectOnDemand(nc, node)
			expectOnDemand(nc2, node2)
			expectUntainted(node)
			expectUntainted(node2)

			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Reset()
			awsEnv.Clock.Step(2 * time.Minute)
			ExpectSingletonReconciled(ctx, controller)
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.SuccessfulCalls()).To(Equal(2))
		})
		It("should dry-run Modify before changing any label, and change none when the dry run is unauthorized", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc, node, _ := makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Fault: smithy.FaultClient}, fake.MaxCalls(0))
			rec := &labelRecorder{Client: env.Client}
			ctrl := newController(rec)
			ExpectSingletonReconciled(ctx, ctrl)
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.FailedCalls()).To(Equal(1))
			Expect(modifyCalls()).To(Equal(0))
			Expect(rec.labels).ToNot(ContainElement(karpv1.CapacityTypeReserved))
			expectOnDemand(nc, node)
			Expect(ExpectExists(ctx, env.Client, nc).Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrationTarget))
			Expect(recorder.Calls(capacitytype.EventReasonUnauthorized)).To(Equal(2))
			ExpectMetricCounterValue(capacitytype.MigrationPermissionChecksTotal, 1, map[string]string{"result": "unauthorized"})

			// Paused: no dry run either, until the 10 minutes are up.
			for range 9 {
				awsEnv.Clock.Step(time.Minute)
				ExpectSingletonReconciled(ctx, ctrl)
			}
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.Calls()).To(Equal(1))
			Expect(rec.labels).ToNot(ContainElement(karpv1.CapacityTypeReserved))

			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.Error.Reset()
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			awsEnv.Clock.Step(2 * time.Minute)
			ExpectSingletonReconciled(ctx, ctrl)
			Expect(modifyCalls()).To(Equal(1))
			expectReserved(nc, node, "cr-1")
		})
		It("should dry-run once per 5 minutes while authorized", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			makeNode()
			makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(2))
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.Calls()).To(Equal(1))
			dryRun := awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.CalledWithInput.At(0)
			Expect(lo.FromPtr(dryRun.DryRun)).To(BeTrue())
			Expect(lo.FromPtr(dryRun.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)).To(Equal("cr-1"))

			awsEnv.Clock.Step(time.Minute)
			makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(3))
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.Calls()).To(Equal(1))

			awsEnv.Clock.Step(5 * time.Minute)
			makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(4))
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.Calls()).To(Equal(2))
		})
		It("BB3-3 should keep moving other nodes when IAM denies only one instance", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			nc1, node1, id1 := makeNode()
			nc2, node2, _ := makeNode()
			nc3, node3, _ := makeNode()
			// Deny the instance the controller tries first, so the dry run itself is the one that fails.
			awsEnv.EC2API.ModifyUnauthorizedInstances.Store(id1, true)
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			callsFor := func(id string) int {
				n := 0
				for _, b := range []*fake.MockedFunction[ec2.ModifyInstanceCapacityReservationAttributesInput, ec2.ModifyInstanceCapacityReservationAttributesOutput]{
					&awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior, &awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior} {
					b.CalledWithInput.ForEach(func(in *ec2.ModifyInstanceCapacityReservationAttributesInput) {
						if lo.FromPtr(in.InstanceId) == id {
							n++
						}
					})
				}
				return n
			}
			ExpectSingletonReconciled(ctx, controller)
			expectOnDemand(nc1, node1)
			expectReserved(nc2, node2, "cr-1")
			expectReserved(nc3, node3, "cr-1")
			Expect(ExpectExists(ctx, env.Client, nc1).Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrationTarget))
			Expect(callsFor(id1)).To(Equal(1))
			// Only the denied instance backs off; it's retried after the 10 minutes.
			awsEnv.Clock.Step(5 * time.Minute)
			ExpectSingletonReconciled(ctx, controller)
			Expect(callsFor(id1)).To(Equal(1))
			awsEnv.Clock.Step(6 * time.Minute)
			awsEnv.EC2API.ModifyUnauthorizedInstances.Delete(id1)
			ExpectSingletonReconciled(ctx, controller)
			expectReserved(nc1, node1, "cr-1")
		})
		It("BB3-3 should pause every move once 3 instances in one pass are unauthorized", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			var ids []string
			for range 4 {
				_, _, id := makeNode()
				ids = append(ids, id)
				awsEnv.EC2API.ModifyUnauthorizedInstances.Store(id, true)
			}
			rec := &labelRecorder{Client: env.Client}
			ExpectSingletonReconciled(ctx, newController(rec))
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.CalledWithInput.Len()).To(Equal(3))
			Expect(modifyCalls()).To(Equal(0))
			Expect(rec.labels).ToNot(ContainElement(karpv1.CapacityTypeReserved))
		})
		It("should demote a reserved node whose re-target is denied", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Fault: smithy.FaultClient}, fake.MaxCalls(0))
			ExpectSingletonReconciled(ctx, controller)
			nc, node, _ := makeNode(targeted("cr-dead", false), labeledReserved("cr-dead"))
			awsEnv.Clock.Step(time.Minute)
			ExpectSingletonReconciled(ctx, controller)
			expectOnDemand(nc, node)
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.FailedCalls()).To(Equal(2))
		})
	})

	Context("Latency metric", func() {
		It("BB3 should not record a coverage latency for a move Karpenter didn't make", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			before, _ := histogram()
			nc, node, id := makeNode(targeted("cr-1", false))
			cover(id)
			awsEnv.Clock.Step(45 * time.Minute)
			ExpectSingletonReconciled(ctx, controller)
			expectReserved(nc, node, "cr-1")
			Expect(modifyCalls()).To(Equal(0))
			after, _ := histogram()
			Expect(after).To(Equal(before))
			ExpectMetricCounterValue(capacitytype.MigrationCompletedTotal, 1, map[string]string{"case": "adopted"})
		})
		It("BB4 should measure latency from the slot becoming usable, not from the Modify call", func() {
			cr := reservation("cr-1", 12)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			for range 12 {
				makeNode()
			}
			n0, sum0 := histogram()
			// The slot is usable at t=0 for all 12 nodes. At 1 call per second they're moved at t=0..11 in one pass and all
			// covered at the poll after the last call, so each observes 11s + poll from the slot becoming usable.
			lctx := options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{ReservedCapacityMigration: lo.ToPtr(true)},
				CapacityReservationMigrationMaxModifyPerSecond: lo.ToPtr(1),
			}))
			ExpectSingletonReconciled(lctx, controller)
			n, sum := histogram()
			poll := capacitytype.CoveragePollDelay.Seconds()
			// Measured from each Modify call instead, the sum would be 66s lower.
			expected := 12 * (11 + poll)
			GinkgoWriter.Printf("observations %d, sum %vs, expected %vs\n", n-n0, sum-sum0, expected)
			Expect(n - n0).To(Equal(uint64(12)))
			Expect(sum - sum0).To(BeNumerically("~", expected, 1.0))
		})
	})

	Context("Eligibility", func() {
		It("should skip an empty node already marked consolidatable", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			_, emptyNode, _ := makeNode(nodeOpts{nodeClaim: func(nc *karpv1.NodeClaim) { nc.StatusConditions().SetTrue(karpv1.ConditionTypeConsolidatable) }})
			_, busyNode, _ := makeNode(nodeOpts{nodeClaim: func(nc *karpv1.NodeClaim) { nc.StatusConditions().SetTrue(karpv1.ConditionTypeConsolidatable) }})
			ExpectApplied(ctx, env.Client, coretest.Pod(coretest.PodOptions{NodeName: busyNode.Name}))
			spy := &modifySpy{Provider: awsEnv.InstanceProvider}
			ExpectSingletonReconciled(ctx, capacitytype.NewController(awsEnv.Clock, env.Client, cloudProvider, spy, awsEnv.CapacityReservationProvider, recorder))
			Expect(modifyCalls()).To(Equal(1))
			ExpectMetricGaugeValue(capacitytype.MigrationIneligible, 1, map[string]string{"reason": "empty"})
			_ = emptyNode
		})
		It("should report standalone NodeClaims as ineligible", func() {
			cr := reservation("cr-1", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			makeNode(nodeOpts{nodeClaim: func(nc *karpv1.NodeClaim) { delete(nc.Labels, karpv1.NodePoolLabelKey) }})
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(0))
			ExpectMetricGaugeValue(capacitytype.MigrationIneligible, 1, map[string]string{"reason": "standalone"})
		})
	})
})
