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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

type fakeSunshine struct {
	host     string
	user     string
	pass     string
	pending  []sunshine.PendingPairing
	goodPIN  string
	approved []string
	pins     []string
	err      error
	// What Sunshine holds paired: an approval adds the client, unpair-all
	// empties it unless keep says it stays.
	paired    []sunshine.PairedClient
	keep      bool
	unpairErr error
	listErr   error
	// calls is every unpair step, in order, as onCall saw it.
	calls  []string
	onCall func(step string) string
	// onPending runs while the pass waits on Sunshine's answer.
	onPending func()
	// password is Sunshine's admin password, any while empty; a login
	// through as with another is refused.
	password  string
	changeErr error
	// log is Sunshine's log file; streamReads counts its reads.
	log         string
	streamReads int
}

func (f *fakeSunshine) LastStream(context.Context) (*sunshine.Stream, error) {
	f.streamReads++
	return sunshine.ParseStream(strings.NewReader(f.log))
}

func (f *fakeSunshine) ChangePassword(_ context.Context, next string) error {
	f.record("password")
	if f.changeErr != nil {
		return f.changeErr
	}
	f.password = next
	return nil
}

// as is the fake reached with one password, as Sunshine's authenticate
// checks it on every call.
func (f *fakeSunshine) as(password string) PairingClient { return &fakeLogin{f: f, password: password} }

type fakeLogin struct {
	f        *fakeSunshine
	password string
}

func (l *fakeLogin) refused() error {
	if l.f.password != "" && l.password != l.f.password {
		return fmt.Errorf("GET /api/clients/list: %w", sunshine.ErrUnauthorized)
	}
	return nil
}

func (l *fakeLogin) PendingPairings(ctx context.Context) ([]sunshine.PendingPairing, error) {
	if err := l.refused(); err != nil {
		return nil, err
	}
	return l.f.PendingPairings(ctx)
}

func (l *fakeLogin) ApprovePairing(ctx context.Context, id, pin, name string) (bool, error) {
	if err := l.refused(); err != nil {
		return false, err
	}
	return l.f.ApprovePairing(ctx, id, pin, name)
}

func (l *fakeLogin) CloseApp(ctx context.Context) error {
	if err := l.refused(); err != nil {
		return err
	}
	return l.f.CloseApp(ctx)
}

func (l *fakeLogin) UnpairAll(ctx context.Context) error {
	if err := l.refused(); err != nil {
		return err
	}
	return l.f.UnpairAll(ctx)
}

func (l *fakeLogin) UnpairClient(ctx context.Context, uuid string) (bool, error) {
	if err := l.refused(); err != nil {
		return false, err
	}
	return l.f.UnpairClient(ctx, uuid)
}

func (l *fakeLogin) PairedClients(ctx context.Context) ([]sunshine.PairedClient, error) {
	if err := l.refused(); err != nil {
		return nil, err
	}
	return l.f.PairedClients(ctx)
}

func (l *fakeLogin) LastStream(ctx context.Context) (*sunshine.Stream, error) {
	if err := l.refused(); err != nil {
		return nil, err
	}
	return l.f.LastStream(ctx)
}

func (l *fakeLogin) ChangePassword(ctx context.Context, next string) error {
	if err := l.refused(); err != nil {
		return err
	}
	return l.f.ChangePassword(ctx, next)
}

func (f *fakeSunshine) record(step string) {
	if f.onCall != nil {
		step = f.onCall(step)
	}
	f.calls = append(f.calls, step)
}

func (f *fakeSunshine) CloseApp(context.Context) error {
	f.record("close")
	return nil
}

func (f *fakeSunshine) UnpairAll(context.Context) error {
	f.record("unpair")
	if f.unpairErr != nil {
		return f.unpairErr
	}
	if !f.keep {
		f.paired = nil
	}
	return nil
}

func (f *fakeSunshine) UnpairClient(_ context.Context, uuid string) (bool, error) {
	f.record("unpair " + uuid)
	held := len(f.paired)
	f.paired = slices.DeleteFunc(f.paired, func(c sunshine.PairedClient) bool { return c.UUID == uuid })
	return len(f.paired) < held, nil
}

func (f *fakeSunshine) PairedClients(context.Context) ([]sunshine.PairedClient, error) {
	f.record("list")
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.paired, nil
}

func (f *fakeSunshine) PendingPairings(context.Context) ([]sunshine.PendingPairing, error) {
	if f.onPending != nil {
		f.onPending()
	}
	return f.pending, f.err
}

func (f *fakeSunshine) ApprovePairing(_ context.Context, id, pin, name string) (bool, error) {
	f.approved = append(f.approved, id+":"+name)
	f.pins = append(f.pins, pin)
	if pin != f.goodPIN {
		return false, nil
	}
	// Sunshine's uuid for a client is its own, not the pairing's id.
	f.paired = append(f.paired, sunshine.PairedClient{Name: name, UUID: "uuid-" + id})
	return true, nil
}

// An admin's request serves a desktop with no owner alone: on one with
// an owner, the owner's own included, it would take it over.
func TestServable(t *testing.T) {
	for _, c := range []struct {
		owner, user string
		admin, want bool
	}{
		{"alice", "alice", false, true},
		{"alice", "bob", false, false},
		{"alice", "alice", true, false},
		{"alice", "root", true, false},
		{"", "root", true, true},
		{"", "root", false, false},
	} {
		vdi := &vdiv1alpha1.VdiInstance{Spec: vdiv1alpha1.VdiInstanceSpec{Owner: c.owner}}
		p := &vdiv1alpha1.VdiPairing{Spec: vdiv1alpha1.VdiPairingSpec{User: c.user, Admin: c.admin}}
		if got := servable(vdi, p); got != c.want {
			t.Errorf("owner %q, user %q, admin %v: servable %v, want %v", c.owner, c.user, c.admin, got, c.want)
		}
	}
}

// Argo CD shows a desktop's live spec and status to whoever may view
// its Application, and whoever reads a pending PIN pairs first.
func TestDesktopCarriesNoPIN(t *testing.T) {
	type schema struct {
		Properties map[string]schema `json:"properties"`
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Name   string `json:"name"`
				Schema struct {
					OpenAPIV3Schema schema `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := readManifest(filepath.Join("..", "..", "config", "crd", "bases", "vdi.desku.be_vdiinstances.yaml"), &crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) == 0 {
		t.Fatal("the CRD has no version")
	}
	for _, v := range crd.Spec.Versions {
		root := v.Schema.OpenAPIV3Schema.Properties
		if _, ok := root["spec"].Properties["pairing"]; ok {
			t.Errorf("%s has spec.pairing", v.Name)
		}
		pairing, ok := root["status"].Properties["pairing"]
		if !ok {
			t.Errorf("%s has no status.pairing", v.Name)
		}
		if _, ok := pairing.Properties["pin"]; ok {
			t.Errorf("%s has status.pairing.pin", v.Name)
		}
	}
}

var _ = Describe("Pairing", Ordered, func() {
	const (
		ns = "vdi-pairing-test"
		// Not in the desktop's name: a message naming the desktop names neither.
		owner, other = "pr-alice", "pr-bob"
	)
	var (
		r          *VdiInstanceReconciler
		fake       *fakeSunshine
		key        = types.NamespacedName{Name: "desk", Namespace: ns}
		alice, bob client.Client
		// An admin: create and update on desktops.
		root client.Client
		mu   sync.Mutex
		// The last state of each deleted request, as a watch delivers it.
		ended = map[string]vdiv1alpha1.VdiPairingStatus{}
	)

	reconcile := func() (ctrl.Result, *vdiv1alpha1.VdiInstance) {
		GinkgoHelper()
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		vdi := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key, vdi)).To(Succeed())
		return result, vdi
	}
	request := func(c client.Client, name, pin, clientName string) {
		GinkgoHelper()
		p := pairingRequest(name, ns, key.Name, owner, pin)
		p.Spec.ClientName = clientName
		Expect(c.Create(ctx, p)).To(Succeed())
	}
	stored := func(name string) *vdiv1alpha1.VdiPairing {
		GinkgoHelper()
		p := &vdiv1alpha1.VdiPairing{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, p)).To(Succeed())
		return p
	}
	// endedAs waits for the request's deletion and returns its last status.
	endedAs := func(name string) vdiv1alpha1.VdiPairingStatus {
		GinkgoHelper()
		var st vdiv1alpha1.VdiPairingStatus
		Eventually(func() bool {
			mu.Lock()
			defer mu.Unlock()
			var ok bool
			st, ok = ended[name]
			return ok
		}, "10s", "50ms").Should(BeTrue(), name+" was not deleted")
		err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, &vdiv1alpha1.VdiPairing{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		return st
	}
	// expectNoPIN looks through the whole desktop, managed fields too.
	expectNoPIN := func(pin string) {
		GinkgoHelper()
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(vdiv1alpha1.GroupVersion.WithKind("VdiInstance"))
		Expect(k8sClient.Get(ctx, key, u)).To(Succeed())
		var walk func(path string, v any, values bool)
		walk = func(path string, v any, values bool) {
			switch v := v.(type) {
			case map[string]any:
				for k, x := range v {
					Expect(k).NotTo(BeElementOf("pin", "f:pin"), path)
					// Only spec and status: a uid or resourceVersion may hold the digits.
					walk(path+"."+k, x, values || path == "" && (k == "spec" || k == "status"))
				}
			case []any:
				for _, x := range v {
					walk(path+"[]", x, values)
				}
			case string:
				if values {
					Expect(v).NotTo(ContainSubstring(pin), path)
				}
			}
		}
		walk("", u.Object, false)
	}
	// expectNowhere looks through the whole desktop, managed fields too.
	expectNowhere := func(values ...string) {
		GinkgoHelper()
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(vdiv1alpha1.GroupVersion.WithKind("VdiInstance"))
		Expect(k8sClient.Get(ctx, key, u)).To(Succeed())
		data, err := json.Marshal(u.Object)
		Expect(err).NotTo(HaveOccurred())
		for _, v := range values {
			Expect(string(data)).NotTo(ContainSubstring(v))
		}
	}
	expectNamesNoOne := func(message string) {
		GinkgoHelper()
		Expect(message).NotTo(BeEmpty())
		for _, name := range []string{"alice", "bob"} {
			Expect(message).NotTo(ContainSubstring(name))
		}
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		installPairingPolicy(ns)
		watcher, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		w, err := watcher.Watch(ctx, &vdiv1alpha1.VdiPairingList{}, client.InNamespace(ns))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(w.Stop)
		go func() {
			for ev := range w.ResultChan() {
				if p, ok := ev.Object.(*vdiv1alpha1.VdiPairing); ok && ev.Type == watch.Deleted {
					mu.Lock()
					ended[p.Name] = p.Status
					mu.Unlock()
				}
			}
		}()

		fake = &fakeSunshine{goodPIN: "4693", pending: []sunshine.PendingPairing{{ID: "abc", Name: "roth-mbp", Address: "100.64.0.2"}}}
		r = &VdiInstanceReconciler{
			Client: k8sClient,
			Scheme: scheme.Scheme,
			Probe: func(context.Context, string, int32) (*sunshine.ServerInfo, error) {
				return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}, nil
			},
			AdminClient: func(host string, _ int32, user, pass string) PairingClient {
				fake.host, fake.user, fake.pass = host, user, pass
				return fake
			},
		}
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: owner,
				// Pinned away from the windows the instance specs expect.
				Expose: vdiv1alpha1.ExposeSpec{Host: "desk.example.org", BasePort: 32704},
			},
		})).To(Succeed())
		_, vdi := reconcile()
		Expect(vdi.Status.Phase).To(Equal(vdiv1alpha1.PhaseProvisioning))
		Expect(vdi.Status.Pairing).To(BeNil())

		// The other owner's desktop, for its owner Role alone.
		theirs := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "other-desk", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: other},
		}
		Expect(k8sClient.Create(ctx, theirs)).To(Succeed())
		settings := resolve(theirs, nil)
		Expect(r.ensureOwnerRBAC(ctx, theirs, &settings, true)).To(Succeed())

		alice, bob = userClient(owner), userClient(other)
		// RBAC and the policy take effect a moment after they are created.
		Eventually(func() error {
			return alice.Create(ctx, pairingRequest("probe", ns, key.Name, owner, "0000"), client.DryRunAll)
		}, "20s", "200ms").Should(Succeed())
		Eventually(func() error {
			return bob.Create(ctx, pairingRequest("probe", ns, key.Name, owner, "0000"), client.DryRunAll)
		}, "20s", "200ms").Should(MatchError(ContainSubstring("spec.user must be your own username")))

		Expect(k8sClient.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-root", Namespace: ns},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{vdiv1alpha1.GroupVersion.Group}, Resources: []string{"vdiinstances"}, Verbs: []string{"create", "update"}},
				{APIGroups: []string{vdiv1alpha1.GroupVersion.Group}, Resources: []string{"vdipairings"}, Verbs: []string{"create"}},
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-root", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "pr-root"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "pr-root"},
		})).To(Succeed())
		root = userClient("pr-root")
		Eventually(func() error {
			return root.Create(ctx, adminRequest("probe", ns, key.Name, "pr-root", "0000"), client.DryRunAll)
		}, "20s", "200ms").Should(Succeed())
	})

	It("waits while the desktop is not ready", func() {
		request(alice, "laptop", "4693", "laptop")
		result, vdi := reconcile()
		st := vdi.Status.Pairing
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingPending))
		Expect(st.Request).To(Equal("laptop"))
		Expect(st.ClientName).To(Equal("laptop"))
		Expect(st.Message).To(ContainSubstring("not ready"))
		Expect(st.RequestedAt.Time).To(BeTemporally("~", time.Now(), 10*time.Second))
		Expect(stored("laptop").Status).To(Equal(vdiv1alpha1.VdiPairingStatus{
			Phase: vdiv1alpha1.PairingPending, Message: "desktop is not ready",
		}))
		Expect(result.RequeueAfter).To(BeNumerically("<=", requeueStarting))
		Expect(fake.approved).To(BeEmpty())
	})

	It("lets no owner read a request, their own included", func() {
		forbidden := WithTransform(apierrors.IsForbidden, BeTrue())
		for _, c := range []client.Client{alice, bob} {
			Expect(c.Get(ctx, types.NamespacedName{Name: "laptop", Namespace: ns}, &vdiv1alpha1.VdiPairing{})).To(forbidden)
			Expect(c.List(ctx, &vdiv1alpha1.VdiPairingList{}, client.InNamespace(ns))).To(forbidden)
			_, err := c.(client.WithWatch).Watch(ctx, &vdiv1alpha1.VdiPairingList{}, client.InNamespace(ns))
			Expect(err).To(forbidden)
		}
	})

	It("approves the waiting client with the admin credentials once Ready, then deletes the request", func() {
		// envtest runs no kubelet and no deployment controller: the test plays both.
		desktopPod(ns, key.Name, "desk-0", "10.128.4.7", true, func(p *corev1.Pod) { p.Spec.NodeName = "node-p" })
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

		_, vdi := reconcile()
		Expect(vdi.Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
		st := vdi.Status.Pairing
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingPaired))
		Expect(st.Request).To(Equal("laptop"))
		Expect(st.ClientName).To(Equal("laptop"))
		Expect(st.Message).To(Equal("paired as laptop"))
		Expect(st.PairedAt).NotTo(BeNil())
		Expect(fake.approved).To(ConsistOf("abc:laptop"))
		Expect(endedAs("laptop").Phase).To(Equal(vdiv1alpha1.PairingPaired))
		expectNoPIN("4693")
		// Argo CD shows the desktop past RBAC, and an address says where a
		// person is. Sunshine's name for the client is not the owner's choice.
		expectNowhere("100.64.0.2", "roth-mbp")

		Expect(fake.host).To(Equal("10.128.4.7"))
		admin := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "desk-sunshine-admin", Namespace: ns}, admin)).To(Succeed())
		Expect(fake.user).To(Equal("admin"))
		Expect(fake.pass).To(Equal(string(admin.Data["password"])))

		// A final pairing is never replayed.
		fake.approved = nil
		_, vdi = reconcile()
		Expect(fake.approved).To(BeEmpty())
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPaired))
	})

	It("fails a request another owner made for the desktop, and sends Sunshine nothing", func() {
		fake.approved, fake.pins = nil, nil
		// Their own name passes admission, and the PIN is the one Sunshine waits for.
		theirs := pairingRequest("their-try", ns, key.Name, other, "4693")
		Expect(bob.Create(ctx, theirs)).To(Succeed())
		_, vdi := reconcile()
		st := endedAs("their-try")
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		expectNamesNoOne(st.Message)
		Expect(fake.approved).To(BeEmpty())
		Expect(fake.pins).To(BeEmpty())
		Expect(vdi.Status.Pairing.Request).To(Equal("laptop"))
	})

	It("reaches the admin API through the client address from outside the cluster", func() {
		r.ProbeExternal = true
		defer func() { r.ProbeExternal = false }()
		request(alice, "outside", "1111", "")
		reconcile()
		Expect(fake.host).To(Equal("desk.example.org"))
	})

	It("fails on a wrong PIN and waits when nobody is pairing", func() {
		fake.approved = nil
		request(alice, "wrong", "0000", "")
		_, vdi := reconcile()
		Expect(vdi.Status.Pairing.Request).To(Equal("wrong"))
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		Expect(endedAs("wrong").Phase).To(Equal(vdiv1alpha1.PairingFailed))
		// The CRD defaults the client name.
		Expect(fake.approved).To(ConsistOf("abc:moonlight"))
		Expect(vdi.Status.Pairing.ClientName).To(Equal("moonlight"))

		fake.pending = nil
		request(alice, "nobody", "4693", "")
		result, vdi := reconcile()
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPending))
		Expect(vdi.Status.Pairing.Message).To(ContainSubstring("no Moonlight client"))
		Expect(stored("nobody").Status.Phase).To(Equal(vdiv1alpha1.PairingPending))
		Expect(result.RequeueAfter).To(Equal(requeuePairing))
	})

	It("lets a newer request supersede an older one, with ten minutes of its own", func() {
		_, vdi := reconcile()
		first := vdi.Status.Pairing.RequestedAt
		vdi.Status.Pairing.RequestedAt = &metav1.Time{Time: first.Add(-5 * time.Minute)}
		Expect(k8sClient.Status().Update(ctx, vdi)).To(Succeed())

		request(alice, "newer", "1234", "")
		_, vdi = reconcile()
		st := endedAs("nobody")
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		Expect(st.Message).To(Equal("superseded by VdiPairing newer"))
		Expect(vdi.Status.Pairing.Request).To(Equal("newer"))
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPending))
		Expect(vdi.Status.Pairing.RequestedAt.Time).To(BeTemporally("~", time.Now(), 10*time.Second))
		Expect(stored("newer").Status.Phase).To(Equal(vdiv1alpha1.PairingPending))
	})

	It("gives up ten minutes after the request, and deletes it", func() {
		_, vdi := reconcile()
		Expect(vdi.Status.Pairing.Request).To(Equal("newer"))
		vdi.Status.Pairing.RequestedAt = &metav1.Time{Time: time.Now().Add(-pairingTTL - time.Second)}
		Expect(k8sClient.Status().Update(ctx, vdi)).To(Succeed())

		_, vdi = reconcile()
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		Expect(vdi.Status.Pairing.Message).To(ContainSubstring("expired"))
		st := endedAs("newer")
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		Expect(st.Message).To(ContainSubstring("expired"))
	})

	It("serves a request made again under the name of one already served", func() {
		fake.pending = []sunshine.PendingPairing{{ID: "def", Name: "roth-mbp", Address: "100.64.0.2"}}
		fake.approved = nil
		// Within a second, maybe: the status from before must not pass for its outcome.
		request(alice, "newer", "4693", "")
		_, vdi := reconcile()
		Expect(fake.approved).To(ConsistOf("def:moonlight"))
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPaired))
	})

	It("keeps the admin API's errors to the request, off the desktop", func() {
		fake.err = errors.New(`Get "https://10.128.4.7:32705/api/pin": dial tcp 10.128.4.7:32705: connect: connection refused`)
		defer func() { fake.err = nil }()
		request(alice, "unanswered", "4693", "")
		_, vdi := reconcile()
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPending))
		Expect(vdi.Status.Pairing.Message).To(Equal("Sunshine's admin API did not answer"))
		expectNowhere("10.128.4.7")
		// An admin reads the cause on the request.
		Expect(stored("unanswered").Status.Message).To(ContainSubstring("connection refused"))
	})

	It("fails a request an admin withdrew", func() {
		fake.pending = nil
		request(alice, "withdrawn", "4321", "")
		_, vdi := reconcile()
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPending))

		Expect(k8sClient.Delete(ctx, stored("withdrawn"))).To(Succeed())
		_, vdi = reconcile()
		Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		Expect(vdi.Status.Pairing.Message).To(ContainSubstring("withdrawn"))
	})

	It("fails and deletes a request for a desktop that does not exist", func() {
		fake.pins = nil
		Expect(alice.Create(ctx, pairingRequest("nowhere", ns, "no-desk", owner, "4693"))).To(Succeed())
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "no-desk", Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		st := endedAs("nowhere")
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		Expect(st.Message).To(Equal("VdiInstance no-desk does not exist"))
		expectNamesNoOne(st.Message)
		Expect(fake.pins).To(BeEmpty())
	})

	It("settles every request of a desktop whose passes end early", func() {
		classless := types.NamespacedName{Name: "no-class", Namespace: ns}
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: classless.Name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{ClassName: "pairing-missing", Owner: owner},
		})).To(Succeed())
		pass := func() ctrl.Result {
			GinkgoHelper()
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: classless})
			Expect(err).NotTo(HaveOccurred())
			return result
		}
		pass()
		// Made in one second, maybe: the name then decides which is newer.
		Expect(alice.Create(ctx, pairingRequest("early-a", ns, classless.Name, owner, "1111"))).To(Succeed())
		Expect(alice.Create(ctx, pairingRequest("early-b", ns, classless.Name, owner, "2222"))).To(Succeed())
		Expect(bob.Create(ctx, pairingRequest("early-theirs", ns, classless.Name, other, "3333"))).To(Succeed())
		for range 3 {
			// The class watch alone would never wake it to expire the request.
			Expect(pass().RequeueAfter).To(BeNumerically("~", pairingTTL, 10*time.Second))
		}
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, classless, d)).To(Succeed())
		Expect(d.Status.Conditions).To(ContainElement(HaveField("Reason", "ClassNotFound")))
		Expect(endedAs("early-theirs").Message).To(Equal("only the owner of VdiInstance no-class may pair it"))
		Expect(endedAs("early-a").Message).To(Equal("superseded by VdiPairing early-b"))
		// The owner's newest alone waits for a full pass.
		Expect(stored("early-b").Status.Phase).To(BeEmpty())

		r.now = func() time.Time { return time.Now().Add(pairingTTL) }
		defer func() { r.now = nil }()
		Expect(pass().RequeueAfter).To(BeZero())
		st := endedAs("early-b")
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		Expect(st.Message).To(Equal(pairingExpired))
	})

	It("fails an admin request on a desktop with an owner, and sends Sunshine nothing", func() {
		fake.pending = []sunshine.PendingPairing{{ID: "ghi", Name: "root-tablet", Address: "100.64.0.3"}}
		fake.approved, fake.pins = nil, nil
		Expect(root.Create(ctx, adminRequest("root-try", ns, key.Name, "pr-root", "4693"))).To(Succeed())
		_, vdi := reconcile()
		st := endedAs("root-try")
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		// As another person's: an admin learns nothing of the owner.
		Expect(st.Message).To(Equal("only the owner of VdiInstance desk may pair it"))
		Expect(fake.approved).To(BeEmpty())
		Expect(fake.pins).To(BeEmpty())
		Expect(vdi.Status.Pairing.Request).NotTo(Equal("root-try"))
	})

	It("serves an admin request on a desktop with no owner, and fails a plain one there", func() {
		staff := types.NamespacedName{Name: "staff", Namespace: ns}
		pass := func() *vdiv1alpha1.VdiInstance {
			GinkgoHelper()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: staff})
			Expect(err).NotTo(HaveOccurred())
			vdi := &vdiv1alpha1.VdiInstance{}
			Expect(k8sClient.Get(ctx, staff, vdi)).To(Succeed())
			return vdi
		}
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: staff.Name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage,
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "staff.example.org",
				},
			},
		})).To(Succeed())
		pass()
		desktopPod(ns, staff.Name, "staff-0", "10.128.4.8", true, func(p *corev1.Pod) { p.Spec.NodeName = "node-p" })
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, staff, dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		Expect(pass().Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))

		fake.pending = []sunshine.PendingPairing{{ID: "ghi", Name: "root-tablet", Address: "100.64.0.3"}}
		fake.approved = nil
		Expect(root.Create(ctx, pairingRequest("root-plain", ns, staff.Name, "pr-root", "4693"))).To(Succeed())
		bench := adminRequest("root-admin", ns, staff.Name, "pr-root", "4693")
		bench.Spec.ClientName = "bench"
		Expect(root.Create(ctx, bench)).To(Succeed())
		vdi := pass()
		st := endedAs("root-plain")
		Expect(st.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		Expect(st.Message).To(Equal("VdiInstance staff has no owner: an admin pairs it, with spec.admin"))
		Expect(endedAs("root-admin").Phase).To(Equal(vdiv1alpha1.PairingPaired))
		Expect(fake.approved).To(ConsistOf("ghi:bench"))
		Expect(vdi.Status.Pairing.Request).To(Equal("root-admin"))
		Expect(vdi.Status.Pairing.Message).To(Equal("paired as bench"))
		Expect(vdi.Status.ClientsOf).To(BeEmpty())
	})
})
