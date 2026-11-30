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

package controller

import (
	"regexp"
	"slices"
	"testing"

	"k8s.io/utils/ptr"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// The default door is pinned, as the bridge is: a tag would move under
// every cluster that runs the manager.
func TestDefaultDoorImagePinned(t *testing.T) {
	if !regexp.MustCompile(`^ghcr\.io/epheo/deskube-door@sha256:[0-9a-f]{64}$`).MatchString(DefaultDoorImage) {
		t.Errorf("DefaultDoorImage %s is not pinned by digest", DefaultDoorImage)
	}
}

// A pasted token is for admins and tests: once a flow signs people in,
// it is off unless asked for.
func TestDoorArgsPasteToken(t *testing.T) {
	flow := &vdiv1alpha1.DoorOAuth{DoorClient: vdiv1alpha1.DoorClient{ClientID: "door"}}
	for name, c := range map[string]struct {
		spec vdiv1alpha1.VdiDoorSpec
		want string
	}{
		"no flow":             {vdiv1alpha1.VdiDoorSpec{}, "--paste-token=true"},
		"a flow":              {vdiv1alpha1.VdiDoorSpec{OAuth: flow}, "--paste-token=false"},
		"a flow, asked for":   {vdiv1alpha1.VdiDoorSpec{OAuth: flow, PasteToken: ptr.To(true)}, "--paste-token=true"},
		"no flow, turned off": {vdiv1alpha1.VdiDoorSpec{PasteToken: ptr.To(false)}, "--paste-token=false"},
	} {
		args := doorArgs(&vdiv1alpha1.VdiDoor{Spec: c.spec}, []string{"design"})
		if !slices.Contains(args, c.want) {
			t.Errorf("%s: args %v; want %s", name, args, c.want)
		}
	}
}
