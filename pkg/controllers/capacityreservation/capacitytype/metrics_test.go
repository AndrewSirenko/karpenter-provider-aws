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
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"

	"github.com/aws/karpenter-provider-aws/pkg/controllers/capacityreservation/capacitytype"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Metrics", func() {
	Context("Gauges", func() {
		It("should publish every ineligible reason each pass and drop only stale pending series", func() {
			cr := reservation("cr-gauge", 2)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			_, _, id := makeNode()
			ExpectSingletonReconciled(ctx, controller)
			ExpectMetricGaugeValue(capacitytype.MigrationPending, 1, map[string]string{"capacity_reservation_id": "cr-gauge"})
			for _, reason := range []string{"preference_open", "pod_incompatible", "nodepool_incompatible", "no_capacity", "no_compatible_cr", "standalone", "empty"} {
				_, ok := FindMetricWithLabelValues("karpenter_capacity_reservation_migration_ineligible", map[string]string{"reason": reason})
				Expect(ok).To(BeTrue(), reason)
			}

			cover(id)
			ExpectSingletonReconciled(ctx, controller)
			_, ok := FindMetricWithLabelValues("karpenter_capacity_reservation_migration_pending", map[string]string{"capacity_reservation_id": "cr-gauge"})
			Expect(ok).To(BeFalse())
		})
	})
	Context("Permission checks", func() {
		It("should count one authorized dry run for a pass of moves", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			makeNode()
			makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(2))
			ExpectMetricCounterValue(capacitytype.MigrationPermissionChecksTotal, 1, map[string]string{"result": "authorized"})
		})
	})

	Context("Paused and waiting", func() {
		It("should report the pause and the idle slots while the controller role can't call Modify", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			// Three denied instances in one pass pause every move.
			makeNode()
			makeNode()
			makeNode()
			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Fault: smithy.FaultClient}, fake.MaxCalls(0))
			ExpectSingletonReconciled(ctx, controller)
			ExpectMetricGaugeValue(capacitytype.MigrationPaused, 1, map[string]string{"reason": "unauthorized"})
			// The third denial paused the pass; the first two were still being tried.
			ExpectMetricGaugeValue(capacitytype.MigrationWaiting, 1, map[string]string{"reason": "paused_unauthorized"})
			awsEnv.Clock.Step(time.Minute)
			ExpectSingletonReconciled(ctx, controller)
			ExpectMetricGaugeValue(capacitytype.MigrationWaiting, 3, map[string]string{"reason": "paused_unauthorized"})
			Expect(modifyCalls()).To(Equal(0))

			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesDryRunBehavior.Error.Reset()
			awsEnv.Clock.Step(10 * time.Minute)
			ExpectSingletonReconciled(ctx, controller)
			ExpectMetricGaugeValue(capacitytype.MigrationPaused, 0, map[string]string{"reason": "unauthorized"})
			ExpectMetricGaugeValue(capacitytype.MigrationWaiting, 0, map[string]string{"reason": "paused_unauthorized"})
		})
		It("should report the pause and the idle slots when the Modify rate limit is 0", func() {
			cr := reservation("cr-1", 5)
			setReservations([]ec2types.CapacityReservation{cr}, cr)
			makeNode()
			makeNode()
			off := options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{ReservedCapacityMigration: lo.ToPtr(true)},
				CapacityReservationMigrationMaxModifyPerSecond: lo.ToPtr(0),
			}))
			ExpectSingletonReconciled(off, controller)
			ExpectMetricGaugeValue(capacitytype.MigrationPaused, 1, map[string]string{"reason": "disabled"})
			ExpectMetricGaugeValue(capacitytype.MigrationWaiting, 2, map[string]string{"reason": "paused_disabled"})
		})
	})

	Context("Flaps", func() {
		It("should count a node relabeled reserved soon after it was relabeled on-demand", func() {
			cr1, cr2 := reservation("cr-1", 1), reservation("cr-2", 1)
			setReservations([]ec2types.CapacityReservation{cr1}, cr1)
			nc, node, id := makeNode()
			ExpectSingletonReconciled(ctx, controller)
			cover(id)
			ExpectSingletonReconciled(ctx, controller)
			_, flapped := FindMetricWithLabelValues("karpenter_capacity_reservation_migration_flaps_total", map[string]string{})
			Expect(flapped).To(BeFalse())

			// cr-1 is canceled while the only other selected reservation is full, so the node is demoted; then a slot frees.
			uncover(id)
			full := reservation("cr-2", 0)
			setReservations([]ec2types.CapacityReservation{full}, full)
			ExpectSingletonReconciled(ctx, controller)
			expectOnDemand(nc, node)
			awsEnv.Clock.Step(time.Minute)
			setReservations([]ec2types.CapacityReservation{cr2}, cr2)
			awsEnv.EC2API.ModifyInstanceCapacityReservationCoverage.Store(true)
			ExpectSingletonReconciled(ctx, controller)
			ExpectMetricCounterValue(capacitytype.MigrationFlapsTotal, 1, map[string]string{})
		})
	})
})
