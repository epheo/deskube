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

package desks_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/controller"
)

// pools is where the operator runs; declared is where it does not, so
// a spec writes a desktop's status by hand.
const (
	pools    = "door-pools"
	declared = "door-declared"
	doorUser = "system:serviceaccount:deskube-system:door"

	groupRoleFile = "vdiinstance_user_role.yaml"
)

var (
	root   = filepath.Join("..", "..", "..", "..")
	scheme = k8sruntime.NewScheme()
	admin  client.Client
	// doorCfg is the door's own identity: the shipped door roles, and
	// nothing else.
	doorCfg *rest.Config
	apiCfg  *rest.Config
	tokens  = map[string]string{
		"t-alice": "alice", "t-bob": "bob", "t-carol": "carol", "t-dan": "dan", "t-door": doorUser,
		"t-gail": "gail", "t-gus": "gus",
	}
	// studio holds the group role on the namespace declared.
	studio = []string{"gail", "gus"}
)

func TestMain(m *testing.M) {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(vdiv1alpha1.AddToScheme(scheme))
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "door-envtest")
	must(err)
	defer func() { _ = os.RemoveAll(dir) }()
	lines := make([]string, 0, len(tokens))
	for token, user := range tokens {
		line := fmt.Sprintf("%s,%s,%s", token, user, user)
		if slices.Contains(studio, user) {
			line += ",studio"
		}
		lines = append(lines, line)
	}
	tokenFile := filepath.Join(dir, "tokens.csv")
	must(os.WriteFile(tokenFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(root, "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: filepath.Join(root, "bin", "k8s", fmt.Sprintf("1.35.0-%s-%s", runtime.GOOS, runtime.GOARCH)),
		ControlPlane:          envtest.ControlPlane{APIServer: &envtest.APIServer{}},
	}
	env.ControlPlane.GetAPIServer().Configure().Set("token-auth-file", tokenFile)
	cfg, err := env.Start()
	must(err)
	defer func() { _ = env.Stop() }()
	apiCfg = cfg
	admin, err = client.New(cfg, client.Options{Scheme: scheme})
	must(err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	must(setup(ctx, cfg))
	return m.Run()
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func asToken(token string) *rest.Config {
	c := rest.AnonymousClientConfig(apiCfg)
	c.BearerToken = token
	return c
}

func readManifest(path string, into any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, into)
}

func setup(ctx context.Context, cfg *rest.Config) error {
	for _, ns := range []string{pools, declared, "deskube-system"} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			return err
		}
	}
	// DeskuBe's admission policies, as config/policy ships them, on both
	// namespaces: every write the door makes as a person passes them.
	files, err := filepath.Glob(filepath.Join(root, "config", "policy", "*.yaml"))
	if err != nil {
		return err
	}
	for _, f := range files {
		if strings.HasSuffix(f, "kustomization.yaml") {
			continue
		}
		var obj client.Object
		if strings.HasSuffix(f, "_binding.yaml") {
			b := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
			if err := readManifest(f, b); err != nil {
				return err
			}
			b.Spec.MatchResources = &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: []string{pools, declared},
				}}},
			}
			obj = b
		} else {
			p := &admissionregistrationv1.ValidatingAdmissionPolicy{}
			if err := readManifest(f, p); err != nil {
				return err
			}
			obj = p
		}
		if err := admin.Create(ctx, obj); err != nil {
			return err
		}
	}

	// The roles config/rbac ships, under config/default's prefix.
	for file, name := range map[string]string{
		"vdiclaim_user_role.yaml": controller.DefaultClaimUserRole,
		"door_reader_role.yaml":   "deskube-door-reader-role",
		groupRoleFile:             "deskube-vdiinstance-user-role",
	} {
		role := &rbacv1.ClusterRole{}
		if err := readManifest(filepath.Join(root, "config", "rbac", file), role); err != nil {
			return err
		}
		role.Name = name
		if err := admin.Create(ctx, role); err != nil {
			return err
		}
	}
	door := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: doorUser}}
	for _, ns := range []string{pools, declared} {
		if err := admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "door-reader", Namespace: ns}, Subjects: door,
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "deskube-door-reader-role"},
		}); err != nil {
			return err
		}
	}
	if err := admin.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "studio", Namespace: declared},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "studio"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "deskube-vdiinstance-user-role"},
	}); err != nil {
		return err
	}
	doorCfg = asToken("t-door")

	if err := admin.Create(ctx, &vdiv1alpha1.VdiClass{
		ObjectMeta: metav1.ObjectMeta{Name: "door-desktop"},
		Spec:       vdiv1alpha1.VdiClassSpec{Image: "registry.example/desktop:1"},
	}); err != nil {
		return err
	}

	// The operator, on the pools' namespace only.
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			ByObject:          controller.CacheByObject(),
			DefaultNamespaces: map[string]cache.Config{pools: {}},
		},
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		return err
	}
	if err := (&controller.VdiInstanceReconciler{
		Client: mgr.GetClient(), Scheme: scheme, APIReader: mgr.GetAPIReader(), ManagerNamespace: "deskube-system",
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	go func() {
		if err := mgr.Start(ctx); err != nil {
			panic(err)
		}
	}()
	// RBAC and the policies take effect a moment after they are made.
	time.Sleep(2 * time.Second)
	return nil
}
