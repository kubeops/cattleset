# hack/e2e-arch

The reference architectures of `design/` (01 to 09) as e2e cases, on kind clusters with real OCM, the hub controller
with its webhook, and the gate agents, built from the checkout. TEST.md has the usage and the host requirements; this
file is for whoever changes a case.

```
hack/e2e-arch.sh list | check | versions | clean
hack/e2e-arch.sh <name|number>... | all
```

## Layout

| File | Role |
|---|---|
| `../e2e-arch.sh` | the entry point: runs a case in its own process, tees `run.log`, dumps and cleans up |
| `cases.txt` | the registry: `name \| design document \| platform \| job timeout in minutes \| title`; the workflow's matrix is built from it |
| `versions.sh` | every pinned tool, chart and image version, with sha256 sums |
| `install-tools.sh` | installs the pinned kind, kubectl and helm; prints the directory |
| `lib.sh` | settings, time bounds (each with its justification), assertions, diagnostics, readers of a herd's state |
| `platform.sh` | the layers: `base_up`, `istio_up`, `slice_up`, `k8gb_up`, `deploy_design`, `lab_down` |
| `scenarios.sh` | the shared lifecycle: `ap_steady`, `ap_agent_restart` (the serving Member's gate agent is rolled and its leader killed: the site never closes), `ap_planned`, `ap_kill`, `ap_restore`, `ap_lifecycle`, and the optional hooks a case defines to look at its own layer between the steps |
| `anycast.sh` | what the two anycast cases share: the router read through FRR's JSON, the clients behind it, a probe per Member, and the hooks that judge the router at each step |
| `case-<name>.sh` | one architecture: its variables, and `case_run` (and `case_up` when it needs its own platform) |

The lab layer is `hack/mesh-lab` and `hack/traffic-lab`; they take their names, subnet, image tags and chart versions
from the environment, which `lib.sh` sets, so a run never shares a cluster, a network or an image with another lab. Every
cluster, container and network of a run starts with `cattleset-e2e`, and `hack/e2e-arch.sh clean` removes only those.

## Adding an architecture (09 was the last: two cases, because MetalLB and Cilium need different clusters)

1. A line in `cases.txt`. The design document is found by its number (`design/09-*.md`); several cases may run one document.
   A word that begins several names (`anycast` for `anycast-metallb` and `anycast-cilium`) runs all of them on the command line.
2. The same name in the `options:` list of `.github/workflows/e2e-arch.yml`, in the registry's order, with such a word before
   the first name it covers. `hack/e2e-arch.sh check` fails until the registry, the case files, the documents and the workflow agree.
3. `case-<name>.sh`. Set `CASE_PLAYED` and `CASE_NOT_COVERED` (they go into the job summary), `AP_ACTIVE` and
   `AP_STANDBY` (the replica counts of the manifests), and define `case_run`. Most cases deploy the design's manifests with
   `deploy_design NN-dir [files]`, point the readers at the herd with `use_herd NS NAME [DB APP]`, and call
   `ap_lifecycle` for the shared steady state, gate agent restart, planned switchover, loss of dc-a, restart and failback; add what is
   specific to the architecture before and after. Override `clients_start`, `client_files` and `client_rule` when the
   clients are not a pod per Member calling its own Service (the Istio, KubeSlice, k8gb and anycast cases do). A platform of its
   own (a new `platform` value in the registry) needs a branch in `default_up` in `hack/e2e-arch.sh` and in `cmd_check`, or a
   `case_up`. What is true of the layer between the steps (the router's table, in 09) is judged by defining the hooks
   documented at the top of `scenarios.sh` (`ap_after_move`, `ap_planned_extra`, `ap_after_kill`, `ap_kill_extra`,
   `ap_before_restore`, `ap_after_restore`); a hook that finds nothing to judge must fail, not pass (`routes_sampled`).

## Rules the assertions follow

* An assertion that waits (`eventually`) names the mechanism its bound covers, in `lib.sh`; a check that something does
  *not* happen (`holds`, a sampler, a request log) runs for a window that is longer than the mechanism that would
  break it.
* A client that can only be shown "the closed site did not answer" is not asked to be served (`client_rule` `deny`).
* Nothing played is claimed as real: `CASE_PLAYED` says what is played, and the summary prints it.
* A case that finds a bug in the product fails; do not widen a bound or skip a client to get it green.
* An assertion about one step whose failure should not hide the steps after it may be soft (`soft_assert_eq`, `soft_assert_ge`,
  `soft_fail`): the failure is printed and recorded, the case goes on, and `settle_deferred` fails it at its end with every
  recorded failure. A soft assertion is as red as any other; it only keeps the later steps reporting. The anycast cases use it
  for what a Member that returns after being lost does to the router while another site is open.
* A loop that runs inside a container is ended inside it (`clients_stop`): killing the `docker exec` that started it does not
  end it, and it would send requests through every later step.
