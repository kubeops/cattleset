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

package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestMain lets a test run the real main: with CATTLESET_MAIN_ARGS set, this
// process is the cattleset binary.
func TestMain(m *testing.M) {
	if args := os.Getenv("CATTLESET_MAIN_ARGS"); args != "" {
		os.Args = append([]string{"cattleset"}, strings.Fields(args)...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A failed command must exit non-zero: scripts and kubectl plugins act on it.
func TestFailedCommandExitsNonZero(t *testing.T) {
	for _, args := range []string{
		"rollout history some-app --no-such-flag",
		"rollout undo some-app -n x --kubeconfig /nonexistent/kubeconfig",
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), "CATTLESET_MAIN_ARGS="+args)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Errorf("cattleset %s: want exit code 1, got %v\n%s", args, err, out)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "CATTLESET_MAIN_ARGS=rollout --help")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("cattleset rollout --help must succeed: %v\n%s", err, out)
	}
}
