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

package capacitytype

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
)

const (
	EventReasonStarted            = "CapacityReservationMigrationStarted"
	EventReasonCompleted          = "CapacityReservationMigrationCompleted"
	EventReasonFailed             = "CapacityReservationMigrationFailed"
	EventReasonStalled            = "CapacityReservationMigrationStalled"
	EventReasonNotRelabeled       = "CapacityReservationMigrationNotRelabeled"
	EventReasonUnauthorized       = "CapacityReservationMigrationUnauthorized"
	EventReasonPodsRejectReserved = "CapacityReservationMigrationPodsRejectReserved"
)

func startedEvent(nc *karpv1.NodeClaim, reservationID string) events.Event {
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeNormal,
		Reason:         EventReasonStarted,
		Message:        fmt.Sprintf("Re-targeted instance at capacity reservation %s", reservationID),
		DedupeValues:   []string{string(nc.UID), reservationID},
	}
}

func completedEvent(nc *karpv1.NodeClaim, reservationID string) events.Event {
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeNormal,
		Reason:         EventReasonCompleted,
		Message:        fmt.Sprintf("Instance is covered by capacity reservation %s, relabeled reserved", reservationID),
		DedupeValues:   []string{string(nc.UID), reservationID},
	}
}

func failedEvent(nc *karpv1.NodeClaim, reservationID string, err error) events.Event {
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeWarning,
		Reason:         EventReasonFailed,
		Message:        fmt.Sprintf("Failed to re-target instance at capacity reservation %s: %s", reservationID, err),
		DedupeValues:   []string{string(nc.UID), reservationID},
	}
}

func stalledEvent(nc *karpv1.NodeClaim, reservationID string, pendingFor time.Duration) events.Event {
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeWarning,
		Reason:         EventReasonStalled,
		Message:        fmt.Sprintf("Instance not covered by capacity reservation %s after %s, waiting for a free slot", reservationID, pendingFor.Round(time.Minute)),
		DedupeValues:   []string{string(nc.UID), reservationID},
		DedupeTimeout:  time.Hour,
	}
}

func notRelabeledEvent(nc *karpv1.NodeClaim, reservationID, reason string) events.Event {
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeWarning,
		Reason:         EventReasonNotRelabeled,
		Message:        fmt.Sprintf("Instance is covered by capacity reservation %s but left labeled on-demand: %s", reservationID, reason),
		DedupeValues:   []string{string(nc.UID), reservationID},
	}
}

// podsRejectReservedEvent names pods that landed during a move and require labels the reserved node no longer has. The
// node is relabeled anyway, because the labels follow EC2 coverage, so the user or descheduler can reschedule them.
func podsRejectReservedEvent(nc *karpv1.NodeClaim, reservationID string, pods []string) events.Event {
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeWarning,
		Reason:         EventReasonPodsRejectReserved,
		Message:        fmt.Sprintf("Relabeled reserved in capacity reservation %s, but these pods require other labels: %s", reservationID, strings.Join(pods, ", ")),
		DedupeValues:   []string{string(nc.UID), reservationID},
	}
}

func unauthorizedEvent(obj client.Object, pause time.Duration) events.Event {
	return events.Event{
		InvolvedObject: obj,
		Type:           corev1.EventTypeWarning,
		Reason:         EventReasonUnauthorized,
		Message:        fmt.Sprintf("Missing permission ec2:ModifyInstanceCapacityReservationAttributes, pausing in-place capacity reservation migration for %s", pause),
		DedupeValues:   []string{string(obj.GetUID())},
		DedupeTimeout:  pause,
	}
}
