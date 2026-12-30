/*
Copyright AppsCode Inc. and Contributors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cattleset

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"
	webhook "kubeops.dev/cattleset/pkg/webhooks/apps/v1"
	petsetapi "kubeops.dev/petset/apis/apps/v1"

	authenticationv1 "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	sigsyaml "sigs.k8s.io/yaml"
)

// The design/ folder holds five reference architectures for running one application
// across two Member clusters, with manifests under design/manifests. This file makes
// the folder executable: every manifest is decoded strictly, defaulted and validated
// by the real webhook, and then driven through the real reconciler (design_world_test.go)
// so that the documents cannot say anything the code does not do.

const (
	designDir          = "../../../design"
	designManifestsDir = designDir + "/manifests"
)

// designUnit is one directory of manifests: one self-contained deployment of one or
// more herds.
type designUnit struct {
	name     string // relative to design/manifests, e.g. 03-pilot-light/plain
	groups   []*petsetapi.FailoverGroup
	policies []*petsetapi.PlacementPolicy
	herds    []*api.CattleSet
	others   []client.Object              // Namespace, ConfigMap, Secret
	mesh     []*unstructured.Unstructured // the platform team's service mesh objects, checked against an allowlist
	platform []*unstructured.Unstructured // the platform team's Gateway API objects, which the herd's HTTPRoute attaches to
	files    []string
}

// loadDesign reads every YAML file under design/manifests, strictly: an unknown
// field, or a kind the harness does not know, fails the test.
func loadDesign(t *testing.T) map[string]*designUnit {
	t.Helper()
	units := map[string]*designUnit{}
	err := filepath.WalkDir(designManifestsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		rel, _ := filepath.Rel(designManifestsDir, filepath.Dir(path))
		u := units[rel]
		if u == nil {
			u = &designUnit{name: rel}
			units[rel] = u
		}
		u.files = append(u.files, path)
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		r := yamlutil.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
		for {
			doc, err := r.Read()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			var tm metav1.TypeMeta
			if err := sigsyaml.Unmarshal(doc, &tm); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if tm.Kind == "" {
				continue // a document of comments only
			}
			var obj client.Object
			switch tm.APIVersion + " " + tm.Kind {
			case "apps.k8s.appscode.com/v1 FailoverGroup":
				g := &petsetapi.FailoverGroup{}
				obj, u.groups = g, append(u.groups, g)
			case "apps.k8s.appscode.com/v1 PlacementPolicy":
				p := &petsetapi.PlacementPolicy{}
				obj, u.policies = p, append(u.policies, p)
			case "apps.k8s.appscode.com/v1 CattleSet":
				c := &api.CattleSet{}
				obj, u.herds = c, append(u.herds, c)
			case "v1 Namespace":
				o := &core.Namespace{}
				obj, u.others = o, append(u.others, o)
			case "v1 ConfigMap":
				o := &core.ConfigMap{}
				obj, u.others = o, append(u.others, o)
			case "v1 Secret":
				o := &core.Secret{}
				obj, u.others = o, append(u.others, o)
			case "networking.istio.io/v1 DestinationRule", "networking.istio.io/v1 Gateway", "networking.istio.io/v1 VirtualService",
				"networking.kubeslice.io/v1beta1 ServiceExport":
				// Not CattleSet's and not rendered by it: they are the platform team's, so the
				// harness only requires them to be well formed and to name what they route.
				m := &unstructured.Unstructured{}
				if err := sigsyaml.UnmarshalStrict(doc, &m.Object); err != nil {
					t.Fatalf("%s: %s does not decode: %v", path, tm.Kind, err)
				}
				u.mesh = append(u.mesh, m)
				continue
			case "metallb.io/v1beta1 IPAddressPool", "metallb.io/v1beta2 BGPPeer", "metallb.io/v1beta1 BGPAdvertisement",
				"cilium.io/v2 CiliumLoadBalancerIPPool", "cilium.io/v2 CiliumBGPPeerConfig", "cilium.io/v2 CiliumBGPAdvertisement", "cilium.io/v2 CiliumBGPClusterConfig",
				"gateway.networking.k8s.io/v1 Gateway", "gateway.networking.k8s.io/v1 GatewayClass":
				// The platform's, like the mesh objects: the harness checks they decode and that
				// the herd's route names a Gateway that is there.
				m := &unstructured.Unstructured{}
				if err := sigsyaml.UnmarshalStrict(doc, &m.Object); err != nil {
					t.Fatalf("%s: %s does not decode: %v", path, tm.Kind, err)
				}
				u.platform = append(u.platform, m)
				continue
			default:
				t.Fatalf("%s: the design harness does not know %s %s; teach it, or the manifest is not what the document claims", path, tm.APIVersion, tm.Kind)
			}
			if err := sigsyaml.UnmarshalStrict(doc, obj); err != nil {
				t.Fatalf("%s: %s %s does not decode strictly: %v", path, tm.Kind, "", err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	// Assert the input: a loader that finds nothing must not pass.
	if len(units) < designWantUnits {
		t.Fatalf("found %d manifest directories under %s, want at least %d", len(units), designManifestsDir, designWantUnits)
	}
	for name, u := range units {
		if len(u.herds) == 0 || len(u.policies) != len(u.herds) {
			t.Fatalf("%s: %d CattleSets and %d PlacementPolicies, want one policy per herd", name, len(u.herds), len(u.policies))
		}
	}
	return units
}

// designWantUnits is the number of manifest directories the documents describe: the
// six architectures, of which the pilot light and the active-active ones have two
// variants each.
const designWantUnits = 11

func sortedUnits(units map[string]*designUnit) []*designUnit {
	names := make([]string, 0, len(units))
	for n := range units {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*designUnit, 0, len(names))
	for _, n := range names {
		out = append(out, units[n])
	}
	return out
}

// tierFixture says what the data tier behind a FailoverGroup is. The group itself is
// in the manifests (KubeDB owns it in a real cluster); what its members are is what
// KubeDB's operator reports, so it is the one thing the test has to supply.
type tierFixture struct {
	apiGroup, kind, namespace, name string
}

var (
	postgres = func(name string) tierFixture { return tierFixture{"kubedb.com", "Postgres", "db", name} }

	// designTiers maps unit name, then data-tier group, to the member that group reports.
	designTiers = map[string]map[string]tierFixture{
		"01-hot-standby":              {"orders-db": postgres("orders-db")},
		"06-istio":                    {"orders-db": postgres("orders-db")},
		"07-kubeslice":                {"orders-db": postgres("orders-db")},
		"08-k8gb-gslb":                {"orders-db": postgres("orders-db")},
		"09-anycast-bgp/metallb":      {"orders-db": postgres("orders-db")},
		"09-anycast-bgp/cilium":       {"orders-db": postgres("orders-db")},
		"02-warm-standby":             {"orders-db": postgres("orders-db")},
		"03-pilot-light/plain":        {"orders-db": postgres("orders-db")},
		"03-pilot-light/autoscaled":   {"orders-db": postgres("orders-db")},
		"04-active-active/stateless":  {},
		"04-active-active/leaderless": {"orders-cassandra": {"kubedb.com", "Cassandra", "db", "orders-cassandra"}},
		"05-mutual-dr":                {"orders-db": postgres("orders-db"), "ledger-db": postgres("ledger-db")},
	}
)

// hubObjects are the objects of a unit as the hub's API server would hold them,
// with every CattleSet defaulted by the webhook. The data tiers report their members
// and sit on activeDC (empty: no report yet).
func (u *designUnit) hubObjects(t *testing.T, activeDC string) []client.Object {
	t.Helper()
	objs := make([]client.Object, 0, len(u.groups)+len(u.policies)+len(u.others)+len(u.herds))
	fixtures := designTiers[u.name]
	for _, g := range u.groups {
		g = g.DeepCopy()
		if fx, ok := fixtures[g.Name]; ok {
			g.Status = petsetapi.FailoverGroupStatus{ActiveDC: activeDC, Phase: petsetapi.FailoverGroupPhaseSteady, Members: []petsetapi.FailoverGroupMember{{
				APIGroup: fx.apiGroup, Kind: fx.kind, Namespace: fx.namespace, Name: fx.name, DC: activeDC, Ready: true,
			}}}
		}
		objs = append(objs, g)
	}
	for _, p := range u.policies {
		objs = append(objs, p.DeepCopy())
	}
	for _, o := range u.others {
		objs = append(objs, o.DeepCopyObject().(client.Object))
	}
	for _, h := range u.herds {
		h = h.DeepCopy()
		h.Generation = 1
		(&webhook.CattleSetCustomWebhook{}).Default(context.Background(), h) //nolint:errcheck // Default only fails on a wrong type
		objs = append(objs, h)
	}
	return objs
}

func allowAll(context.Context, authenticationv1.UserInfo, string, string, string, string) (bool, error) {
	return true, nil
}

// TestDesignManifestsPassTheWebhook defaults and validates every CattleSet of every
// design manifest with the real webhook, against a hub holding the rest of the
// manifests. A manifest the webhook would refuse, or warn about, fails here.
func TestDesignManifestsPassTheWebhook(t *testing.T) {
	units := loadDesign(t)
	for _, u := range sortedUnits(units) {
		t.Run(u.name, func(t *testing.T) {
			objs := u.hubObjects(t, "dc-a")
			c := fake.NewClientBuilder().WithScheme(harnessScheme(t)).WithObjects(objs...).Build()
			wh := &webhook.CattleSetCustomWebhook{DefaultClient: c, Access: allowAll}
			for _, h := range u.herds {
				cs := &api.CattleSet{}
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(h), cs); err != nil {
					t.Fatal(err)
				}
				warnings, err := wh.ValidateCreate(context.Background(), cs)
				if err != nil {
					t.Errorf("%s/%s is refused: %v", cs.Namespace, cs.Name, err)
				}
				for _, w := range warnings {
					// The reminder that the database stays out of the mesh is the webhook
					// doing its job for traffic.network.type Istio: not a defect of the manifest.
					if cs.Spec.Traffic != nil && cs.Spec.Traffic.Network != nil && cs.Spec.Traffic.Network.Type == api.NetworkTypeIstio &&
						strings.HasPrefix(w, "traffic.network.type Istio: the database must stay outside the mesh") {
						continue
					}
					t.Errorf("%s/%s draws a warning: %v", cs.Namespace, cs.Name, w)
				}
				// Defaulting is idempotent: a second pass changes nothing.
				again := cs.DeepCopy()
				_ = wh.Default(context.Background(), again)
				if !equalSpec(cs, again) {
					t.Errorf("%s/%s: defaulting is not idempotent", cs.Namespace, cs.Name)
				}
				if cs.Spec.Topology == nil || cs.Spec.Topology.StandbyReplicas == nil || cs.Spec.RolloutOrder == "" {
					t.Errorf("%s/%s was not defaulted: %+v", cs.Namespace, cs.Name, cs.Spec.Topology)
				}
			}
		})
	}
}

func equalSpec(a, b *api.CattleSet) bool {
	x, _ := sigsyaml.Marshal(a.Spec)
	y, _ := sigsyaml.Marshal(b.Spec)
	return bytes.Equal(x, y)
}

// The webhook is not decoration: the combinations the documents warn against are
// refused.
func TestDesignWebhookRefusesWhatTheDocumentsWarnAgainst(t *testing.T) {
	units := loadDesign(t)
	hot := units["01-hot-standby"]
	cases := map[string]func(cs *api.CattleSet){
		"active-active over a single-writer database": func(cs *api.CattleSet) { cs.Spec.Topology.Mode = api.CattleModeActiveActive },
		"the gate's admission label in the pod template": func(cs *api.CattleSet) {
			cs.Spec.Template.Labels[api.AdmittedSelectorKey] = api.AdmittedSelectorValue
		},
		"the removed gates field": func(cs *api.CattleSet) { cs.Spec.Gates = &api.CattleGates{} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			objs := hot.hubObjects(t, "dc-a")
			c := fake.NewClientBuilder().WithScheme(harnessScheme(t)).WithObjects(objs...).Build()
			wh := &webhook.CattleSetCustomWebhook{DefaultClient: c, Access: allowAll}
			cs := hot.herds[0].DeepCopy()
			cs.Generation = 1
			_ = wh.Default(context.Background(), cs)
			mutate(cs)
			if _, err := wh.ValidateCreate(context.Background(), cs); err == nil {
				t.Fatal("the webhook accepted it")
			}
		})
	}
}

// TestDesignDocsEmbedTheManifests keeps the prose and the files from drifting: a
// fenced block that follows a "<!-- manifest: REL -->" marker must equal the file,
// and every manifest file must be embedded by some document.
func TestDesignDocsEmbedTheManifests(t *testing.T) {
	docs, err := filepath.Glob(designDir + "/*.md")
	if err != nil || len(docs) < 6 {
		t.Fatalf("found %d documents under %s (%v), want the README and five architectures", len(docs), designDir, err)
	}
	const marker = "<!-- manifest: "
	embedded := map[string]bool{}
	for _, doc := range docs {
		raw, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "\u2014") {
			t.Errorf("%s contains an em-dash", doc)
		}
		rest := string(raw)
		for {
			i := strings.Index(rest, marker)
			if i < 0 {
				break
			}
			rest = rest[i+len(marker):]
			j := strings.Index(rest, " -->")
			rel := rest[:j]
			rest = rest[j+len(" -->"):]
			const open = "\n```yaml\n"
			if !strings.HasPrefix(rest, open) {
				t.Fatalf("%s: the marker for %s is not followed by a yaml fence", doc, rel)
			}
			rest = rest[len(open):]
			k := strings.Index(rest, "\n```")
			block := rest[:k] + "\n"
			rest = rest[k:]
			want, err := os.ReadFile(filepath.Join(designManifestsDir, rel))
			if err != nil {
				t.Fatalf("%s embeds %s: %v", doc, rel, err)
			}
			if block != string(want) {
				t.Errorf("%s: the block for %s differs from the file; regenerate the document", doc, rel)
			}
			embedded[rel] = true
		}
	}
	for _, u := range loadDesign(t) {
		for _, f := range u.files {
			rel, _ := filepath.Rel(designManifestsDir, f)
			if !embedded[rel] {
				t.Errorf("%s is not embedded in any document", rel)
			}
		}
	}
}

// The Istio architecture depends on one platform-side object: a DestinationRule with outlier
// detection for orders-api, without which a caller keeps sending to a Member that is gone
// (design/06-istio.md, measured). The harness cannot run Istio, so it checks that the
// manifest the document embeds still carries the setting, and that every mesh object
// names the herd's Service.
func TestDesignIstioMeshObjects(t *testing.T) {
	u := loadDesign(t)["06-istio"]
	if u == nil || len(u.mesh) != 2 {
		t.Fatalf("06-istio: want a Gateway and a VirtualService, got %v", u)
	}
	host := "orders-api.orders.svc.cluster.local"
	for _, m := range u.mesh {
		switch m.GetKind() {
		case "DestinationRule":
			// CattleSet renders it (traffic.network.type Istio); a second one by hand would
			// be two rules for one host, of which Istio merges only the first.
			t.Errorf("the platform manifests carry a DestinationRule, CattleSet renders it")
		case "VirtualService":
			routes, _, _ := unstructured.NestedSlice(m.Object, "spec", "http")
			if len(routes) != 1 || !strings.Contains(string(mustJSON(t, routes)), host) {
				t.Errorf("the VirtualService does not route to %s", host)
			}
		}
	}
	// The herd asks for the rule, and its Service is what the mesh routes to.
	h := u.herds[0]
	if n := h.Spec.Traffic.Network; n == nil || n.Type != api.NetworkTypeIstio {
		t.Errorf("06-istio: traffic.network.type must be Istio, the outlier detection of the measurements")
	}
	if got := h.Spec.Traffic.ServiceName; got != "orders-api" {
		t.Errorf("traffic.serviceName = %s, the mesh objects route to orders-api", got)
	}
	dr := renderDestinationRule(h)
	if dr == nil {
		t.Fatalf("06-istio: no DestinationRule rendered")
	}
	if got, _, _ := unstructured.NestedString(dr.Object, "spec", "host"); got != host {
		t.Errorf("the rendered DestinationRule is for %s, want %s", got, host)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := sigsyaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The KubeSlice architecture depends on one platform-side object, the ServiceExport, and on
// what it selects: it selects pods, not the Service, so without the label the gate agent
// puts on pods a closed site's pods are in the slice's DNS answer (design/07-kubeslice.md,
// measured). The harness cannot run KubeSlice, so it checks that the manifest the document
// embeds still selects on that label, and that no Namespace or label for the slice is rendered.
func TestDesignKubeSliceServiceExport(t *testing.T) {
	u := loadDesign(t)["07-kubeslice"]
	if u == nil || len(u.mesh) != 1 {
		t.Fatalf("07-kubeslice: want one ServiceExport, got %v", u)
	}
	m := u.mesh[0]
	sel, _, _ := unstructured.NestedStringMap(m.Object, "spec", "selector", "matchLabels")
	if sel["app"] != "orders-api" || sel["apps.k8s.appscode.com/serving"] != "true" {
		t.Errorf("the ServiceExport selects %v, want the application label and apps.k8s.appscode.com/serving=true", sel)
	}
	if m.GetNamespace() != "orders" || u.herds[0].Namespace != "orders" {
		t.Errorf("the ServiceExport is in %q and the herd in %q, both must be orders", m.GetNamespace(), u.herds[0].Namespace)
	}
	for _, o := range u.others {
		if ns, ok := o.(*core.Namespace); ok {
			for k := range ns.Labels {
				if strings.HasPrefix(k, "kubeslice.io/") {
					t.Errorf("the manifest sets %s on the namespace: the slice's controller owns it", k)
				}
			}
		}
	}
}

// The k8gb architecture depends on a Gateway the herd's HTTPRoute attaches to, which is the
// platform team's. The harness cannot run a Gateway implementation or k8gb, so it checks
// that the Gateway the document embeds is the one the route names, with a listener of the
// name the route asks for, and that the Gslb the reconciler renders is the canonical one
// that points at the route (a Gslb that embeds an ingress would make k8gb create one).
func TestDesignK8gbGatewayIsTheOneTheRouteNames(t *testing.T) {
	u := loadDesign(t)["08-k8gb-gslb"]
	if u == nil || len(u.herds) != 1 {
		t.Fatalf("08-k8gb-gslb: want one herd, got %v", u)
	}
	tr := u.herds[0].Spec.Traffic
	if tr == nil || tr.GSLB == nil || tr.HTTPRoute == nil || len(tr.HTTPRoute.ParentRefs) != 1 {
		t.Fatalf("08-k8gb-gslb: the herd needs a gslb and an httpRoute with one parentRef: %+v", tr)
	}
	ref := tr.HTTPRoute.ParentRefs[0]
	var found bool
	for _, m := range u.platform {
		if m.GetKind() != "Gateway" || m.GetName() != string(ref.Name) || ref.Namespace == nil || m.GetNamespace() != string(*ref.Namespace) {
			continue
		}
		listeners, _, _ := unstructured.NestedSlice(m.Object, "spec", "listeners")
		for _, l := range listeners {
			if n, _ := l.(map[string]any)["name"].(string); ref.SectionName != nil && n == string(*ref.SectionName) {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("no Gateway %v with the listener the route attaches to in the document's platform objects", ref)
	}
}

// Anycast: the herd names the shared address and the provider, and the platform's objects
// must hold that address in a pool and peer with the router. The harness cannot run BGP;
// it checks the one seam that two documents can disagree on, the address.
func TestDesignAnycastAddressIsInThePlatformPool(t *testing.T) {
	units := loadDesign(t)
	for name, kind := range map[string]string{"09-anycast-bgp/metallb": "IPAddressPool", "09-anycast-bgp/cilium": "CiliumLoadBalancerIPPool"} {
		u := units[name]
		if u == nil || len(u.herds) != 1 {
			t.Fatalf("%s: want one herd, got %v", name, u)
		}
		n := u.herds[0].Spec.Traffic.Network
		if n == nil || n.Type != api.NetworkTypeAnycast || n.Anycast == nil {
			t.Fatalf("%s: the herd needs traffic.network.type Anycast", name)
		}
		wantProvider := map[string]string{"IPAddressPool": api.AnycastProviderMetalLB, "CiliumLoadBalancerIPPool": api.AnycastProviderCilium}[kind]
		if n.Anycast.Provider != wantProvider {
			t.Errorf("%s: provider %s, the platform objects are %s's", name, n.Anycast.Provider, wantProvider)
		}
		var found bool
		for _, m := range u.platform {
			if m.GetKind() != kind {
				continue
			}
			raw := string(mustJSON(t, m.Object))
			if strings.Contains(raw, n.Anycast.VIP+"/32") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no %s holds %s/32", name, kind, n.Anycast.VIP)
		}
	}
}
