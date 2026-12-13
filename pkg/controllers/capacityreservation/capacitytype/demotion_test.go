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
	"github.com/samber/lo"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Demotion", func() {
	expectDemoted := func(labels map[string]string) {
		GinkgoHelper()
		Expect(labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
		Expect(labels).ToNot(HaveKey(corecloudprovider.ReservationIDLabel))
		Expect(labels).ToNot(HaveKey(v1.LabelCapacityReservationType))
		Expect(labels).ToNot(HaveKey(v1.LabelCapacityReservationInterruptible))
	}
	DescribeTable("should demote nodeclaims and nodes from reserved to on-demand",
		func(migrationGate bool) {
			nc, node, id := makeNode(targeted("cr-foo", true), labeledReserved("cr-foo"))
			ExpectSingletonReconciled(withMigration(migrationGate), controller)

			// Since the backing instance is still under a capacity reservation, we shouldn't demote the nodeclaim or node
			for _, labels := range []map[string]string{ExpectExists(ctx, env.Client, nc).Labels, ExpectExists(ctx, env.Client, node).Labels} {
				Expect(labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
				Expect(labels).To(HaveKeyWithValue(corecloudprovider.ReservationIDLabel, "cr-foo"))
				Expect(labels).To(HaveKeyWithValue(v1.LabelCapacityReservationType, string(v1.CapacityReservationTypeDefault)))
			}

			// Now that the backing instance is no longer part of a capacity reservation, we should demote the resources by
			// updating the capacity type to on-demand and removing the reservation ID label.
			uncover(id)
			ExpectSingletonReconciled(withMigration(migrationGate), controller)
			expectDemoted(ExpectExists(ctx, env.Client, nc).Labels)
			expectDemoted(ExpectExists(ctx, env.Client, node).Labels)
		},
		Entry("migration gate on", true),
		Entry("migration gate off", false),
	)
	It("should demote nodes from reserved to on-demand even if their nodeclaim was demoted previously", func() {
		nc, node, id := makeNode(targeted("cr-foo", false), labeledReserved("cr-foo"))
		ExpectDeleted(ctx, env.Client, node)
		ExpectSingletonReconciled(ctx, controller)
		expectDemoted(ExpectExists(ctx, env.Client, nc).Labels)

		node = coretest.NodeClaimLinkedNode(nc)
		node.Labels = lo.Assign(node.Labels, map[string]string{
			karpv1.CapacityTypeLabelKey:          karpv1.CapacityTypeReserved,
			corecloudprovider.ReservationIDLabel: "cr-foo",
			v1.LabelCapacityReservationType:      string(v1.CapacityReservationTypeDefault),
		})
		ExpectApplied(ctx, env.Client, node)
		ExpectSingletonReconciled(ctx, controller)
		expectDemoted(ExpectExists(ctx, env.Client, node).Labels)
		Expect(ec2Instance(id).CapacityReservationId).To(BeNil())
	})
	It("should skip nodes that haven't registered", func() {
		nc, node, id := makeNode(targeted("cr-foo", true), labeledReserved("cr-foo"))
		node = ExpectExists(ctx, env.Client, node)
		delete(node.Labels, karpv1.NodeRegisteredLabelKey)
		ExpectApplied(ctx, env.Client, node)
		uncover(id)
		ExpectSingletonReconciled(ctx, controller)
		expectDemoted(ExpectExists(ctx, env.Client, nc).Labels)
		Expect(ExpectExists(ctx, env.Client, node).Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
	})
	It("should leave spot nodes alone", func() {
		nc, _, _ := makeNode(nodeOpts{
			instance: func(i *ec2types.Instance) {
				i.SpotInstanceRequestId = lo.ToPtr("sir-1")
				i.InstanceLifecycle = ec2types.InstanceLifecycleTypeSpot
			},
			nodeClaim: func(nc *karpv1.NodeClaim) { nc.Labels[karpv1.CapacityTypeLabelKey] = karpv1.CapacityTypeSpot },
		})
		ExpectSingletonReconciled(ctx, controller)
		Expect(ExpectExists(ctx, env.Client, nc).Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeSpot))
	})
})
