/*
Copyright AppsCode Inc. and Contributors.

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
	"testing"

	api "kubeops.dev/cattleset/apis/apps/v1"
	"kubeops.dev/cattleset/pkg/controller/gate"
)

// The pilot-light manifests of design/03-pilot-light.md set standbyCanary. A rollout
// in them must prove the new template in the standby's one closed pod before the
// serving DC takes it, and leave the standby at 0 (and the serving DC at its own
// count) afterwards.
func TestDesignPilotLightCanary(t *testing.T) {
	for _, unit := range []string{"03-pilot-light/plain", "03-pilot-light/autoscaled"} {
		t.Run(unit, func(t *testing.T) {
			w := newWorld(t, unit, "dc-a")
			h := w.herds[0]
			w.start()
			w.requireDesired("steady", h, map[string]int32{"dc-a": 6, "dc-b": 0})
			before := siteRevision(w.cs(h), "dc-b")

			cs := w.cs(h)
			cs.Spec.Template.Spec.Containers[0].Image += "-next"
			if err := w.c.Update(context.Background(), cs); err != nil {
				t.Fatal(err)
			}
			target := siteRevision(w.cs(h), "dc-b")
			if target == before {
				t.Fatal("the template change did not change the revision")
			}
			revisionOf := func(dc string) string {
				dep, _ := deploymentFromManifestWork(w.mw(h, dc))
				return dep.Labels[api.RevisionLabel]
			}

			sawCanary := false
			for i := 0; i < 40 && revisionOf("dc-a") != target; i++ {
				w.step()
				if w.desired(h, "dc-b") == 1 && revisionOf("dc-b") == target {
					sawCanary = true
					proven := false
					for _, ss := range w.cs(h).Status.Sites {
						if ss.ClusterName == "dc-b" && ss.ProvenRevision == target {
							proven = true
						}
					}
					if revisionOf("dc-a") == target && !proven {
						t.Fatal("the serving DC took the template while the standby was still proving it")
					}
					if spec, gated := w.gateSpec(h, "dc-b"); !gated || spec.Mode != gate.GateModeClosed {
						t.Fatalf("the canary's gate is %+v (gated %v), want Closed", spec, gated)
					}
					if w.hpaFloor(h, "dc-b") != -1 {
						t.Fatal("the canary has an HPA")
					}
				}
			}
			if !sawCanary {
				t.Fatal("the standby never ran the canary")
			}
			w.settle()
			w.requireDesired("after the rollout", h, map[string]int32{"dc-a": 6, "dc-b": 0})
			if revisionOf("dc-a") != target || revisionOf("dc-b") != target {
				t.Fatalf("revisions after the rollout: dc-a %s, dc-b %s, want %s", revisionOf("dc-a"), revisionOf("dc-b"), target)
			}
			if got := w.traffic(h); len(got) != 1 || got[0] != "dc-a" {
				t.Fatalf("traffic is at %v, want dc-a only", got)
			}
		})
	}
}
