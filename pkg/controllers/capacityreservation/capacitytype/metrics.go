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
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/metrics"
)

const (
	subsystem = "capacity_reservation_migration"

	resultSuccess      = "success"
	resultClientError  = "client_error"
	resultUnauthorized = "unauthorized"
	resultThrottled    = "throttled"
	resultUnknown      = "unknown"
	resultError        = "error"

	permissionAuthorized   = "authorized"
	permissionUnauthorized = "unauthorized"
	permissionError        = "error"

	revertPodIncompatible = "pod_incompatible"
	revertModifyFailed    = "modify_failed"
	revertPatchFailed     = "patch_failed"
	revertGraceExpired    = "grace_expired"

	pausedUnauthorized = "unauthorized"
	pausedDisabled     = "disabled"

	waitingUnauthorized = "paused_unauthorized"
	waitingDisabled     = "paused_disabled"
	waitingStopped      = "stopped"

	caseOnDemand = "on_demand"
	caseOrphaned = "orphaned"
	caseAdopted  = "adopted"

	reasonPreferenceOpen       = "preference_open"
	reasonPodIncompatible      = "pod_incompatible"
	reasonNodePoolIncompatible = "nodepool_incompatible"
	reasonNoCapacity           = "no_capacity"
	reasonNoCompatibleCR       = "no_compatible_cr"
	reasonStandalone           = "standalone"
	reasonEmpty                = "empty"
)

var (
	resultLabel = opmetrics.Label{
		Name: "result",
		Help: "The outcome of the ModifyInstanceCapacityReservationAttributes call.",
		Values: []opmetrics.Value{
			{Name: resultSuccess, Help: "EC2 accepted the new target."},
			{Name: resultClientError, Help: "EC2 rejected the request, e.g. the transition or target is not allowed."},
			{Name: resultUnauthorized, Help: "The controller role lacks ec2:ModifyInstanceCapacityReservationAttributes."},
			{Name: resultThrottled, Help: "EC2 throttled the request."},
			{Name: resultUnknown, Help: "A server error or timeout, after which EC2 may or may not have applied the change; a later DescribeInstances decides."},
			{Name: resultError, Help: "Any other error."},
		},
	}
	caseLabel = opmetrics.Label{
		Name: "case",
		Help: "Why the node is being migrated.",
		Values: []opmetrics.Value{
			{Name: caseOnDemand, Help: "An on-demand node with no capacity reservation target."},
			{Name: caseOrphaned, Help: "A node whose targeted capacity reservation expired or was canceled."},
			{Name: caseAdopted, Help: "A node covered by a move Karpenter didn't make, or made before a restart."},
		},
	}
	reservationIDLabel = opmetrics.Label{
		Name: "capacity_reservation_id",
		Help: "The ID of the target capacity reservation.",
	}
	reasonLabel = opmetrics.Label{
		Name: metrics.ReasonLabel,
		Help: "Why a node is not eligible for migration.",
		Values: []opmetrics.Value{
			{Name: reasonPreferenceOpen, Help: "The instance has capacity reservation preference open, which EC2 can't re-target."},
			{Name: reasonPodIncompatible, Help: "A pod on the node requires labels the reserved node wouldn't have."},
			{Name: reasonNodePoolIncompatible, Help: "The NodePool requirements don't allow the reserved labels."},
			{Name: reasonNoCapacity, Help: "Every compatible capacity reservation is full."},
			{Name: reasonNoCompatibleCR, Help: "No capacity reservation selected by the EC2NodeClass matches the instance."},
			{Name: reasonStandalone, Help: "The NodeClaim has no NodePool."},
			{Name: reasonEmpty, Help: "The node is empty and consolidatable, so consolidation is about to remove it."},
		},
	}

	permissionLabel = opmetrics.Label{
		Name: "result",
		Help: "The outcome of the ModifyInstanceCapacityReservationAttributes dry run.",
		Values: []opmetrics.Value{
			{Name: permissionAuthorized, Help: "The controller role may call ModifyInstanceCapacityReservationAttributes."},
			{Name: permissionUnauthorized, Help: "The controller role lacks ec2:ModifyInstanceCapacityReservationAttributes; migration pauses for 10 minutes."},
			{Name: permissionError, Help: "Any other error; no node is moved in this pass."},
		},
	}
	revertLabel = opmetrics.Label{
		Name: metrics.ReasonLabel,
		Help: "Why a node labeled reserved before its Modify call was labeled on-demand again.",
		Values: []opmetrics.Value{
			{Name: revertPodIncompatible, Help: "A pod that rejects the reservation landed on the node before the relabel."},
			{Name: revertModifyFailed, Help: "EC2 rejected the Modify call."},
			{Name: revertPatchFailed, Help: "Relabeling the Node or NodeClaim failed."},
			{Name: revertGraceExpired, Help: "EC2 didn't cover the node within the visibility grace after the call."},
		},
	}
	pausedLabel = opmetrics.Label{
		Name: metrics.ReasonLabel,
		Help: "Why migration is paused.",
		Values: []opmetrics.Value{
			{Name: pausedUnauthorized, Help: "The controller role lacks ec2:ModifyInstanceCapacityReservationAttributes."},
			{Name: pausedDisabled, Help: "The Modify rate limit is set to 0."},
		},
	}
	waitingLabel = opmetrics.Label{
		Name: metrics.ReasonLabel,
		Help: "Why an eligible node with a free slot wasn't moved in the last pass.",
		Values: []opmetrics.Value{
			{Name: waitingUnauthorized, Help: "Migration is paused because the controller role lacks ec2:ModifyInstanceCapacityReservationAttributes."},
			{Name: waitingDisabled, Help: "The Modify rate limit is set to 0."},
			{Name: waitingStopped, Help: "An earlier call in the pass was throttled or failed with an unknown outcome, so the pass stopped moving nodes."},
		},
	}

	MigrationAttemptsTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "attempts_total",
			Help:      "Number of ModifyInstanceCapacityReservationAttributes calls made to move a running node into a capacity reservation.",
		},
		[]opmetrics.Label{resultLabel, caseLabel},
		opmetrics.Alpha,
	)
	MigrationCompletedTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "completed_total",
			Help:      "Number of nodes relabeled reserved after EC2 reported them covered by a capacity reservation.",
		},
		[]opmetrics.Label{caseLabel},
		opmetrics.Alpha,
	)
	MigrationPending = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "pending",
			Help:      "Number of nodes re-targeted at a capacity reservation that EC2 doesn't report covered yet.",
		},
		[]opmetrics.Label{reservationIDLabel},
		opmetrics.Alpha,
	)
	MigrationStalled = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "stalled",
			Help:      "Number of pending nodes whose coverage has taken longer than 30 minutes.",
		},
		[]opmetrics.Label{},
		opmetrics.Alpha,
	)
	MigrationCoverageDurationSeconds = opmetrics.NewPrometheusHistogram(
		crmetrics.Registry,
		prometheus.HistogramOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "coverage_duration_seconds",
			Help:      "Time from a free slot in a compatible capacity reservation being usable by a node to the node being covered. Moves Karpenter didn't make aren't observed.",
			Buckets:   []float64{30, 60, 120, 300, 600, 900, 1200, 1500, 1800, 3600, 7200},
		},
		[]opmetrics.Label{},
		opmetrics.Alpha,
	)
	MigrationIneligible = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "ineligible",
			Help:      "Number of on-demand or orphaned nodes not migrated in the last pass, by reason.",
		},
		[]opmetrics.Label{reasonLabel},
		opmetrics.Alpha,
	)
	MigrationPermissionChecksTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "permission_checks_total",
			Help:      "Number of ModifyInstanceCapacityReservationAttributes dry runs made before relabeling a node, by result.",
		},
		[]opmetrics.Label{permissionLabel},
		opmetrics.Alpha,
	)
	MigrationLabelRevertedTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "label_reverted_total",
			Help:      "Number of nodes labeled reserved for a move and then labeled on-demand again, by reason.",
		},
		[]opmetrics.Label{revertLabel},
		opmetrics.Alpha,
	)
	MigrationFlapsTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "flaps_total",
			Help:      "Number of nodes relabeled reserved within 10 minutes of being relabeled on-demand.",
		},
		[]opmetrics.Label{},
		opmetrics.Alpha,
	)
	MigrationUncovered = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "uncovered",
			Help:      "Number of nodes labeled reserved for a move that EC2 doesn't report covered yet.",
		},
		[]opmetrics.Label{},
		opmetrics.Alpha,
	)
	MigrationUncoveredOldestSeconds = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "uncovered_oldest_seconds",
			Help:      "Seconds since the Modify call for the longest-uncovered node labeled reserved, or 0.",
		},
		[]opmetrics.Label{},
		opmetrics.Alpha,
	)
	MigrationPaused = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "paused",
			Help:      "1 when migration is paused, by reason, else 0.",
		},
		[]opmetrics.Label{pausedLabel},
		opmetrics.Alpha,
	)
	MigrationWaiting = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "waiting",
			Help:      "Number of eligible on-demand or orphaned nodes with a free slot in a compatible capacity reservation that weren't moved in the last pass, by reason. Each one is a paid reservation slot left idle while an on-demand node runs.",
		},
		[]opmetrics.Label{waitingLabel},
		opmetrics.Alpha,
	)
)
