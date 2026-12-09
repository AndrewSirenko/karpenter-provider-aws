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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/object"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/capacityreservation/capacitytype"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var stop context.CancelFunc
var env *coretest.Environment
var awsEnv *test.Environment
var cloudProvider *cloudprovider.CloudProvider
var recorder *coretest.EventRecorder
var controller *capacitytype.Controller
var nodeClass *v1.EC2NodeClass
var nodePool *karpv1.NodePool

const (
	zone         = "test-zone-1a"
	instanceType = "m5.large"
	platform     = "Linux/UNIX"
	ownerID      = "012345678901"
)

func TestCapacityType(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "Capacity Reservation State Controller")
}

var _ = BeforeSuite(func() {
	env = coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithCRDs(v1alpha1.CRDs...), coretest.WithFieldIndexers(coretest.NodeProviderIDFieldIndexer(ctx)))
	ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacityMigration: lo.ToPtr(true)}}))
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true)}}))
	ctx, stop = context.WithCancel(ctx)
	awsEnv = test.NewEnvironment(ctx, env)
	cloudProvider = cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, events.NewRecorder(&record.FakeRecorder{}),
		env.Client, awsEnv.AMIProvider, awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.InstanceTypeStore, lo.ToPtr(""))
	recorder = coretest.NewEventRecorder()
})

var _ = AfterSuite(func() {
	stop()
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = BeforeEach(func() {
	awsEnv.Reset()
	recorder.Reset()
	capacitytype.MigrationAttemptsTotal.Reset()
	capacitytype.MigrationIneligible.Reset()
	capacitytype.MigrationCompletedTotal.Reset()
	capacitytype.MigrationPermissionChecksTotal.Reset()
	capacitytype.MigrationLabelRevertedTotal.Reset()
	capacitytype.MigrationFlapsTotal.Reset()
	controller = newController(env.Client)
	nodeClass = test.EC2NodeClass()
	nodePool = coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{
		Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn,
			Values: []string{karpv1.CapacityTypeReserved, karpv1.CapacityTypeOnDemand}}},
	}}}})
	ExpectApplied(ctx, env.Client, nodeClass, nodePool)
})

var _ = AfterEach(func() {
	ExpectCleanedUp(ctx, env.Client)
})

func newController(c client.Client) *capacitytype.Controller {
	return capacitytype.NewController(awsEnv.Clock, c, cloudProvider, awsEnv.InstanceProvider, awsEnv.CapacityReservationProvider, recorder)
}

// withMigration returns ctx with the ReservedCapacityMigration gate set.
func withMigration(enabled bool) context.Context {
	return options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacityMigration: lo.ToPtr(enabled)}}))
}

// nodeClaimPatchNotFound simulates a NodeClaim deleted between the List and a Patch.
type nodeClaimPatchNotFound struct{ client.Client }

func (c nodeClaimPatchNotFound) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*karpv1.NodeClaim); ok {
		return apierrors.NewNotFound(schema.GroupResource{Group: "karpenter.sh", Resource: "nodeclaims"}, obj.GetName())
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

// patchForbidden simulates an admission webhook that rejects changes to the named objects.
type patchForbidden struct {
	client.Client
	names []string
}

func (c patchForbidden) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if lo.Contains(c.names, obj.GetName()) {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "objects"}, obj.GetName(), errors.New("denied by policy"))
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

// modifySpy records whether the instance's Node was already labeled reserved in the target while Modify ran.
type modifySpy struct {
	instance.Provider
	labeledDuringCall []bool
	before            func(id string)
}

func (m *modifySpy) ModifyCapacityReservationTarget(ctx context.Context, id, reservationID string) error {
	nodes := &corev1.NodeList{}
	Expect(env.Client.List(ctx, nodes)).To(Succeed())
	node, ok := lo.Find(nodes.Items, func(n corev1.Node) bool { return strings.HasSuffix(n.Spec.ProviderID, "/"+id) })
	m.labeledDuringCall = append(m.labeledDuringCall, ok && node.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved && node.Labels[corecloudprovider.ReservationIDLabel] == reservationID)
	if m.before != nil {
		m.before(id)
	}
	return m.Provider.ModifyCapacityReservationTarget(ctx, id, reservationID)
}

func reservation(id string, available int32, mutate ...func(*ec2types.CapacityReservation)) ec2types.CapacityReservation {
	cr := ec2types.CapacityReservation{
		CapacityReservationId:  lo.ToPtr(id),
		AvailabilityZone:       lo.ToPtr(zone),
		InstanceType:           lo.ToPtr(instanceType),
		InstancePlatform:       ec2types.CapacityReservationInstancePlatform(platform),
		Tenancy:                ec2types.CapacityReservationTenancyDefault,
		OwnerId:                lo.ToPtr(ownerID),
		InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
		State:                  ec2types.CapacityReservationStateActive,
		ReservationType:        ec2types.CapacityReservationTypeDefault,
		AvailableInstanceCount: lo.ToPtr(available),
		TotalInstanceCount:     lo.ToPtr(available + 5),
	}
	for _, m := range mutate {
		m(&cr)
	}
	return cr
}

func statusFor(cr ec2types.CapacityReservation) v1.CapacityReservation {
	return v1.CapacityReservation{
		ID:                    *cr.CapacityReservationId,
		AvailabilityZone:      *cr.AvailabilityZone,
		InstanceType:          *cr.InstanceType,
		OwnerID:               *cr.OwnerId,
		InstanceMatchCriteria: string(cr.InstanceMatchCriteria),
		ReservationType:       lo.Ternary(cr.ReservationType == ec2types.CapacityReservationTypeCapacityBlock, v1.CapacityReservationTypeCapacityBlock, v1.CapacityReservationTypeDefault),
		Interruptible:         lo.FromPtr(cr.Interruptible),
		State:                 v1.CapacityReservationStateActive,
	}
}

// setReservations seeds EC2 with crs and puts the ones in status into the EC2NodeClass status.
func setReservations(inEC2 []ec2types.CapacityReservation, inStatus ...ec2types.CapacityReservation) {
	GinkgoHelper()
	awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{CapacityReservations: inEC2})
	awsEnv.CapacityReservationCache.Flush()
	nodeClass.Spec.CapacityReservationSelectorTerms = lo.Map(inStatus, func(cr ec2types.CapacityReservation, _ int) v1.CapacityReservationSelectorTerm {
		return v1.CapacityReservationSelectorTerm{ID: *cr.CapacityReservationId}
	})
	nodeClass.Status.CapacityReservations = lo.Map(inStatus, func(cr ec2types.CapacityReservation, _ int) v1.CapacityReservation { return statusFor(cr) })
	ExpectApplied(ctx, env.Client, nodeClass)
}

type nodeOpts struct {
	instance  func(*ec2types.Instance)
	nodeClaim func(*karpv1.NodeClaim)
}

// targeted makes the instance target id with preference capacity-reservations-only, the shape Karpenter launches and migrates.
func targeted(id string, covered bool) nodeOpts {
	return nodeOpts{instance: func(i *ec2types.Instance) {
		i.CapacityReservationSpecification = &ec2types.CapacityReservationSpecificationResponse{
			CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
			CapacityReservationTarget:     &ec2types.CapacityReservationTargetResponse{CapacityReservationId: lo.ToPtr(id)},
		}
		if covered {
			i.CapacityReservationId = lo.ToPtr(id)
		}
	}}
}

// labeledReserved labels the NodeClaim, and so its Node, reserved in id.
func labeledReserved(id string) nodeOpts {
	return nodeOpts{nodeClaim: func(nc *karpv1.NodeClaim) {
		nc.Labels = lo.Assign(nc.Labels, map[string]string{
			karpv1.CapacityTypeLabelKey:              karpv1.CapacityTypeReserved,
			corecloudprovider.ReservationIDLabel:     id,
			v1.LabelCapacityReservationType:          string(v1.CapacityReservationTypeDefault),
			v1.LabelCapacityReservationInterruptible: "false",
		})
	}}
}

// makeNode creates an initialized on-demand NodeClaim, its Node, and the backing running instance.
func makeNode(opts ...nodeOpts) (*karpv1.NodeClaim, *corev1.Node, string) {
	GinkgoHelper()
	id := fake.InstanceID()
	inst := ec2types.Instance{
		InstanceId:      lo.ToPtr(id),
		ImageId:         lo.ToPtr(fake.ImageID()),
		InstanceType:    ec2types.InstanceType(instanceType),
		SubnetId:        lo.ToPtr(fake.SubnetID()),
		PlatformDetails: lo.ToPtr(platform),
		LaunchTime:      lo.ToPtr(time.Now()),
		State:           &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
		Placement:       &ec2types.Placement{AvailabilityZone: lo.ToPtr(zone), Tenancy: ec2types.TenancyDefault},
		CapacityReservationSpecification: &ec2types.CapacityReservationSpecificationResponse{
			CapacityReservationPreference: ec2types.CapacityReservationPreferenceNone,
		},
		Tags: []ec2types.Tag{
			{Key: lo.ToPtr(v1.NodePoolTagKey), Value: lo.ToPtr(nodePool.Name)},
			{Key: lo.ToPtr(v1.NodeClassTagKey), Value: lo.ToPtr(nodeClass.Name)},
			{Key: lo.ToPtr(v1.EKSClusterNameTagKey), Value: lo.ToPtr("test-cluster")},
		},
	}
	nc := coretest.NodeClaim(karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				karpv1.NodePoolLabelKey:        nodePool.Name,
				karpv1.CapacityTypeLabelKey:    karpv1.CapacityTypeOnDemand,
				corev1.LabelInstanceTypeStable: instanceType,
				corev1.LabelTopologyZone:       zone,
				karpv1.NodeRegisteredLabelKey:  "true",
			},
		},
		Spec: karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{Group: object.GVK(nodeClass).Group, Kind: object.GVK(nodeClass).Kind, Name: nodeClass.Name}},
		Status: karpv1.NodeClaimStatus{
			ProviderID: fmt.Sprintf("aws:///%s/%s", zone, id),
		},
	})
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeLaunched)
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeInitialized)
	for _, o := range opts {
		if o.instance != nil {
			o.instance(&inst)
		}
		if o.nodeClaim != nil {
			o.nodeClaim(nc)
		}
	}
	awsEnv.EC2API.Instances.Store(id, inst)
	node := coretest.NodeClaimLinkedNode(nc)
	ExpectApplied(ctx, env.Client, nc, node)
	return nc, node, id
}

func ec2Instance(id string) ec2types.Instance {
	GinkgoHelper()
	raw, ok := awsEnv.EC2API.Instances.Load(id)
	Expect(ok).To(BeTrue())
	return raw.(ec2types.Instance)
}

func cover(id string) {
	GinkgoHelper()
	inst := ec2Instance(id)
	inst.CapacityReservationId = inst.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId
	awsEnv.EC2API.Instances.Store(id, inst)
}

func uncover(id string) {
	GinkgoHelper()
	inst := ec2Instance(id)
	inst.CapacityReservationId = nil
	awsEnv.EC2API.Instances.Store(id, inst)
}

func modifyCalls() int {
	return awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Calls()
}

func expectOnDemand(nc *karpv1.NodeClaim, node *corev1.Node) {
	GinkgoHelper()
	nc = ExpectExists(ctx, env.Client, nc)
	Expect(nc.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
	Expect(nc.Labels).ToNot(HaveKey(corecloudprovider.ReservationIDLabel))
	node = ExpectExists(ctx, env.Client, node)
	Expect(node.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
	Expect(node.Labels).ToNot(HaveKey(corecloudprovider.ReservationIDLabel))
}

func expectReserved(nc *karpv1.NodeClaim, node *corev1.Node, id string) {
	GinkgoHelper()
	for _, labels := range []map[string]string{ExpectExists(ctx, env.Client, nc).Labels, ExpectExists(ctx, env.Client, node).Labels} {
		Expect(labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
		Expect(labels).To(HaveKeyWithValue(corecloudprovider.ReservationIDLabel, id))
		Expect(labels).To(HaveKeyWithValue(v1.LabelCapacityReservationType, string(v1.CapacityReservationTypeDefault)))
		Expect(labels).To(HaveKeyWithValue(v1.LabelCapacityReservationInterruptible, "false"))
	}
}

func expectUntainted(node *corev1.Node) {
	GinkgoHelper()
	Expect(ExpectExists(ctx, env.Client, node).Spec.Taints).ToNot(ContainElement(HaveField("Key", migrationTaintKey)))
}

// migrationTaintKey is the taint earlier prototypes put on a node during a move; label-first moves never add it.
const migrationTaintKey = "karpenter.k8s.aws/capacity-reservation-migration"
