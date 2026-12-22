/*
Copyright 2025 Thibaut Lapierre.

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
	"flag"
	"testing"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/epheo/deskube/internal/controller"
)

func TestReconcilersTakeTheFlags(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "beside")
	// Nothing listens there: a manager not started asks nothing.
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	made := func(args ...string) (*controller.VdiInstanceReconciler, *controller.DoorReconciler) {
		t.Helper()
		var f controllerFlags
		fs := flag.NewFlagSet("manager", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return f.reconcilers(mgr, nil)
	}

	desktops, doors := made()
	if desktops.NoOwnerBindings {
		t.Error("no flag set: the manager would delete every owner's binding")
	}
	if desktops.ManagerNamespace != "beside" {
		t.Errorf("the desktops' manager namespace is %q", desktops.ManagerNamespace)
	}
	if doors.ManagerNamespace != "beside" {
		t.Errorf("the doors' manager namespace is %q: none would get a shared client secret", doors.ManagerNamespace)
	}
	if doors.Image != controller.DefaultDoorImage || desktops.RelayImage != controller.DefaultDoorImage ||
		desktops.BridgeImage != controller.DefaultBridgeImage || desktops.ClaimUserRole != controller.DefaultClaimUserRole {
		t.Errorf("defaults: door %q, relay %q, bridge %q, claim role %q",
			doors.Image, desktops.RelayImage, desktops.BridgeImage, desktops.ClaimUserRole)
	}

	desktops, doors = made("--owner-bindings=false", "--door-image=door", "--relay-image=relay", "--bridge-image=bridge",
		"--claim-user-role=claims", "--sandbox-scc-role=scc", "--sandbox-seccomp-profile=profile")
	if !desktops.NoOwnerBindings {
		t.Error("--owner-bindings=false still binds owners")
	}
	if doors.Image != "door" || desktops.RelayImage != "relay" || desktops.BridgeImage != "bridge" ||
		desktops.ClaimUserRole != "claims" || desktops.SandboxSCCRole != "scc" || desktops.SandboxSeccompProfile != "profile" {
		t.Errorf("a flag reaches another field: %+v %+v", desktops, doors)
	}
}
