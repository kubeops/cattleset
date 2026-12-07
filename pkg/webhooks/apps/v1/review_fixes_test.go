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

package v1

import (
	"strings"
	"testing"
	"time"

	api "kubeops.dev/cattleset/apis/apps/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Review R1: the gate's admission label may not be put on the herd's pods or in
// its selector. A pod carrying it is selected by a closed Service, so the
// standby DC would serve.
func TestValidateRejectsTheAdmissionLabel(t *testing.T) {
	refs := resolvedRefs{pp: geoPolicy(true, "dc-a", "dc-b")}
	for name, build := range map[string]func(cs *api.CattleSet){
		"template label": func(cs *api.CattleSet) {
			cs.Spec.Template.Labels[api.AdmittedSelectorKey] = api.AdmittedSelectorValue
		},
		"template label with any value": func(cs *api.CattleSet) {
			cs.Spec.Template.Labels[api.AdmittedSelectorKey] = "false"
		},
		"selector matchLabels": func(cs *api.CattleSet) {
			cs.Spec.Selector.MatchLabels[api.AdmittedSelectorKey] = api.AdmittedSelectorValue
			cs.Spec.Template.Labels[api.AdmittedSelectorKey] = api.AdmittedSelectorValue
		},
		"selector matchExpressions": func(cs *api.CattleSet) {
			cs.Spec.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: api.AdmittedSelectorKey, Operator: metav1.LabelSelectorOpExists}}
		},
	} {
		for _, distributed := range []bool{true, false} {
			cs := baseCattleSet()
			if distributed {
				cs = distributedAP()
			}
			cs.Spec.Traffic = &api.CattleTraffic{ServiceName: "orders-api", Ports: httpPorts()}
			build(cs)
			errs := ValidateCattleSet(cs, refs)
			found := false
			for _, e := range errs {
				if strings.Contains(e.Field, api.AdmittedSelectorKey) || strings.Contains(e.Detail, "closed Service") {
					found = true
				}
			}
			if !found {
				t.Errorf("%s (distributed=%v): must be rejected, got %v", name, distributed, errs)
			}
		}
	}
	// Other keys under the group stay allowed in the template.
	cs := distributedAP()
	cs.Spec.Template.Labels["apps.k8s.appscode.com/tier"] = "web"
	for _, e := range ValidateCattleSet(cs, refs) {
		if strings.Contains(e.Detail, "closed Service") {
			t.Errorf("an unrelated label was rejected: %v", e)
		}
	}
}

// Review R8: a sub-second markerMaxAge is rejected; the gate counts whole
// seconds and would read 0 as the 30 s default.
func TestValidateMarkerMaxAgeAtLeastASecond(t *testing.T) {
	refs := resolvedRefs{pp: geoPolicy(true, "dc-a", "dc-b")}
	for d, wantErr := range map[time.Duration]bool{
		500 * time.Millisecond: true,
		999 * time.Millisecond: true,
		time.Second:            false,
		10 * time.Second:       false,
	} {
		cs := distributedAP()
		cs.Spec.Admission = &api.CattleAdmission{MarkerMaxAge: &metav1.Duration{Duration: d}}
		got := false
		for _, e := range ValidateCattleSet(cs, refs) {
			if strings.HasSuffix(e.Field, "markerMaxAge") {
				got = true
			}
		}
		if got != wantErr {
			t.Errorf("markerMaxAge %v: rejected=%v, want %v", d, got, wantErr)
		}
	}
}
