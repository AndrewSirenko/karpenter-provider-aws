---
title: "Utilizing On-Demand Capacity Reservations and Capacity Blocks"
linkTitle: "Utilizing ODCRs and Capacity Blocks"
---

<i class="fa-solid fa-circle-info"></i> <b>Feature State: </b> [Beta]({{<ref "../reference/settings#feature-gates" >}})

Karpenter introduced native support for [EC2 On-Demand Capacity Reservations](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-capacity-reservations.html)  (ODCRs) in [v1.3](https://github.com/aws/karpenter-provider-aws/releases/tag/v1.3.0), enabling users to select upon and prioritize specific capacity reservations.
In [v1.6](https://github.com/aws/karpenter-provider-aws/releases/tag/v1.6.0), this support was expanded to include [EC2 Capacity Blocks for ML](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-capacity-blocks.html). In [v1.10](https://github.com/aws/karpenter-provider-aws/releases/tag/v1.10.0), this was further extended to support [Interruptible Capacity Reservations](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/interruptible-capacity-reservations.html).
To enable native ODCR support, ensure the [`ReservedCapacity` feature gate]({{< relref "../reference/settings#feature-gates" >}}) is enabled.

{{% alert title="Note" color="primary" %}}
If you were previously utilizing `open` ODCRs using Karpenter, review the [migration section]({{< relref "#migrating-from-previous-versions" >}}) of this task before enabling this feature.
{{% /alert %}}

## Selecting Capacity Reservations

To configure native ODCR support, you will need to make updates to both your EC2NodeClass and NodePool.
First, you should configure `capacityReservationSelectorTerms` on your EC2NodeClass.
Similar to `amiSelectorTerms`, you can specify a number of terms which are ANDed together to select ODCRs in your AWS account.
The following example demonstrates how to select all capacity reservations tagged with `application: foobar` in addition to `cr-56fac701cc1951b03`:

```yaml
capacityReservationSelectorTerms:
- tags:
    application: foobar
- id: cr-56fac701cc1951b03
```

{{% alert title="Note" color="primary" %}}
Capacity blocks are modeled as on-demand capacity reservations in EC2.
To select capacity blocks, specify them in your `capacityReservationSelectorTerms` in the same way you would for a default ODCR.
{{% /alert %}}

For more information on configuring `capacityReservationSelectorTerms`, see the [NodeClass docs]({{< relref "../concepts/nodeclasses#speccapacityreservationselectorterms" >}}).

Additionally, you will need to update your NodePool to be compatible with ODCRs.
Karpenter doesn't model ODCRs as standard on-demand capacity, and instead uses a dedicated capacity type: `reserved`.
For a NodePool to utilize ODCRs, it must be compatible with `karpenter.sh/capacity-type: reserved`.
The following example demonstrates how to configure a NodePool to prioritize ODCRs and fallback to on-demand capacity:

```yaml
requirements:
- key: karpenter.sh/capacity-type
  operator: In
  values: ['reserved', 'on-demand']
```

Additionaly, Karpenter supports the following scheduling labels:

| Label                                                  | Example                       | Description                                       |
| ------------------------------------------------------ | ----------------------------- | ------------------------------------------------- |
| `karpenter.k8s.aws/capacity-reservation-id`            | `cr-56fac701cc1951b03`        | The capacity reservation's ID                     |
| `karpenter.k8s.aws/capacity-reservation-type`          | `default` or `capacity-block` | The type of capacity reservation                  |
| `karpenter.k8s.aws/capacity-reservation-interruptible` | `true` or `false`             | Whether the capacity reservation is interruptible |

These labels will only be present on reserved nodes.
They are supported as NodePool requirements and as pod scheduling constaints (e.g. [node affinity](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#node-affinity)).

{{% alert title="Warning" color="warning" %}}
Karpenter does **not** support open matching for ODCRs.
This means that all ODCRs you wish to utilize, even those with `open` instance eligibility, must be included in your NodeClass' `spec.capacityReservationSelectorTerms`.
{{% /alert %}}

## Prioritization Behavior

NodePools are not limited to a single compatible capacity-type -- they can be compatible with any combination of the available capacity-types (`on-demand`, `spot`, and `reserved`).
Consider the following NodePool requirements:

```yaml
requirements:
- key: karpenter.sh/capacity-type
  operator: In
  values: ['reserved', 'on-demand', 'spot']
```

In this example, the NodePool is compatible with all capacity types.
Karpenter will prioritize ODCRs, but if none are available or none are compatible with the pending workloads it will fallback to spot or on-demand.
Similarly, Karpenter will prioritize reserved capacity during consolidation.
Since ODCRs are pre-paid, Karpenter will model them as free and consolidate spot / on-demand nodes when possible.

## Disrupting Nodes in Full Reservations

For [Drift]({{<ref "../concepts/disruption#drift" >}}) and [Node Auto Repair]({{<ref "../concepts/disruption#node-auto-repair" >}}), Karpenter pre-spins a replacement before it terminates a node.
When a node's reservation is full and its pods can't run anywhere else, such as on on-demand or spot capacity in the same NodePool or in a lower-weight NodePool, Karpenter can't pre-spin a replacement, and Drift and Node Auto Repair are blocked for that node.
To replace these nodes within the same reservation, enable the `TerminateFirstDrift` and `TerminateFirstRepair` [feature gates]({{<ref "../reference/settings#feature-gates" >}}). `TerminateFirstRepair` has no effect unless `NodeRepair` is enabled, and has no effect with `--legacy-node-repair`.
Karpenter will then terminate the node first and launch its replacement into the freed reservation slot.
The gates apply to every NodePool in the cluster, including static NodePools, which also terminate nodes first when they reach their `limits.nodes`.
See [Terminate-First Disruption]({{<ref "../concepts/disruption#terminate-first-disruption" >}}) for details.

{{% alert title="Warning" color="warning" %}}
Terminate-first disruption can leave the node's pods pending for a long time. Read the Warning in [Terminate-First Disruption]({{<ref "../concepts/disruption#terminate-first-disruption" >}}) before you enable it.
{{% /alert %}}

## Expiration

An instance launched into an ODCR is not necessarily in that ODCR indefinitely.
The ODCR could expire, be cancelled, or the instance could be manually removed from the ODCR.
If any of these occur, and Karpenter detects that the instance no longer belongs to an ODCR, it will update the `karpenter.sh/capacity-type` label to `on-demand`.

### Capacity Blocks

Unlike default ODCRs, Capacity Blocks must have an end time.
Additionally, instances launched into a capacity block will be terminated by EC2 ahead of the end time, rather than becoming standard on-demand capacity.

From the [AWS docs](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-capacity-blocks.html):

> You can use all the instances you reserved until 30 minutes (for instance types) or 60 minutes (for UltraServer type) before the end time of the Capacity Block.
> With 30 minutes (for instance types) or 60 minutes (for UltraServer types) left in your Capacity Block reservation, we begin terminating any instances that are running in the Capacity Block.
> We use this time to clean up your instances before delivering the Capacity Block to the next customer.

Karpenter will preemptively begin draining nodes launched for capacity blocks 10 minutes before EC2 begins termination, ensuring your workloads can gracefully terminate before reclaimation.

### Interruptible Capacity Reservations

Unlike default ODCRs, capacity launched from interruptible ODCRs can be interrupted when capacity is reclaimed back the source ODCR.

From the [AWS docs](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/interruptible-capacity-reservations.html), when capacity is reclaimed:

> Running instances receive a 2-minute interruption warning through EventBridge events.
> After the notice period, running instances in the reclaimed capacity enter a shutting down state and get terminated.

Karpenter will begin draining nodes launched for IODCRs when the 2-minute interruption warning is recieved.

## Migrating Running Nodes into Capacity Reservations

<i class="fa-solid fa-circle-info"></i> <b>Feature State: </b> [Alpha]({{<ref "../reference/settings#aws-specific-feature-gates" >}})

With the `ReservedCapacityMigration` [AWS feature gate]({{<ref "../reference/settings#aws-specific-feature-gates" >}}) enabled, Karpenter moves running on-demand nodes into a capacity reservation the EC2NodeClass selects, without replacing them. No pods or nodes restart.
It uses [ModifyInstanceCapacityReservationAttributes](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyInstanceCapacityReservationAttributes.html), which needs the `ec2:ModifyInstanceCapacityReservationAttributes` permission on the controller role.
The gate has no effect without the `ReservedCapacity` feature gate.

### Example

1. Allow `reserved` in the NodePool and select reservations in the EC2NodeClass:

```yaml
apiVersion: karpenter.sh/v1
kind: NodePool
spec:
  template:
    spec:
      requirements:
        - key: karpenter.sh/capacity-type
          operator: In
          values: ["reserved", "on-demand"]   # reserved must be allowed
---
apiVersion: karpenter.k8s.aws/v1
kind: EC2NodeClass
spec:
  capacityReservationSelectorTerms:
    - tags:
        team: demo                           # any reservation with this tag is eligible
```

2. Start a workload. It lands on on-demand because no reservation is selected yet.
3. Create a reservation that fits the node, tagged so the EC2NodeClass selects it:

```bash
aws ec2 create-capacity-reservation --instance-type m5.large --instance-platform Linux/UNIX \
  --availability-zone us-west-2a --instance-count 1 --instance-match-criteria targeted \
  --tag-specifications 'ResourceType=capacity-reservation,Tags=[{Key=team,Value=demo}]'
```

4. Within about a minute, Karpenter sees the reservation and re-targets the instance. Once EC2 reports the instance covered, a few seconds later, the node is labeled `reserved`:

```
$ kubectl get nodes -L karpenter.sh/capacity-type,karpenter.k8s.aws/capacity-reservation-id
NAME                                      CAPACITY-TYPE   CAPACITY-RESERVATION-ID
ip-10-0-1-23.us-west-2.compute.internal   reserved        cr-0123456789abcdef0
```

The NodeClaim gets `CapacityReservationMigrationStarted`, then `CapacityReservationMigrationCompleted`. If EC2 rejects the move, it gets `CapacityReservationMigrationFailed` with EC2's reason.

5. If the reservation is cancelled or expires, the node is relabeled `on-demand` within about a minute and keeps running. If another selected reservation fits, the node moves there instead.

### Which nodes move

Karpenter considers on-demand nodes that don't target any capacity reservation, and nodes whose capacity reservation expired or was cancelled.
A node is moved only when all of the following hold:
- its NodePool requirements allow `karpenter.sh/capacity-type: reserved` and the reservation's labels
- every pod on it, including DaemonSet pods and excluding static pods, can run on a reserved node in that reservation. Only required node affinity and `nodeSelector` are checked; preferred affinity doesn't block a move.
- the reservation is in the EC2NodeClass's `status.capacityReservations`, is a `default` (not capacity block or interruptible) reservation, matches the node's instance type, zone, platform and tenancy, has a free slot, and doesn't end within an hour

Karpenter keeps the node labeled `on-demand` until EC2 reports it covered by the reservation, then labels the NodeClaim and Node `reserved`, with `karpenter.k8s.aws/capacity-reservation-id`, `karpenter.k8s.aws/capacity-reservation-type: default` and `karpenter.k8s.aws/capacity-reservation-interruptible: false`.
A failed or slow move leaves the node `on-demand`, so labels never flip back and forth.
Karpenter makes at most `CAPACITY_RESERVATION_MIGRATION_MAX_MODIFY_PER_SECOND` (default 5) Modify calls per second. One cluster moves about 1-3 nodes per second, so 500 nodes take about 4-7 minutes.

If the controller role lacks the permission, Karpenter changes no labels, emits a Warning `CapacityReservationMigrationUnauthorized` on the EC2NodeClass and NodeClaim, and retries after 10 minutes.

### Things to know

{{% alert title="Pod scheduling during a move" color="warning" %}}
Karpenter checks pods before it moves a node, but a pod that requires `karpenter.sh/capacity-type: on-demand` can be scheduled onto the node while it moves.
Once EC2 covers the node, Karpenter labels it `reserved` anyway and emits a Warning `CapacityReservationMigrationPodsRejectReserved` that names those pods. The pods keep running.
Pod constraints apply when a pod is scheduled, not for the lifetime of the node. If a workload must never run on reserved capacity, run it on a NodePool that doesn't allow `reserved`, or use a descheduler to move pods whose constraints no longer match.
{{% /alert %}}

{{% alert title="Sharing a reservation between clusters or NodePools" color="warning" %}}
Free slots are first come, first served, across new launches, migrating nodes and other clusters, the same way EC2 handles them.
If several clusters or NodePools select the same reservation, a node migrating in one of them can take a slot another one expected to launch into.
Selecting a reservation also fills it with running nodes that fit. If you want a reservation kept free for scale-up, don't select it.
{{% /alert %}}

- There is no per-NodeClass opt-out. Migration applies to every reservation an EC2NodeClass selects.
- Removing a reservation from `capacityReservationSelectorTerms` drifts the nodes that migrated into it, and Karpenter replaces them.
- The move can't be undone. Once an instance targets a capacity reservation, it can't return to on-demand without being replaced.
- Nodes launched before `ReservedCapacity` was enabled have the `open` capacity reservation preference and are never moved.
- If you roll back to a release without migration while a node is moving, the node can stay labeled `on-demand` while EC2 bills it against the reservation. Upgrading again relabels it within a minute.

## Migrating From Previous Versions

Although it was not natively supported, it was possible to utilize ODCRs on previous versions of Karpenter.
If a NodeClaim's requirements happened to be compatible with an open ODCR in the target AWS account, it may have launched an instance into that open ODCR.
This could be ensured by constraining a NodePool such that it was only compatible with the desired open ODCR, and limits could be used to enable fallback to a different NodePool once the ODCR was exhausted.
This behavior is no longer supported when native on-demand capacity support is enabled.

If you were relying on this behavior, you should configure your `EC2NodeClasses` to select the desired ODCRs **before** enabling the feature gate.
You should also ensure any NodePools which you wish to use with ODCRs are compatible with `karpenter.sh/capacity-type: reserved`.
Performing these steps before enabling the feature gate will ensure that Karpenter can immediately continue utilizing your reservations, rather than falling back to on-demand.
