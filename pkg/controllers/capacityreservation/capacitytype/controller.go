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
	"context"
	stderrors "errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/awslabs/operatorpkg/singleton"
	"github.com/samber/lo"
	"go.uber.org/multierr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	nodeutils "sigs.k8s.io/karpenter/pkg/utils/node"
	nodeclaimutils "sigs.k8s.io/karpenter/pkg/utils/nodeclaim"
	podutils "sigs.k8s.io/karpenter/pkg/utils/pod"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/capacityreservation"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	pollInterval        = time.Minute
	pendingRequeue      = 5 * time.Second
	stallThreshold      = 30 * time.Minute
	initialBackoff      = 5 * time.Minute
	maxBackoff          = time.Hour
	unauthorizedBackoff = 10 * time.Minute
	// unauthorizedBeforePause is how many distinct instances one pass may find unauthorized before migration pauses for
	// every node. Below it only those instances back off, so an IAM policy or SCP that denies a few instances (for
	// example by tag) doesn't stop every other move.
	unauthorizedBeforePause = 3
	// permissionCheckTTL is how long a successful Modify dry run is trusted before the next move.
	permissionCheckTTL = 5 * time.Minute
	// flapWindow is how soon a relabel to reserved after a relabel to on-demand counts as a flap.
	flapWindow = 10 * time.Minute
	// DescribeInstances can lag a Modify, so a missing target isn't trusted until this long after the call.
	modifyVisibilityGrace = 5 * time.Minute
	// minRemainingLifetime skips reservations about to end. EC2 ends a reservation up to an hour after its end date,
	// and a move into one that ends soon only flips the node's labels twice.
	minRemainingLifetime = time.Hour
)

// CoveragePollDelay is how long after a pass's Modify calls the controller re-reads the moved instances. EC2 usually
// covers a re-targeted instance within about 2 seconds, so most moves are relabeled in the pass that made them.
var CoveragePollDelay = 3 * time.Second

// serverErrorCodes are EC2 faults after which a Modify may still have been applied.
var serverErrorCodes = sets.New("InternalError", "InternalFailure", "ServiceUnavailable", "Unavailable", "RequestTimeout", "RequestExpired")

// MigrationEnabled reports whether the controller may re-target instances; it needs core ReservedCapacity for reserved
// offerings and labels. Relabeling and cleanup run either way.
func MigrationEnabled(ctx context.Context) bool {
	return options.FromContext(ctx).FeatureGates.ReservedCapacityMigration && coreoptions.FromContext(ctx).FeatureGates.ReservedCapacity
}

type backoffEntry struct {
	next  time.Time
	delay time.Duration
	// unauthorized marks an instance backed off because the controller may not modify it. It stays a candidate so the
	// waiting gauge shows its idle slot, but isn't moved until the backoff ends.
	unauthorized bool
}

// move is a re-target this controller made, kept in memory for metrics.
type move struct {
	caseLabel   string
	usableSince time.Time
}

// Controller is the only writer of reservation state for registered NodeClaims and their Nodes: the capacity type and
// reservation labels and the migration annotations. Each pass works from one DescribeInstances snapshot. It demotes
// nodes EC2 no longer covers, relabels nodes EC2 covers, and, with the ReservedCapacityMigration gate, re-targets
// on-demand and orphaned instances at a capacity reservation their EC2NodeClass selects. Labels only ever follow EC2:
// a moved node stays labeled on-demand until EC2 reports it covered, so a failed or slow move never flips a label.
type Controller struct {
	clk              clock.Clock
	kubeClient       client.Client
	cloudProvider    cloudprovider.CloudProvider
	instanceProvider instance.Provider
	crProvider       capacityreservation.Provider
	recorder         events.Recorder

	backoff           map[string]backoffEntry
	moves             map[string]move
	usableSince       map[string]time.Time
	unauthorizedUntil time.Time
	authorizedUntil   time.Time
	modifies          []time.Time
	publishedPending  sets.Set[string]
	// demotedAt records when this controller last relabeled a NodeClaim on-demand, to count flaps.
	demotedAt map[string]time.Time
}

func NewController(clk clock.Clock, kubeClient client.Client, cloudProvider cloudprovider.CloudProvider, instanceProvider instance.Provider,
	crProvider capacityreservation.Provider, recorder events.Recorder) *Controller {
	return &Controller{
		clk:              clk,
		kubeClient:       kubeClient,
		cloudProvider:    cloudProvider,
		instanceProvider: instanceProvider,
		crProvider:       crProvider,
		recorder:         recorder,
		backoff:          map[string]backoffEntry{},
		moves:            map[string]move{},
		usableSince:      map[string]time.Time{},
		publishedPending: sets.New[string](),
		demotedAt:        map[string]time.Time{},
	}
}

func (*Controller) Name() string {
	return "capacityreservation.capacitytype"
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(c.Name()).
		WatchesRawSource(singleton.Source()).
		Complete(singleton.AsReconciler(c))
}

// pass memoizes API reads for one reconcile.
type pass struct {
	nodeClasses map[string]*v1.EC2NodeClass
	nodePools   map[string]*karpv1.NodePool
	raw         map[string]map[string]*ec2types.CapacityReservation // nodeclass name -> reservation id -> reservation
	active      map[string]bool
	pending     map[string]sets.Set[string]
	endTimes    map[string]*time.Time // reservation id -> end time, nil if it doesn't end
	ineligible  map[string]int
	usable      sets.Set[string] // instances that saw a free compatible slot this pass
	stalled     int
	requeue     bool
	waiting     map[string]int
	// unauthorized counts instances this pass found unauthorized.
	unauthorized int
	// start is when the pass began; a slot found free in this pass was usable from then, however long the node waited
	// for the Modify rate limit.
	start time.Time
}

type candidate struct {
	nodeClaim    *karpv1.NodeClaim
	instance     *instance.Instance
	caseLabel    string
	reservations []string
	// reserved is set for a node still labeled reserved whose reservation is gone. It's demoted unless re-targeted and
	// covered in this pass.
	reserved bool
	// denied is set for an instance backed off because IAM denied the Modify call.
	denied bool
}

func (c *Controller) Reconcile(ctx context.Context) (reconciler.Result, error) {
	ctx = injection.WithControllerName(ctx, c.Name())
	nodeClaims, err := nodeclaimutils.ListManaged(ctx, c.kubeClient, c.cloudProvider)
	if err != nil {
		return reconciler.Result{}, fmt.Errorf("listing nodeclaims, %w", err)
	}
	instances, err := c.instanceProvider.List(ctx)
	if err != nil {
		return reconciler.Result{}, fmt.Errorf("listing instances, %w", err)
	}
	byID := lo.KeyBy(instances, func(i *instance.Instance) string { return i.ID })
	p := &pass{
		nodeClasses: map[string]*v1.EC2NodeClass{},
		nodePools:   map[string]*karpv1.NodePool{},
		raw:         map[string]map[string]*ec2types.CapacityReservation{},
		active:      map[string]bool{},
		pending:     map[string]sets.Set[string]{},
		endTimes:    map[string]*time.Time{},
		ineligible:  map[string]int{},
		usable:      sets.New[string](),
		start:       c.clk.Now(),
		waiting:     map[string]int{},
	}
	c.prune(byID)
	migrating := MigrationEnabled(ctx)

	var errs []error
	var candidates []*candidate
	for _, nc := range nodeClaims {
		cand, err := c.reconcileNodeClaim(ctx, p, nc, byID, migrating)
		if err != nil {
			errs = append(errs, serrors.Wrap(err, "NodeClaim", klog.KObj(nc)))
			continue
		}
		if cand != nil {
			candidates = append(candidates, cand)
		}
	}
	// Publish the ledger before selection so the scheduler and our budget both see in-flight migrations.
	c.crProvider.SetPendingMigrations(p.pending)

	// Orphaned nodes first since they're at drift risk, then oldest first.
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].caseLabel != candidates[j].caseLabel {
			return candidates[i].caseLabel == caseOrphaned
		}
		ti, tj := candidates[i].nodeClaim.CreationTimestamp, candidates[j].nodeClaim.CreationTimestamp
		if !ti.Equal(&tj) {
			return ti.Before(&tj)
		}
		return candidates[i].nodeClaim.Name < candidates[j].nodeClaim.Name
	})
	errs = append(errs, c.migrate(ctx, p, candidates)...)
	c.publishGauges(ctx, p)

	// Errors are per node, so one object we can't patch doesn't slow the pass down for every other node.
	errs = lo.Compact(errs)
	for _, err := range errs {
		if errors.IsConflict(err) {
			p.requeue = true
			continue
		}
		log.FromContext(ctx).Error(err, "failed reconciling capacity reservation state")
	}
	if p.requeue {
		return reconciler.Result{RequeueAfter: pendingRequeue}, nil
	}
	return reconciler.Result{RequeueAfter: pollInterval}, nil
}

// reconcileNodeClaim makes the NodeClaim's labels match its instance, advances a pending move, and returns the
// NodeClaim if it may be re-targeted in this pass.
//
//nolint:gocyclo
func (c *Controller) reconcileNodeClaim(ctx context.Context, p *pass, nc *karpv1.NodeClaim, byID map[string]*instance.Instance, migrating bool) (*candidate, error) {
	id, err := utils.ParseInstanceID(nc.Status.ProviderID)
	if err != nil {
		// Unlaunched NodeClaims don't hold slots: launches and migrations race for a free slot, first come first served.
		return nil, nil //nolint:nilerr
	}
	inst, ok := byID[id]
	target := nc.Annotations[v1.AnnotationCapacityReservationMigrationTarget]
	// A draining or briefly unlisted instance keeps its EC2 target, so its slot stays held.
	if !nc.DeletionTimestamp.IsZero() {
		if ok && inst.CapacityReservationState.CoveringID == "" {
			p.hold(target, id)
		}
		return nil, nil
	}
	if !ok {
		p.hold(target, id)
		return nil, nil
	}
	switch inst.CapacityType {
	case karpv1.CapacityTypeSpot:
		return nil, nil
	case karpv1.CapacityTypeReserved:
		return nil, c.reconcileCovered(ctx, p, nc, inst, target)
	}

	// EC2 doesn't cover the instance as reserved, so it must not stay labeled reserved past this pass.
	if target != "" {
		pending, err := c.reconcilePending(ctx, p, nc, inst, target, migrating)
		if err != nil {
			return nil, multierr.Combine(err, c.demote(ctx, nc))
		}
		if pending {
			// A move that lost its slot, for example to another cluster sharing the reservation, would otherwise wait in
			// a full target for as long as it stays full. Offer it to another reservation with a free slot instead.
			full, err := c.queuedBehindFull(ctx, p, nc, target)
			var cand *candidate
			if err == nil && full {
				cand, err = c.eligible(ctx, p, nc, inst, false, true)
			}
			return cand, multierr.Combine(err, c.demote(ctx, nc))
		}
	} else if err := c.holdUncovered(ctx, p, inst); err != nil {
		return nil, multierr.Combine(err, c.demote(ctx, nc))
	}
	reserved := nc.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved
	var cand *candidate
	if migrating {
		// Paused candidates are still found, so the waiting gauge shows the slots left idle; migrate doesn't move them.
		cand, err = c.eligible(ctx, p, nc, inst, reserved, false)
	}
	if cand != nil && reserved {
		// Re-target in this pass instead of demoting first; migrate demotes it if the move doesn't cover it.
		return cand, nil
	}
	// Nodes can still be labeled reserved after their NodeClaim was demoted.
	if err = multierr.Combine(err, c.demote(ctx, nc)); err != nil {
		return nil, err
	}
	return cand, nil
}

// reconcileCovered handles an instance EC2 covers as reserved: it relabels the NodeClaim reserved in the covering
// reservation when that's accurate and compatible, and clears any finished move.
func (c *Controller) reconcileCovered(ctx context.Context, p *pass, nc *karpv1.NodeClaim, inst *instance.Instance, target string) error {
	state := inst.CapacityReservationState
	if labeledReserved(nc, state.CoveringID) {
		if target == state.CoveringID {
			// A move was relabeled but its annotations weren't cleared, for example after a crash; finish it.
			_, err := c.complete(ctx, p, nc, inst, target, true)
			return err
		}
		if target != "" {
			c.finish(inst.ID, false)
			return c.clearTarget(ctx, nc)
		}
		return nil
	}
	// Only relabel instances covered by their own target, e.g. not through a resource group.
	if state.TargetID != state.CoveringID {
		return nil
	}
	_, err := c.complete(ctx, p, nc, inst, state.CoveringID, target != "")
	return err
}

// reconcilePending advances a move recorded in the annotations, and reports whether it's still pending.
func (c *Controller) reconcilePending(ctx context.Context, p *pass, nc *karpv1.NodeClaim, inst *instance.Instance, target string, migrating bool) (bool, error) {
	state := inst.CapacityReservationState
	if !migrating {
		// With the gate off nothing advances the ledger, so drop it; the instance's own target still holds its slot.
		c.finish(inst.ID, false)
		return false, multierr.Combine(c.clearTarget(ctx, nc), c.holdUncovered(ctx, p, inst))
	}
	if state.TargetID != target {
		if c.withinGrace(nc) {
			p.hold(target, inst.ID)
			return true, nil
		}
		// The Modify never landed or failed, or something else re-targeted the instance. The instance is the source of truth.
		c.finish(inst.ID, false)
		return false, multierr.Combine(c.clearTarget(ctx, nc), c.holdUncovered(ctx, p, inst))
	}
	active, err := c.isActive(ctx, p, target)
	if err != nil {
		// Stay conservative: an error must not release a slot this instance may hold.
		p.hold(target, inst.ID)
		return true, err
	}
	if !active {
		// The target died while pending; this is now the orphaned case.
		c.finish(inst.ID, false)
		return false, c.clearTarget(ctx, nc)
	}
	p.hold(target, inst.ID)
	if requestedAt, err := time.Parse(time.RFC3339, nc.Annotations[v1.AnnotationCapacityReservationMigrationRequestedAt]); err == nil {
		if pendingFor := c.clk.Since(requestedAt); pendingFor > stallThreshold {
			p.stalled++
			c.recorder.Publish(stalledEvent(nc, target, pendingFor))
		}
	}
	return true, nil
}

// holdUncovered holds a slot for an instance whose live target will cover it once a slot frees.
func (c *Controller) holdUncovered(ctx context.Context, p *pass, inst *instance.Instance) error {
	state := inst.CapacityReservationState
	if state.TargetID == "" || state.CoveringID != "" {
		return nil
	}
	active, err := c.isActive(ctx, p, state.TargetID)
	if err != nil {
		p.hold(state.TargetID, inst.ID)
		return err
	}
	if active {
		p.hold(state.TargetID, inst.ID)
	}
	return nil
}

func (c *Controller) withinGrace(nc *karpv1.NodeClaim) bool {
	requestedAt, err := time.Parse(time.RFC3339, nc.Annotations[v1.AnnotationCapacityReservationMigrationRequestedAt])
	return err == nil && c.clk.Since(requestedAt) < modifyVisibilityGrace
}

// complete relabels a NodeClaim covered by id reserved, if the EC2NodeClass selects id and the NodePool allows the
// labels, and reports whether it did.
//
// Pods don't block the relabel: the instance is already billed against the reservation, so the labels say so. A pod
// that requires other labels and landed during the move keeps running, and a Warning event names it so the user or
// descheduler can act. The NodePool still blocks, because labels its requirements reject would drift and replace the
// node, which migration must never cause; the node stays labeled on-demand with a NotRelabeled event instead.
//
//nolint:gocyclo
func (c *Controller) complete(ctx context.Context, p *pass, nc *karpv1.NodeClaim, inst *instance.Instance, id string, tracked bool) (bool, error) {
	nodes, err := nodeclaimutils.AllNodesForNodeClaim(ctx, c.kubeClient, nc)
	if err != nil {
		return false, err
	}
	nodeClass, err := c.nodeClass(ctx, p, nc)
	if err != nil {
		return false, err
	}
	reason := ""
	if nodeClass == nil || !adoptable(nodeClass, id) {
		reason = "the reservation is no longer selected by the EC2NodeClass"
	} else if ok, err := c.nodePoolAllows(ctx, p, nc, id); err != nil {
		return false, err
	} else if !ok {
		reason = "the NodePool doesn't allow the reserved labels"
	}
	if tracked || reason == "" {
		// EC2's count now includes this instance, but our cache won't until its next sync.
		c.crProvider.MarkMigrated(id, inst.ID)
	}
	if reason != "" {
		// The move can't be undone, so the labels say on-demand; a later pass relabels it once it is compatible.
		var errs []error
		if tracked {
			errs = append(errs, c.clearTarget(ctx, nc))
			c.recorder.Publish(notRelabeledEvent(nc, id, reason))
		}
		c.finish(inst.ID, false)
		return false, multierr.Combine(append(errs, c.demote(ctx, nc))...)
	}
	rejecting, err := c.podsRejecting(ctx, nodes, id)
	if err != nil {
		return false, err
	}
	err = c.relabel(ctx, nc, nodes, id, true)
	if errors.IsConflict(err) {
		// Another writer touched the NodeClaim since this pass read it; re-read it and relabel once more.
		if err = c.kubeClient.Get(ctx, client.ObjectKeyFromObject(nc), nc); err == nil {
			err = c.relabel(ctx, nc, nodes, id, true)
		}
	}
	if err != nil {
		return false, err
	}
	c.finish(inst.ID, true)
	c.recorder.Publish(completedEvent(nc, id))
	if len(rejecting) != 0 {
		c.recorder.Publish(podsRejectReservedEvent(nc, id, rejecting))
	}
	log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(nc), "capacity-reservation-id", id).Info("relabeled node reserved")
	return true, nil
}

// relabel labels the Nodes, then the NodeClaim, reserved in id. The Nodes go first so a failed NodeClaim patch retries
// both. With clear, it also drops the migration annotations.
func (c *Controller) relabel(ctx context.Context, nc *karpv1.NodeClaim, nodes []*corev1.Node, id string, clear bool) error {
	labels := reservedLabels(id)
	for _, node := range nodes {
		if !node.DeletionTimestamp.IsZero() || node.Labels[karpv1.NodeRegisteredLabelKey] != "true" {
			continue
		}
		stored := node.DeepCopy()
		node.Labels = lo.Assign(node.Labels, labels)
		if err := c.kubeClient.Patch(ctx, node, client.MergeFrom(stored)); client.IgnoreNotFound(err) != nil {
			return serrors.Wrap(fmt.Errorf("patching node, %w", err), "Node", klog.KObj(node))
		}
	}
	wasReserved := nc.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved
	stored := nc.DeepCopy()
	nc.Labels = lo.Assign(nc.Labels, labels)
	if clear {
		delete(nc.Annotations, v1.AnnotationCapacityReservationMigrationTarget)
		delete(nc.Annotations, v1.AnnotationCapacityReservationMigrationRequestedAt)
	}
	if err := c.kubeClient.Patch(ctx, nc, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("patching nodeclaim, %w", err))
	}
	if !wasReserved {
		c.countFlap(nc)
	}
	return nil
}

// countFlap counts a NodeClaim relabeled reserved soon after this controller relabeled it on-demand.
func (c *Controller) countFlap(nc *karpv1.NodeClaim) {
	if at, ok := c.demotedAt[nc.Name]; ok && c.clk.Since(at) < flapWindow {
		MigrationFlapsTotal.Inc(map[string]string{})
	}
	delete(c.demotedAt, nc.Name)
}

func labeledReserved(nc *karpv1.NodeClaim, id string) bool {
	return id != "" && nc.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved && nc.Labels[cloudprovider.ReservationIDLabel] == id
}

// finish forgets a move. When the node was relabeled, it records the latency for moves this controller made, and
// counts the rest as adopted.
func (c *Controller) finish(instanceID string, relabeled bool) {
	m, ok := c.moves[instanceID]
	delete(c.moves, instanceID)
	delete(c.usableSince, instanceID)
	if !relabeled {
		return
	}
	if !ok {
		MigrationCompletedTotal.Inc(map[string]string{caseLabel.Name: caseAdopted})
		return
	}
	MigrationCoverageDurationSeconds.Observe(c.clk.Since(m.usableSince).Seconds(), map[string]string{})
	MigrationCompletedTotal.Inc(map[string]string{caseLabel.Name: m.caseLabel})
}

// demote relabels a NodeClaim and its Nodes on-demand if they are labeled reserved.
//
//nolint:gocyclo
func (c *Controller) demote(ctx context.Context, nc *karpv1.NodeClaim) error {
	updated := false
	if nc.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved {
		stored := nc.DeepCopy()
		nc.Labels[karpv1.CapacityTypeLabelKey] = karpv1.CapacityTypeOnDemand
		for label := range cloudprovider.ReservedCapacityLabels {
			delete(nc.Labels, label)
		}
		if err := c.kubeClient.Patch(ctx, nc, client.MergeFrom(stored)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("patching nodeclaim, %w", err)
		}
		updated = true
	}
	// If the reservation expired before the NodeClaim became registered, there may not be a Node on the cluster.
	nodes, err := nodeclaimutils.AllNodesForNodeClaim(ctx, c.kubeClient, nc)
	if err != nil {
		return fmt.Errorf("listing nodes for nodeclaim, %w", err)
	}
	for _, n := range nodes {
		// Skip Nodes which haven't been registered since we still may not have synced labels.
		if !n.DeletionTimestamp.IsZero() || n.Labels[karpv1.NodeRegisteredLabelKey] != "true" || n.Labels[karpv1.CapacityTypeLabelKey] != karpv1.CapacityTypeReserved {
			continue
		}
		stored := n.DeepCopy()
		n.Labels[karpv1.CapacityTypeLabelKey] = karpv1.CapacityTypeOnDemand
		for label := range cloudprovider.ReservedCapacityLabels {
			delete(n.Labels, label)
		}
		if err := c.kubeClient.Patch(ctx, n, client.MergeFrom(stored)); client.IgnoreNotFound(err) != nil {
			return serrors.Wrap(fmt.Errorf("patching node, %w", err), "Node", klog.KObj(n))
		}
		updated = true
	}
	if updated {
		c.demotedAt[nc.Name] = c.clk.Now()
		log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(nc)).V(1).Info("relabeled node on-demand")
	}
	return nil
}

// adoptable reports whether id is a reservation the controller could have chosen, so the labels it writes are accurate.
func adoptable(nodeClass *v1.EC2NodeClass, id string) bool {
	return lo.ContainsBy(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation) bool {
		return cr.ID == id && cr.ReservationType == v1.CapacityReservationTypeDefault && !cr.Interruptible
	})
}

func reservedLabels(reservationID string) map[string]string {
	return map[string]string{
		karpv1.CapacityTypeLabelKey:              karpv1.CapacityTypeReserved,
		cloudprovider.ReservationIDLabel:         reservationID,
		v1.LabelCapacityReservationType:          string(v1.CapacityReservationTypeDefault),
		v1.LabelCapacityReservationInterruptible: strconv.FormatBool(false),
	}
}

// eligible returns the NodeClaim as a migration candidate with the reservations it could be re-targeted at, ignoring
// capacity and pods, or nil if it can't move. A queued instance targets a live reservation that EC2 reports full; it
// may only move to another reservation.
//
//nolint:gocyclo
func (c *Controller) eligible(ctx context.Context, p *pass, nc *karpv1.NodeClaim, inst *instance.Instance, reserved, queued bool) (*candidate, error) {
	if !reserved && nc.Labels[karpv1.CapacityTypeLabelKey] != karpv1.CapacityTypeOnDemand {
		return nil, nil
	}
	if !nc.StatusConditions().Get(karpv1.ConditionTypeLaunched).IsTrue() ||
		!nc.StatusConditions().Get(karpv1.ConditionTypeRegistered).IsTrue() ||
		!nc.StatusConditions().Get(karpv1.ConditionTypeInitialized).IsTrue() {
		return nil, nil
	}
	denied := false
	if b, ok := c.backoff[inst.ID]; ok && c.clk.Now().Before(b.next) {
		if !b.unauthorized {
			return nil, nil
		}
		denied = true
	}
	state := inst.CapacityReservationState
	if inst.State != ec2types.InstanceStateNameRunning || inst.CapacityType != karpv1.CapacityTypeOnDemand ||
		state.Lifecycle == ec2types.InstanceLifecycleTypeCapacityBlock || state.Lifecycle == ec2types.InstanceLifecycleTypeInterruptibleCapacityReservation ||
		state.Lifecycle == ec2types.InstanceLifecycleTypeSpot || state.CoveringID != "" {
		return nil, nil
	}
	var migrationCase string
	switch {
	case state.TargetID == "" && state.Preference == ec2types.CapacityReservationPreferenceNone:
		migrationCase = caseOnDemand
	case state.TargetID != "":
		active, err := c.isActive(ctx, p, state.TargetID)
		if err != nil || (active && !queued) {
			return nil, err
		}
		migrationCase = lo.Ternary(active, caseOnDemand, caseOrphaned)
	case state.Preference == ec2types.CapacityReservationPreferenceOpen:
		p.ineligible[reasonPreferenceOpen]++
		return nil, nil
	default:
		return nil, nil
	}
	if reserved {
		migrationCase = caseOrphaned
	}
	if _, ok := nc.Labels[karpv1.NodePoolLabelKey]; !ok {
		p.ineligible[reasonStandalone]++
		return nil, nil
	}
	nodeClass, err := c.nodeClass(ctx, p, nc)
	if err != nil || nodeClass == nil || len(nodeClass.Status.CapacityReservations) == 0 {
		return nil, err
	}
	reservations, err := c.compatibleReservations(ctx, p, nodeClass, inst, state.TargetID)
	if err != nil {
		return nil, err
	}
	if len(reservations) == 0 {
		p.ineligible[reasonNoCompatibleCR]++
		return nil, nil
	}
	return &candidate{nodeClaim: nc, instance: inst, caseLabel: migrationCase, reservations: reservations, reserved: reserved, denied: denied}, nil
}

// prepare returns the candidate's reservations that have a free slot and that its NodePool and pods allow, or none.
// Capacity is checked first, so a full reservation doesn't list every node's pods every pass.
func (c *Controller) prepare(ctx context.Context, p *pass, cand *candidate) ([]string, map[string]int, error) {
	nc := cand.nodeClaim
	// The ledger-adjusted count already excludes slots claimed earlier in this pass.
	budgets := lo.SliceToMap(cand.reservations, func(id string) (string, int) { return id, c.crProvider.GetAvailableInstanceCount(id) })
	reservations := lo.Filter(cand.reservations, func(id string, _ int) bool { return budgets[id] > 0 })
	if len(reservations) == 0 {
		p.ineligible[reasonNoCapacity]++
		return nil, nil, nil
	}
	node, err := nodeclaimutils.NodeForNodeClaim(ctx, c.kubeClient, nc)
	if err != nil {
		return nil, nil, client.IgnoreNotFound(nodeclaimutils.IgnoreNodeNotFoundError(nodeclaimutils.IgnoreDuplicateNodeError(err)))
	}
	if !node.DeletionTimestamp.IsZero() || lo.ContainsBy(node.Spec.Taints, func(t corev1.Taint) bool { return t.MatchTaint(&karpv1.DisruptedNoScheduleTaint) }) {
		return nil, nil, nil
	}
	if nc.StatusConditions().Get(karpv1.ConditionTypeConsolidatable).IsTrue() {
		pods, err := nodeutils.GetPods(ctx, c.kubeClient, node.Name)
		if err != nil {
			return nil, nil, err
		}
		// Consolidation is about to delete an empty node, so moving it only spends a call and a slot.
		if !lo.ContainsBy(pods, podutils.IsReschedulable) {
			p.ineligible[reasonEmpty]++
			return nil, nil, nil
		}
	}
	reservations, reason, err := c.filterCompatible(ctx, p, nc, []*corev1.Node{node}, reservations)
	if err != nil {
		return nil, nil, err
	}
	if len(reservations) == 0 && reason != "" {
		p.ineligible[reason]++
	}
	return reservations, budgets, nil
}

// nodePoolAllows reports whether the NodePool's requirements accept the NodeClaim labeled reserved in id. It's the same
// check as core requirements drift, so a relabel it allows can't drift the node.
func (c *Controller) nodePoolAllows(ctx context.Context, p *pass, nc *karpv1.NodeClaim, id string) (bool, error) {
	nodePool, err := c.nodePool(ctx, p, nc)
	if err != nil || nodePool == nil {
		return false, err
	}
	reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodePool.Spec.Template.Spec.Requirements...)
	return scheduling.NewLabelRequirements(lo.Assign(nc.Labels, reservedLabels(id))).Compatible(reqs) == nil, nil
}

// podsRejecting returns the namespace/name of pods on the nodes whose required node affinity rejects the labels reserved in id.
func (c *Controller) podsRejecting(ctx context.Context, nodes []*corev1.Node, id string) ([]string, error) {
	var names []string
	for _, node := range nodes {
		pods, err := nodeutils.GetPods(ctx, c.kubeClient, node.Name)
		if err != nil {
			return nil, err
		}
		synthetic := &corev1.Node{ObjectMeta: node.ObjectMeta}
		synthetic.Labels = lo.Assign(node.Labels, reservedLabels(id))
		for _, pod := range pods {
			if podutils.IsOwnedByNode(pod) || podutils.IsTerminal(pod) {
				continue
			}
			if ok, err := nodeaffinity.GetRequiredNodeAffinity(pod).Match(synthetic); err != nil || !ok {
				names = append(names, pod.Namespace+"/"+pod.Name)
			}
		}
	}
	sort.Strings(names)
	return names, nil
}

// filterCompatible keeps the reservations whose labels neither the NodePool nor any pod on the nodes rejects, else returns why.
func (c *Controller) filterCompatible(ctx context.Context, p *pass, nc *karpv1.NodeClaim, nodes []*corev1.Node, ids []string) ([]string, string, error) {
	nodePool, err := c.nodePool(ctx, p, nc)
	if err != nil || nodePool == nil {
		return nil, "", err
	}
	nodePoolReqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodePool.Spec.Template.Spec.Requirements...)
	// Same check as core requirements drift, so relabeling can't drift the node.
	ids = lo.Filter(ids, func(id string, _ int) bool {
		return scheduling.NewLabelRequirements(lo.Assign(nc.Labels, reservedLabels(id))).Compatible(nodePoolReqs) == nil
	})
	if len(ids) == 0 {
		return nil, reasonNodePoolIncompatible, nil
	}
	for _, node := range nodes {
		pods, err := nodeutils.GetPods(ctx, c.kubeClient, node.Name)
		if err != nil {
			return nil, "", err
		}
		// The DaemonSet controller deletes pods whose required affinity stops matching, so they count too.
		pods = lo.Filter(pods, func(pod *corev1.Pod, _ int) bool { return !podutils.IsOwnedByNode(pod) && !podutils.IsTerminal(pod) })
		ids = lo.Filter(ids, func(id string, _ int) bool {
			synthetic := &corev1.Node{ObjectMeta: node.ObjectMeta}
			synthetic.Labels = lo.Assign(node.Labels, reservedLabels(id))
			return lo.EveryBy(pods, func(pod *corev1.Pod) bool {
				ok, err := nodeaffinity.GetRequiredNodeAffinity(pod).Match(synthetic)
				return err == nil && ok
			})
		})
		if len(ids) == 0 {
			return nil, reasonPodIncompatible, nil
		}
	}
	return ids, "", nil
}

// compatibleReservations returns the NodeClass's reservations the instance can be re-targeted at, ignoring capacity.
//
//nolint:gocyclo
func (c *Controller) compatibleReservations(ctx context.Context, p *pass, nodeClass *v1.EC2NodeClass, inst *instance.Instance, source string) ([]string, error) {
	raw, err := c.rawReservations(ctx, p, nodeClass)
	if err != nil {
		return nil, err
	}
	// An unknown platform could pick a reservation EC2 won't match, and the move can't be undone.
	if inst.CapacityReservationState.Platform == "" {
		return nil, nil
	}
	return lo.FilterMap(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation, _ int) (string, bool) {
		if cr.ReservationType != v1.CapacityReservationTypeDefault || cr.Interruptible || cr.State != v1.CapacityReservationStateActive ||
			cr.InstanceType != string(inst.Type) || cr.AvailabilityZone != inst.Zone || cr.ID == source {
			return "", false
		}
		if cr.EndTime != nil && cr.EndTime.Time.Before(c.clk.Now().Add(minRemainingLifetime)) {
			return "", false
		}
		p.endTimes[cr.ID] = nil
		if cr.EndTime != nil {
			p.endTimes[cr.ID] = lo.ToPtr(cr.EndTime.Time)
		}
		r, ok := raw[cr.ID]
		// EC2 doesn't validate placement group or Outpost on Modify, so such a target might never cover the instance.
		if !ok || r.State != ec2types.CapacityReservationStateActive || r.PlacementGroupArn != nil || r.OutpostArn != nil ||
			string(r.InstancePlatform) != inst.CapacityReservationState.Platform ||
			string(lo.Ternary(r.Tenancy == "", ec2types.CapacityReservationTenancyDefault, r.Tenancy)) != inst.Tenancy {
			return "", false
		}
		return cr.ID, true
	}), nil
}

// rawReservations returns the EC2 view of the reservations the EC2NodeClass selects, once per pass.
func (c *Controller) rawReservations(ctx context.Context, p *pass, nodeClass *v1.EC2NodeClass) (map[string]*ec2types.CapacityReservation, error) {
	if raw, ok := p.raw[nodeClass.Name]; ok {
		return raw, nil
	}
	reservations, err := c.crProvider.List(ctx, nodeClass.Spec.CapacityReservationSelectorTerms...)
	if err != nil {
		return nil, fmt.Errorf("listing capacity reservations, %w", err)
	}
	raw := lo.KeyBy(reservations, func(r *ec2types.CapacityReservation) string { return lo.FromPtr(r.CapacityReservationId) })
	p.raw[nodeClass.Name] = raw
	return raw, nil
}

// queuedBehindFull reports whether a move past the visibility grace is still uncovered because EC2 reports its target
// full. It reads EC2's count rather than the ledger, which also counts this instance's own hold.
func (c *Controller) queuedBehindFull(ctx context.Context, p *pass, nc *karpv1.NodeClaim, target string) (bool, error) {
	if c.withinGrace(nc) {
		return false, nil
	}
	nodeClass, err := c.nodeClass(ctx, p, nc)
	if err != nil || nodeClass == nil {
		return false, err
	}
	raw, err := c.rawReservations(ctx, p, nodeClass)
	if err != nil {
		return false, err
	}
	r, ok := raw[target]
	return ok && lo.FromPtr(r.AvailableInstanceCount) <= 0, nil
}

// migrate re-targets candidates at a reservation with a free slot, then checks coverage and relabels the covered ones in
// the same pass. Labels never change before EC2 reports coverage. A candidate still labeled reserved is demoted unless it
// ends the pass covered in its new reservation.
//
//nolint:gocyclo
func (c *Controller) migrate(ctx context.Context, p *pass, candidates []*candidate) []error {
	var errs []error
	var issued []*candidate
	stopped := false
	for _, cand := range candidates {
		nc, inst := cand.nodeClaim, cand.instance
		if cand.denied || c.clk.Now().Before(c.unauthorizedUntil) {
			if lo.SomeBy(cand.reservations, func(id string) bool { return c.crProvider.GetAvailableInstanceCount(id) > 0 }) {
				p.waiting[waitingUnauthorized]++
			}
			continue
		}
		reservations, budgets, err := c.prepare(ctx, p, cand)
		if err != nil || len(reservations) == 0 {
			errs = append(errs, err)
			continue
		}
		p.usable.Insert(inst.ID)
		if _, ok := c.usableSince[inst.ID]; !ok {
			c.usableSince[inst.ID] = p.start
		}
		if stopped || !c.waitForModify(ctx) {
			p.waiting[lo.Ternary(!stopped, waitingDisabled, lo.Ternary(c.clk.Now().Before(c.unauthorizedUntil), waitingUnauthorized, waitingStopped))]++
			continue
		}
		sort.SliceStable(reservations, func(i, j int) bool {
			// Prefer the reservation that lasts longest, so the node isn't orphaned again soon.
			if ei, ej := p.endTimes[reservations[i]], p.endTimes[reservations[j]]; !lo.FromPtr(ei).Equal(lo.FromPtr(ej)) {
				return ei == nil || (ej != nil && ei.After(*ej))
			}
			if budgets[reservations[i]] != budgets[reservations[j]] {
				return budgets[reservations[i]] > budgets[reservations[j]]
			}
			return reservations[i] < reservations[j]
		})
		target := reservations[0]
		// Check the permission before writing any intent, so missing IAM leaves no trace on the NodeClaim.
		if ok, stop, err := c.checkPermission(ctx, p, cand, target); !ok {
			errs = append(errs, err)
			p.waiting[lo.Ternary(c.clk.Now().Before(c.unauthorizedUntil), waitingUnauthorized, waitingStopped)]++
			stopped = stop
			continue
		}
		// Record intent first so a crash after the call still leaves durable state for the ledger.
		if err := c.setTarget(ctx, nc, target); err != nil {
			if !errors.IsConflict(err) {
				c.backOff(inst.ID)
			}
			errs = append(errs, client.IgnoreNotFound(err))
			continue
		}
		nodes, err := nodeclaimutils.AllNodesForNodeClaim(ctx, c.kubeClient, nc)
		if err != nil {
			errs = append(errs, err, c.clearTarget(ctx, nc))
			continue
		}
		// Pods that landed since the eligibility check still block the move. After the call they no longer can: the
		// labels then follow EC2.
		if ids, _, err := c.filterCompatible(ctx, p, nc, nodes, []string{target}); err != nil || len(ids) == 0 {
			errs = append(errs, err, c.clearTarget(ctx, nc))
			continue
		}
		c.modifies = append(c.modifies, c.clk.Now())
		err = c.instanceProvider.ModifyCapacityReservationTarget(ctx, inst.ID, target)
		logger := log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(nc), "capacity-reservation-id", target)
		if err == nil || ambiguous(err) {
			p.hold(target, inst.ID)
			c.crProvider.SetPendingMigrations(p.pending)
			c.moves[inst.ID] = move{caseLabel: cand.caseLabel, usableSince: c.usableSince[inst.ID]}
			issued = append(issued, cand)
		}
		if err == nil {
			delete(c.backoff, inst.ID)
			MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: resultSuccess, caseLabel.Name: cand.caseLabel})
			c.recorder.Publish(startedEvent(nc, target))
			logger.Info("re-targeted instance at capacity reservation")
			continue
		}
		if ambiguous(err) {
			// EC2 may have applied it: keep the annotation and hold, leave the labels on-demand, and let a later
			// DescribeInstances decide.
			MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: resultUnknown, caseLabel.Name: cand.caseLabel})
			c.backOff(inst.ID)
			c.recorder.Publish(failedEvent(nc, target, err))
			logger.Error(err, "failed re-targeting instance at capacity reservation, outcome unknown")
			stopped = true
			continue
		}
		// A definite failure changed nothing in EC2, and no label was touched.
		errs = append(errs, c.clearTarget(ctx, nc))
		switch {
		case cloudprovider.IsNodeClaimNotFoundError(err):
		case awserrors.IsUnauthorizedOperationError(err):
			MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: resultUnauthorized, caseLabel.Name: cand.caseLabel})
			stopped = c.unauthorized(ctx, p, nc, inst.ID, err)
		case awserrors.IsRateLimitedError(err):
			MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: resultThrottled, caseLabel.Name: cand.caseLabel})
			stopped = true
		default:
			_, isAPIErr := lo.ErrorsAs[smithy.APIError](err)
			MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: lo.Ternary(isAPIErr, resultClientError, resultError), caseLabel.Name: cand.caseLabel})
			c.backOff(inst.ID)
			c.recorder.Publish(failedEvent(nc, target, err))
			logger.Error(err, "failed re-targeting instance at capacity reservation")
		}
	}
	relabeled := sets.New[string]()
	if len(issued) != 0 {
		errs = append(errs, c.checkCoverage(ctx, p, issued, relabeled)...)
	}
	// An orphan still labeled reserved goes straight to its new reservation when covered by the poll; otherwise EC2
	// doesn't cover it, so it's demoted now and relabeled once the move lands.
	for _, cand := range candidates {
		if cand.reserved && !relabeled.Has(cand.instance.ID) {
			errs = append(errs, c.demote(ctx, cand.nodeClaim))
		}
	}
	for id := range c.usableSince {
		if _, ok := c.moves[id]; !ok && !p.usable.Has(id) {
			delete(c.usableSince, id)
		}
	}
	return errs
}

// checkCoverage re-reads the instances moved in this pass shortly after the calls, and relabels the covered ones. The
// rest stay labeled as they were, with the annotation and hold, until a later pass sees coverage or the grace ends.
func (c *Controller) checkCoverage(ctx context.Context, p *pass, issued []*candidate, relabeled sets.Set[string]) []error {
	c.clk.Sleep(CoveragePollDelay)
	// The NodePool may have changed while the calls ran; the relabel must not drift the node, so re-read it.
	p.nodePools = map[string]*karpv1.NodePool{}
	instances := make([]*instance.Instance, len(issued))
	getErrs := make([]error, len(issued))
	workqueue.ParallelizeUntil(ctx, len(issued), len(issued), func(i int) {
		instances[i], getErrs[i] = c.instanceProvider.Get(ctx, issued[i].instance.ID, instance.SkipCache)
	})
	var errs []error
	for i, cand := range issued {
		target := cand.nodeClaim.Annotations[v1.AnnotationCapacityReservationMigrationTarget]
		inst := instances[i]
		if getErrs[i] != nil || inst.CapacityType != karpv1.CapacityTypeReserved || inst.CapacityReservationState.CoveringID != target ||
			inst.CapacityReservationState.TargetID != target {
			errs = append(errs, cloudprovider.IgnoreNodeClaimNotFoundError(getErrs[i]))
			p.requeue = true
			continue
		}
		ok, err := c.complete(ctx, p, cand.nodeClaim, inst, target, true)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			relabeled.Insert(inst.ID)
			p.pending[target].Delete(inst.ID)
		}
	}
	c.crProvider.SetPendingMigrations(p.pending)
	return errs
}

// ambiguous reports whether a failed Modify may still have been applied by EC2.
func ambiguous(err error) bool {
	if stderrors.Is(err, instance.ErrModifyNotAttempted) || cloudprovider.IsNodeClaimNotFoundError(err) ||
		awserrors.IsUnauthorizedOperationError(err) || awserrors.IsRateLimitedError(err) {
		return false
	}
	apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
	if !ok {
		return true
	}
	if resp, ok := lo.ErrorsAs[interface {
		error
		HTTPStatusCode() int
	}](err); ok && resp.HTTPStatusCode() >= 500 {
		return true
	}
	return serverErrorCodes.Has(apiErr.ErrorCode())
}

func (p *pass) hold(target, instanceID string) {
	if target == "" {
		return
	}
	if p.pending[target] == nil {
		p.pending[target] = sets.New[string]()
	}
	p.pending[target].Insert(instanceID)
}

func (c *Controller) backOff(instanceID string) {
	delay := initialBackoff
	if b, ok := c.backoff[instanceID]; ok {
		delay = min(b.delay*2, maxBackoff)
	}
	c.backoff[instanceID] = backoffEntry{next: c.clk.Now().Add(delay), delay: delay}
}

func (c *Controller) prune(instances map[string]*instance.Instance) {
	for name, at := range c.demotedAt {
		if c.clk.Since(at) >= flapWindow {
			delete(c.demotedAt, name)
		}
	}
	for id := range c.backoff {
		if _, ok := instances[id]; !ok {
			delete(c.backoff, id)
		}
	}
	for id := range c.moves {
		if _, ok := instances[id]; !ok {
			delete(c.moves, id)
		}
	}
	for id := range c.usableSince {
		if _, ok := instances[id]; !ok {
			delete(c.usableSince, id)
		}
	}
}

func (c *Controller) setTarget(ctx context.Context, nc *karpv1.NodeClaim, target string) error {
	stored := nc.DeepCopy()
	nc.Annotations = lo.Assign(nc.Annotations, map[string]string{
		v1.AnnotationCapacityReservationMigrationTarget:      target,
		v1.AnnotationCapacityReservationMigrationRequestedAt: c.clk.Now().UTC().Format(time.RFC3339),
	})
	if err := c.kubeClient.Patch(ctx, nc, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("annotating nodeclaim, %w", err)
	}
	return nil
}

func (c *Controller) clearTarget(ctx context.Context, nc *karpv1.NodeClaim) error {
	if _, ok := nc.Annotations[v1.AnnotationCapacityReservationMigrationTarget]; !ok {
		if _, ok := nc.Annotations[v1.AnnotationCapacityReservationMigrationRequestedAt]; !ok {
			return nil
		}
	}
	stored := nc.DeepCopy()
	delete(nc.Annotations, v1.AnnotationCapacityReservationMigrationTarget)
	delete(nc.Annotations, v1.AnnotationCapacityReservationMigrationRequestedAt)
	if err := c.kubeClient.Patch(ctx, nc, client.MergeFrom(stored)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("removing nodeclaim annotations, %w", err)
	}
	return nil
}

// checkPermission dry-runs the Modify call for the first move after permissionCheckTTL, so a missing permission is
// found before any intent is written. It reports whether the move may go ahead, and whether the pass should stop.
func (c *Controller) checkPermission(ctx context.Context, p *pass, cand *candidate, target string) (bool, bool, error) {
	if c.clk.Now().Before(c.authorizedUntil) {
		return true, false, nil
	}
	err := c.instanceProvider.CheckModifyCapacityReservationTarget(ctx, cand.instance.ID, target)
	if err == nil {
		MigrationPermissionChecksTotal.Inc(map[string]string{permissionLabel.Name: permissionAuthorized})
		c.authorizedUntil = c.clk.Now().Add(permissionCheckTTL)
		return true, false, nil
	}
	if awserrors.IsUnauthorizedOperationError(err) {
		MigrationPermissionChecksTotal.Inc(map[string]string{permissionLabel.Name: permissionUnauthorized})
		return false, c.unauthorized(ctx, p, cand.nodeClaim, cand.instance.ID, err), nil
	}
	MigrationPermissionChecksTotal.Inc(map[string]string{permissionLabel.Name: permissionError})
	return false, true, fmt.Errorf("checking permission to modify instance capacity reservation attributes, %w", err)
}

// unauthorized backs off an instance the controller may not modify, tells the customer, and pauses migration for every
// node once unauthorizedBeforePause instances in one pass were denied. It reports whether migration paused.
func (c *Controller) unauthorized(ctx context.Context, p *pass, nc *karpv1.NodeClaim, instanceID string, err error) bool {
	c.backoff[instanceID] = backoffEntry{next: c.clk.Now().Add(unauthorizedBackoff), delay: unauthorizedBackoff, unauthorized: true}
	c.authorizedUntil = time.Time{}
	p.unauthorized++
	if nodeClass, _ := c.nodeClass(ctx, p, nc); nodeClass != nil {
		c.recorder.Publish(unauthorizedEvent(nodeClass, unauthorizedBackoff))
	}
	c.recorder.Publish(unauthorizedEvent(nc, unauthorizedBackoff))
	paused := p.unauthorized >= unauthorizedBeforePause
	if paused {
		c.unauthorizedUntil = c.clk.Now().Add(unauthorizedBackoff)
	}
	log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(nc), "paused-all", paused).Error(err, "missing permission ec2:ModifyInstanceCapacityReservationAttributes, pausing capacity reservation migration", "duration", unauthorizedBackoff)
	return paused
}

// isActive reports whether a reservation is still active; List returns active, unexpired reservations only.
func (c *Controller) isActive(ctx context.Context, p *pass, id string) (bool, error) {
	if active, ok := p.active[id]; ok {
		return active, nil
	}
	reservations, err := c.crProvider.List(ctx, v1.CapacityReservationSelectorTerm{ID: id})
	if err != nil {
		return false, fmt.Errorf("getting capacity reservation, %w", err)
	}
	p.active[id] = lo.ContainsBy(reservations, func(r *ec2types.CapacityReservation) bool { return lo.FromPtr(r.CapacityReservationId) == id })
	return p.active[id], nil
}

func (c *Controller) nodeClass(ctx context.Context, p *pass, nc *karpv1.NodeClaim) (*v1.EC2NodeClass, error) {
	name := nc.Spec.NodeClassRef.Name
	if nodeClass, ok := p.nodeClasses[name]; ok {
		return nodeClass, nil
	}
	nodeClass := &v1.EC2NodeClass{}
	if err := c.kubeClient.Get(ctx, types.NamespacedName{Name: name}, nodeClass); err != nil {
		if errors.IsNotFound(err) {
			p.nodeClasses[name] = nil
			return nil, nil
		}
		return nil, fmt.Errorf("getting ec2nodeclass, %w", err)
	}
	p.nodeClasses[name] = nodeClass
	return nodeClass, nil
}

func (c *Controller) nodePool(ctx context.Context, p *pass, nc *karpv1.NodeClaim) (*karpv1.NodePool, error) {
	name, ok := nc.Labels[karpv1.NodePoolLabelKey]
	if !ok {
		return nil, nil
	}
	if nodePool, ok := p.nodePools[name]; ok {
		return nodePool, nil
	}
	nodePool := &karpv1.NodePool{}
	if err := c.kubeClient.Get(ctx, types.NamespacedName{Name: name}, nodePool); err != nil {
		if errors.IsNotFound(err) {
			p.nodePools[name] = nil
			return nil, nil
		}
		return nil, fmt.Errorf("getting nodepool, %w", err)
	}
	p.nodePools[name] = nodePool
	return nodePool, nil
}

// publishGauges sets every series in place, so a scrape never sees a series missing between a reset and a set.
func (c *Controller) publishGauges(ctx context.Context, p *pass) {
	published := sets.New[string]()
	for id, instances := range p.pending {
		if instances.Len() != 0 {
			MigrationPending.Set(float64(instances.Len()), map[string]string{reservationIDLabel.Name: id})
			published.Insert(id)
		}
	}
	for id := range c.publishedPending.Difference(published) {
		MigrationPending.Delete(map[string]string{reservationIDLabel.Name: id})
	}
	c.publishedPending = published
	for _, reason := range []string{reasonPreferenceOpen, reasonPodIncompatible, reasonNodePoolIncompatible, reasonNoCapacity, reasonNoCompatibleCR, reasonStandalone, reasonEmpty} {
		MigrationIneligible.Set(float64(p.ineligible[reason]), map[string]string{reasonLabel.Name: reason})
	}
	MigrationStalled.Set(float64(p.stalled), map[string]string{})
	enabled := MigrationEnabled(ctx)
	MigrationPaused.Set(lo.Ternary(enabled && c.clk.Now().Before(c.unauthorizedUntil), 1.0, 0.0), map[string]string{pausedLabel.Name: pausedUnauthorized})
	MigrationPaused.Set(lo.Ternary(enabled && options.FromContext(ctx).CapacityReservationMigrationMaxModifyPerSecond <= 0, 1.0, 0.0), map[string]string{pausedLabel.Name: pausedDisabled})
	for _, reason := range []string{waitingUnauthorized, waitingDisabled, waitingStopped} {
		MigrationWaiting.Set(float64(p.waiting[reason]), map[string]string{waitingLabel.Name: reason})
	}
}

// waitForModify blocks until another Modify call fits under the per-second limit. It returns false when the limit is 0,
// which pauses migration.
func (c *Controller) waitForModify(ctx context.Context) bool {
	limit := options.FromContext(ctx).CapacityReservationMigrationMaxModifyPerSecond
	if limit <= 0 {
		return false
	}
	for {
		cutoff := c.clk.Now().Add(-time.Second)
		c.modifies = lo.Filter(c.modifies, func(t time.Time, _ int) bool { return t.After(cutoff) })
		if len(c.modifies) < limit {
			return true
		}
		c.clk.Sleep(c.modifies[0].Sub(cutoff))
	}
}
