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

package server

import (
	"strings"
	"testing"
	"time"
)

func TestLeaderElectionTimings(t *testing.T) {
	s := func(hub, agent bool) *OperatorOptions {
		return &OperatorOptions{EnableHubController: hub, EnableGateAgent: agent, EnableLeaderElection: true, DCName: "dc"}
	}
	cases := []struct {
		name                string
		o                   *OperatorOptions
		lease, renew, retry time.Duration
	}{
		{"hub controller keeps the defaults", s(true, false), 15 * time.Second, 10 * time.Second, 2 * time.Second},
		{"combined process keeps the defaults", s(true, true), 15 * time.Second, 10 * time.Second, 2 * time.Second},
		{"a gate agent alone takes over faster", s(false, true), 6 * time.Second, 4 * time.Second, time.Second},
	}
	for _, c := range cases {
		l, r, p := c.o.LeaderElectionTimings()
		if l != c.lease || r != c.renew || p != c.retry {
			t.Errorf("%s: got %s/%s/%s, want %s/%s/%s", c.name, l, r, p, c.lease, c.renew, c.retry)
		}
	}

	o := s(false, true)
	o.LeaderElectionLeaseDuration = 30 * time.Second
	if l, r, _ := o.LeaderElectionTimings(); l != 30*time.Second || r != 4*time.Second {
		t.Errorf("a flag must win over the role default, and only for what it sets: %s/%s", l, r)
	}
}

func TestValidateLeaderElectionBounds(t *testing.T) {
	ok := &OperatorOptions{EnableGateAgent: true, DCName: "dc", EnableLeaderElection: true}
	if errs := ok.Validate(); len(errs) != 0 {
		t.Fatalf("the agent defaults must be valid: %v", errs)
	}
	bad := map[string]*OperatorOptions{
		"lease not above renew":  {EnableGateAgent: true, DCName: "dc", EnableLeaderElection: true, LeaderElectionLeaseDuration: 3 * time.Second},
		"renew not above jitter": {EnableGateAgent: true, DCName: "dc", EnableLeaderElection: true, LeaderElectionRetryPeriod: 4 * time.Second},
	}
	for name, o := range bad {
		errs := o.Validate()
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "leader-election") {
			t.Errorf("%s: got %v, want one leader-election error", name, errs)
		}
	}
	// With leader election off the timings are unused and must not block startup.
	off := &OperatorOptions{EnableGateAgent: true, DCName: "dc", LeaderElectionLeaseDuration: time.Second}
	if errs := off.Validate(); len(errs) != 0 {
		t.Errorf("timings are validated even though leader election is off: %v", errs)
	}
}
