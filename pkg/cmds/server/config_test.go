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
	"testing"

	"k8s.io/client-go/rest"
)

// The gate agent's startup sweep is what closes a Service that a returning site's
// last agent left open, and it only helps if it does not wait for the lease its dead
// predecessor still holds. The manager starts a runnable that says it needs leader
// election only after the lease is won, so what the wiring hands it must say not.
func TestGateSweeperIsWiredWithoutLeaderElection(t *testing.T) {
	elected := make(chan struct{})
	// no connection is made when the client is built
	sw, err := newGateSweeper(&rest.Config{Host: "http://127.0.0.1:1"}, "dc-a", nil, elected)
	if err != nil {
		t.Fatal(err)
	}
	if sw.NeedLeaderElection() {
		t.Fatal("the sweep would wait for the lease: it must run on every replica from the start")
	}
	if sw.Agent == nil || sw.Agent.DC != "dc-a" {
		t.Fatalf("the sweep must know which DC this spoke is: %+v", sw.Agent)
	}
	if sw.Agent.Client == nil || sw.Agent.Reader == nil {
		t.Fatal("the sweep needs a client of its own, outside the manager's cache")
	}
	if (<-chan struct{})(elected) != sw.Elected {
		t.Fatal("the sweep must end when the manager says this replica is elected")
	}
}
