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
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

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
		args := doorArgs(&vdiv1alpha1.VdiDoor{Spec: c.spec})
		if !slices.Contains(args, c.want) {
			t.Errorf("%s: args %v; want %s", name, args, c.want)
		}
	}
}

// The OpenShift template agrees with itself and with the door: one host
// throughout, the callback under publicURL, the Route to the door's
// Service port, the OAuthClient the door names.
func TestDoorOpenShiftTemplate(t *testing.T) {
	dir := filepath.Join("..", "..", "config", "samples", "door-openshift")
	ns := &corev1.Namespace{}
	if err := readManifest(filepath.Join(dir, "namespace.yaml"), ns); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "door.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var client, route map[string]any
	door := &vdiv1alpha1.VdiDoor{}
	for _, doc := range strings.Split(string(data), "\n---\n") {
		var kind struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(doc), &kind); err != nil {
			t.Fatal(err)
		}
		switch kind.Kind {
		case "OAuthClient":
			err = yaml.Unmarshal([]byte(doc), &client)
		case "Route":
			err = yaml.Unmarshal([]byte(doc), &route)
		case "VdiDoor":
			err = yaml.Unmarshal([]byte(doc), door)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if client == nil || route == nil || door.Name == "" {
		t.Fatalf("door.yaml lacks the OAuthClient, the Route or the VdiDoor")
	}
	host := strings.TrimPrefix(door.Spec.PublicURL, "https://")
	get := func(m map[string]any, path ...string) any {
		for _, p := range path[:len(path)-1] {
			m, _ = m[p].(map[string]any)
		}
		return m[path[len(path)-1]]
	}
	for what, c := range map[string]struct{ got, want any }{
		"the door's namespace":      {door.Spec.Namespace, ns.Name},
		"the Route's namespace":     {get(route, "metadata", "namespace"), ns.Name},
		"the Route's host":          {get(route, "spec", "host"), host},
		"the Route's Service":       {get(route, "spec", "to", "name"), door.Name},
		"the Route's port":          {get(route, "spec", "port", "targetPort"), doorPortName},
		"the Route's TLS":           {get(route, "spec", "tls", "termination"), "edge"},
		"the Route's plain HTTP":    {get(route, "spec", "tls", "insecureEdgeTerminationPolicy"), "Redirect"},
		"the OAuthClient":           {get(client, "metadata", "name"), door.Spec.OAuth.ClientID},
		"the OAuthClient's grant":   {get(client, "grantMethod"), "auto"},
		"the OAuthClient's secret":  {get(client, "secret"), nil},
		"the door's selector label": {door.Spec.NamespaceSelector.MatchLabels[vdiv1alpha1.DesktopsLabel], vdiv1alpha1.DesktopsEnabled},
	} {
		if c.got != c.want {
			t.Errorf("%s is %v; want %v", what, c.got, c.want)
		}
	}
	if uris, _ := client["redirectURIs"].([]any); len(uris) != 1 || uris[0] != door.Spec.PublicURL+"/auth/callback" {
		t.Errorf("the OAuthClient redirects to %v; the door comes back to %s/auth/callback", uris, door.Spec.PublicURL)
	}
}

// A door's pod annotations follow its spec: one dropped leaves the pods,
// another's stays.
func TestDoorPodAnnotations(t *testing.T) {
	door := &vdiv1alpha1.VdiDoor{Spec: vdiv1alpha1.VdiDoorSpec{PodAnnotations: map[string]string{
		"k8s.v1.cni.cncf.io/networks": "transit", "example.org/team": "studio",
	}}}
	d := &appsv1.Deployment{}
	fillDoorDeployment(d, door, DefaultDoorImage)
	if got := d.Spec.Template.Annotations; !maps.Equal(got, door.Spec.PodAnnotations) {
		t.Errorf("pod annotations %v, want %v", got, door.Spec.PodAnnotations)
	}
	const restarted = "kubectl.kubernetes.io/restartedAt"
	d.Spec.Template.Annotations[restarted] = "2026-12-02T10:00:00Z"
	door.Spec.PodAnnotations = map[string]string{"k8s.v1.cni.cncf.io/networks": "other"}
	fillDoorDeployment(d, door, DefaultDoorImage)
	want := map[string]string{"k8s.v1.cni.cncf.io/networks": "other", restarted: "2026-12-02T10:00:00Z"}
	if got := d.Spec.Template.Annotations; !maps.Equal(got, want) {
		t.Errorf("pod annotations %v, want %v", got, want)
	}
	door.Spec.PodAnnotations = nil
	fillDoorDeployment(d, door, DefaultDoorImage)
	if got := d.Spec.Template.Annotations; !maps.Equal(got, map[string]string{restarted: "2026-12-02T10:00:00Z"}) {
		t.Errorf("pod annotations %v, want kubectl's alone", got)
	}
	if _, ok := d.Annotations[annotationDoorPodKeys]; ok {
		t.Errorf("the record stays with no annotation to record: %v", d.Annotations)
	}
}
