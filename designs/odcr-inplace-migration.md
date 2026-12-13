# In-place ODCR Migration RFC

## Overview

When a customer buys an On-Demand Capacity Reservation (ODCR), they want their running on-demand nodes billed against it right away.

Today Karpenter only uses ODCRs for new launches. Running on-demand nodes never move into a newly selected or newly freed ODCR, so the customer pays for idle reserved slots and for their existing on-demand nodes at the same time. Only consolidation can use the slot, by replacing nodes.

With migration, Karpenter moves running on-demand nodes into a selected ODCR in place. No pods or nodes restart. Karpenter calls EC2 `ModifyInstanceCapacityReservationAttributes`, which changes which ODCR an instance bills against and nothing else.

We assume customers care most about:
- **Billing:** an on-demand node that fits a selected ODCR should be billed against it as soon as possible.
- **ODCRs just work with Karpenter:** Karpenter takes every ODCR saving it can, given how the NodePool and EC2NodeClass are configured.
- **Time to re-cover:** the main measure is how long it takes, after an ODCR expires or is cancelled, to move its nodes into another compatible ODCR.

![Old vs new chain of events for the reservation label controller](./images/odcr-inplace-migration-label-controller.png)

## User Experience

**1. Create a NodePool and EC2NodeClass.**

```yaml
kind: NodePool
spec:
  template:
    spec:
      ...
      requirements:
        - key: karpenter.sh/capacity-type
          operator: In
          values: ["reserved", "on-demand"]   # reserved must be allowed
---
kind: EC2NodeClass
spec:
  ...
  capacityReservationSelectorTerms:
    - tags:
        team: demo                           # any ODCR with this tag is eligible
```

**2. Start a workload.** It lands on on-demand because there is no ODCR yet.

**3. Buy an ODCR that fits the node, and tag it so the EC2NodeClass selects it.**

```
$ aws ec2 create-capacity-reservation --instance-type m5.large ... \
    --tag-specifications 'ResourceType=capacity-reservation,Tags=[{Key=team,Value=demo}]'
```

**4. The node moves.** Karpenter sees the new ODCR on its next refresh (about 1 min) and re-targets the running instance. Once EC2 confirms coverage, a few seconds later, the node is relabeled.

```
$ kubectl get nodes -L karpenter.sh/capacity-type,karpenter.k8s.aws/capacity-reservation-id
NAME                                      CAPACITY-TYPE   CAPACITY-RESERVATION-ID
ip-10-0-1-23.us-west-2.compute.internal   reserved        cr-0123456789abcdef0

$ kubectl get events
Normal  CapacityReservationMigrationStarted    Re-targeted instance at capacity reservation cr-0123456789abcdef0
Normal  CapacityReservationMigrationCompleted  Instance is covered by capacity reservation cr-0123456789abcdef0, relabeled reserved
```

**5. Optional: cancel the ODCR, to simulate one expiring.** Within about a minute the node is relabeled `on-demand` and keeps running. If another selected ODCR fits, it moves there instead.

```
$ aws ec2 cancel-capacity-reservation --capacity-reservation-id cr-0123456789abcdef0
```

Events:
- The NodeClaim gets `CapacityReservationMigrationStarted`, then `CapacityReservationMigrationCompleted`.
- If EC2 rejects the move, the NodeClaim gets `CapacityReservationMigrationFailed` with EC2's reason.
- If the controller can't call Modify, the EC2NodeClass and NodeClaim get a Warning `CapacityReservationMigrationUnauthorized`.

## Design Requirements

1. No workload or node disruption.
2. Migration happens within a documented time of a slot becoming usable, when all of these hold:
   - the EC2NodeClass selects the ODCR;
   - the NodePool allows `reserved`;
   - every pod on the node accepts `reserved` and the ODCR's labels;
   - the instance matches the ODCR's type, zone, platform and tenancy.
3. The `reserved` label means EC2 bills the instance against that ODCR. It never leads EC2 coverage.
4. Rolling back to any supported release doesn't disrupt migrated nodes.
5. Clusters in the same account behave well despite shared EC2 API limits.
6. Reuse the existing ODCR opt-in: NodePool requirements plus EC2NodeClass selector terms. No new API field.

## Design Decisions

1. **On by default once the feature gate graduates, with no opt-out field.** Customers opt in per ODCR through selectors. The gotchas below are documented instead.
2. **Label after coverage.** Karpenter relabels the node `reserved` only after EC2 confirms the instance is covered by the target ODCR. There's no taint. A failed, ambiguous or slow Modify leaves the node `on-demand`, so labels never flap back.
   - **Tradeoff:** a pod that requires `on-demand` can land on the node while it moves. Pod constraints apply at launch, not for the node's lifetime. Customers who need lifetime constraints can target specific NodePools, or use descheduler.
   - **Why not a taint:** a taint has the same race and flaps taints instead of labels.
3. **Don't coordinate migration with provisioning or consolidation.** Free slots go first come, first served across launches, moves and other clusters, as in EC2 today. Coordinating would need state shared across controllers.
4. **One owner for reservation labels.** The `capacityreservation.capacitytype` controller sets the capacity-type and reservation labels on every node and NodeClaim from one DescribeInstances snapshot per pass, so migration, demotion and drift don't race.
5. **Rollback safe.** Modify sends `capacity-reservations-only` plus the target, the same shape as a reserved launch, so older releases keep migrated nodes labeled `reserved`.

## How it works

The controller runs every minute, and 5 s after a move that EC2 hasn't covered yet. Each pass:

1. Reads all NodeClaims and one DescribeInstances snapshot.
2. Sets labels from EC2: `reserved` only when EC2 covers the instance with an ODCR the EC2NodeClass selects, otherwise `on-demand`.
3. Picks nodes that can move, oldest first, and the ODCR that lasts longest. ODCRs ending within 1 h are skipped.
4. For each move:
   1. Checks permission with a Modify dry run. A successful check is trusted for 5 min.
   2. Writes the target as a NodeClaim annotation. That holds the slot, so launches and other moves don't take it.
   3. Re-checks the NodePool and pods.
   4. Calls Modify, paced at `CAPACITY_RESERVATION_MIGRATION_MAX_MODIFY_PER_SECOND` (default 5).
5. About 3 s after the calls, reads the moved instances by ID:
   - **Covered by the target:** relabels the Node and NodeClaim `reserved` in the same pass, clears the annotation, emits `Completed`.
   - **Not covered yet:** stays `on-demand`, keeps the annotation and the hold, and retries in 5 s. After 5 min without coverage, the annotation is cleared.

**Orphans.** A node labeled `reserved` whose ODCR is gone is re-targeted in the same pass. If the new ODCR covers it by the poll, the labels go straight to the new ID, so a reserved-only NodePool never sees `on-demand`. Otherwise it's demoted.

**Pods after coverage.** Once EC2 covers the node, the label follows EC2 even if a pod that requires `on-demand` landed during the move. A Warning `CapacityReservationMigrationPodsRejectReserved` names those pods. The node stays `on-demand`, with `CapacityReservationMigrationNotRelabeled`, only when its NodePool no longer allows `reserved`, because relabeling would drift and replace it.

## Customer failure modes

| What the customer does | What happens | How they find out | Mitigation |
| --- | --- | --- | --- |
| Doesn't add the new IAM action | The dry run fails, no label changes, migration pauses 10 min and retries | Warning `CapacityReservationMigrationUnauthorized` on the EC2NodeClass and NodeClaim; `paused` metric | Upgrade guide and release notes list the action |
| IAM tag condition misses some instances | Only those instances back off; the rest move. 3 or more denied in one pass pause all moves | Unauthorized event on those NodeClaims | Fix the tag condition |
| A pod that requires `on-demand` lands while its node moves | The node is relabeled `reserved` after coverage; the pod keeps running | Warning `CapacityReservationMigrationPodsRejectReserved` | Target specific NodePools, or use descheduler for lifetime constraints |
| Shares an ODCR between clusters or NodePools | First come, first served: a migrating node can take a slot another cluster or NodePool expected | ODCR `AvailableInstanceCount` drops | Use separate ODCRs, or select a shared ODCR from one place only |
| Selects an ODCR they wanted kept empty for scale-up | Running nodes fill it | ODCR `AvailableInstanceCount` drops | Don't select an ODCR you want kept empty |
| Un-selects an ODCR that holds migrated nodes | Those nodes drift and are replaced | Drift events | Known behavior |
| Rolls back to a release without migration mid-move | Nodes EC2 already covered stay labeled `on-demand` until the next upgrade | Labels lag billing | Labels lag in the safe direction; upgrading relabels them within a pass |

## Service failure modes

| Dependency | Failure | Effect | Customer impact | Recovery |
| --- | --- | --- | --- | --- |
| EC2 Modify returns a client error | Hard | Annotation cleared; that instance backs off 5 min, doubling to 1 h | None; label stays `on-demand` | Next eligible pass |
| EC2 Modify 5xx or timeout | Soft | Annotation and hold kept; the next DescribeInstances decides | None; label stays `on-demand` until covered | Up to 5 min |
| EC2 Modify throttled | Soft | The pass stops; retries next pass | Moves take longer | 1 min |
| EC2 DescribeInstances down | Soft | Pass skipped; no moves | None | EC2 recovery |
| EC2 DescribeCapacityReservations down | Soft | Cached ODCR list used | A move into a just-filled ODCR fails cleanly | EC2 recovery |
| Kubernetes API down or a patch conflict | Soft | That node retries; others continue | None | Next pass |
| ODCR cancelled or expires | Expected | Node relabeled `on-demand`, then moved to another ODCR if one fits | No restart | Under 1 min |

Running nodes never depend on the controller. If the controller, EC2 or the Kubernetes API is down, nothing moves and nothing breaks. Coverage is EC2-side state.

## Observability

Metrics (`karpenter_capacity_reservation_migration_*`):

| Metric | What it answers |
| --- | --- |
| `attempts_total{case,result}` | Are Modify calls working? (success, unauthorized, throttled, client_error, unknown) |
| `completed_total{case}` | How many nodes moved |
| `coverage_duration_seconds` | Time from a usable slot to coverage |
| `waiting{reason}` | Eligible nodes left on on-demand while a slot is free, which is idle money for the customer |
| `paused{reason}` | Whether migration is paused, and why |
| `pending`, `stalled` | Moves in flight, and moves pending over 30 min |
| `ineligible{reason}` | Why a node didn't move |
| `permission_checks_total{result}` | Modify dry runs |
| `flaps_total` | Nodes relabeled `reserved` within 10 min of being relabeled `on-demand` |

NodeClaim events:
- `CapacityReservationMigrationStarted`
- `CapacityReservationMigrationCompleted`
- `CapacityReservationMigrationFailed`
- `CapacityReservationMigrationStalled`
- `CapacityReservationMigrationNotRelabeled`
- `CapacityReservationMigrationPodsRejectReserved`
- `CapacityReservationMigrationUnauthorized`, which also goes on the EC2NodeClass

Debugging without metrics:
- **kubectl:** `karpenter.sh/capacity-type` and `karpenter.k8s.aws/capacity-reservation-id` labels, the events above, and the `karpenter.k8s.aws/capacity-reservation-migration-target` annotation while a move is in flight.
- **CloudTrail:** `ModifyInstanceCapacityReservationAttributes` with the target ODCR.

## Testing

- **Unit:**
  - the eligibility matrix and ODCR choice;
  - relabel only after coverage;
  - the dry run and pacing;
  - crash and lag recovery, and error classes;
  - slot holds and per-node errors.
- **Mutation checks:** relabeling before coverage, skipping the dry run, pods blocking the post-coverage relabel, and an orphan flapping through `on-demand` each fail specs.
- **Fuzz:** seeded runs interleave moves, coverage, ODCR create, cancel and expiry, on-demand pods, 5xx and timeouts, and restarts. After every pass, every `reserved` label is covered by that ODCR, no ODCR is over-booked and nothing is deleted.
- **E2E on real EC2** (`test/suites/capacityreservation`):
  - move in place;
  - a watcher that fails if a node is ever labeled `reserved` before EC2 covers it;
  - re-target after a cancel;
  - full ODCR;
  - no fit (zone, type, NodePool, pod);
  - EC2NodeClass edit;
  - pods that require `on-demand`;
  - the mid-move pod case;
  - gate on and off;
  - downgrade;
  - no noise without selectors;
  - missing IAM (the label never leaves `on-demand`).
- **Chaos on two clusters:**
  - leader kills before and after Modify;
  - rollback mid-move;
  - gate off mid-move;
  - Modify into a just-cancelled ODCR;
  - instances stopped or terminated mid-move;
  - partial and full IAM deny;
  - 70 nodes at 5/s;
  - two NodePools sharing an ODCR;
  - consolidation, drift and expiration.

  No node was ever labeled `reserved` before coverage, and there was no overbooking and no disruption from migration.
- **Load test on real EC2,** 100 to 600 nodes:
  - 0 throttled Modify calls in about 3,500;
  - one cluster moves 1.3-2.7 nodes per second, so 500 nodes move in 4-6.5 min;
  - 0 flaps, 0 replaced nodes, 0 overbooked ODCRs.

## Rollout and rollback

Migration is behind the `ReservedCapacityMigration` AWS feature gate: off by default in alpha, on by default in beta. It needs the new IAM action `ec2:ModifyInstanceCapacityReservationAttributes`, scoped to instances tagged for the cluster and a NodePool.

Rollback:
1. **Turn the gate off.** Migrated nodes stay covered and labeled `reserved`. In-flight moves still finish: the controller keeps relabeling nodes EC2 covers.
2. **Roll back the release.** That's safe too: older releases keep migrated nodes `reserved`, verified on v1.15.3. Nodes caught mid-move stay `on-demand` until the next upgrade.
3. **Undoing a move isn't possible.** EC2 doesn't allow moving a running instance out of an active ODCR. The customer can replace the node.

## Impact on existing APIs

- **Clusters with no selected ODCRs:** no change.
- **EC2:**
  - one new mutating call, at most 5 per second per cluster by default;
  - one Modify dry run per 5 min while migrating;
  - one DescribeInstances list per minute, plus one by-ID read per pass that moved nodes.
- **The EC2 mutating bucket:** Modify is in EC2's default mutating bucket, which every cluster and tool in an account and region shares. The pace keeps one cluster under the default refill rate; it's tunable with `CAPACITY_RESERVATION_MIGRATION_MAX_MODIFY_PER_SECOND`, and `0` pauses migration.
- **Kubernetes API:** a few patches per moved node: an annotation, labels on the Node and NodeClaim, then clearing the annotation.
- **Consolidation:** a migrated node is priced as reserved, so consolidation stops replacing it.
- **Drift:** targets come only from the EC2NodeClass status, so migration itself never causes drift.

## Open questions

- Nodes launched with preference `open` can't be moved into a targeted ODCR. Document it, or replace them over time.
- A NodeClaim API that separates launch-time and lifetime constraints would remove the mid-move pod quirk.
- Migration for standalone NodeClaims (no NodePool).
- A batch Modify API, and a dedicated EC2 throttle bucket for it, would help giant ODCRs and accounts with many clusters.
