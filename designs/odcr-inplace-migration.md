# In-Place ODCR Migration

## Summary

Karpenter moves running on-demand nodes, and nodes whose ODCR expired, into a free ODCR their EC2NodeClass selects, without draining or replacing them. It uses EC2's ability to change the Capacity Reservation settings of a running instance ([docs](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/capacity-reservations-modify-instance.html), Nov 20 2026). The move itself is gated by the `ReservedCapacityMigration` AWS feature gate, which also requires `ReservedCapacity`. It closes the last gap before native ODCR support goes GA (#7979, #9518 in part).

## Motivation

With `ReservedCapacity` on, Karpenter launches:
- reserved nodes with `capacity-reservations-only` + a target ODCR
- every other node with preference `none`

Until now that choice was fixed at launch. So customers end up with idle ODCRs next to on-demand nodes that could have filled them:
- when a new ODCR is added
- when slots free up
- when a targeted ODCR expires and its nodes are orphaned

The only remedy was consolidation (terminate and relaunch). do-not-disrupt, long jobs and scarce instance types block it, so some users turn `ReservedCapacity` off and give up ODCR prioritization.

**Goals**
- Fill free ODCR slots with existing nodes, with no disruption.
- Keep the `reserved` label honest: a node is labeled reserved only while EC2 reports coverage, checked every pass.
- Never violate NodePool requirements or pod constraints.

**Non-goals**
- Moving a node between two live ODCRs, or back to `none`. EC2 doesn't support this for running instances.
- Open-preference instances, Capacity Blocks, interruptible ODCRs, placement-group ODCRs, Outposts, capacity reservation groups.
- Coordinating with pending launches or other clusters. A free slot goes to whoever asks first, as in EC2.
- Creating an ODCR from a running instance (#9518 when the pool is exhausted).

## Proposal

One singleton controller, `capacityreservation.capacitytype`, owns all reservation state for registered NodeClaims and their Nodes. After launch it is the only writer of:
- `karpenter.sh/capacity-type`;
- the reservation labels (`karpenter.k8s.aws/capacity-reservation-id`, `-type`, `-interruptible`);
- the migration annotations.

It runs every 1m (5s after a pass whose move EC2 hadn't covered yet). Each pass works from one NodeClaim list and one DescribeInstances snapshot, and decides one action per NodeClaim:

| Instance in EC2 | NodeClaim labels | Action |
|---|---|---|
| Covered by its own target (reserved shape) | reserved in that ODCR | none |
| Covered by its own target | on-demand, or another ID | relabel reserved if the EC2NodeClass selects the ODCR and the NodePool allows the labels; else keep on-demand (`NotRelabeled` for our own moves). Pods don't block: a pod that rejects the labels gets a `PodsRejectReserved` Warning naming it |
| Not covered | reserved | re-target at another selected ODCR that fits; relabel straight to it if the poll sees coverage, else demote to on-demand in the same pass |
| Not covered, our move pending | on-demand | hold the slot; clear the annotation if EC2 shows no target after the 5m visibility grace; `Stalled` after 30m |
| Preference `none`, or a dead target | on-demand | migrate if eligible and a slot is free |
| Spot, open, Capacity Block, interruptible | any | none |

The ReservedCapacityMigration gate wraps only the Modify branches. With the gate off, the controller still demotes, relabels nodes EC2 covers, and removes leftover migration annotations, so a gate flip or a rollback mid-move heals on its own.

```mermaid
flowchart TD
  A[Pass: list NodeClaims, one DescribeInstances] --> B{EC2 covers the instance<br/>by its own target?}
  B -- yes --> C{ODCR selected, NodePool<br/>allows reserved?}
  C -- yes --> D[relabel reserved, clear annotations;<br/>warn about pods that reject it]
  C -- no --> E[keep on-demand; NotRelabeled for our moves]
  B -- no --> F{move pending?}
  F -- yes --> G[hold slot; stays on-demand until covered]
  F -- no --> H{gate on, not paused,<br/>eligible, compatible ODCR?}
  H -- no --> I[demote if labeled reserved]
  H -- yes --> J[candidate]
  J --> K{free slot after holds?<br/>pods and NodePool allow it?}
  K -- no --> I
  K -- yes, paced at the per-second limit --> R{Modify dry run authorized?<br/>cached 5m}
  R -- no --> S[back off the instance; pause 10m after 3 in a pass;<br/>Unauthorized event, no label change]
  R -- yes --> L[annotate target + requested-at]
  L --> M{re-check NodePool and pods}
  M -- a pod or the NodePool rejects it --> T[clear annotation; labels untouched]
  M -- ok --> N[Modify: capacity-reservations-only + target]
  N -- definite failure --> T
  N -- ok or ambiguous --> P[wait ~3s, DescribeInstances by ID]
  P -- covered --> D
  P -- not yet --> Q[stay on-demand, annotation + hold, requeue 5s]
```

```mermaid
sequenceDiagram
  participant C as capacitytype
  participant EC2
  C->>EC2: Modify(i-1, capacity-reservations-only, cr-A)
  C->>EC2: ~3s later, DescribeInstances(i-1)
  EC2-->>C: covered by cr-A
  C->>C: same pass: relabel reserved/cr-A
  Note over EC2: cr-A cancelled, coverage drops
  C->>EC2: next pass: Modify(i-1, cr-B), still labeled reserved/cr-A
  C->>EC2: ~3s later, DescribeInstances(i-1)
  EC2-->>C: covered by cr-B
  C->>C: same pass: relabel reserved/cr-B, never on-demand in between
```

## Design Details

- **One snapshot, one writer.** Demotion, relabeling and migration used to be two loops with two DescribeInstances snapshots. A label written by one could be undone by the other's older snapshot, which needed a NodeClaims-before-instances ordering. With one writer there's nothing to order against.
- **Labels follow EC2, no taint.** A node is labeled `reserved` only once EC2 reports it covered by an ODCR the EC2NodeClass selects. A move writes the target annotation, re-checks the NodePool and pods, calls Modify, and relabels in the same pass when the coverage poll sees it. A failed, slow or ambiguous move never changes a label, so an EC2 outage or a throttled call can't make labels flap. Taints weren't used because removing one is the same flap, moved from labels to taints.
- **Permission check.** Before the first move, and again after 5m, the controller sends the same Modify with `DryRun`. `UnauthorizedOperation` backs off that instance for 10m, and pauses every move for 10m once 3 instances in one pass are denied. Dry runs aren't counted against the per-second Modify limit; there's at most one per 5m while authorized.
- **Edge case: pods that land during the call.** A pod that requires `on-demand` can schedule onto the node between the re-check and coverage, a window of a few seconds. Once EC2 covers the node it is relabeled `reserved` anyway, because the labels follow billing, and a `CapacityReservationMigrationPodsRejectReserved` Warning names the pods. Nothing evicts them. Customers who care about lifetime constraints can keep such pods in a NodePool that doesn't allow `reserved`, or run descheduler. The NodePool still blocks the relabel: labels its requirements reject would drift and replace the node, so the node stays `on-demand` with `NotRelabeled`.
- **Same-pass coverage.** After its Modify calls, a pass waits `CoveragePollDelay` (3s; EC2 covers in about 2s), reads the moved instances by ID through the batched DescribeInstances, re-reads the NodePool, and relabels the covered ones. An uncovered move stays `on-demand` and requeues the controller after 5s.
- **Orphans.** A node still labeled reserved whose ODCR is gone is re-targeted before it is demoted, and relabeled in the new ODCR before the call, so the labels go reserved to reserved and a reserved-only NodePool never sees on-demand. If the call fails or no ODCR fits, it is demoted in the same pass.
- **State.** Two annotations, `karpenter.k8s.aws/capacity-reservation-migration-target` and `-requested-at`, record only this controller's own in-flight move. They make it restart-safe. EC2's view of the instance is the source of truth; any disagreement outside the 5m visibility grace clears the annotation.
- **No double-booking.** The controller's pending moves, and any uncovered instance whose live target will cover it once a slot frees, hold slots in the reservation cache, so neither the provisioner nor another move takes them. Covered moves are held until the next EC2 sync includes them. Unlaunched reserved NodeClaims don't hold slots (decision 4).
- **Selection.** Only ODCRs in the EC2NodeClass status count; no selector terms means no ODCRs. Candidates must match type, zone, platform and tenancy, be the default type, not in a placement group or on an Outpost, and have at least 1h left. Capacity is checked before any pod work. Orphans go first, then the oldest node. The ODCR that lasts longest wins, then the one with most free slots, then the lowest ID.
- **Classification.** An instance whose target equals its covering ODCR is `reserved`, independent of the gate. Modify always sends `capacity-reservations-only` plus the target, the same shape as a reserved launch, so every released version classifies a migrated node `reserved` after a rollback.
- **Rate.** Modify calls are paced at `CAPACITY_RESERVATION_MIGRATION_MAX_MODIFY_PER_SECOND` (default 5, EC2's refill rate for this call; `0` pauses migration) across the whole pass, so one pass moves every eligible node. The limit is per controller; clusters in one account share EC2's per-account bucket.
- **Errors.** Errors are per node: one object we can't patch is logged and backed off, and the pass keeps its 1m cadence. Client errors such as `IncorrectInstanceState` are definite: clear the annotation, back off the instance (5m doubling to 1h). 5xx, timeouts and resets are ambiguous: keep the annotation and hold, stop this pass's Modify calls, and let a later DescribeInstances decide. Throttling stops this pass's Modify calls. `UnauthorizedOperation` pauses every Modify for 10m and emits a Warning `CapacityReservationMigrationUnauthorized` on the EC2NodeClass and the NodeClaim.
- **Scope exclusions.** Not initialized, deleting, disrupted, standalone (no NodePool), and empty nodes already marked `Consolidatable` are skipped.
- **IAM.** `ec2:ModifyInstanceCapacityReservationAttributes`, scoped to instances tagged with the cluster and a NodePool.

## Customer Experience (gate on)

| Area | Change |
|---|---|
| Availability | None: no drain, replacement or restart (live: same boot ID and pod UIDs). |
| Cost | Idle ODCR slots are absorbed by running on-demand nodes, raising ODCR utilization and cutting on-demand spend. |
| Capacity | Existing nodes and new launches compete for free slots; first come, first served. |
| One-way | A migrated instance stays pinned to its ODCR until replaced. If that ODCR ends, the node moves to another selected ODCR, or is labeled on-demand. |
| Labels | `capacity-type` flips `on-demand` to `reserved` on a running node once EC2 reports coverage, usually in the pass that moved it, about 3s after the Modify call. A failed or slow move never changes it. |
| Taint | None. |
| Observability | Metrics `karpenter_capacity_reservation_migration_{attempts_total{case,result}, completed_total{case}, pending, stalled, ineligible{reason}, coverage_duration_seconds, permission_checks_total{result}, flaps_total, paused{reason}, waiting{reason}}`. `waiting` is the customer pain signal: eligible nodes with a free compatible slot that weren't moved, so a paid slot sits idle while an on-demand node runs. `coverage_duration_seconds` runs from the first pass where a free compatible slot was usable by the node to the pass that saw it covered; moves Karpenter didn't make, or made before a restart, count as `completed_total{case="adopted"}` and aren't observed. `attempts_total{result="unknown"}` counts 5xx and timeouts, whose outcome a later DescribeInstances decides. Call rates and throttling come from `aws_sdk_go_request_total{action,code}`. NodeClaim events `CapacityReservationMigration{Started,Completed,Failed,Stalled,NotRelabeled,PodsRejectReserved,Unauthorized}`; `Unauthorized` is also on the EC2NodeClass. |

## Compatibility with Existing Functionality

| Area | Behavior / gotcha |
|---|---|
| Provisioning | Pending moves shrink the reserved offerings the scheduler sees, avoiding `ReservationCapacityExceeded`. Migration and new launches compete for the same slot; first one wins. |
| Consolidation | A migrated node is priced as reserved (about $0), so consolidation stops replacing it and may pack pods onto it. Same-pass relabel shrinks the window in which consolidation prices a covered node as on-demand from a full pass to seconds. Nodes tainted `karpenter.sh/disrupted` are skipped. |
| Drift | Targets come only from NodeClass status, so `CapacityReservationDrift` stays false. An orphan re-targeted in one pass keeps its reserved label, so a reserved-only NodePool doesn't drift. Deselecting an ODCR still drifts the nodes migrated into it (open LLD decision). |
| Expiration | Only Capacity Blocks near their end are deleted, and they're never migration targets. |
| DRA | Unchanged. Only labels change; devices and ResourceSlices are untouched. |
| Spot / open / Capacity Block / interruptible | Never migrated. EC2 also rejects open to target, and Capacity Block or interruptible targets. |

## Testing

Unit tests (`pkg/controllers/capacityreservation/capacitytype`) cover the eligibility matrix, ODCR selection, crash and lag recovery, error classification, cache holds, labels changing only after coverage, the Modify dry run, post-coverage pod warnings, same-pass relabel, orphan re-target, gate-off cleanup, per-node errors, the IAM pause, and the latency metric. A seeded fuzz spec interleaves reconciles, EC2 coverage, ODCR create, cancel and expiry, pods that require on-demand, NodeClaim deletion, reserved and on-demand launches, Modify 5xx and timeouts (applied or not), and controller restarts. After every step it checks that nothing is deleted, no migration taint appears, no ODCR is promised to more instances than it has slots, every Modify sends `capacity-reservations-only` and a selected target, every reserved label matches EC2 coverage, and a node running a pod that requires on-demand is labeled reserved only with a Warning naming the pod. `CAPACITYTYPE_FUZZ_SEEDS=N` adds N random seeds.

Live tests ran on EKS 1.34 with real ODCRs before the merge into one controller (re-run pending):

| Scenario | Result |
|---|---|
| On-demand node, then a matching ODCR is created | Re-targeted ~80s later, relabeled the next pass; same instance |
| Pod requires on-demand / NodePool allows on-demand only | Both skipped, no EC2 call |
| ODCR cancelled, then a new one created | Demoted in 32s, migrated to the new ODCR ~60s later |
| Rollback to v1.15.3 | Migrated nodes stay reserved |

## Graduation Plan

Native ODCR support (`ReservedCapacity`, Beta) graduates to GA only once in-place migration works by default.

| Step | Change |
|---|---|
| 1. This PR | Migration lands behind `ReservedCapacityMigration` for opt-in validation. |
| 2. Before GA | Settle the open questions below; run the e2e suites. |
| 3. GA PR | Migration on by default, and `ReservedCapacity` promoted to stable, together. |

## Open Questions

- **Deselect drift (BB6):** deselecting an ODCR drifts the nodes migrated into it, including ones left `NotRelabeled`. Accept and document, or exempt in-place nodes.
- **Queued and dead-target instances:** can EC2 move a running instance whose target is queued or dead back to `none`? Until then a queued move waits in line for the next freed slot.
- **API budget:** the 10-calls-per-pass cap is a constant. A configurable rate and an account-level budget for many clusters per account are ORR items.
- **Nodes launched `open`:** they can't migrate. Replace them over time, or get EC2 support.

## Alternatives

**Two controllers (the earlier prototype):** a migration controller next to capacitytype. *Why not?* Two writers with two snapshots raced (consolidation and drift acted on a label a pass late), and the taint and annotations leaked when the migration controller wasn't running.

**Open matching:** launch non-reserved nodes with preference `open`.
*Why not?* The `reserved` label would no longer be guaranteed. Open ODCRs could be used by NodePools that disallow reserved. Pod-level ODCR constraints couldn't be enforced.

**Capacity reservation group per NodeClass:** EC2 places instances into the group's ODCRs.
*Why not?* There's a regional resource-group limit. The `capacity-reservation-id` scheduling label would be dropped. Group membership changes would still need drift.

**Do nothing (consolidation):** *Why not?* Consolidation disrupts workloads, and it's blocked exactly where customers care most: do-not-disrupt pods, long jobs and scarce capacity.
