#!/usr/bin/env bash

# Copyright AppsCode Inc. and Contributors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Every version the architecture e2e (hack/e2e-arch.sh) runs with. Source it; do not run it.
# The tools and charts are pinned, and what is downloaded is checked against a SHA-256 here,
# so a run on a developer machine and a run on GitHub use the same bits. Change a pin and
# its checksum in the same commit, and say in the commit what was re-run.
#
# The pins of the lab scripts themselves live where they are used and are printed by
# "hack/e2e-arch.sh versions": OCM, Istio and MetalLB (hack/mesh-lab/lib.sh, with their
# checksums), and the values exported below that the labs read.

# Host tools (hack/e2e-arch/install-tools.sh installs them, checksum verified).
E2E_KIND_VERSION=v0.33.0
E2E_KIND_SHA256=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d
E2E_KUBECTL_VERSION=v1.35.8
E2E_KUBECTL_SHA256=874d5e72dbb819f43cff16bcd1e4f8bac5b7f2361fe1e55049b0a6c676fb0cbf
E2E_HELM_VERSION=v3.22.1
E2E_HELM_SHA256=896cf63684a42a723d61c980369d6e588330927deb13676ca0d85006dd6da0ea

# The Kubernetes of every kind cluster: the node image kind v0.33.0 ships for 1.35, by digest.
export NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0

# Read by the lab scripts (their own defaults are the same values).
export K8GB_VERSION=v1.1.0     # chart, hack/traffic-lab/k8gb/up.sh
export CILIUM_VERSION=1.19.12  # chart, hack/mesh-lab/up.sh with CNI_CILIUM=1 (the BGP speaker of the Cilium case)
export EG_VERSION=v1.10.1      # Envoy Gateway chart, same
export KUBESLICE_VERSION=1.5.0 # controller and worker charts, hack/mesh-lab/kubeslice.sh
export CERT_MANAGER_CHART_VERSION=v1.7.0
export CALICO_VERSION=v3.33.1 # hack/mesh-lab/up.sh with CNI_CALICO=1

# The CRDs the cases without a real k8gb or Gateway controller install, so that what the hub
# controller renders (a Gslb, an HTTPRoute) is validated by the real API server.
E2E_GATEWAY_API_VERSION=v1.6.3
E2E_GATEWAY_API_SHA256=356c2b8e286a964dc20995435659ad1095386329974793af10bbfe3eff977fe5
export K8GB_CHART_SHA256=0ec2da9adcc5bf58ad40cc4d14b91dcc329e3900a89af46534d287a38072567f
export CILIUM_CHART_SHA256=f4abec6d3f21587cac849fba2c74f055306fd2c936ec7b5639778a3d862cacc2

# The router of the anycast cases (hack/traffic-lab/anycast/router.sh), by digest: FRRouting 10.3.0, the version
# design/09-anycast-bgp.md was measured with. MetalLB is METALLB_VERSION of hack/mesh-lab/lib.sh (its manifest is
# checked against a sha256 there).
export FRR_IMAGE=quay.io/frrouting/frr@sha256:c26f183a7ac0ece17565bc147d2e7126d6f24a55b178c6a5275b4902b921692b
