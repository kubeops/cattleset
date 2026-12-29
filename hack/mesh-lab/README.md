# mesh lab

Scripts that built and measured the Istio and KubeSlice reference architectures (`design/06-istio.md`, `design/07-kubeslice.md`) on real
kind clusters. They create only clusters named `cattleset-*` and a docker network `cattleset-mesh`,
use a private kubeconfig (`$LAB/kubeconfig`, `LAB` defaults to `~/cattleset-mesh-lab`), and never touch other
clusters. Needs kind, kubectl, helm, docker, jq, openssl, curl and about 8 GB of free memory. Run the heavy
steps under `flock /tmp/heavy-job.lock` on a shared host.

```
hack/mesh-lab/tools.sh                 # clusteradm v1.4.0, istioctl 1.32.2 and the Istio release, MetalLB v0.16.2
hack/mesh-lab/up.sh                    # hub + dc-a + dc-b, MetalLB, real OCM, CattleSet hub and gate agents, a PostgreSQL pod per Member
hack/mesh-lab/drc.sh seed && hack/mesh-lab/drc.sh start   # plays dr-controlplane (Leases, markers) and the database operator
hack/mesh-lab/istio.sh                 # Istio multi-primary, multi-network, east-west gateways, remote secrets
hack/mesh-lab/istio-ingress.sh         # an ingress gateway per Member, Gateway and VirtualService
hack/mesh-lab/clients.sh               # an in-mesh request client per Member
hack/mesh-lab/app.sh 06-istio          # the design manifests, applied to the hub
hack/mesh-lab/checks-istio.sh steady planned locality dbleak inject kill killdr
hack/mesh-lab/down.sh                  # delete the lab (ALL=1 also the network)
```

`loop.sh` and `analyze.sh` are the request loop and its summary; `traffic-lib.sh` runs four loops at once.
`drc.sh move DC` plays what dr-controlplane does in a failover; it is not dr-controlplane. The two databases are
independent PostgreSQL instances (no replication), and the failure detector is a fixed wait (`DETECT`, 10 s).
The application image is `app/Dockerfile` (a CGI script on `postgres:17-alpine`).

## KubeSlice (design/07-kubeslice.md)

One stack at a time on a 16 GB host: `down.sh` the Istio lab first.

```
CNI_CALICO=1 hack/mesh-lab/up.sh       # as above, with Calico as the CNI on the three clusters
hack/mesh-lab/drc.sh seed && hack/mesh-lab/drc.sh start
hack/mesh-lab/kubeslice.sh             # cert-manager, the controller on the hub, a worker per Member, the slice "demo" over namespace orders
hack/mesh-lab/app.sh 07-kubeslice      # the design manifests (the ServiceExport is applied by checks-slice.sh)
hack/mesh-lab/checks-slice.sh clients gate selector newpods agentdown propagation db inject kill failback
```

`checks-slice.sh` keeps its output under `$LAB/results/slice`. `LOOP_RR=HOST` makes `loop.sh` resolve HOST once a
second itself (curl's own lookups against the slice's DNS stub were unreliable), `LOOP_FIRST=1` takes the first
address and otherwise it picks one at random; `LOOP_IPV4=1` asks for A records only.
