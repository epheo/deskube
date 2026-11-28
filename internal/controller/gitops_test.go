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
	"cmp"
	"os"
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// spec.pairing is its owner's live write on a desktop git declares. What
// README says of each way a GitOps tool syncs it.
var _ = Describe("spec.pairing under a GitOps sync", Ordered, func() {
	const ns = "vdi-gitops"
	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	pairing := func(name string) *vdiv1alpha1.PairingSpec {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
		return d.Spec.Pairing
	}
	// As the quick start has the owner write it.
	ownerPatch := func(name string) {
		GinkgoHelper()
		pin := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"pairing":{"pin":"4693"}}}`))
		Expect(k8sClient.Patch(ctx, &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}, pin)).
			To(Succeed())
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	})

	It("keeps it through a server-side apply, and drops it through a replace", func() {
		// Fresh each time: an apply fills in what the API server answers.
		manifest := func() runtime.ApplyConfiguration {
			return client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: map[string]any{
				"apiVersion": vdiv1alpha1.GroupVersion.String(), "kind": "VdiInstance",
				"metadata": map[string]any{"name": "ssa-desk", "namespace": ns},
				"spec":     map[string]any{"image": testImage, "owner": "gita", "running": true},
			}})
		}
		argo := client.FieldOwner("argocd-controller")
		Expect(k8sClient.Apply(ctx, manifest(), argo)).To(Succeed())
		ownerPatch("ssa-desk")
		Expect(k8sClient.Apply(ctx, manifest(), argo)).To(Succeed())
		Expect(pairing("ssa-desk")).NotTo(BeNil())
		Expect(k8sClient.Apply(ctx, manifest(), argo, client.ForceOwnership)).To(Succeed())
		Expect(pairing("ssa-desk")).NotTo(BeNil())

		// Replace=true sends the manifest whole, as kubectl replace does.
		stored := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key("ssa-desk"), stored)).To(Succeed())
		replaced := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ssa-desk", Namespace: ns, ResourceVersion: stored.ResourceVersion},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: "gita", Running: ptr.To(true)},
		}
		Expect(k8sClient.Update(ctx, replaced)).To(Succeed())
		Expect(pairing("ssa-desk")).To(BeNil())
	})

	It("keeps it through a client-side apply after the owner's patch, not after the owner's own apply", func() {
		u, err := testEnv.AddUser(envtest.User{Name: "gitops-argo", Groups: []string{"system:masters"}}, nil)
		Expect(err).NotTo(HaveOccurred())
		kubeconfig, err := u.KubeConfig()
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		write := func(name, content string) string {
			GinkgoHelper()
			path := filepath.Join(dir, name)
			Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
			return path
		}
		config := write("kubeconfig", string(kubeconfig))
		desk := "apiVersion: vdi.desku.be/v1alpha1\nkind: VdiInstance\nmetadata:\n  name: csa-desk\n  namespace: " + ns +
			"\nspec:\n  image: " + testImage + "\n  owner: gita\n"
		git := write("git.yaml", desk)
		owned := write("owner.yaml", desk+"  pairing:\n    pin: \"1111\"\n")
		kubectl := func(args ...string) {
			GinkgoHelper()
			assets := cmp.Or(os.Getenv("KUBEBUILDER_ASSETS"), testEnv.BinaryAssetsDirectory)
			out, err := exec.Command(filepath.Join(assets, "kubectl"), append([]string{"--kubeconfig", config}, args...)...).
				CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}

		kubectl("apply", "-f", git)
		ownerPatch("csa-desk")
		kubectl("apply", "-f", git)
		Expect(pairing("csa-desk")).NotTo(BeNil())

		// The owner's apply records the PIN as applied: git's next apply,
		// which lacks it, deletes it.
		kubectl("apply", "-f", owned)
		kubectl("apply", "-f", git)
		Expect(pairing("csa-desk")).To(BeNil())
	})
})
