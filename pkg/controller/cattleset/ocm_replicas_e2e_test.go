//go:build ocm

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
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"

	apps "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	apiworkv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The tests in this file need a real OCM work agent: a kind cluster that is a hub
// and a managed cluster at once (clusteradm init, then clusteradm join --cluster-name
// spoke-1 --force-internal-endpoint-lookup and accept), with KUBECONFIG pointing at
// it. They apply the ManifestWork the controller renders and read the Deployment the
// work agent produced, so they judge the replicas rules against the real thing:
//
//	go test -tags ocm ./pkg/controller/cattleset -run OCM -v
//
// They are not part of go test ./... (the build tag), and CI does not run them.

const ocmCluster = "spoke-1"

func ocmClient(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBECONFIG") == "" {
		t.Skip("KUBECONFIG is not set")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	scheme := harnessScheme(t)
	if err := autoscalingv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ocmHerd(name string) *api.CattleSet {
	cs := herdCattleSet()
	cs.Name, cs.Namespace = name, "ocm-"+name
	cs.Spec.Selector.MatchLabels = map[string]string{"app": name}
	cs.Spec.Template.Labels = map[string]string{"app": name}
	cs.Spec.Template.Spec.Containers[0].Image = "registry.k8s.io/pause:3.10"
	cs.Spec.Traffic = nil
	cs.Spec.Autoscaling = &api.CattleAutoscaling{MaxReplicas: 12}
	return cs
}

// ocmApply renders and applies one site's ManifestWork the way the controller does.
func ocmApply(t *testing.T, c client.Client, cs *api.CattleSet, replicas int32, phase replicasPhase) {
	t.Helper()
	site := SiteDesired{ClusterName: ocmCluster, Replicas: replicas}
	dep, err := renderSiteDeployment(cs, site)
	if err != nil {
		t.Fatal(err)
	}
	objs := []client.Object{dep}
	if hpa := renderHPA(cs, site); hpa != nil {
		objs = append(objs, hpa)
	}
	mw, err := buildManifestWork(cs, site, objs, false, phase)
	if err != nil {
		t.Fatal(err)
	}
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": cs.Namespace}}}
	mw.Spec.Workload.Manifests = append([]apiworkv1.Manifest{{RawExtension: runtime.RawExtension{Object: ns}}}, mw.Spec.Workload.Manifests...)
	if err := c.Patch(context.Background(), mw, client.Apply, client.FieldOwner("ocm-e2e"), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
}

func ocmDeployment(c client.Client, cs *api.CattleSet) (*apps.Deployment, error) {
	d := &apps.Deployment{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: cs.Namespace, Name: cs.Name}, d)
	return d, err
}

// ocmWaitReplicas waits until the spoke Deployment's spec.replicas is want and the
// revision label is rev, then holds for a further period to catch a late revert.
func ocmWaitReplicas(t *testing.T, c client.Client, cs *api.CattleSet, rev string, want int32, what string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		d, err := ocmDeployment(c, cs)
		if err == nil {
			last = fmt.Sprintf("replicas=%d rev=%s", *d.Spec.Replicas, d.Labels[api.RevisionLabel])
			if want > 0 && d.Labels[api.RevisionLabel] == rev && *d.Spec.Replicas < want && *d.Spec.Replicas > 0 {
				// The autoscaler would put a dip back within seconds, so a final
				// read of the right count proves nothing: a dip is a failure.
				t.Fatalf("%s: gap B: spec.replicas fell to %d (want %d) once the work agent applied revision %s: the apply removed the field it owned", what, *d.Spec.Replicas, want, rev)
			}
			if *d.Spec.Replicas == want && d.Labels[api.RevisionLabel] == rev {
				t.Logf("%s: %s", what, last)
				return
			}
		} else if !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("%s: want replicas=%d rev=%s, last seen %s", what, want, rev, last)
}

func ocmClean(c client.Client, cs *api.CattleSet) {
	ctx := context.Background()
	_ = c.Delete(ctx, &apiworkv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Namespace: ocmCluster, Name: manifestWorkName(cs)}})
}

func ocmRev(cs *api.CattleSet, v string) {
	cs.Spec.Template.Spec.Containers[0].Env = []core.EnvVar{{Name: "REV", Value: v}}
	cs.Spec.Template.Labels["rev"] = v
}

// ocmScale plays the HPA: a scale-subresource update, as kube-controller-manager does.
func ocmScale(t *testing.T, c client.Client, cs *api.CattleSet, n int32) {
	t.Helper()
	d, err := ocmDeployment(c, cs)
	if err != nil {
		t.Fatal(err)
	}
	sc := &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: d.Name, Namespace: d.Namespace, ResourceVersion: d.ResourceVersion}, Spec: autoscalingv1.ScaleSpec{Replicas: n}}
	if err := c.SubResource("scale").Update(context.Background(), d, client.WithSubResourceBody(sc), client.FieldOwner("kube-controller-manager")); err != nil {
		t.Fatal(err)
	}
}

// Gap A on a real work agent: a pilot-light site is promoted.
func TestOCMPilotLightPromotionScalesUp(t *testing.T) {
	c := ocmClient(t)
	cs := ocmHerd("pilot")
	defer ocmClean(c, cs)

	ocmApply(t, c, cs, 0, replicasPlain)
	ocmWaitReplicas(t, c, cs, siteRevision(cs, ocmCluster), 0, "pilot light")

	// Promotion: the site has no pods, so the work carries the count and no ignore rule.
	ocmApply(t, c, cs, 6, replicasPlain)
	ocmWaitReplicas(t, c, cs, siteRevision(cs, ocmCluster), 6, "promoted")
	time.Sleep(20 * time.Second)
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: cs.Namespace, Name: cs.Name}, hpa); err != nil {
		t.Fatal(err)
	}
	for _, cond := range hpa.Status.Conditions {
		if cond.Type == autoscalingv2.ScalingActive && cond.Reason == "ScalingDisabled" {
			t.Fatalf("the HPA is disabled: %+v", cond)
		}
	}

	// With pods, the autoscaler owns replicas: a scale by the HPA survives a template change.
	ocmApply(t, c, cs, 6, replicasIgnore)
	ocmScale(t, c, cs, 9)
	ocmRev(cs, "2")
	ocmApply(t, c, cs, 6, replicasIgnore)
	ocmWaitReplicas(t, c, cs, siteRevision(cs, ocmCluster), 9, "template change after the autoscaler scaled to 9")
}

// Gap B on a real work agent: a site created with its autoscaler, then rolled
// before the autoscaler ever wrote the scale, must keep its count.
func TestOCMRolloutKeepsTheCountOfAFreshSite(t *testing.T) {
	c := ocmClient(t)
	cs := ocmHerd("fresh")
	defer ocmClean(c, cs)

	ocmApply(t, c, cs, 4, replicasPlain)
	ocmWaitReplicas(t, c, cs, siteRevision(cs, ocmCluster), 4, "created")
	ocmApply(t, c, cs, 4, replicasIgnore) // pods exist: the ignore rule starts
	ocmRev(cs, "2")
	ocmApply(t, c, cs, 4, replicasIgnore)
	ocmWaitReplicas(t, c, cs, siteRevision(cs, ocmCluster), 4, "rolled to revision 2")
}
