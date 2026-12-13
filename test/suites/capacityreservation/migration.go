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
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudtrail"
	cloudtrailtypes "github.com/aws/aws-sdk-go-v2/service/cloudtrail/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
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

//nolint:gocyclo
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
		nodeClaimFor := func(node *corev1.Node) *karpv1.NodeClaim {
			GinkgoHelper()
			ncs := &karpv1.NodeClaimList{}
			Expect(Env.Client.List(Env.Context, ncs)).To(Succeed())
			nc, ok := lo.Find(ncs.Items, func(nc karpv1.NodeClaim) bool { return nc.Status.ProviderID == node.Spec.ProviderID })
			Expect(ok).To(BeTrue(), fmt.Sprintf("no NodeClaim for node %s", node.Name))
			return &nc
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
			nodeClaim := nodeClaimFor(node)
			Eventually(func(g Gomega) {
				n := stopIfReplaced(node, nodeClaim)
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
		// consistentlyStaysReserved checks the node stays in place, covered by the reservation and labeled reserved.
		consistentlyStaysReserved := func(node *corev1.Node, id string, duration time.Duration) {
			GinkgoHelper()
			nodeClaim := nodeClaimFor(node)
			Consistently(func(g Gomega) {
				n := stopIfReplaced(node, nodeClaim)
				g.Expect(n.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
				g.Expect(n.Labels).To(HaveKeyWithValue(v1.LabelCapacityReservationID, id))
				g.Expect(lo.FromPtr(Env.GetInstance(node.Name).CapacityReservationId)).To(Equal(id))
			}).WithTimeout(duration).WithPolling(20 * time.Second).Should(Succeed())
		}
		// moveInPlace launches an on-demand node and moves it into a new reservation.
		moveInPlace := func() (*corev1.Node, *corev1.Pod, aws.CapacityReservation) {
			GinkgoHelper()
			cr := createReservation()
			node, pod := launchOnDemand(cr)
			selectReservation(cr.ID)
			eventuallyReservedIn(node, cr.ID)
			return node, pod, cr
		}
		controllerImage := func() string {
			GinkgoHelper()
			d := &appsv1.Deployment{}
			Expect(Env.Client.Get(Env.Context, types.NamespacedName{Namespace: "kube-system", Name: "karpenter"}, d)).To(Succeed())
			return d.Spec.Template.Spec.Containers[0].Image
		}
		setControllerImage := func(image string) {
			GinkgoHelper()
			Env.RequireInClusterController("changing the controller image")
			d := &appsv1.Deployment{}
			Expect(Env.Client.Get(Env.Context, types.NamespacedName{Namespace: "kube-system", Name: "karpenter"}, d)).To(Succeed())
			stored := d.DeepCopy()
			d.Spec.Template.Spec.Containers[0].Image = image
			By(fmt.Sprintf("setting the controller image to %s", image))
			Expect(Env.Client.Patch(Env.Context, d, client.StrategicMergeFrom(stored))).To(Succeed())
			Env.EventuallyExpectKarpenterRestarted()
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

		// watchLabels reads the node every second. Whenever it is labeled reserved in a reservation, EC2 must already have
		// reported the instance covered by that reservation, because labels only follow EC2; a DescribeInstances made right
		// after the read is the check. It returns a function that stops watching, checks that, and returns when the node was
		// first seen labeled reserved in id.
		watchLabels := func(node *corev1.Node, id string) func() time.Time {
			GinkgoHelper()
			instance := Env.GetInstance(node.Name)
			instanceID := lo.FromPtr(instance.InstanceId)
			var mu sync.Mutex
			var firstReserved, firstCovered time.Time
			var violations []string
			// Seed with the current coverage, so a reservation canceled right after this returns still counts as having covered it.
			covering := sets.New[string]()
			if cur := lo.FromPtr(instance.CapacityReservationId); cur != "" {
				covering.Insert(cur)
			}
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				for {
					n := &corev1.Node{}
					labelErr := Env.Client.Get(Env.Context, client.ObjectKeyFromObject(node), n)
					now := time.Now()
					out, ec2Err := Env.EC2API.DescribeInstances(Env.Context, &ec2.DescribeInstancesInput{InstanceIds: []string{instanceID}})
					coveredBy := ""
					if ec2Err == nil && len(out.Reservations) == 1 && len(out.Reservations[0].Instances) == 1 {
						coveredBy = lo.FromPtr(out.Reservations[0].Instances[0].CapacityReservationId)
					}
					mu.Lock()
					if coveredBy != "" {
						covering.Insert(coveredBy)
					}
					if coveredBy == id && firstCovered.IsZero() {
						firstCovered = now
					}
					labeled := n.Labels[v1.LabelCapacityReservationID]
					if labelErr == nil && ec2Err == nil && n.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved {
						if labeled == id && firstReserved.IsZero() {
							firstReserved = now
						}
						// A reservation that covered the node before may have just been canceled; demotion catches up.
						if !covering.Has(labeled) {
							violations = append(violations, fmt.Sprintf("%s labeled reserved in %q but EC2 covers it by %q and never reported %q", now.Format(time.RFC3339), labeled, coveredBy, labeled))
						}
					}
					mu.Unlock()
					select {
					case <-stop:
						return
					case <-time.After(time.Second):
					}
				}
			}()
			return func() time.Time {
				GinkgoHelper()
				close(stop)
				<-done
				mu.Lock()
				defer mu.Unlock()
				By(fmt.Sprintf("first covered at %s, first labeled reserved at %s", firstCovered.Format(time.RFC3339), firstReserved.Format(time.RFC3339)))
				Expect(violations).To(BeEmpty())
				Expect(firstReserved).ToNot(BeZero())
				Expect(firstCovered).ToNot(BeZero())
				Expect(firstCovered).ToNot(BeTemporally(">", firstReserved))
				return firstReserved
			}
		}
		// expectModifyLoggedBefore checks that CloudTrail logged a successful Modify for the instance at or before t.
		expectModifyLoggedBefore := func(node *corev1.Node, id string, since, t time.Time) {
			GinkgoHelper()
			instanceID := lo.FromPtr(Env.GetInstance(node.Name).InstanceId)
			trail := cloudtrail.NewFromConfig(lo.Must(config.LoadDefaultConfig(Env.Context)))
			// CloudTrail delivers events up to about 15 minutes late.
			Eventually(func(g Gomega) {
				out, err := trail.LookupEvents(Env.Context, &cloudtrail.LookupEventsInput{
					LookupAttributes: []cloudtrailtypes.LookupAttribute{{AttributeKey: cloudtrailtypes.LookupAttributeKeyEventName, AttributeValue: lo.ToPtr("ModifyInstanceCapacityReservationAttributes")}},
					StartTime:        lo.ToPtr(since.Add(-time.Minute)),
				})
				g.Expect(err).ToNot(HaveOccurred())
				calls := lo.Filter(out.Events, func(e cloudtrailtypes.Event, _ int) bool {
					ev := map[string]any{}
					if json.Unmarshal([]byte(lo.FromPtr(e.CloudTrailEvent)), &ev) != nil || ev["errorCode"] != nil {
						return false
					}
					raw := lo.FromPtr(e.CloudTrailEvent)
					return strings.Contains(raw, instanceID) && strings.Contains(raw, id)
				})
				g.Expect(calls).ToNot(BeEmpty(), "no successful Modify for %s into %s in CloudTrail yet", instanceID, id)
				first := lo.MinBy(calls, func(a, b cloudtrailtypes.Event) bool { return a.EventTime.Before(*b.EventTime) })
				By(fmt.Sprintf("CloudTrail logged the Modify at %s", first.EventTime.Format(time.RFC3339)))
				// CloudTrail event times are truncated to the second.
				g.Expect(first.EventTime.Truncate(time.Second)).ToNot(BeTemporally(">", t))
			}).WithTimeout(20 * time.Minute).WithPolling(30 * time.Second).Should(Succeed())
		}

		It("should move a running on-demand node into a reservation without replacing it", func() {
			start := time.Now()
			cr := createReservation()
			node, pod := launchOnDemand(cr)

			stopWatching := watchLabels(node, cr.ID)
			selectReservation(cr.ID)
			eventuallyReservedIn(node, cr.ID)
			firstReserved := stopWatching()
			expectSameNodeAndPod(node, pod)
			expectModifyLoggedBefore(node, cr.ID, start, firstReserved)
			instance := Env.GetInstance(node.Name)
			Expect(lo.FromPtr(instance.CapacityReservationId)).To(Equal(cr.ID))
			// The same shape EC2 reports for a reserved launch, so older releases still see the node as reserved.
			Expect(instance.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceCapacityReservationsOnly))
			Expect(lo.FromPtr(instance.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)).To(Equal(cr.ID))
		})
		It("should move a node into a new reservation after its reservation is canceled", func() {
			cr := createReservation()
			node, pod := launchOnDemand(cr)
			selectReservation(cr.ID)
			eventuallyReservedIn(node, cr.ID)

			next := Env.ExpectCapacityReservationCreatedIn(cr.InstanceType, cr.Zone, 1).ID
			reservations = append(reservations, next)
			selectReservation(next)
			stopWatching := watchLabels(node, next)
			_, err := Env.EC2API.CancelCapacityReservation(Env.Context, &ec2.CancelCapacityReservationInput{CapacityReservationId: lo.ToPtr(cr.ID)})
			Expect(err).ToNot(HaveOccurred())
			eventuallyReservedIn(node, next)
			stopWatching()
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
		// Labels follow EC2, so a node that EC2 covers is relabeled reserved even when a pod on it requires on-demand,
		// for example one that landed during a move. The pod keeps running and a Warning names it.
		It("should relabel a covered node reserved and name the pods that require on-demand", Label("pod-quirk"), func() {
			cr := createReservation()
			node, pod := launchOnDemand(cr, corev1.NodeSelectorRequirement{
				Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand},
			})
			nodeClaim := nodeClaimFor(node)
			selectReservation(cr.ID)
			eventuallySelected(cr.ID)
			consistentlyNotMoved(node, time.Minute)

			stopWatching := watchLabels(node, cr.ID)
			By("moving the instance outside Karpenter, as a move whose pod landed during the call would end up")
			_, err := Env.EC2API.ModifyInstanceCapacityReservationAttributes(Env.Context, &ec2.ModifyInstanceCapacityReservationAttributesInput{
				InstanceId: Env.GetInstance(node.Name).InstanceId,
				CapacityReservationSpecification: &ec2types.CapacityReservationSpecification{
					CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
					CapacityReservationTarget:     &ec2types.CapacityReservationTarget{CapacityReservationId: lo.ToPtr(cr.ID)},
				},
			})
			Expect(err).ToNot(HaveOccurred())
			eventuallyReservedIn(node, cr.ID)
			stopWatching()
			expectSameNodeAndPod(node, pod)
			Eventually(func(g Gomega) {
				events := &corev1.EventList{}
				g.Expect(Env.Client.List(Env.Context, events)).To(Succeed())
				g.Expect(lo.Filter(events.Items, func(e corev1.Event, _ int) bool {
					return e.InvolvedObject.Kind == "NodeClaim" && e.InvolvedObject.Name == nodeClaim.Name && e.Type == corev1.EventTypeWarning &&
						e.Reason == "CapacityReservationMigrationPodsRejectReserved" && strings.Contains(e.Message, pod.Namespace+"/"+pod.Name)
				})).ToNot(BeEmpty())
			}).WithTimeout(time.Minute).Should(Succeed())
			consistentlyStaysReserved(node, cr.ID, 2*time.Minute)
			expectSameNodeAndPod(node, pod)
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
				ineligible := lo.SliceToMap(lo.Filter(Env.ExpectPodMetrics(), func(m common.PrometheusMetric, _ int) bool {
					return m.Name == "karpenter_capacity_reservation_migration_ineligible"
				}), func(m common.PrometheusMetric) (string, float64) { return m.Labels["reason"], m.Value })
				Expect(ineligible).To(HaveKeyWithValue(reason, BeNumerically(">=", 1)))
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
		// Consolidation sees the reservation as a cheaper offering as soon as the EC2NodeClass lists it, so it can race the
		// move and replace the node instead.
		It("should move a node in place rather than replace it when consolidation is on", Label("prefer-migration"), func() {
			NodePool.Spec.Disruption.ConsolidationPolicy = karpv1.ConsolidationPolicyWhenEmptyOrUnderutilized
			NodePool.Spec.Disruption.ConsolidateAfter = karpv1.MustParseNillableDuration("0s")
			cr := createReservation()
			node, pod := launchOnDemand(cr)
			nodeClaim := nodeClaimFor(node)

			selectReservation(cr.ID)
			eventuallyReservedIn(node, cr.ID)
			expectSameNodeAndPod(node, pod)
			Expect(Env.ExpectNodeClaimCount("==", 1)[0].UID).To(Equal(nodeClaim.UID))
		})
		It("should move a node in place once the migration gate turns on", Label("gate-on"), func() {
			setMigration(false)
			cr := createReservation()
			node, pod := launchOnDemand(cr)
			selectReservation(cr.ID)
			eventuallySelected(cr.ID)
			consistentlyNotMoved(node, 2*time.Minute)

			setMigration(true)
			eventuallyReservedIn(node, cr.ID)
			expectSameNodeAndPod(node, pod)
		})
		Context("No reverse move", Label("no-reverse"), func() {
			It("should keep a moved node reserved and in place after the migration gate turns off", func() {
				node, pod, cr := moveInPlace()
				setMigration(false)
				consistentlyStaysReserved(node, cr.ID, 5*time.Minute)
				expectSameNodeAndPod(node, pod)
			})
			It("should keep a moved node reserved and in place after a downgrade to a release without migration", Label("downgrade"), func() {
				downgrade := lo.CoalesceOrEmpty(os.Getenv("DOWNGRADE_CONTROLLER_IMAGE"), "public.ecr.aws/karpenter/controller:1.15.3")
				node, pod, cr := moveInPlace()
				image := controllerImage()
				DeferCleanup(func() {
					if controllerImage() != image {
						setControllerImage(image)
					}
				})
				setControllerImage(downgrade)
				consistentlyStaysReserved(node, cr.ID, 5*time.Minute)
				expectSameNodeAndPod(node, pod)
				setControllerImage(image)
			})
		})
		It("should leave nodes alone when no NodePool allows reserved and the EC2NodeClass selects no reservations", Label("no-noise"), func() {
			NodeClass.Spec.CapacityReservationSelectorTerms = nil
			NodePool.Spec.Template.Spec.Requirements = append(lo.Reject(NodePool.Spec.Template.Spec.Requirements, func(r karpv1.NodeSelectorRequirementWithMinValues, _ int) bool {
				return r.Key == karpv1.CapacityTypeLabelKey
			}), karpv1.NodeSelectorRequirementWithMinValues{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}})
			// A free open reservation the nodes would match if they launched with preference open.
			cr := createReservation()
			_, err := Env.EC2API.ModifyCapacityReservation(Env.Context, &ec2.ModifyCapacityReservationInput{
				CapacityReservationId: lo.ToPtr(cr.ID),
				InstanceMatchCriteria: ec2types.InstanceMatchCriteriaOpen,
			})
			Expect(err).ToNot(HaveOccurred())

			start := time.Now().Add(-time.Second)
			attempts := migrationMetric("attempts_total", nil)
			opts := coretest.PodOptions{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "no-noise"}},
				PodAntiRequirements: []corev1.PodAffinityTerm{{
					TopologyKey:   corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "no-noise"}},
				}},
			}
			pods := lo.Times(3, func(int) *corev1.Pod { return pinnedPod(cr.InstanceType, cr.Zone, opts) })
			Env.ExpectCreated(NodeClass, NodePool)
			for _, pod := range pods {
				Env.ExpectCreated(pod)
			}
			Env.EventuallyExpectHealthy(pods...)
			nodes := Env.ExpectCreatedNodeCount("==", 3)

			Consistently(func(g Gomega) {
				for _, node := range nodes {
					stopIfReplaced(node, nil)
					instance := Env.GetInstance(node.Name)
					g.Expect(instance.CapacityReservationId).To(BeNil())
					g.Expect(instance.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceNone))
					g.Expect(instance.CapacityReservationSpecification.CapacityReservationTarget).To(BeNil())
				}
			}).WithTimeout(10 * time.Minute).WithPolling(30 * time.Second).Should(Succeed())
			Expect(migrationMetric("attempts_total", nil)).To(Equal(attempts))
			Expect(migrationMetric("ineligible", nil)).To(BeZero())
			events := &corev1.EventList{}
			Expect(Env.Client.List(Env.Context, events)).To(Succeed())
			Expect(lo.Filter(events.Items, func(e corev1.Event, _ int) bool {
				return strings.HasPrefix(e.Reason, "CapacityReservationMigration") && e.CreationTimestamp.After(start)
			})).To(BeEmpty())
		})
		// Changes the controller's IAM policy, so run it on its own and last.
		It("should tell the customer, move nothing and never relabel when the controller can't modify instances", Label("missing-iam"), func() {
			const action = "ec2:ModifyInstanceCapacityReservationAttributes"
			const message = "Missing permission ec2:ModifyInstanceCapacityReservationAttributes, pausing in-place capacity reservation migration for 10m0s"
			policyARN := os.Getenv("CONTROLLER_POLICY_ARN")
			if policyARN == "" {
				id, err := Env.STSAPI.GetCallerIdentity(Env.Context, &sts.GetCallerIdentityInput{})
				Expect(err).ToNot(HaveOccurred())
				policyARN = fmt.Sprintf("arn:aws:iam::%s:policy/KarpenterControllerNodeLifecyclePolicy-%s", lo.FromPtr(id.Account), Env.ClusterName)
			}
			policy, err := Env.IAMAPI.GetPolicy(Env.Context, &iam.GetPolicyInput{PolicyArn: lo.ToPtr(policyARN)})
			if err != nil {
				Skip(fmt.Sprintf("controller policy %s not found: %s", policyARN, err))
			}
			original := lo.FromPtr(policy.Policy.DefaultVersionId)
			version, err := Env.IAMAPI.GetPolicyVersion(Env.Context, &iam.GetPolicyVersionInput{PolicyArn: lo.ToPtr(policyARN), VersionId: lo.ToPtr(original)})
			Expect(err).ToNot(HaveOccurred())
			raw, err := url.QueryUnescape(lo.FromPtr(version.PolicyVersion.Document))
			Expect(err).ToNot(HaveOccurred())
			doc := map[string]any{}
			Expect(json.Unmarshal([]byte(raw), &doc)).To(Succeed())
			statements, _ := doc["Statement"].([]any)
			doc["Statement"] = lo.FilterMap(statements, func(st any, _ int) (any, bool) {
				m := st.(map[string]any)
				switch actions := m["Action"].(type) {
				case string:
					return m, actions != action
				case []any:
					m["Action"] = lo.Reject(actions, func(a any, _ int) bool { return a == action })
					return m, len(m["Action"].([]any)) > 0
				}
				return m, true
			})
			Expect(json.Marshal(doc)).ToNot(ContainSubstring(action))
			withoutModify := string(lo.Must(json.Marshal(doc)))
			created, err := Env.IAMAPI.CreatePolicyVersion(Env.Context, &iam.CreatePolicyVersionInput{
				PolicyArn: lo.ToPtr(policyARN), PolicyDocument: lo.ToPtr(withoutModify), SetAsDefault: true,
			})
			Expect(err).ToNot(HaveOccurred())
			removed := time.Now()
			testVersion := lo.FromPtr(created.PolicyVersion.VersionId)
			By(fmt.Sprintf("removed %s from %s with version %s, default was %s", action, policyARN, testVersion, original))
			restored := false
			restore := func() {
				GinkgoHelper()
				_, err := Env.IAMAPI.SetDefaultPolicyVersion(Env.Context, &iam.SetDefaultPolicyVersionInput{PolicyArn: lo.ToPtr(policyARN), VersionId: lo.ToPtr(original)})
				Expect(err).ToNot(HaveOccurred())
				_, err = Env.IAMAPI.DeletePolicyVersion(Env.Context, &iam.DeletePolicyVersionInput{PolicyArn: lo.ToPtr(policyARN), VersionId: lo.ToPtr(testVersion)})
				Expect(err).ToNot(HaveOccurred())
				p, err := Env.IAMAPI.GetPolicy(Env.Context, &iam.GetPolicyInput{PolicyArn: lo.ToPtr(policyARN)})
				Expect(err).ToNot(HaveOccurred())
				Expect(lo.FromPtr(p.Policy.DefaultVersionId)).To(Equal(original))
				_, err = Env.IAMAPI.GetPolicyVersion(Env.Context, &iam.GetPolicyVersionInput{PolicyArn: lo.ToPtr(policyARN), VersionId: lo.ToPtr(testVersion)})
				Expect(err).To(HaveOccurred())
				By(fmt.Sprintf("restored %s to version %s and deleted %s", policyARN, original, testVersion))
				restored = true
			}
			DeferCleanup(func() {
				if !restored {
					restore()
				}
			})

			cr := createReservation()
			node, _ := launchOnDemand(cr)
			nodeClaim := nodeClaimFor(node)
			// IAM took about 150 s to deny the action in earlier runs, and 220 s in one.
			time.Sleep(time.Until(removed.Add(300 * time.Second)))
			// Without the permission the node must never be labeled reserved.
			var mu sync.Mutex
			seen := sets.New[string]()
			stop := make(chan struct{})
			watched := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(watched)
				for {
					n := &corev1.Node{}
					if err := Env.Client.Get(Env.Context, client.ObjectKeyFromObject(node), n); err == nil {
						mu.Lock()
						seen.Insert(n.Labels[karpv1.CapacityTypeLabelKey])
						mu.Unlock()
					}
					select {
					case <-stop:
						return
					case <-time.After(time.Second):
					}
				}
			}()
			stopWatching := func() {
				GinkgoHelper()
				close(stop)
				<-watched
				mu.Lock()
				defer mu.Unlock()
				By(fmt.Sprintf("capacity-type labels seen while the permission was missing: %v", sets.List(seen)))
				Expect(sets.List(seen)).To(Equal([]string{karpv1.CapacityTypeOnDemand}))
			}
			selectReservation(cr.ID)
			Eventually(func(g Gomega) {
				events := &corev1.EventList{}
				g.Expect(Env.Client.List(Env.Context, events)).To(Succeed())
				warned := lo.FilterMap(events.Items, func(e corev1.Event, _ int) (string, bool) {
					return e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name, e.Type == corev1.EventTypeWarning &&
						e.Reason == "CapacityReservationMigrationUnauthorized" && e.Message == message
				})
				g.Expect(warned).To(ContainElements("EC2NodeClass/"+NodeClass.Name, "NodeClaim/"+nodeClaim.Name))
			}).WithTimeout(migrationTimeout).WithPolling(10 * time.Second).Should(Succeed())
			warned := time.Now()
			consistentlyNotMoved(node, 3*time.Minute)
			stopWatching()

			// Migration resumes once the permission is back and the 10-minute pause ends.
			restore()
			time.Sleep(time.Until(warned.Add(10 * time.Minute)))
			eventuallyReservedIn(node, cr.ID)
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
