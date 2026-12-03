# Kube Descheduler Operator

Run the descheduler in your OpenShift cluster to move pods based on specific strategies.

## Releases

```
releases:
- {version: "4.12.1-4.12.2", ocp: "4.12",       k8s: "1.25", go: "1.19", release_branch: "4.12"}
- {version: "4.13.1",        ocp: "4.13",       k8s: "1.26", go: "1.19", release_branch: "4.13"}
- {version: "4.14.1-4.14.4", ocp: "4.14",       k8s: "1.27", go: "1.20", release_branch: "4.14"}
- {version: "5.0.0",         ocp: "4.15, 4.16", k8s: "1.28", go: "1.20", release_branch: "4.15"}
- {version: "5.0.1-5.0.6",   ocp: "4.15, 4.16", k8s: "1.29", go: "1.21", release_branch: "4.16"}
- {version: "5.1.0",         ocp: "4.17, 4.18", k8s: "1.30", go: "1.22", release_branch: "4.17"}
- {version: "5.1.1-5.1.6",   ocp: "4.17, 4.18", k8s: "1.31", go: "1.22", release_branch: "4.18"}
- {version: "5.2.0",         ocp: "4.19, 4.20", k8s: "1.32", go: "1.23", release_branch: "4.19"}
- {version: "5.2.1-5.2.3",   ocp: "4.19, 4.20", k8s: "1.32", go: "1.23", release_branch: "4.19"}
- {version: "5.3.0-5.3.1",   ocp: "4.20, 4.21", k8s: "1.33", go: "1.24", release_branch: "4.20"}
- {version: "5.3.2-5.3.5",   ocp: "4.20, 4.21", k8s: "1.34", go: "1.24", release_branch: "4.21"}
- {version: "5.4.0-5.4.3",   ocp: "4.22, 5.0",  k8s: "1.35", go: "1.25", release_branch: "4.22"}
- {version: "5.4.4",         ocp: "4.22, 5.0",  k8s: "1.36", go: "1.26", release_branch: "5.0" }
```

## Rebase instruction

```
Steps:
- [ ] bump .ci-operator.yaml if needed (as a separate PR and wait until the changes gets propagated to https://github.com/openshift/release/tree/master/ci-operator/config/openshift/ of the corresponding CI definition)
- [ ] bump go version in a go.mod file if needed (check go.mod of the corresponding kubernetes release under https://github.com/kubernetes/kubernetes/branches)
- [ ] bump all k8s.io/*, github.com/openshift/* and other relevant dependencies (you can consults the corresponding go.mod file as mentioned previously)
- [ ] (recommended) commit all the go.mod and go.sum changes separatelly from `go mod vendor` changes
- [ ] run "go mod vendor" and commit the changes
- [ ] build the code (e.g. by running make) and adjust the code if needed to make the building step compile successfully
- [ ] run unit tests (e.g. by running make unit-tests) successfully
- [ ] commit the code adjustments if there are any
```

## Deploy the operator

### Quick Development

1. Build and push the operator image to a registry:
2. Ensure the `image` spec in `deploy/05_deployment.yaml` refers to the operator image you pushed
3. Run `oc create -f deploy/.`

### OperatorHub install with custom index image

1. Build a custom FBC (File-Based Catalog) via a PR against the `fbc` branch by extending either of the existing catalogs. Access the FBC pull Konflux job to get the FBC image.

1. Create and apply catalogsource manifest (remember to change 4-22 and <sha> to the right values):
   ```yaml
   apiVersion: operators.coreos.com/v1alpha1
   kind: CatalogSource
   metadata:
     name: cluster-kube-descheduler-operator
     namespace: openshift-marketplace
   spec:
     sourceType: grpc
     image: quay.io/redhat-user-workloads/kdo-workloads-tenant/kube-descheduler-operator-fbc-4-22:on-pr-<sha>
   ```

1. create `openshift-kube-descheduler-operator` namespace:
   ```
   $ oc create ns openshift-kube-descheduler-operator
   ```

1. open the console Operators -> OperatorHub, search for `descheduler operator` and install the operator


## Sample CR

A sample CR definition looks like below (the operator expects `cluster` CR under `openshift-kube-descheduler-operator` namespace):

```yaml
apiVersion: operator.openshift.io/v1
kind: KubeDescheduler
metadata:
  name: cluster
  namespace: openshift-kube-descheduler-operator
spec:
  deschedulingIntervalSeconds: 1800
  profiles:
  - AffinityAndTaints
  - LifecycleAndUtilization
  profileCustomizations:
    podLifetime: 5m
    namespaces:
      included:
      - ns1
      - ns2
```

The operator spec provides a `profiles` field, which allows users to set one or more descheduling profiles to enable.

These profiles map to preconfigured policy definitions, enabling several descheduler strategies grouped by intent, and
any that are enabled will be merged.

## Profiles

The following profiles are currently provided:
* [`AffinityAndTaints`](#AffinityAndTaints)
* [`TopologyAndDuplicates`](#TopologyAndDuplicates)
* [`SoftTopologyAndDuplicates`](#SoftTopologyAndDuplicates)
* [`LifecycleAndUtilization`](#LifecycleAndUtilization)
* [`LongLifecycle`](#LongLifecycle)
* [`CompactAndScale`](#compactandscale-techpreview)
* [`KubeVirtRelieveAndMigrate`](#kubevirtrelieveandmigrate)
* [`KubeVirtCompactAndScale`](#kubevirtcompactandscale)
* [`EvictPodsWithPVC`](#EvictPodsWithPVC)
* [`EvictPodsWithLocalStorage`](#EvictPodsWithLocalStorage)

Each of these enables cluster-wide descheduling (excluding openshift and kube-system namespaces) based on certain goals.

### AffinityAndTaints
This is the most basic descheduling profile and it removes running pods which violate node and pod affinity, and node
taints.

This profile enables the [`RemovePodsViolatingInterPodAntiAffinity`](https://github.com/kubernetes-sigs/descheduler/#removepodsviolatinginterpodantiaffinity),
[`RemovePodsViolatingNodeAffinity`](https://github.com/kubernetes-sigs/descheduler/#removepodsviolatingnodeaffinity), and
[`RemovePodsViolatingNodeTaints`](https://github.com/kubernetes-sigs/descheduler/#removepodsviolatingnodetaints) strategies.

### TopologyAndDuplicates
This profile attempts to balance pod distribution based on topology constraint definitions and evicting duplicate copies
of the same pod running on the same node. It enables the [`RemovePodsViolatingTopologySpreadConstraints`](https://github.com/kubernetes-sigs/descheduler/#removepodsviolatingtopologyspreadconstraint)
and [`RemoveDuplicates`](https://github.com/kubernetes-sigs/descheduler/#removeduplicates) strategies.

### SoftTopologyAndDuplicates
This profile is the same as `TopologyAndDuplicates`, however it will also consider pods with "soft" topology constraints
for eviction (ie, `whenUnsatisfiable: ScheduleAnyway`)

### LifecycleAndUtilization
This profile focuses on pod lifecycles and node resource consumption. It will evict any running pod older than 24 hours
and attempts to evict pods from "high utilization" nodes that can fit onto "low utilization" nodes. A high utilization
node is any node consuming more than 50% its available cpu, memory, *or* pod capacity. A low utilization node is any node
with less than 20% of its available cpu, memory, *and* pod capacity.

This profile enables the [`LowNodeUtilizaition`](https://github.com/kubernetes-sigs/descheduler/#lownodeutilization),
[`RemovePodsHavingTooManyRestarts`](https://github.com/kubernetes-sigs/descheduler/#removepodshavingtoomanyrestarts) and
[`PodLifeTime`](https://github.com/kubernetes-sigs/descheduler/#podlifetime) strategies. In the future, more configuration
may be made available through the operator for these strategies based on user feedback.

### LongLifecycle
This profile provides cluster resource balancing similar to [LifecycleAndUtilization](#LifecycleAndUtilization) for longer-running
clusters. It does not evict pods based on the 24 hour lifetime used by LifecycleAndUtilization.

### CompactAndScale
This profile seeks to evict pods to enable the same workload to run on a smaller set of nodes.
It will attempts to evict pods from "under utilized" nodes that can fit into fewer nodes.
An under utilized node is any node consuming less than 20% of its available cpu, memory, *and* pod capacity.

This profile enables the [`HighNodeUtilization`](https://github.com/kubernetes-sigs/descheduler/#highnodeutilization) strategy.
In the future, more configuration may be made available through the operator based on user feedback.

### KubeVirtRelieveAndMigrate

This profiles seeks to evict pods from high-cost nodes to relieve overall expenses while considering workload migration.
Node cost can include:
- Actual resource utilization: Increased resource pressure leads to higher overhead for running applications.
- Node maintenance costs: A higher number of containers on a node results in greater resource counting.
Migration strategies may involve VM live migration, state transitions between stateful set pods, and other methods.

This profile enables the [`LowNodeUtilization`](https://github.com/kubernetes-sigs/descheduler/#lownodeutilization) strategy
with `EvictionsInBackground` alpha feature enabled.
At the same time, allow the eviction of pods with PVC or local storage (both disabled by default),
as they are commonly encountered during VM eviction and migration.
Equivalent to enabling both `EvictPodsWithPVC` and `EvictPodsWithLocalStorage` profiles in parallel.
In the future, additional configurations may be introduced through the operator based on user feedback.

This profile sets a nodeSelector (`kubevirt.io/schedulable=true`)
in the Descheduler policy to limit its action to nodes that are considered schedulable for `KubeVirt`.
That nodeSelector is a top level configuration option affecting all the active descheduler profiles:
this profile is not expected to be combined with other profiles
unless all profiles are expected to operate over the same set of nodes.

This profile deploys the soft-tainter component to dynamically set/remove soft taints according to the
same criteria used for load aware descheduling. In case of load-aware descheduling we can potentially have a
relevant asymmetry between the descheduling and successive scheduling decisions.
The soft taints set by the descheduler soft-tainter act as a hint for the scheduler to mitigate
this asymmetry and foster a quicker convergence.

This profile requires [PSI](https://docs.kernel.org/accounting/psi.html) metrics to be enabled (psi=1 kernel parameter)
for all the worker nodes.

The profile exposes the following customizations:
- `devLowNodeUtilizationThresholds`: Sets experimental thresholds for the LowNodeUtilization strategy.
- `devActualUtilizationProfile`: Enable load-aware descheduling.
- `devDeviationThresholds`: Have the thresholds be based on the average utilization.
- `devMigrationCooldown`: Base cooldown after a VM migration before the same VM is eligible for re-eviction.
- `devMaxMigrationCooldown`: Upper bound on the exponential backoff cooldown between successive migrations.
- `devMigrationHistoryWindow`: Sliding window over which past migrations are counted for backoff calculation.

By default, this profile will enable load-aware descheduling based on the `PrometheusCPUMemoryCombinedProfile` Prometheus query. That query is based on a recording rule combining the impact of CPU and memory utilization and PSI pressure.
By default, the thresholds will be dynamic (based on the distance from the average utilization) and asymmetric (all the nodes below the average will be considered as underutilized to help rebalancing overutilized outliers) tolerating low deviations (10%).

By default, this profile configures the descheduler to restrict the maximum number of overall parallel evictions to 5 and
the maximum number of evictions per node to 2 aligning with KubeVirt defaults around concurrent live migrations.
Those two values can be customized with `evictionLimits.total` and `evictionLimits.node` parameters.

This profile configures the `DefaultEvictor` plugin with a `Mandatory noEvictionPolicy`. As a result, the `descheduler.alpha.kubernetes.io/prefer-no-eviction` annotation can be dynamically applied to VM templates and/or VMIs to exclude them from the descheduler's scope.

This profile also enables the `KubevirtMigrationAware` plugin as both a filter and a pre-eviction filter.
As a filter, it hard-blocks eviction of any pod whose VMI has a live migration already in progress.
As a pre-eviction filter, it applies an adaptive cooldown after each migration completes, using exponential
backoff bounded by a configurable maximum, to prevent cascading re-evictions of the same VM.
The cooldown parameters can be tuned with the `devMigrationCooldown`, `devMaxMigrationCooldown`, and
`devMigrationHistoryWindow` profile customizations.

### KubeVirtCompactAndScale

This profile seeks to run the same set of virtual machines on fewer nodes, so
that the surplus nodes can be removed and their cost reclaimed. It evicts
workload from the *least* utilized KubeVirt nodes and relies on live migration
to move the VMs elsewhere.

This profile enables the [`HighNodeUtilization`](https://github.com/kubernetes-sigs/descheduler/#highnodeutilization)
strategy together with the `KubevirtMigrationAware` plugin, which blocks
eviction of a VM while a live migration for it is already in progress and
applies an adaptive, exponentially backed-off cooldown after each migration
completes. The `DefaultEvictor` is configured with `nodeFit`, so a VM is only
evicted when the scheduler has somewhere valid to place it.

Unlike `CompactAndScale`, this profile evicts virt-launcher pods that carry
`emptyDir` scratch volumes: KubeVirt regenerates those volumes on the target
node during a live migration, so `emptyDir` does not make a VMI non-migratable.
Only `hostPath` storage pins a pod to its node; a VM backed by `hostPath`
cannot live-migrate and is not evicted by this profile. The `EvictPodsWithLocalStorage`
profile is therefore redundant here.

The pinned `KubevirtMigrationAware` plugin blocks eviction while a migration is
in progress and applies a post-migration cooldown; it does **not** verify that a
VMI is migratable. The compactor refuses to seal a node whose virt-launcher
pod's VMI reports `LiveMigratable=False` (see the compactor paragraph below).

This profile sets the same nodeSelector (`kubevirt.io/schedulable=true`) as
`KubeVirtRelieveAndMigrate`, limiting its action to nodes that are schedulable
for KubeVirt.

Unlike `KubeVirtRelieveAndMigrate`, this profile does **not** require
[PSI](https://docs.kernel.org/accounting/psi.html) metrics or Prometheus: the
packing decision is based on resource requests, not on measured load. The
`KubevirtMigrationAware` cooldown works from the VMI object's own
`status.migrationState`, so no metrics provider is involved.

By default, this profile configures the descheduler to restrict the maximum
number of overall parallel evictions to 5 and the maximum number of evictions
per node to 2, aligning with KubeVirt defaults around concurrent live
migrations. Those two values can be customized with `evictionLimits.total` and
`evictionLimits.node` parameters.

This profile also deploys the node compactor, which marks a drained, least
utilized node with a `NoSchedule` taint
(`compaction.descheduler.openshift.io/sealed=true`) so the scheduler cannot
place migrated VMs back onto it. The compactor seals at most one node per
descheduler cycle, only in `Automatic` mode, never seals a node that still hosts
pods pinned by `hostPath` storage or a virt-launcher whose VMI reports
`LiveMigratable=False`, and pauses once only the configured number of ready
KubeVirt nodes remain (`devMinCompactionReadyNodes`, default 2).
It does **not** delete machines: once a sealed node is empty, removal is up to
the Machine API, the cluster autoscaler, or an operator.
If removal does not happen and the cluster later needs the capacity (pending
pods that fit no ready node), the compactor unseals a node so the scheduler can
use it again.

The profile exposes the following customizations:

- `devHighNodeUtilizationThresholds`: sets the packing threshold. `Minimal`
  (10%), `Modest` (20%, default) and `Moderate` (30%).
- `devMigrationCooldown`, `devMaxMigrationCooldown`,
  `devMigrationHistoryWindow`: tune the `KubevirtMigrationAware` cooldown, as
  described for `KubeVirtRelieveAndMigrate`.

> **Important — compaction of an already-idle cluster.** The underlying
> `HighNodeUtilization` strategy does nothing when *every* node is below the
> packing threshold ("All nodes are underutilized, nothing to do here"). On a
> cluster where all nodes are lightly loaded, no VMs will be moved until
> `devHighNodeUtilizationThresholds` is lowered to `Minimal`.

```yaml
apiVersion: operator.openshift.io/v1
kind: KubeDescheduler
metadata:
  name: cluster
  namespace: openshift-kube-descheduler-operator
spec:
  managementState: Managed
  deschedulingIntervalSeconds: 3600
  mode: Automatic
  profiles:
  - KubeVirtCompactAndScale
  profileCustomizations:
    devHighNodeUtilizationThresholds: Minimal
```

### EvictPodsWithPVC
By default, the operator prevents pods with PVCs from being evicted. Enabling this
profile in combination with any of the above profiles allows pods with PVCs to be
eligible for eviction.

### EvictPodsWithLocalStorage
By default, pods with local storage are not eligible to be considered for eviction by any
profile. Using this profile allows them to be evicted if necessary. A pod is defined as using
local storage if any of its volumes have `HostPath` or `EmptyDir` set (note that a pod that only
uses PVCs does not fit this definition, and will need the `EvictPodsWithPVC` profile instead. Pods
that use both will need both profiles to be evicted).

## Profile Customizations
Some profiles expose options which may be used to configure the underlying Descheduler strategy parameters. These are available under
the `profileCustomizations` field:

|Name|Type|Description|
|---|---|---|
|`podLifetime`|`time.Duration`|Sets the lifetime value for pods evicted by the `LifecycleAndUtilization` profile|
|`thresholdPriorityClassName`|`string`|Sets the priority class threshold by name for all strategies|
|`thresholdPriority`|`string`|Sets the priority class threshold by value for all strategies|
|`namespaces.included`, `namespaces.excluded`|`[]string`| Sets the included/excluded namespaces for all strategies (included namespaces are not allowed to include protected namespaces which consist of `kube-system`, `hypershift` and all `openshift-` prefixed namespaces)|
| `devLowNodeUtilizationThresholds` | `string` | Sets experimental thresholds for the [LowNodeUtilization](https://github.com/kubernetes-sigs/descheduler#lownodeutilization) strategy of the `LifecycleAndUtilization` profile in the following ratios: `Low` for 10%:30%, `Medium` for 20%:50%, `High` for 40%:70%|
|`devEnableEvictionsInBackground`|`bool`| Enables descheduler's EvictionsInBackground alpha feature. The EvictionsInBackground alpha feature is a subject to change. Currently provided as an experimental feature.|
| `devHighNodeUtilizationThresholds` | `string` | Sets thresholds for the [HighNodeUtilization](https://github.com/kubernetes-sigs/descheduler#highnodeutilization) strategy of the `CompactAndScale` and `KubeVirtCompactAndScale` profiles in the following ratios: `Minimal` for 10%, `Modest` for 20%, `Moderate` for 30%. Currently provided as an experimental feature.|
| `devMinCompactionReadyNodes` | `int32` | Sets the minimum number of schedulable KubeVirt nodes the node compactor must leave available before it stops sealing nodes for removal, for the `KubeVirtCompactAndScale` profile. Defaults to `2`. Raising it keeps more capacity in reserve; setting it to `1` allows draining down to a single node. |
|`devActualUtilizationProfile`|`string`| Sets a profile that gets translated into a predefined prometheus query |
| `devDeviationThresholds` | `string` | Have the thresholds be based on the average utilization. Thresholds signify the distance from the average node utilization. An AsymmetricDeviationThreshold will force all nodes below the average to be considered as underutilized to help rebalancing overutilized outliers. Supported settings: `Low`: 10%:10%, `Medium`: 20%:20%, `High`: 30%:30%, `AsymmetricLow`: 0%:10%, `AsymmetricMedium`: 0%:20%, `AsymmetricHigh`: 0%:30% |
| `devMigrationCooldown` | `duration` | Sets the base cooldown period for the `KubevirtMigrationAware` plugin of the `KubeVirtRelieveAndMigrate` profile. After a VM migration completes, the plugin will not evict that VM again for at least this duration (subject to exponential backoff). Only applicable to the `KubeVirtRelieveAndMigrate` and `KubeVirtCompactAndScale` profiles. |
| `devMaxMigrationCooldown` | `duration` | Sets the upper bound on the exponential backoff cooldown for the `KubevirtMigrationAware` plugin of the `KubeVirtRelieveAndMigrate` profile. Regardless of how many migrations have occurred within the history window, the cooldown will not exceed this value. Only applicable to the `KubeVirtRelieveAndMigrate` and `KubeVirtCompactAndScale` profiles. |
| `devMigrationHistoryWindow` | `duration` | Sets the sliding time window used by the `KubevirtMigrationAware` plugin to count past migrations when computing the exponential backoff cooldown. Only applicable to the `KubeVirtRelieveAndMigrate` and `KubeVirtCompactAndScale` profiles. |

## Prometheus query profiles
The operator provides the following profiles:
- `PrometheusCPUUsage`: `instance:node_cpu:rate:sum` (metric available in OpenShift by default)
- `PrometheusCPUPSIPressure`: `rate(node_pressure_cpu_waiting_seconds_total[1m])` (`node_pressure_cpu_waiting_seconds_total` is reported in OpenShift only for nodes configured with psi=1 kernel argument)
- `PrometheusCPUPSIPressureByUtilization`: `avg by (instance) ( rate(node_pressure_cpu_waiting_seconds_total[1m])) and (1 - avg by (instance) (rate(node_cpu_seconds_total{mode="idle"}[1m]))) > 0.7 or avg by (instance) ( rate(node_pressure_cpu_waiting_seconds_total[1m])) * 0` (`node_pressure_cpu_waiting_seconds_total` is reported in OpenShift only for nodes configured with psi=1 kernel argument; the query is filtering out PSI pressure on nodes with average CPU utilization < 0.7 to filter out false positives pressure spikes due to self imposed CPU throttling)
- `PrometheusMemoryPSIPressure`: `rate(node_pressure_memory_waiting_seconds_total[1m])` (`node_pressure_memory_waiting_seconds_total` is reported in OpenShift only for nodes configured with psi=1 kernel argument)
- `PrometheusIOPSIPressure`: `rate(node_pressure_io_waiting_seconds_total[1m])` (`node_pressure_memory_waiting_seconds_total` is reported in OpenShift only for nodes configured with psi=1 kernel argument)
- `PrometheusCPUCombined`: `descheduler:combined_utilization_and_pressure:avg1m` (`descheduler:combined_utilization_and_pressure:avg1m` uses a combination of CPU utilization and CPU PSI pressure based on a recording rule; CPU PSI pressure is reported in OpenShift only for nodes configured with psi=1 kernel argument)
- `PrometheusCPUMemoryCombinedProfile`: `descheduler:node:linear_amplified_ideal_point_positive_distance:k3:avg1m` (`descheduler:node:linear_amplified_ideal_point_positive_distance:k3:avg1m` uses a multidimensional combination of CPU (utilization and pressure) and memory (utilization and pressure) based on a recording rule; PSI pressure is reported in OpenShift only for nodes configured with psi=1 kernel argument)

```yaml
apiVersion: operator.openshift.io/v1
kind: KubeDescheduler
metadata:
  name: cluster
  namespace: openshift-kube-descheduler-operator
spec:
  managementState: Managed
  deschedulingIntervalSeconds: 3600
  profiles:
  - KubeVirtRelieveAndMigrate
  profileCustomizations:
    devActualUtilizationProfile: PrometheusCPUMemoryCombinedProfile
```

## Descheduling modes
The operator provides two modes of eviction:
- `Predictive`: configures the descheduler to only simulate eviction
- `Automatic`: configures the descheduler to evict pods

The predictive mode is the default mode.
The descheduler in either of the modes still produces metrics (unless the metrics are disabled).
When the predictive mode is configured, the reported metrics can serve as an estimation
of evicted pods in the cluster.


## How does the descheduler operator work?

Descheduler operator at a high level is responsible for watching the above CR
- Create a configmap that could be used by descheduler.
- Run descheduler as a deployment mounting the configmap as a policy file in the pod.

The configmap created from above sample CR definition looks like this:

```yaml
apiVersion: descheduler/v1alpha1
    kind: DeschedulerPolicy
    strategies:
      RemovePodsViolatingInterPodAntiAffinity:
        enabled: true
        ...
      RemovePodsViolatingNodeAffinity:
        enabled: true
        params:
          ...
          nodeAffinityType:
          - requiredDuringSchedulingIgnoredDuringExecution
      RemovePodsViolatingNodeTaints:
        enabled: true
        ...
```
(Some generated parameters omitted.)


## Parameters
The Descheduler operator exposes the following parameters in its CRD:

|Name|Type|Description|
|---|---|---|
|`deschedulingIntervalSeconds`|`int32`|Sets the number of seconds between descheduler runs|
|`profiles`|`[]string`|Sets which descheduler strategy profiles are enabled|
|`profileCustomizations`|`map`|Contains various parameters for modifying the default behavior of certain profiles|
|`mode`|`string`|Configures the descheduler to either evict pods or to simulate the eviction|
|`evictionLimits`|`map`|Restrict the number of evictions during each descheduling run. Available fields are: `total`|
|`evictionLimits.total`|`int32`|Restricts the maximum number of overall evictions|
|`evictionLimits.node`|`int32`|Restricts the maximum number of of evictions per node|

## Tests

This repository is compatible with the [OpenShift Tests Extension (OTE)](https://github.com/openshift-eng/openshift-tests-extension) framework.

### Building the test binary

```bash
make build
```

### Running test suites and tests

```bash
# Run a specific test suite or test
./cluster-kube-descheduler-operator-tests-ext run-suite openshift/cluster-kube-descheduler-operator/all
./cluster-kube-descheduler-operator-tests-ext run-test "test-name"

# Run with JUnit output
./cluster-kube-descheduler-operator-tests-ext run-suite openshift/cluster-kube-descheduler-operator/all --junit-path /tmp/junit.xml
```

### Listing available tests and suites

```bash
# List all test suites
./cluster-kube-descheduler-operator-tests-ext list suites

# List tests in a suite
./cluster-kube-descheduler-operator-tests-ext list tests --suite=openshift/cluster-kube-descheduler-operator/all
```

For more information about the OTE framework, see the [openshift-tests-extension documentation](https://github.com/openshift-eng/openshift-tests-extension).
