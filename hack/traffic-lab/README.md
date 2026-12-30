# traffic lab

Scripts that built and measured the traffic options of `design/networking.md`: k8gb GSLB
(`design/08-k8gb-gslb.md`), Istio multicluster (`design/06-istio.md`) and anycast over BGP
(`design/09-anycast-bgp.md`). The lab reuses the scripts of `hack/mesh-lab` under other names
(`PFX=cattleset-traffic-`), so the two never share a cluster or a network. It creates only clusters
named `cattleset-traffic-*`, containers named `cattleset-traffic-lab-*` and the docker network
`cattleset-traffic`, uses a private kubeconfig (`$LAB/kubeconfig`, `LAB` defaults to
`~/cattleset-traffic-lab`) and never touches other clusters or containers.

Every name is taken from the environment, and the defaults are the ones above, so another harness can run the same scripts
under its own names: `PFX`, `NET`, `SUBNET`, `LAB`, `POOL_PREFIX`, `BIND_IP` and `RESOLVER_IP` (see `env.sh`), and for the
anycast scripts `ROUTER_IP` (the router's address on the lab network, which `anycast/metallb.sh` and `anycast/cilium.sh`
write into the design's BGP objects in place of 172.31.0.250), `ROUTER` and `CLIENT_PFX` (the containers, which start with
`PFX`), `VIP` and `FRR_IMAGE`. `hack/e2e-arch.sh` does so for its anycast cases (TEST.md).

Two kind clusters, not three: this host allows 128 inotify instances to the user that runs the kind nodes,
and three clusters with OCM and a hub controller used all of them (kube-proxy and MetalLB then failed with
"too many open files"). The OCM hub and the CattleSet controller therefore run on `dc-b` (`HUBDC=dc-b`),
the OCM add-on and placement controllers are scaled to zero, and CoreDNS runs one replica. Consequences:
losing `dc-b` loses the controller, so "losing a whole Member" stops `dc-a`; and there is no third
location for an Arbiter. Run one stack at a time: each needs its own `base.sh` after `down.sh`.

```
hack/traffic-lab/base.sh               # two clusters, MetalLB, real OCM, hub controller and gate agents from this tree, a database per Member, the dr-controlplane player
hack/traffic-lab/k8gb/up.sh            # Envoy Gateway, k8gb, bind (edge DNS) and a resolver
hack/mesh-lab/app.sh 08-k8gb-gslb      # (with env.sh sourced) the design manifests, applied to the hub
hack/traffic-lab/k8gb/run.sh steady planned kill
hack/traffic-lab/k8gb/migrate.sh       # the upgrade of a legacy-group Gslb (OLD_BIN, NEW_BIN)
hack/traffic-lab/istio/run.sh rule steady planned kill killnodr   # after hack/mesh-lab/istio.sh, istio-ingress.sh, clients.sh, app.sh 06-istio
hack/traffic-lab/anycast/router.sh up  # FRRouting container peering with both Members, and two clients behind it
hack/traffic-lab/anycast/metallb.sh    # MetalLB BGP objects (for Cilium: CNI_CILIUM=1 NO_METALLB=1 base.sh, then anycast/cilium.sh)
hack/mesh-lab/app.sh 09-anycast-bgp/metallb   # or 09-anycast-bgp/cilium
hack/traffic-lab/anycast/run.sh steady policy planned kill   # KILL_CMD=pause freezes the node instead of stopping it
hack/traffic-lab/anycast/routes.sh 150 # the router's next hops for the address every 0.5 s
hack/traffic-lab/down.sh               # delete the lab (ALL=1 also the network and $LAB)
```

`dnsloop.sh` is the client of a DNS name (it asks a recursive resolver on every request, or resolves once with
`PINNED=1`); `lib.sh` holds the scenarios every stack is put through (steady, planned switchover and failback,
a whole Member stopped, restored and failed back). `hack/mesh-lab/drc.sh` plays dr-controlplane and the
failure detector (a fixed `DETECT`, 10 s); the two databases are independent PostgreSQL instances.
