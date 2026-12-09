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
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/aws/karpenter-provider-aws/pkg/controllers/capacityreservation/capacitytype"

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
})
