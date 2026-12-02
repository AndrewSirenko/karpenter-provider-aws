---
title: "Monitoring Karpenter with Amazon Managed Service for Prometheus"
linkTitle: "Monitoring Karpenter"
weight: 50
description: >
  Scrape Karpenter's metrics into Amazon Managed Service for Prometheus, alert on them, and graph them in Amazon Managed Grafana
---

Karpenter sits in the path of every pod that needs a new node, and several of the ways it can fail are silent: its view
of the cluster stops syncing and it launches nothing, nodes launch but never join, or a PodDisruptionBudget blocks a
drain until the node's `terminationGracePeriod` runs out and Karpenter deletes the pods anyway. This task sets up
monitoring that catches those failures without running any monitoring infrastructure in your cluster:

- An [Amazon Managed Service for Prometheus](https://docs.aws.amazon.com/prometheus/latest/userguide/what-is-Amazon-Managed-Service-Prometheus.html)
  workspace stores Karpenter's metrics, scraped by an
  [AWS managed collector](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP-collector.html).
- The workspace evaluates a set of Karpenter alert rules and sends firing alerts to an Amazon SNS topic.
- An [Amazon Managed Grafana](https://docs.aws.amazon.com/grafana/latest/userguide/what-is-Amazon-Managed-Service-Grafana.html)
  workspace shows the Karpenter dashboards from the [Getting Started guide]({{<ref "../../getting-started/getting-started-with-karpenter" >}}).

The alert rules follow the [Karpenter monitoring guide](https://github.com/kubernetes-sigs/karpenter/blob/main/docs/monitoring.md),
which explains what each alert means and what to check when it fires. [Appendix B](#appendix-b-break-something-and-watch-it-fire)
shows two of them firing on purpose.

## Before you begin

This task starts from a cluster built with the [Getting Started guide]({{<ref "../../getting-started/getting-started-with-karpenter" >}}),
and reuses its `CLUSTER_NAME`, `AWS_DEFAULT_REGION`, `AWS_ACCOUNT_ID`, `AWS_PARTITION`, `KARPENTER_NAMESPACE` and
`KARPENTER_VERSION` variables. If you open a new shell, set them again.

You also need:

- The AWS CLI, `kubectl`, `helm`, `jq` and `envsubst`.
- [`awscurl`](https://github.com/okigan/awscurl), to query the workspace with SigV4-signed requests.
- An AWS Region where both Amazon Managed Service for Prometheus and Amazon Managed Grafana are available.
- [AWS IAM Identity Center](https://docs.aws.amazon.com/singlesignon/latest/userguide/what-is.html) enabled, or a SAML
  identity provider, so people can sign in to Grafana.

This task was tested with Karpenter 1.15.3, Kubernetes 1.36 and AWS CLI 2.36.

{{% alert title="Note" color="primary" %}}
The managed collector, the workspace and the Grafana workspace are billed. See
[Amazon Managed Service for Prometheus pricing](https://aws.amazon.com/prometheus/pricing/) and
[Amazon Managed Grafana pricing](https://aws.amazon.com/grafana/pricing/). [Clean up](#clean-up) when you are done.
{{% /alert %}}

## Set up

### 1. Set environment variables

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step01-config.sh" language="bash" %}}

### 2. Allow the collector to reach your cluster

The managed collector connects to your cluster through its private endpoint, and gets an
[EKS access entry](https://docs.aws.amazon.com/eks/latest/userguide/access-entries.html) automatically when the cluster
accepts access entries. The Getting Started cluster has a public endpoint only, so this step turns on private access
as well. Each update takes a few minutes.

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step02-cluster-access.sh" language="bash" %}}

### 3. Create a workspace

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step03-create-workspace.sh" language="bash" %}}

### 4. Create the managed collector

The collector scrapes two jobs. `karpenter` reads the `http-metrics` port of the Karpenter service, and
`kube-state-metrics` supplies the pod restart and out-of-memory signals Karpenter can't report about itself. The
[scraper configuration](scraper-config.yaml) is a Prometheus configuration file. Creating the collector takes up to
20 minutes.

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step04-create-scraper.sh" language="bash" %}}

Only the Karpenter leader runs controllers, so most `karpenter_*` series come from one pod at a time. The alert rules
aggregate across pods for that reason.

### 5. Load the alert rules

[`karpenter-alert-rules.yaml`](karpenter-alert-rules.yaml) holds 43 alerts in groups. The five in `karpenter.core`
mean Karpenter can't do its job and are labelled `severity: page`:

| Alert | Fires when |
|---|---|
| `KarpenterClusterStateUnsynced` | Karpenter's view of nodes and NodeClaims hasn't matched the API server for 5 minutes. Provisioning and disruption are paused. |
| `KarpenterPodsWaitingForCapacity` | A pod Karpenter decided to provision for has been unbound for 15 minutes. |
| `KarpenterNoLeader` | No Karpenter replica holds the leader lease, or no replica is reporting. |
| `KarpenterNodeRegistrationUnhealthy` | Karpenter marked a NodePool's `NodeRegistrationHealthy` condition `False`, because its nodes keep failing to join. |
| `KarpenterControllerHung` | A core controller has had work in progress for 15 minutes. |

The other groups are `severity: ticket`. They cover provisioning, launch, disruption and controller health, signals
that should stay at zero, and AWS-specific launch, termination and interruption signals. Thresholds are starting
points. Edit the file before you load it if your `terminationGracePeriod`, `expireAfter` or install namespace differ.

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step05-alert-rules.sh" language="bash" %}}

### 6. Send alerts to Amazon SNS

The workspace's alert manager publishes to an SNS topic. The topic policy lets only this workspace publish. The
[alert manager definition](alert-manager.yaml) groups alerts by name and NodePool.

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step06-alert-manager.sh" language="bash" %}}

### 7. Subscribe to the topic

Subscribe whatever should receive alerts: an email address, a chat integration, or an incident tool. For example:

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step07-subscribe.sh" language="bash" %}}

### 8. Create a Grafana workspace

The workspace gets an IAM role that can only query Amazon Managed Service for Prometheus
(`AmazonPrometheusQueryAccess`). It takes about 10 minutes to become active.

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step08-create-grafana.sh" language="bash" %}}

Then give people access. With IAM Identity Center, assign users or groups to the workspace and make at least one an
admin. See [Managing user and group access](https://docs.aws.amazon.com/grafana/latest/userguide/AMG-manage-users-and-groups-AMG.html).

### 9. Add the data source and dashboards

A short-lived service account token adds the workspace as the default data source and imports the Karpenter
capacity and performance dashboards. The script deletes the service account when it finishes.

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step09-configure-grafana.sh" language="bash" %}}

### 10. Verify

Wait a few minutes after the collector becomes active, then check that metrics are arriving and the rules are loaded.

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step10-verify.sh" language="bash" %}}

You should see one line per Karpenter pod, and one line per rule group:

```
karpenter-65c474cb85-rhbjr 1.15.3
karpenter-65c474cb85-q94gx 1.15.3
karpenter.aws.should-be-zero: 6 rules
karpenter.controller: 5 rules
karpenter.core: 5 rules
karpenter.disruption: 6 rules
karpenter.launch: 5 rules
karpenter.provisioning: 3 rules
karpenter.should-be-zero: 14 rules
```

Sign in to the Grafana workspace URL from step 8. The **Karpenter Capacity v1** dashboard shows nodes created and
terminated by NodePool, and **Karpenter Performance v1** shows node termination latency, pod startup latency and
controller reconcile rates.

![Karpenter Performance v1 dashboard in Amazon Managed Grafana, showing node termination latency and pod startup latency](images/grafana-karpenter-performance.png)

## Clean up

This removes what this task created. The [Getting Started cleanup]({{<ref "../../getting-started/getting-started-with-karpenter#9-delete-the-cluster" >}})
removes the cluster.

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/step11-cleanup.sh" language="bash" %}}

## Appendix A: reproduce this task

Run the steps in order in one shell. Each script relies on the variables exported by the ones before it.

```bash
for STEP in step01-config step02-cluster-access step03-create-workspace step04-create-scraper \
            step05-alert-rules step06-alert-manager step07-subscribe step08-create-grafana \
            step09-configure-grafana step10-verify; do
  source <(curl -fsSL "https://raw.githubusercontent.com/aws/karpenter-provider-aws/v${KARPENTER_VERSION}/website/content/en/preview/tasks/monitoring-karpenter/scripts/${STEP}.sh")
done
```

Edit the email address in `step07-subscribe.sh` first, or skip that step.

## Appendix B: break something and watch it fire

These two demos trigger alerts on purpose, so you can see an alert move from pending to firing and arrive on the SNS
topic. The real rules wait 15 to 30 minutes before firing, so the demos load copies with shorter thresholds from
[`karpenter-demo-rules.yaml`](karpenter-demo-rules.yaml).

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/appendix01-demo-rules.sh" language="bash" %}}

### Pods that can't be scheduled

Create a NodePool whose only allowed instance type doesn't exist, and a pod that can only run on it:

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/appendix02-break-unschedulable.sh" language="bash" %}}

Within two minutes, check the workspace's alerts:

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/appendix03-watch-alerts.sh" language="bash" %}}

```
firing	KarpenterDemoPodsUnschedulable
pending	KarpenterPodsUnschedulable
```

The demo alert fires about two minutes after the pod is created. The real rule, `KarpenterPodsUnschedulable`, is
already pending and would fire after 30 minutes. The SNS topic receives the notification:

```
SNS Subject: [FIRING] KarpenterDemoPodsUnschedulable (demo)
Karpenter found pods no NodePool can satisfy.
Alerts Firing:
Labels:
 - alertname = KarpenterDemoPodsUnschedulable
 - severity = demo
```

Remove the demo resources:

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/appendix04-fix-unschedulable.sh" language="bash" %}}

### A PodDisruptionBudget that blocks a drain

Create a NodePool with a 2 minute `terminationGracePeriod`, a pod on it, and a PodDisruptionBudget that allows no
evictions, then delete the node's NodeClaim:

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/appendix05-break-pdb.sh" language="bash" %}}

Karpenter starts draining the node, and the eviction API refuses with HTTP 429 because of the PodDisruptionBudget.
Shortly before the grace period ends, Karpenter deletes the pod anyway. Run `appendix03-watch-alerts.sh` again a
few minutes later:

```
firing	KarpenterDemoEvictionsBlockedByPDB
firing	KarpenterDemoTerminationGracePeriodNearlyElapsed	tgp-demo-xdsvm
```

The forced deletion also shows up as a `Disrupted` event on the pod:

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/appendix06-watch-forced-delete.sh" language="bash" %}}

```
TIME                   POD                          MESSAGE
2026-12-02T07:51:10Z   protected-66d4549c4c-vmmt8   Deleting the pod to accommodate the terminationTime 2026-12-02 07:51:37 +0000 UTC of the node. The pod was granted 26 seconds of grace-period of its 30 terminationGracePeriodSeconds. This bypasses the PDB of the pod and the do-not-disrupt annotation.
```

A few minutes later the real `KarpenterNodesDeletedOutsideDisruption` alert fires too, because the demo deleted the
NodeClaim directly instead of letting Karpenter disrupt it. That is exactly what this should-be-zero alert is for.
The graph below shows every alert from both demos in Grafana's Explore view, querying the `ALERTS` series the workspace
records:

![Grafana Explore graph of the ALERTS series, showing the alerts from both demos as stacked bars](images/grafana-alerts-explore.png)

Karpenter has no metric that counts these forced deletions yet, so in production the alert to rely on is
`KarpenterTerminationGracePeriodNearlyElapsed`, which watches how long a NodeClaim has been terminating. Set its
threshold to your `terminationGracePeriod` minus your longest pod `terminationGracePeriodSeconds`.

Remove the demo resources and the demo rules:

{{% script file="./content/en/{VERSION}/tasks/monitoring-karpenter/scripts/appendix07-fix-pdb.sh" language="bash" %}}
