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

package storage

import (
	"fmt"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/samber/lo"
	"github.com/samber/lo/mutable"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/apis/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func RegisterNodeOverlayTests() bool {
	return Describe("Node Overlay Volume Attachment Limits", func() {
		var storageClass *storagev1.StorageClass
		BeforeEach(func() {
			Env.RequireEBSCSIDriver()
			zones := lo.Keys(Env.DiscoveredSubnets())
			mutable.Shuffle(zones)
			storageClass = test.StorageClass(test.StorageClassOptions{
				ObjectMeta:        metav1.ObjectMeta{Name: "test-storage-class"},
				Provisioner:       awssdk.String(Env.EBSCSIDriver.Provisioner),
				VolumeBindingMode: lo.ToPtr(storagev1.VolumeBindingWaitForFirstConsumer),
			})
			storageClass.AllowedTopologies = []corev1.TopologySelectorTerm{{
				MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{
					Key:    Env.EBSCSIDriver.ZoneLabel,
					Values: []string{zones[0]},
				}},
			}}
			NodePool = withEBSStartupTaint(NodePool)
		})

		It("should launch one NodeClaim per limit volumes in one pass when an overlay lowers the EBS limit", func() {
			ExpectSetEBSDriverLimit(4)
			DeferCleanup(ExpectRemoveEBSDriverLimit)
			overlay := volumeLimitOverlay(NodePool.Name, 10, Env.EBSCSIDriver.Provisioner, 4)
			pods := dynamicVolumePods(storageClass, 12, nil)

			Env.ExpectCreated(NodeClass, NodePool, storageClass, overlay)
			Env.ExpectCreated(objects(pods)...)
			Env.EventuallyExpectHealthy(pods...)

			nodeClaims := Env.ExpectNodeClaimCount("==", 3)
			Expect(nodeClaimsCreatedBeforeFirstRegistration(nodeClaims)).To(Equal(3))
			expectVolumeLimitOverlayAnnotation(nodeClaims, true)
		})
		It("should plan with an overlay limit for a driver the cloud provider does not know", func() {
			driver := "fuse.csi.example.com"
			csiDriver := &storagev1.CSIDriver{
				ObjectMeta: metav1.ObjectMeta{Name: driver},
				Spec:       storagev1.CSIDriverSpec{AttachRequired: lo.ToPtr(false)},
			}
			Env.ExpectCreated(csiDriver)
			DeferCleanup(func() { Env.ExpectDeleted(csiDriver) })
			overlay := volumeLimitOverlay(NodePool.Name, 10, driver, 4)
			var objs []client.Object
			var pods []*corev1.Pod
			for range 8 {
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					VolumeName:       test.RandomName(),
					StorageClassName: lo.ToPtr(""),
				})
				pv := test.PersistentVolume(test.PersistentVolumeOptions{
					ObjectMeta: metav1.ObjectMeta{Name: pvc.Spec.VolumeName},
					Driver:     driver,
				})
				pod := test.Pod(test.PodOptions{
					PersistentVolumeClaims: []string{pvc.Name},
					ResourceRequirements:   smallRequests(),
				})
				objs = append(objs, pv, pvc, pod)
				pods = append(pods, pod)
			}

			Env.ExpectCreated(NodeClass, NodePool, overlay)
			Env.ExpectCreated(objs...)
			Eventually(func(g Gomega) {
				for _, pod := range pods {
					g.Expect(Env.Client.Get(Env.Context, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
					g.Expect(pod.Spec.NodeName).ToNot(BeEmpty())
				}
			}).Should(Succeed())

			nodeClaims := Env.ExpectNodeClaimCount("==", 2)
			Expect(nodeClaimsCreatedBeforeFirstRegistration(nodeClaims)).To(Equal(2))
			expectVolumeLimitOverlayAnnotation(nodeClaims, true)
		})
		It("should use the limit from the higher weight overlay", func() {
			ExpectSetEBSDriverLimit(3)
			DeferCleanup(ExpectRemoveEBSDriverLimit)
			high := volumeLimitOverlay(NodePool.Name, 20, Env.EBSCSIDriver.Provisioner, 3)
			low := volumeLimitOverlay(NodePool.Name, 10, Env.EBSCSIDriver.Provisioner, 6)
			pods := dynamicVolumePods(storageClass, 9, nil)

			Env.ExpectCreated(NodeClass, NodePool, storageClass, high, low)
			Env.ExpectCreated(objects(pods)...)
			Env.EventuallyExpectHealthy(pods...)

			nodeClaims := Env.ExpectNodeClaimCount("==", 3)
			Expect(nodeClaimsCreatedBeforeFirstRegistration(nodeClaims)).To(Equal(3))
		})
		It("should only apply an overlay to the NodePool it selects", func() {
			ExpectSetEBSDriverLimit(4)
			DeferCleanup(ExpectRemoveEBSDriverLimit)
			otherNodePool := withEBSStartupTaint(Env.DefaultNodePool(NodeClass))
			overlay := volumeLimitOverlay(NodePool.Name, 10, Env.EBSCSIDriver.Provisioner, 4)
			selectedPods := dynamicVolumePods(storageClass, 8, map[string]string{karpv1.NodePoolLabelKey: NodePool.Name})
			otherPods := dynamicVolumePods(storageClass, 2, map[string]string{karpv1.NodePoolLabelKey: otherNodePool.Name})

			Env.ExpectCreated(NodeClass, NodePool, otherNodePool, storageClass, overlay)
			Env.ExpectCreated(objects(append(selectedPods, otherPods...))...)
			Env.EventuallyExpectHealthy(append(selectedPods, otherPods...)...)

			nodeClaims := Env.ExpectNodeClaimCount("==", 3)
			selected := lo.Filter(nodeClaims, func(nc *karpv1.NodeClaim, _ int) bool {
				return nc.Labels[karpv1.NodePoolLabelKey] == NodePool.Name
			})
			other := lo.Filter(nodeClaims, func(nc *karpv1.NodeClaim, _ int) bool {
				return nc.Labels[karpv1.NodePoolLabelKey] == otherNodePool.Name
			})
			Expect(selected).To(HaveLen(2))
			Expect(nodeClaimsCreatedBeforeFirstRegistration(selected)).To(Equal(2))
			expectVolumeLimitOverlayAnnotation(selected, true)
			Expect(other).To(HaveLen(1))
			expectVolumeLimitOverlayAnnotation(other, false)
		})
		It("should ignore the overlay when the NodeOverlay feature gate is off", func() {
			featureGates, _ := lo.Find(Env.ExpectSettings(), func(v corev1.EnvVar) bool { return v.Name == "FEATURE_GATES" })
			Env.ExpectSettingsOverridden(corev1.EnvVar{Name: "FEATURE_GATES", Value: strings.ReplaceAll(featureGates.Value, "NodeOverlay=true", "NodeOverlay=false")})
			ExpectSetEBSDriverLimit(4)
			DeferCleanup(ExpectRemoveEBSDriverLimit)
			overlay := volumeLimitOverlay(NodePool.Name, 10, Env.EBSCSIDriver.Provisioner, 4)
			pods := dynamicVolumePods(storageClass, 8, nil)

			Env.ExpectCreated(NodeClass, NodePool, storageClass, overlay)
			Env.ExpectCreated(objects(pods)...)
			Env.EventuallyExpectHealthy(pods...)

			nodeClaims := Env.ExpectNodeClaimCount(">=", 2)
			Expect(nodeClaimsCreatedBeforeFirstRegistration(nodeClaims)).To(Equal(1))
			expectVolumeLimitOverlayAnnotation(nodeClaims, false)
		})
		It("should not consolidate nodes into one that exceeds the overlay limit", func() {
			ExpectSetEBSDriverLimit(4)
			DeferCleanup(ExpectRemoveEBSDriverLimit)
			NodePool.Spec.Disruption.ConsolidateAfter = karpv1.MustParseNillableDuration("0s")
			NodePool.Spec.Disruption.Budgets = []karpv1.Budget{{Nodes: "100%"}}
			NodePool = test.ReplaceRequirements(NodePool, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      v1.LabelInstanceCPU,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"2", "4"},
			})
			overlay := volumeLimitOverlay(NodePool.Name, 10, Env.EBSCSIDriver.Provisioner, 4)
			fillerLabels := map[string]string{"app": "filler"}
			fillers := lo.Times(2, func(_ int) *corev1.Pod {
				return test.Pod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{Labels: fillerLabels},
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2500m"),
					}},
					PodAntiRequirements: []corev1.PodAffinityTerm{{
						TopologyKey:   corev1.LabelHostname,
						LabelSelector: &metav1.LabelSelector{MatchLabels: fillerLabels},
					}},
				})
			})
			deployment := test.Deployment(test.DeploymentOptions{
				Replicas: 6,
				PodOptions: test.PodOptions{
					ObjectMeta:           metav1.ObjectMeta{Labels: map[string]string{"app": "volume"}},
					ResourceRequirements: smallRequests(),
					EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{
						StorageClassName: &storageClass.Name,
					}},
				},
			})
			selector := labels.SelectorFromSet(deployment.Spec.Selector.MatchLabels)

			Env.ExpectCreated(NodeClass, NodePool, storageClass, overlay)
			Env.ExpectCreated(objects(fillers)...)
			Env.ExpectCreated(deployment)
			Env.EventuallyExpectHealthy(fillers...)
			Env.EventuallyExpectHealthyPodCount(selector, 6)
			expectVolumeLimitOverlayAnnotation(Env.ExpectNodeClaimCount("==", 2), true)
			Env.EventuallyExpectInitializedNodeCount("==", 2)

			Env.ExpectDeleted(objects(fillers)...)
			Consistently(func(g Gomega) {
				nodeClaims := &karpv1.NodeClaimList{}
				g.Expect(Env.Client.List(Env.Context, nodeClaims, client.HasLabels{test.DiscoveryLabel})).To(Succeed())
				g.Expect(lo.CountBy(nodeClaims.Items, func(nc karpv1.NodeClaim) bool { return nc.DeletionTimestamp.IsZero() })).To(BeNumerically(">=", 2))
			}, 4*time.Minute, 10*time.Second).Should(Succeed())
			Env.EventuallyExpectHealthyPodCount(selector, 6)
		})
	})
}

func volumeLimitOverlay(nodePoolName string, weight int32, driver string, limit int32) *v1alpha1.NodeOverlay {
	return test.NodeOverlay(v1alpha1.NodeOverlay{
		Spec: v1alpha1.NodeOverlaySpec{
			Weight: lo.ToPtr(weight),
			Requirements: []v1alpha1.NodeSelectorRequirement{{
				Key:      karpv1.NodePoolLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{nodePoolName},
			}},
			VolumeAttachmentLimits: []v1alpha1.VolumeAttachmentLimit{{Driver: driver, Limit: lo.ToPtr(limit)}},
		},
	})
}

func dynamicVolumePods(storageClass *storagev1.StorageClass, count int, nodeSelector map[string]string) []*corev1.Pod {
	return lo.Times(count, func(_ int) *corev1.Pod {
		return test.Pod(test.PodOptions{
			NodeSelector:         nodeSelector,
			ResourceRequirements: smallRequests(),
			EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{
				StorageClassName: &storageClass.Name,
			}},
		})
	})
}

func objects(pods []*corev1.Pod) []client.Object {
	return lo.Map(pods, func(pod *corev1.Pod, _ int) client.Object { return pod })
}

func smallRequests() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100m"),
		corev1.ResourceMemory: resource.MustParse("128Mi"),
	}}
}

func withEBSStartupTaint(nodePool *karpv1.NodePool) *karpv1.NodePool {
	nodePool.Spec.Template.Spec.StartupTaints = append(nodePool.Spec.Template.Spec.StartupTaints, corev1.Taint{
		Key:    fmt.Sprintf("%s/agent-not-ready", Env.EBSCSIDriver.Provisioner),
		Effect: corev1.TaintEffectNoExecute,
	})
	return nodePool
}

func nodeClaimsCreatedBeforeFirstRegistration(nodeClaims []*karpv1.NodeClaim) int {
	GinkgoHelper()
	registered := lo.Filter(nodeClaims, func(nc *karpv1.NodeClaim, _ int) bool {
		return nc.StatusConditions().Get(karpv1.ConditionTypeRegistered).IsTrue()
	})
	Expect(registered).ToNot(BeEmpty())
	firstRegistration := lo.MinBy(registered, func(a, b *karpv1.NodeClaim) bool {
		return a.StatusConditions().Get(karpv1.ConditionTypeRegistered).LastTransitionTime.Before(&b.StatusConditions().Get(karpv1.ConditionTypeRegistered).LastTransitionTime)
	}).StatusConditions().Get(karpv1.ConditionTypeRegistered).LastTransitionTime
	return lo.CountBy(nodeClaims, func(nc *karpv1.NodeClaim) bool {
		return nc.CreationTimestamp.Before(&firstRegistration)
	})
}

func expectVolumeLimitOverlayAnnotation(nodeClaims []*karpv1.NodeClaim, applied bool) {
	GinkgoHelper()
	for _, nodeClaim := range nodeClaims {
		if applied {
			Expect(nodeClaim.Annotations).To(HaveKeyWithValue(v1alpha1.VolumeAttachmentLimitsOverlayAppliedAnnotationKey, "true"), nodeClaim.Name)
		} else {
			Expect(nodeClaim.Annotations).ToNot(HaveKey(v1alpha1.VolumeAttachmentLimitsOverlayAppliedAnnotationKey), nodeClaim.Name)
		}
	}
}
