# Boot fence (PROTOTYPE)

Keeps a node that has just booted from speaking BGP until this boot's gate state is confirmed, so
that a Member returning from a power loss does not advertise its anycast address from the
EndpointSlices persisted before the outage. Why it exists and what was measured:
[design/09-anycast-bgp.md](../../design/09-anycast-bgp.md#boot-fence-prototype). Not for production.

| file | where it runs | what it does |
|---|---|---|
| `cattleset-boot-fence.sh`, `*.service` | host, systemd | drops TCP 179 (both directions, IPv4 and IPv6) before kubelet starts; lifts it when the request file holds this boot's token |
| `release-agent.yaml`, `release.sh`, `Dockerfile` | DaemonSet | asks for the lift once the gate state is confirmed for this boot |
| `release_test.sh` | anywhere with bash and jq | the agent's decisions against a faked API and Cilium |

## Before you install

- It drops **all** BGP of the node, not only the anycast address. If pod networking or anything the API
  server depends on is routed by BGP, do not use it: the release agent could never reach the API.
- Set the speaker's connect retry short (Cilium: `CiliumBGPPeerConfig` `timers.connectRetryTimeSeconds: 5`,
  the default is 120 s). Leave BGP graceful restart off.
- A firewall that flushes the whole ruleset **after** boot (`nft flush ruleset`, a firewalld reload) removes
  the fence: it then fails open until the next boot.

## Install (per node)

```console
docker build -t <registry>/cattleset-boot-fence:prototype deploy/boot-fence
# on the node
install -m 755 cattleset-boot-fence.sh /usr/local/sbin/cattleset-boot-fence
install -m 644 cattleset-boot-fence.service cattleset-boot-fence-release.service /etc/systemd/system/
cattleset-boot-fence adopt          # a running node is not fenced until its next boot
systemctl daemon-reload
systemctl enable --now cattleset-boot-fence cattleset-boot-fence-release
# then, with the image in release-agent.yaml set to yours
kubectl label node <node> apps.k8s.appscode.com/boot-fence=true
kubectl apply -f release-agent.yaml   # remove CILIUM_SOCKET and its volume for another speaker
```

## Break-glass

A broken or absent release agent, gate agent or API server leaves the node unadvertised, **including
when it is the only site left**. After checking that this site should serve:

```console
cattleset-boot-fence status         # fenced | open, and why it was opened
cattleset-boot-fence lift           # until the next boot
```

To remove the fence altogether: `cattleset-boot-fence lift && systemctl disable cattleset-boot-fence cattleset-boot-fence-release`.
`systemctl stop` alone does not remove the rules.
