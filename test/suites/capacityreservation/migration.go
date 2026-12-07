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

package capacityreservation

import (
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/aws"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/common"
)

var Env *aws.Environment
var NodeClass *v1.EC2NodeClass
var NodePool *karpv1.NodePool

const migrationTimeout = 8 * time.Minute

func RegisterTests() bool {
	return Describe("Capacity Reservation Migration", Label("needs:capacity-reservation"), func() {
		var selectorTag string
		var reservations []string
		// setMigration turns the ReservedCapacityMigration gate on or off, keeping every other AWS feature gate.
		setMigration := func(enabled bool) {
			GinkgoHelper()
			gates, _ := lo.Find(Env.ExpectSettings(), func(v corev1.EnvVar) bool { return v.Name == "AWS_FEATURE_GATES" })
			kept := lo.Reject(strings.Split(gates.Value, ","), func(g string, _ int) bool {
				return g == "" || strings.HasPrefix(g, "ReservedCapacityMigration=")
			})
			Env.ExpectSettingsOverridden(corev1.EnvVar{Name: "AWS_FEATURE_GATES", Value: strings.Join(append(kept, fmt.Sprintf("ReservedCapacityMigration=%t", enabled)), ",")})
		}
		BeforeEach(func() {
			setMigration(true)
			// Select reservations by a tag no reservation has yet, so nodes launch on-demand with preference none and a
			// reservation only becomes eligible once the test tags it.
			selectorTag = fmt.Sprintf("odcr-migration-%s", uuid.NewString()[:8])
			NodeClass.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{Tags: map[string]string{"karpenter-e2e-selector": selectorTag}}}
			NodePool.Spec.Template.Spec.Requirements = append(lo.Reject(NodePool.Spec.Template.Spec.Requirements, func(r karpv1.NodeSelectorRequirementWithMinValues, _ int) bool {
				return r.Key == karpv1.CapacityTypeLabelKey || r.Key == corev1.LabelOSStable
			}),
				karpv1.NodeSelectorRequirementWithMinValues{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeReserved}},
				karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
			)
			reservations = nil
		})
		AfterEach(func() {
			for _, id := range reservations {
				_, _ = Env.EC2API.CancelCapacityReservation(Env.Context, &ec2.CancelCapacityReservationInput{CapacityReservationId: lo.ToPtr(id)})
			}
		})
		createReservation := func() aws.CapacityReservation {
			GinkgoHelper()
			cr := Env.ExpectCapacityReservationCreated(1)
			reservations = append(reservations, cr.ID)
			return cr
		}
		selectReservation := func(id string) {
			GinkgoHelper()
			_, err := Env.EC2API.CreateTags(Env.Context, &ec2.CreateTagsInput{
				Resources: []string{id},
				Tags:      []ec2types.Tag{{Key: lo.ToPtr("karpenter-e2e-selector"), Value: lo.ToPtr(selectorTag)}},
			})
			Expect(err).ToNot(HaveOccurred())
		}
		eventuallySelected := func(id string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				nc := &v1.EC2NodeClass{}
				g.Expect(Env.Client.Get(Env.Context, client.ObjectKeyFromObject(NodeClass), nc)).To(Succeed())
				g.Expect(lo.Map(nc.Status.CapacityReservations, func(r v1.CapacityReservation, _ int) string { return r.ID })).To(ContainElement(id))
			}).WithTimeout(3 * time.Minute).Should(Succeed())
		}
		pinnedPod := func(instanceType, zone string, opts coretest.PodOptions) *corev1.Pod {
			opts.NodeRequirements = append(opts.NodeRequirements,
				corev1.NodeSelectorRequirement{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{instanceType}},
				corev1.NodeSelectorRequirement{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{zone}},
			)
			return coretest.Pod(opts)
		}
		// launchOnDemandIn provisions one on-demand node for a pod pinned to an instance type and zone.
		launchOnDemandIn := func(instanceType, zone string, requirements ...corev1.NodeSelectorRequirement) (*corev1.Node, *corev1.Pod) {
			GinkgoHelper()
			pod := pinnedPod(instanceType, zone, coretest.PodOptions{NodeRequirements: requirements})
			Env.ExpectCreated(NodePool, NodeClass, pod)
			Env.EventuallyExpectHealthy(pod)
			node := Env.ExpectCreatedNodeCount("==", 1)[0]
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
			instance := Env.GetInstance(node.Name)
			Expect(instance.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceNone))
			return node, pod
		}
		// launchOnDemand provisions one on-demand node for a pod pinned to the reservation's instance type and zone.
		launchOnDemand := func(cr aws.CapacityReservation, requirements ...corev1.NodeSelectorRequirement) (*corev1.Node, *corev1.Pod) {
			GinkgoHelper()
			return launchOnDemandIn(cr.InstanceType, cr.Zone, requirements...)
		}
		// stopIfReplaced ends an Eventually or Consistently as soon as the node or its NodeClaim is deleted or replaced.
		stopIfReplaced := func(node *corev1.Node, nodeClaim *karpv1.NodeClaim) *corev1.Node {
			n := &corev1.Node{}
			if err := Env.Client.Get(Env.Context, client.ObjectKeyFromObject(node), n); err != nil || n.UID != node.UID || n.DeletionTimestamp != nil {
				StopTrying(fmt.Sprintf("node %s was deleted or replaced", node.Name)).Now()
			}
			if nodeClaim != nil {
				nc := &karpv1.NodeClaim{}
				if err := Env.Client.Get(Env.Context, client.ObjectKeyFromObject(nodeClaim), nc); err != nil || nc.UID != nodeClaim.UID || nc.DeletionTimestamp != nil {
					StopTrying(fmt.Sprintf("nodeclaim %s was deleted or replaced", nodeClaim.Name)).Now()
				}
			}
			return n
		}
		eventuallyReservedIn := func(node *corev1.Node, id string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				n := stopIfReplaced(node, nil)
				g.Expect(n.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
				g.Expect(n.Labels).To(HaveKeyWithValue(v1.LabelCapacityReservationID, id))
			}).WithTimeout(migrationTimeout).WithPolling(10 * time.Second).Should(Succeed())
		}
		expectSameNodeAndPod := func(node *corev1.Node, pod *corev1.Pod) {
			GinkgoHelper()
			n := &corev1.Node{}
			Expect(Env.Client.Get(Env.Context, client.ObjectKeyFromObject(node), n)).To(Succeed())
			Expect(n.UID).To(Equal(node.UID))
			Expect(n.Status.NodeInfo.BootID).To(Equal(node.Status.NodeInfo.BootID))
			// The migration taint only lives around the Modify call.
			Expect(lo.ContainsBy(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == v1.TaintKeyCapacityReservationMigration })).To(BeFalse())
			p := &corev1.Pod{}
			Expect(Env.Client.Get(Env.Context, client.ObjectKeyFromObject(pod), p)).To(Succeed())
			Expect(p.UID).To(Equal(pod.UID))
			Expect(p.Spec.NodeName).To(Equal(node.Name))
			Env.ExpectNodeClaimCount("==", 1)
		}
		// consistentlyNotMoved checks the node stays on-demand, untargeted and in place.
		consistentlyNotMoved := func(node *corev1.Node, duration time.Duration) {
			GinkgoHelper()
			Consistently(func(g Gomega) {
				n := stopIfReplaced(node, nil)
				g.Expect(n.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
				instance := Env.GetInstance(node.Name)
				g.Expect(instance.CapacityReservationId).To(BeNil())
				g.Expect(instance.CapacityReservationSpecification.CapacityReservationTarget).To(BeNil())
			}).WithTimeout(duration).WithPolling(20 * time.Second).Should(Succeed())
		}
		// migrationMetric sums a capacity reservation migration metric over the series that match the labels.
		migrationMetric := func(name string, labels map[string]string) float64 {
			GinkgoHelper()
			return lo.SumBy(Env.ExpectPodMetrics(), func(m common.PrometheusMetric) float64 {
				if m.Name != "karpenter_capacity_reservation_migration_"+name {
					return 0
				}
				for k, v := range labels {
					if m.Labels[k] != v {
						return 0
					}
				}
				return m.Value
			})
		}

		It("should move a running on-demand node into a reservation without replacing it", func() {
			cr := createReservation()
			node, pod := launchOnDemand(cr)

			selectReservation(cr.ID)
			eventuallyReservedIn(node, cr.ID)
			expectSameNodeAndPod(node, pod)
			instance := Env.GetInstance(node.Name)
			Expect(lo.FromPtr(instance.CapacityReservationId)).To(Equal(cr.ID))
			// The same shape EC2 reports for a reserved launch, so older releases still see the node as reserved.
			Expect(instance.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceCapacityReservationsOnly))
			Expect(lo.FromPtr(instance.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)).To(Equal(cr.ID))
		})
		It("should move a node into a new reservation after its reservation is cancelled", func() {
			cr := createReservation()
			node, pod := launchOnDemand(cr)
			selectReservation(cr.ID)
			eventuallyReservedIn(node, cr.ID)

			next := Env.ExpectCapacityReservationCreatedIn(cr.InstanceType, cr.Zone, 1).ID
			reservations = append(reservations, next)
			selectReservation(next)
			_, err := Env.EC2API.CancelCapacityReservation(Env.Context, &ec2.CancelCapacityReservationInput{CapacityReservationId: lo.ToPtr(cr.ID)})
			Expect(err).ToNot(HaveOccurred())
			eventuallyReservedIn(node, next)
			expectSameNodeAndPod(node, pod)
			Expect(lo.FromPtr(Env.GetInstance(node.Name).CapacityReservationId)).To(Equal(next))
		})
		It("should not move a node whose pods require on-demand", func() {
			cr := createReservation()
			node, _ := launchOnDemand(cr, corev1.NodeSelectorRequirement{
				Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand},
			})
			selectReservation(cr.ID)
			eventuallySelected(cr.ID)
			consistentlyNotMoved(node, 3*time.Minute)
		})
		It("should not move an on-demand node while its only reservation is full", Label("slots-full"), func() {
			cr := createReservation()
			selectReservation(cr.ID)
			Env.ExpectCreated(NodeClass)
			eventuallySelected(cr.ID)

			// Two pods that can't share a node: the first fills the reservation, the second lands on-demand next to it.
			opts := coretest.PodOptions{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "slots-full"}},
				PodAntiRequirements: []corev1.PodAffinityTerm{{
					TopologyKey:   corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "slots-full"}},
				}},
			}
			reserved := pinnedPod(cr.InstanceType, cr.Zone, opts)
			Env.ExpectCreated(NodePool, reserved)
			Env.EventuallyExpectHealthy(reserved)
			reservedNode := Env.ExpectCreatedNodeCount("==", 1)[0]
			Expect(reservedNode.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
			Expect(reservedNode.Labels).To(HaveKeyWithValue(v1.LabelCapacityReservationID, cr.ID))

			onDemand := pinnedPod(cr.InstanceType, cr.Zone, opts)
			Env.ExpectCreated(onDemand)
			Env.EventuallyExpectHealthy(onDemand)
			Env.ExpectCreatedNodeCount("==", 2)
			Expect(Env.Client.Get(Env.Context, client.ObjectKeyFromObject(onDemand), onDemand)).To(Succeed())
			node := &corev1.Node{}
			Expect(Env.Client.Get(Env.Context, client.ObjectKey{Name: onDemand.Spec.NodeName}, node)).To(Succeed())
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))

			attempts := migrationMetric("attempts_total", nil)
			consistentlyNotMoved(node, 3*time.Minute)
			Expect(migrationMetric("attempts_total", nil)).To(Equal(attempts))
			Expect(migrationMetric("ineligible", map[string]string{"reason": "no_capacity"})).To(BeNumerically(">=", 1))
			Env.ExpectNodeClaimCount("==", 2)
		})
		DescribeTable("should not move an on-demand node when no selected reservation fits it", Label("no-fit"),
			func(setup func(cr aws.CapacityReservation) (instanceType, zone string, requirements []corev1.NodeSelectorRequirement), reason string) {
				cr := createReservation()
				instanceType, zone, requirements := setup(cr)
				node, _ := launchOnDemandIn(instanceType, zone, requirements...)
				selectReservation(cr.ID)
				eventuallySelected(cr.ID)
				attempts := migrationMetric("attempts_total", nil)
				consistentlyNotMoved(node, 3*time.Minute)
				Expect(migrationMetric("attempts_total", nil)).To(Equal(attempts))
				Expect(migrationMetric("ineligible", map[string]string{"reason": reason})).To(BeNumerically(">=", 1))
			},
			Entry("the reservation is in another zone", func(cr aws.CapacityReservation) (string, string, []corev1.NodeSelectorRequirement) {
				out, err := Env.EC2API.DescribeInstanceTypeOfferings(Env.Context, &ec2.DescribeInstanceTypeOfferingsInput{
					LocationType: ec2types.LocationTypeAvailabilityZone,
					Filters:      []ec2types.Filter{{Name: lo.ToPtr("instance-type"), Values: []string{cr.InstanceType}}},
				})
				Expect(err).ToNot(HaveOccurred())
				offered := lo.Map(out.InstanceTypeOfferings, func(o ec2types.InstanceTypeOffering, _ int) string { return lo.FromPtr(o.Location) })
				zones := lo.Uniq(lo.FilterMap(Env.DiscoveredSubnetInfo(), func(s aws.SubnetInfo, _ int) (string, bool) {
					return s.Zone, s.ZoneType == "availability-zone" && s.Zone != cr.Zone && lo.Contains(offered, s.Zone)
				}))
				Expect(zones).ToNot(BeEmpty(), fmt.Sprintf("no other zone offers %s", cr.InstanceType))
				return cr.InstanceType, zones[0], nil
			}, "no_compatible_cr"),
			Entry("the reservation is for another instance type", func(cr aws.CapacityReservation) (string, string, []corev1.NodeSelectorRequirement) {
				other := strings.Replace(cr.InstanceType, ".large", ".xlarge", 1)
				if strings.HasSuffix(cr.InstanceType, ".xlarge") {
					other = strings.Replace(cr.InstanceType, ".xlarge", ".large", 1)
				}
				return other, cr.Zone, nil
			}, "no_compatible_cr"),
			Entry("the NodePool doesn't allow reserved", func(cr aws.CapacityReservation) (string, string, []corev1.NodeSelectorRequirement) {
				NodePool.Spec.Template.Spec.Requirements = append(lo.Reject(NodePool.Spec.Template.Spec.Requirements, func(r karpv1.NodeSelectorRequirementWithMinValues, _ int) bool {
					return r.Key == karpv1.CapacityTypeLabelKey
				}), karpv1.NodeSelectorRequirementWithMinValues{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}})
				return cr.InstanceType, cr.Zone, nil
			}, "nodepool_incompatible"),
			Entry("a pod excludes the reservation", func(cr aws.CapacityReservation) (string, string, []corev1.NodeSelectorRequirement) {
				return cr.InstanceType, cr.Zone, []corev1.NodeSelectorRequirement{{Key: v1.LabelCapacityReservationID, Operator: corev1.NodeSelectorOpNotIn, Values: []string{cr.ID}}}
			}, "pod_incompatible"),
		)
		It("should move a node in place after the EC2NodeClass selects its reservation by ID", Label("nodeclass-edit"), func() {
			cr := createReservation()
			node, pod := launchOnDemand(cr)

			NodeClass.Spec.CapacityReservationSelectorTerms = append(NodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{ID: cr.ID})
			Env.ExpectUpdated(NodeClass)
			eventuallyReservedIn(node, cr.ID)
			expectSameNodeAndPod(node, pod)
			Expect(lo.FromPtr(Env.GetInstance(node.Name).CapacityReservationId)).To(Equal(cr.ID))
		})
	})
}

var _ = Describe("No capacity reservation selector terms", func() {
	It("should launch on-demand nodes with preference none when the EC2NodeClass selects no reservations", func() {
		NodeClass.Spec.CapacityReservationSelectorTerms = nil
		NodePool.Spec.Template.Spec.Requirements = append(lo.Reject(NodePool.Spec.Template.Spec.Requirements, func(r karpv1.NodeSelectorRequirementWithMinValues, _ int) bool {
			return r.Key == karpv1.CapacityTypeLabelKey || r.Key == corev1.LabelOSStable
		}),
			karpv1.NodeSelectorRequirementWithMinValues{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}},
			karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
		)
		pod := coretest.Pod()
		Env.ExpectCreated(NodePool, NodeClass, pod)
		Env.EventuallyExpectHealthy(pod)
		node := Env.ExpectCreatedNodeCount("==", 1)[0]
		instance := Env.GetInstance(node.Name)
		Expect(instance.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceNone))
		Expect(instance.CapacityReservationId).To(BeNil())
	})
})
