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

package ec2

import (
	"context"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	dto "github.com/prometheus/client_model/go"
	"github.com/samber/lo"
	clock "k8s.io/utils/clock/testing"

	"github.com/aws/karpenter-provider-aws/pkg/errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Capacity reservations", func() {
	var ctx context.Context
	var cancel context.CancelFunc
	var client *Client

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		readBackupCompleted := make(chan struct{})
		close(readBackupCompleted)
		client = &Client{
			rateLimiterProvider: NewNopRateLimiterProvider(),
			clock:               clock.NewFakeClock(time.Now()),
			instanceTypes: []ec2types.InstanceTypeInfo{
				{InstanceType: "m5.large", ProcessorInfo: &ec2types.ProcessorInfo{SupportedArchitectures: []ec2types.ArchitectureType{ec2types.ArchitectureTypeX8664}}},
			},
			subnets: []ec2types.Subnet{
				{SubnetId: lo.ToPtr("subnet-a"), AvailabilityZone: lo.ToPtr("test-zone-1a"), VpcId: lo.ToPtr("vpc-1")},
				{SubnetId: lo.ToPtr("subnet-b"), AvailabilityZone: lo.ToPtr("test-zone-1b"), VpcId: lo.ToPtr("vpc-1")},
			},
			strategy:            priceStrategy{"m5.large/on-demand": 0.096},
			readBackupCompleted: readBackupCompleted,
		}
		for name, target := range map[string]string{"lt-od": "", "lt-cr-1": "cr-1", "lt-cr-2": "cr-2"} {
			spec := &ec2types.LaunchTemplateCapacityReservationSpecificationRequest{CapacityReservationPreference: ec2types.CapacityReservationPreferenceNone}
			if target != "" {
				spec = &ec2types.LaunchTemplateCapacityReservationSpecificationRequest{
					CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
					CapacityReservationTarget:     &ec2types.CapacityReservationTarget{CapacityReservationId: lo.ToPtr(target)},
				}
			}
			_, err := client.CreateLaunchTemplate(ctx, &ec2.CreateLaunchTemplateInput{
				LaunchTemplateName: lo.ToPtr(name),
				LaunchTemplateData: &ec2types.RequestLaunchTemplateData{
					IamInstanceProfile:               &ec2types.LaunchTemplateIamInstanceProfileSpecificationRequest{Name: lo.ToPtr("profile")},
					MetadataOptions:                  &ec2types.LaunchTemplateInstanceMetadataOptionsRequest{},
					Monitoring:                       &ec2types.LaunchTemplatesMonitoringRequest{},
					NetworkInterfaces:                []ec2types.LaunchTemplateInstanceNetworkInterfaceSpecificationRequest{{Groups: []string{"sg-123"}}},
					CapacityReservationSpecification: spec,
				},
			})
			Expect(err).ToNot(HaveOccurred())
		}
		client.SetCapacityReservations([]CapacityReservation{
			{ID: "cr-1", InstanceType: "m5.large", AvailabilityZone: "test-zone-1a", TotalInstanceCount: 2, Tags: map[string]string{"team": "a"}},
			{ID: "cr-2", InstanceType: "m5.large", AvailabilityZone: "test-zone-1a", TotalInstanceCount: 1, Tags: map[string]string{"team": "b"}},
		})
	})
	AfterEach(func() { cancel() })

	fleetErrors := func(code string) float64 {
		GinkgoHelper()
		m := &dto.Metric{}
		Expect(FleetErrorsTotal.WithLabelValues(code).Write(m)).To(Succeed())
		return m.GetCounter().GetValue()
	}
	launch := func(lt string, count int32) (*ec2.CreateFleetOutput, error) {
		return client.CreateFleet(ctx, &ec2.CreateFleetInput{
			Type: ec2types.FleetTypeInstant,
			LaunchTemplateConfigs: []ec2types.FleetLaunchTemplateConfigRequest{{
				LaunchTemplateSpecification: &ec2types.FleetLaunchTemplateSpecificationRequest{LaunchTemplateName: lo.ToPtr(lt), Version: lo.ToPtr("$Latest")},
				Overrides:                   []ec2types.FleetLaunchTemplateOverridesRequest{{InstanceType: "m5.large", SubnetId: lo.ToPtr("subnet-a"), ImageId: lo.ToPtr("ami-123")}},
			}},
			TargetCapacitySpecification: &ec2types.TargetCapacitySpecificationRequest{
				DefaultTargetCapacityType: ec2types.DefaultTargetCapacityTypeOnDemand,
				TotalTargetCapacity:       lo.ToPtr(count),
			},
		})
	}
	available := func(id string) int32 {
		GinkgoHelper()
		out, err := client.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{CapacityReservationIds: []string{id}})
		Expect(err).ToNot(HaveOccurred())
		Expect(out.CapacityReservations).To(HaveLen(1))
		return lo.FromPtr(out.CapacityReservations[0].AvailableInstanceCount)
	}
	instance := func(id string) ec2types.Instance {
		GinkgoHelper()
		raw, ok := client.instances.Load(id)
		Expect(ok).To(BeTrue())
		return raw.(ec2types.Instance)
	}
	modify := func(id, target string) error {
		_, err := client.ModifyInstanceCapacityReservationAttributes(ctx, &ec2.ModifyInstanceCapacityReservationAttributesInput{
			InstanceId: lo.ToPtr(id),
			CapacityReservationSpecification: &ec2types.CapacityReservationSpecification{
				CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
				CapacityReservationTarget:     &ec2types.CapacityReservationTarget{CapacityReservationId: lo.ToPtr(target)},
			},
		})
		return err
	}

	It("should describe synthetic reservations with the state, tag and ID filters Karpenter sends", func() {
		out, err := client.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{Filters: []ec2types.Filter{
			{Name: lo.ToPtr("state"), Values: []string{"active"}},
			{Name: lo.ToPtr("tag:team"), Values: []string{"a"}},
		}})
		Expect(err).ToNot(HaveOccurred())
		Expect(out.CapacityReservations).To(HaveLen(1))
		cr := out.CapacityReservations[0]
		Expect(lo.FromPtr(cr.CapacityReservationId)).To(Equal("cr-1"))
		Expect(lo.FromPtr(cr.TotalInstanceCount)).To(Equal(int32(2)))
		Expect(lo.FromPtr(cr.AvailableInstanceCount)).To(Equal(int32(2)))
		Expect(cr.InstancePlatform).To(Equal(ec2types.CapacityReservationInstancePlatform("Linux/UNIX")))
		Expect(cr.InstanceMatchCriteria).To(Equal(ec2types.InstanceMatchCriteriaTargeted))
		Expect(cr.ReservationType).To(Equal(ec2types.CapacityReservationTypeDefault))
		_, err = client.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{CapacityReservationIds: []string{"cr-missing"}})
		Expect(err).To(HaveOccurred())
	})
	It("should land a reserved launch in its reservation and count it against the slots", func() {
		out, err := launch("lt-cr-1", 1)
		Expect(err).ToNot(HaveOccurred())
		Expect(out.Instances).To(HaveLen(1))
		inst := instance(out.Instances[0].InstanceIds[0])
		Expect(lo.FromPtr(inst.CapacityReservationId)).To(Equal("cr-1"))
		Expect(inst.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceCapacityReservationsOnly))
		Expect(lo.FromPtr(inst.PlatformDetails)).To(Equal("Linux/UNIX"))
		Expect(available("cr-1")).To(Equal(int32(1)))
	})
	It("should launch on-demand with preference none from a launch template without a target", func() {
		out, err := launch("lt-od", 1)
		Expect(err).ToNot(HaveOccurred())
		inst := instance(out.Instances[0].InstanceIds[0])
		Expect(inst.CapacityReservationId).To(BeNil())
		Expect(inst.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceNone))
	})
	It("should return ReservationCapacityExceeded and launch nothing once the reservation is full", func() {
		out, err := launch("lt-cr-1", 3)
		Expect(err).ToNot(HaveOccurred())
		Expect(out.Instances).To(HaveLen(2))
		Expect(out.Errors).To(HaveLen(1))
		Expect(errors.IsReservationCapacityExceeded(out.Errors[0])).To(BeTrue())
		Expect(out.Errors[0].LaunchTemplateAndOverrides.Overrides.InstanceType).To(Equal(ec2types.InstanceType("m5.large")))
		Expect(lo.FromPtr(out.Errors[0].LaunchTemplateAndOverrides.Overrides.AvailabilityZone)).To(Equal("test-zone-1a"))
		Expect(available("cr-1")).To(Equal(int32(0)))
		exceeded := fleetErrors("ReservationCapacityExceeded")
		out, err = launch("lt-cr-1", 1)
		Expect(err).ToNot(HaveOccurred())
		Expect(out.Instances).To(BeEmpty())
		Expect(out.Errors).To(HaveLen(1))
		Expect(fleetErrors("ReservationCapacityExceeded") - exceeded).To(Equal(1.0))
	})
	It("should never overfill a reservation under concurrent launches", func() {
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				defer GinkgoRecover()
				_, err := launch("lt-cr-1", 1)
				Expect(err).ToNot(HaveOccurred())
			})
		}
		wg.Wait()
		covered := 0
		client.instances.Range(func(_, v any) bool {
			if lo.FromPtr(v.(ec2types.Instance).CapacityReservationId) == "cr-1" {
				covered++
			}
			return true
		})
		Expect(covered).To(Equal(2))
		Expect(available("cr-1")).To(Equal(int32(0)))
	})
	It("should cover a moved instance when the target has room, and queue it until a slot frees when it's full", func() {
		out, err := launch("lt-od", 3)
		Expect(err).ToNot(HaveOccurred())
		ids := lo.FlatMap(out.Instances, func(i ec2types.CreateFleetInstance, _ int) []string { return i.InstanceIds })
		Expect(modify(ids[0], "cr-2")).To(Succeed())
		Expect(lo.FromPtr(instance(ids[0]).CapacityReservationId)).To(Equal("cr-2"))
		Expect(available("cr-2")).To(Equal(int32(0)))

		// EC2 accepts the target of a full reservation and covers the instance once a slot frees.
		Expect(modify(ids[1], "cr-2")).To(Succeed())
		Expect(instance(ids[1]).CapacityReservationId).To(BeNil())
		Expect(lo.FromPtr(instance(ids[1]).CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)).To(Equal("cr-2"))
		_, err = client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{ids[0]}})
		Expect(err).ToNot(HaveOccurred())
		Expect(available("cr-2")).To(Equal(int32(1)))
		client.SetCapacityReservations(lo.Values(client.capacityReservations))
		Expect(lo.FromPtr(instance(ids[1]).CapacityReservationId)).To(Equal("cr-2"))
		Expect(available("cr-2")).To(Equal(int32(0)))

		Expect(modify(ids[2], "cr-missing")).To(HaveOccurred())
	})
	It("should move a covered instance between reservations and free its old slot", func() {
		out, err := launch("lt-cr-1", 1)
		Expect(err).ToNot(HaveOccurred())
		id := out.Instances[0].InstanceIds[0]
		Expect(available("cr-1")).To(Equal(int32(1)))
		Expect(modify(id, "cr-2")).To(Succeed())
		Expect(available("cr-1")).To(Equal(int32(2)))
		Expect(available("cr-2")).To(Equal(int32(0)))
	})
	It("should uncover instances when their reservation is cancelled", func() {
		out, err := launch("lt-cr-1", 1)
		Expect(err).ToNot(HaveOccurred())
		id := out.Instances[0].InstanceIds[0]
		client.SetCapacityReservations([]CapacityReservation{
			{ID: "cr-1", InstanceType: "m5.large", AvailabilityZone: "test-zone-1a", TotalInstanceCount: 2, State: "cancelled"},
		})
		inst := instance(id)
		Expect(inst.CapacityReservationId).To(BeNil())
		Expect(lo.FromPtr(inst.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)).To(Equal("cr-1"))
		active, err := client.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{Filters: []ec2types.Filter{{Name: lo.ToPtr("state"), Values: []string{"active"}}}})
		Expect(err).ToNot(HaveOccurred())
		Expect(active.CapacityReservations).To(BeEmpty())
	})
	gauge := func(action string) float64 {
		GinkgoHelper()
		m := &dto.Metric{}
		Expect(MaxCallsPerSecond.WithLabelValues(action).Write(m)).To(Succeed())
		return m.GetGauge().GetValue()
	}
	calls := func(action, dryRun string) float64 {
		GinkgoHelper()
		m := &dto.Metric{}
		Expect(CallsTotal.WithLabelValues(action, dryRun).Write(m)).To(Succeed())
		return m.GetCounter().GetValue()
	}
	It("should report the most calls of an action in any one-second window, ignoring dry runs", func() {
		fake := clock.NewFakeClock(time.Now())
		client.clock = fake
		out, err := launch("lt-od", 5)
		Expect(err).ToNot(HaveOccurred())
		ids := lo.FlatMap(out.Instances, func(i ec2types.CreateFleetInstance, _ int) []string { return i.InstanceIds })
		MaxCallsPerSecond.Reset()
		for i, id := range ids[:3] {
			_ = modify(id, lo.Ternary(i == 0, "cr-2", "cr-1"))
			fake.Step(300 * time.Millisecond)
		}
		fake.Step(2 * time.Second)
		for range 10 {
			_, _ = client.ModifyInstanceCapacityReservationAttributes(ctx, &ec2.ModifyInstanceCapacityReservationAttributesInput{InstanceId: lo.ToPtr(ids[3]), DryRun: lo.ToPtr(true)})
		}
		Expect(gauge("ModifyInstanceCapacityReservationAttributes")).To(Equal(3.0))
	})
	It("should count every faked call by action and dry run", func() {
		describe := calls("DescribeCapacityReservations", "false")
		real := calls("ModifyInstanceCapacityReservationAttributes", "false")
		dry := calls("ModifyInstanceCapacityReservationAttributes", "true")
		fleet := calls("CreateFleet", "false")
		out, err := launch("lt-od", 1)
		Expect(err).ToNot(HaveOccurred())
		available("cr-1")
		Expect(modify(out.Instances[0].InstanceIds[0], "cr-1")).To(Succeed())
		_, err = client.ModifyInstanceCapacityReservationAttributes(ctx, &ec2.ModifyInstanceCapacityReservationAttributesInput{InstanceId: lo.ToPtr(out.Instances[0].InstanceIds[0]), DryRun: lo.ToPtr(true)})
		Expect(errors.IsDryRunError(err)).To(BeTrue())
		Expect(calls("DescribeCapacityReservations", "false") - describe).To(Equal(1.0))
		Expect(calls("ModifyInstanceCapacityReservationAttributes", "false") - real).To(Equal(1.0))
		Expect(calls("ModifyInstanceCapacityReservationAttributes", "true") - dry).To(Equal(1.0))
		Expect(calls("CreateFleet", "false") - fleet).To(Equal(1.0))
	})
})
