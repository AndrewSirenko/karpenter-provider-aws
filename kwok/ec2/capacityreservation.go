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
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/aws/karpenter-provider-aws/pkg/errors"
)

const (
	// CapacityReservationsConfigMapName is the ConfigMap, in the KWOK controller's namespace, whose "reservations" key holds
	// a JSON list of CapacityReservation. Scenarios write it to create, resize, cancel or expire synthetic ODCRs.
	CapacityReservationsConfigMapName = "kwok-aws-capacity-reservations"
	CapacityReservationsConfigMapKey  = "reservations"

	defaultCapacityReservationOwnerID  = "000000000000"
	defaultCapacityReservationPlatform = "Linux/UNIX"
)

// CapacityReservation is a synthetic on-demand capacity reservation. Its available count is derived from the fake
// instances it covers, so launches, moves and terminations keep it accurate without a separate counter.
type CapacityReservation struct {
	ID                    string            `json:"id"`
	InstanceType          string            `json:"instanceType"`
	AvailabilityZone      string            `json:"availabilityZone"`
	TotalInstanceCount    int32             `json:"totalInstanceCount"`
	Platform              string            `json:"platform,omitempty"`
	Tenancy               string            `json:"tenancy,omitempty"`
	EndDate               *time.Time        `json:"endDate,omitempty"`
	Tags                  map[string]string `json:"tags,omitempty"`
	State                 string            `json:"state,omitempty"`
	OwnerID               string            `json:"ownerId,omitempty"`
	InstanceMatchCriteria string            `json:"instanceMatchCriteria,omitempty"`
}

func (r CapacityReservation) withDefaults() CapacityReservation {
	r.Platform = lo.CoalesceOrEmpty(r.Platform, defaultCapacityReservationPlatform)
	r.Tenancy = lo.CoalesceOrEmpty(r.Tenancy, string(ec2types.CapacityReservationTenancyDefault))
	r.State = lo.CoalesceOrEmpty(r.State, string(ec2types.CapacityReservationStateActive))
	r.OwnerID = lo.CoalesceOrEmpty(r.OwnerID, defaultCapacityReservationOwnerID)
	r.InstanceMatchCriteria = lo.CoalesceOrEmpty(r.InstanceMatchCriteria, string(ec2types.InstanceMatchCriteriaTargeted))
	return r
}

func (r CapacityReservation) active() bool {
	return r.State == string(ec2types.CapacityReservationStateActive)
}

// SetCapacityReservations replaces the synthetic reservations, then uncovers instances whose reservation is gone or
// inactive and covers queued instances whose target now has room, as EC2 does.
func (c *Client) SetCapacityReservations(reservations []CapacityReservation) {
	c.reservationMu.Lock()
	defer c.reservationMu.Unlock()
	next := map[string]CapacityReservation{}
	for _, r := range reservations {
		next[r.ID] = r.withDefaults()
	}
	c.capacityReservations = next
	c.reconcileCoverageLocked()
}

// reconcileCoverageLocked must be called with reservationMu held.
func (c *Client) reconcileCoverageLocked() {
	var queued []ec2types.Instance
	c.instances.Range(func(_, v any) bool {
		instance := v.(ec2types.Instance)
		if id := lo.FromPtr(instance.CapacityReservationId); id != "" {
			if r, ok := c.capacityReservations[id]; !ok || !r.active() {
				instance.CapacityReservationId = nil
				c.instances.Store(lo.FromPtr(instance.InstanceId), instance)
			}
		}
		if instance.CapacityReservationId == nil && targetOf(instance) != "" {
			queued = append(queued, instance)
		}
		return true
	})
	sort.Slice(queued, func(i, j int) bool { return lo.FromPtr(queued[i].LaunchTime).Before(lo.FromPtr(queued[j].LaunchTime)) })
	used := c.usedLocked()
	for _, instance := range queued {
		id := targetOf(instance)
		r, ok := c.capacityReservations[id]
		if !ok || !r.active() || !fits(r, instance) || used[id] >= r.TotalInstanceCount {
			continue
		}
		instance.CapacityReservationId = lo.ToPtr(id)
		c.instances.Store(lo.FromPtr(instance.InstanceId), instance)
		used[id]++
	}
}

// usedLocked counts the instances each reservation covers.
func (c *Client) usedLocked() map[string]int32 {
	used := map[string]int32{}
	c.instances.Range(func(_, v any) bool {
		if id := lo.FromPtr(v.(ec2types.Instance).CapacityReservationId); id != "" {
			used[id]++
		}
		return true
	})
	return used
}

func targetOf(instance ec2types.Instance) string {
	if spec := instance.CapacityReservationSpecification; spec != nil && spec.CapacityReservationTarget != nil {
		return lo.FromPtr(spec.CapacityReservationTarget.CapacityReservationId)
	}
	return ""
}

func fits(r CapacityReservation, instance ec2types.Instance) bool {
	return r.InstanceType == string(instance.InstanceType) && instance.Placement != nil && r.AvailabilityZone == lo.FromPtr(instance.Placement.AvailabilityZone)
}

// StartCapacityReservationSyncThread loads the synthetic reservations from their ConfigMap every second.
func (c *Client) StartCapacityReservationSyncThread(ctx context.Context) {
	<-c.readBackupCompleted
	for {
		if err := c.syncCapacityReservations(ctx); err != nil {
			log.FromContext(ctx).Error(err, "unable to sync capacity reservations")
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return
		}
	}
}

func (c *Client) syncCapacityReservations(ctx context.Context) error {
	cm := &corev1.ConfigMap{}
	if err := c.kubeClient.Get(ctx, types.NamespacedName{Namespace: c.namespace, Name: CapacityReservationsConfigMapName}, cm); err != nil {
		if k8serrors.IsNotFound(err) {
			c.SetCapacityReservations(nil)
			return nil
		}
		return fmt.Errorf("getting configmap %q, %w", CapacityReservationsConfigMapName, err)
	}
	var reservations []CapacityReservation
	if raw := cm.Data[CapacityReservationsConfigMapKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &reservations); err != nil {
			return fmt.Errorf("parsing configmap %q, %w", CapacityReservationsConfigMapName, err)
		}
	}
	c.SetCapacityReservations(reservations)
	return nil
}

// DescribeCapacityReservations is overridden so kwok never needs real ODCRs. It supports IDs and the state, owner-id,
// instance-match-criteria, tag:<key> and tag-key filters, and doesn't page.
func (c *Client) DescribeCapacityReservations(_ context.Context, input *ec2.DescribeCapacityReservationsInput, _ ...func(*ec2.Options)) (*ec2.DescribeCapacityReservationsOutput, error) {
	<-c.readBackupCompleted
	c.count("DescribeCapacityReservations", input.DryRun)
	if lo.FromPtr(input.DryRun) {
		return nil, &smithy.GenericAPIError{Code: errors.DryRunOperationErrorCode, Message: "Request would have succeeded, but DryRun flag is set"}
	}
	c.reservationMu.Lock()
	defer c.reservationMu.Unlock()
	used := c.usedLocked()
	for _, id := range input.CapacityReservationIds {
		if _, ok := c.capacityReservations[id]; !ok {
			return nil, &smithy.GenericAPIError{Code: "InvalidCapacityReservationId.NotFound", Message: fmt.Sprintf("The capacity reservation ID '%s' does not exist", id)}
		}
	}
	out := &ec2.DescribeCapacityReservationsOutput{}
	for _, r := range c.capacityReservations {
		if len(input.CapacityReservationIds) != 0 && !lo.Contains(input.CapacityReservationIds, r.ID) {
			continue
		}
		if !lo.EveryBy(input.Filters, func(f ec2types.Filter) bool { return capacityReservationMatches(r, f) }) {
			continue
		}
		out.CapacityReservations = append(out.CapacityReservations, r.toEC2(max(0, r.TotalInstanceCount-used[r.ID])))
	}
	sort.Slice(out.CapacityReservations, func(i, j int) bool {
		return lo.FromPtr(out.CapacityReservations[i].CapacityReservationId) < lo.FromPtr(out.CapacityReservations[j].CapacityReservationId)
	})
	return out, nil
}

func capacityReservationMatches(r CapacityReservation, f ec2types.Filter) bool {
	name := lo.FromPtr(f.Name)
	return lo.SomeBy(f.Values, func(value string) bool {
		switch {
		case name == "state":
			return r.State == value
		case name == "owner-id":
			return r.OwnerID == value
		case name == "instance-match-criteria":
			return r.InstanceMatchCriteria == value
		case name == "tag-key":
			_, ok := r.Tags[value]
			return value == "*" || ok
		case strings.HasPrefix(name, "tag:"):
			v, ok := r.Tags[strings.TrimPrefix(name, "tag:")]
			return ok && (value == "*" || v == value)
		default:
			return false
		}
	})
}

func (r CapacityReservation) toEC2(available int32) ec2types.CapacityReservation {
	return ec2types.CapacityReservation{
		CapacityReservationId:  lo.ToPtr(r.ID),
		CapacityReservationArn: lo.ToPtr(fmt.Sprintf("arn:aws:ec2:%s:%s:capacity-reservation/%s", zoneRegion(r.AvailabilityZone), r.OwnerID, r.ID)),
		OwnerId:                lo.ToPtr(r.OwnerID),
		AvailabilityZone:       lo.ToPtr(r.AvailabilityZone),
		InstanceType:           lo.ToPtr(r.InstanceType),
		InstancePlatform:       ec2types.CapacityReservationInstancePlatform(r.Platform),
		Tenancy:                ec2types.CapacityReservationTenancy(r.Tenancy),
		TotalInstanceCount:     lo.ToPtr(r.TotalInstanceCount),
		AvailableInstanceCount: lo.ToPtr(available),
		State:                  ec2types.CapacityReservationState(r.State),
		InstanceMatchCriteria:  ec2types.InstanceMatchCriteria(r.InstanceMatchCriteria),
		ReservationType:        ec2types.CapacityReservationTypeDefault,
		EndDate:                r.EndDate,
		EndDateType:            lo.Ternary(r.EndDate == nil, ec2types.EndDateTypeUnlimited, ec2types.EndDateTypeLimited),
		Tags: lo.MapToSlice(r.Tags, func(k, v string) ec2types.Tag {
			return ec2types.Tag{Key: lo.ToPtr(k), Value: lo.ToPtr(v)}
		}),
	}
}

func zoneRegion(zone string) string {
	return strings.TrimRight(zone, "abcdefghijklmnopqrstuvwxyz")
}

// reserveLocked returns an error code if the instance can't be placed in the reservation id now: unknown, inactive,
// mismatched, or full. It must be called with reservationMu held.
func (c *Client) reserveLocked(id string, instance ec2types.Instance, used map[string]int32) string {
	r, ok := c.capacityReservations[id]
	switch {
	case !ok:
		return "InvalidCapacityReservationId.NotFound"
	case !r.active():
		return "InvalidCapacityReservationId.NotFound"
	case !fits(r, instance):
		return "InvalidParameterCombination"
	case used[id] >= r.TotalInstanceCount:
		return "ReservationCapacityExceeded"
	}
	return ""
}

func capacityReservationSpecification(req *ec2types.LaunchTemplateCapacityReservationSpecificationRequest) *ec2types.CapacityReservationSpecificationResponse {
	if req == nil {
		return nil
	}
	resp := &ec2types.CapacityReservationSpecificationResponse{CapacityReservationPreference: req.CapacityReservationPreference}
	if req.CapacityReservationTarget != nil && req.CapacityReservationTarget.CapacityReservationId != nil {
		resp.CapacityReservationTarget = &ec2types.CapacityReservationTargetResponse{CapacityReservationId: req.CapacityReservationTarget.CapacityReservationId}
	}
	return resp
}

// reservationErrorLocked returns the fleet error code for launching the override into its launch template's target
// reservation, or "" if it has no target or the target has room. It must be called with reservationMu held.
func (c *Client) reservationErrorLocked(data *ec2types.RequestLaunchTemplateData, override ec2types.FleetLaunchTemplateOverridesRequest, used map[string]int32) string {
	if data == nil || data.CapacityReservationSpecification == nil || data.CapacityReservationSpecification.CapacityReservationTarget == nil {
		return ""
	}
	id := lo.FromPtr(data.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)
	if id == "" {
		return ""
	}
	subnet, _ := lo.Find(c.subnets, func(s ec2types.Subnet) bool { return lo.FromPtr(s.SubnetId) == lo.FromPtr(override.SubnetId) })
	return c.reserveLocked(id, ec2types.Instance{InstanceType: override.InstanceType, Placement: &ec2types.Placement{AvailabilityZone: subnet.AvailabilityZone}}, used)
}

func (c *Client) fleetError(lt *ec2types.LaunchTemplate, override ec2types.FleetLaunchTemplateOverridesRequest, code string) ec2types.CreateFleetError {
	subnet, _ := lo.Find(c.subnets, func(s ec2types.Subnet) bool { return lo.FromPtr(s.SubnetId) == lo.FromPtr(override.SubnetId) })
	return ec2types.CreateFleetError{
		ErrorCode:    lo.ToPtr(code),
		ErrorMessage: lo.ToPtr(fmt.Sprintf("%s for %s in %s", code, override.InstanceType, lo.FromPtr(subnet.AvailabilityZone))),
		Lifecycle:    ec2types.InstanceLifecycleOnDemand,
		LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
			LaunchTemplateSpecification: &ec2types.FleetLaunchTemplateSpecification{
				LaunchTemplateId:   lt.LaunchTemplateId,
				LaunchTemplateName: lt.LaunchTemplateName,
			},
			Overrides: &ec2types.FleetLaunchTemplateOverrides{
				InstanceType:     override.InstanceType,
				SubnetId:         override.SubnetId,
				AvailabilityZone: subnet.AvailabilityZone,
				ImageId:          override.ImageId,
			},
		},
	}
}
