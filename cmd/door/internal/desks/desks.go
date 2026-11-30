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

// Package desks is what the door reads and writes for a person: one
// cache of the served namespaces, read as the door, filtered per person,
// and every write sent with the person's own token.
package desks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/flowcontrol"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// Caller is a signed-in person: who the cluster says they are, and the
// token every call for them presents.
type Caller interface {
	Username() string
	Token(ctx context.Context) (string, error)
}

// ErrUnauthorized is a token the apiserver no longer accepts.
var ErrUnauthorized = errors.New("the cluster no longer accepts your sign-in")

// ErrNotYours answers for an object the caller may not see, whether it
// exists or not.
var ErrNotYours = errors.New("you have no such desktop here")

const (
	userField  = "spec.user"
	ownerField = "spec.owner"

	labelPool         = "vdi.desku.be/pool"
	labelClaimUID     = "vdi.desku.be/claim-uid"
	annotationRestart = "vdi.desku.be/restart"
)

// Desks reads pools, claims and desktops of the served namespaces from
// one cache, three watches a namespace, as the door's ServiceAccount.
// Nothing in it reaches a person before their own token says they may
// get it.
type Desks struct {
	cfg    *rest.Config
	scheme *runtime.Scheme
	// One client and one mapper for every namespace's cache: a cache's
	// own made a discovery each, a label that brought ten namespaces ten.
	httpClient *http.Client
	mapper     meta.RESTMapper

	// serveMu keeps one Serve at a time: caches are built outside mu, and
	// two would build the same one.
	serveMu sync.Mutex
	mu      sync.RWMutex
	// caches holds one cache a namespace: one the door may not list yet
	// waits apart and is retried, and the others serve. A cache of them
	// all waited on its every namespace, and could not grow or shrink.
	caches     map[string]*nsCache
	namespaces []string
	// run is Start's context, nil before: a cache made then starts at
	// once.
	run        context.Context
	onDesktop  []func(types.NamespacedName, *vdiv1alpha1.VdiInstance)
	onUnserved []func(ns string)
	// first closes on the first Serve: until the door has read its served
	// Secret, it knows no namespace to wait for.
	first     chan struct{}
	firstOnce sync.Once

	users  *users
	rights *Rights
	rules  *rulesCache
	now    func() time.Time
}

// New builds the cache for namespaces, none when the door follows its
// served Secret. cfg is the door's own; the person's calls take only its
// address and CA.
func New(cfg *rest.Config, scheme *runtime.Scheme, namespaces []string, rightsTTL time.Duration) (*Desks, error) {
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, hc)
	if err != nil {
		return nil, err
	}
	d := &Desks{
		cfg: cfg, scheme: scheme, httpClient: hc, mapper: mapper, caches: map[string]*nsCache{},
		first: make(chan struct{}),
		users: newUsers(cfg, scheme), rights: NewRights(rightsTTL), rules: newRulesCache(rightsTTL), now: time.Now,
	}
	if len(namespaces) > 0 {
		if err := d.Serve(namespaces); err != nil {
			return nil, err
		}
	}
	return d, nil
}

type nsCache struct {
	cache.Cache
	ns     string
	synced atomic.Bool
	stop   context.CancelFunc
}

// Serve makes the door serve namespaces, and those alone: a cache starts
// for each new one, and stops for each gone, whose links end at once. A
// cache it could not build is in the error, and served on a later call.
func (d *Desks) Serve(namespaces []string) error {
	d.serveMu.Lock()
	defer d.serveMu.Unlock()
	want := map[string]bool{}
	for _, ns := range namespaces {
		want[ns] = true
	}
	d.mu.RLock()
	var add []string
	for ns := range want {
		if d.caches[ns] == nil {
			add = append(add, ns)
		}
	}
	d.mu.RUnlock()
	// Built outside mu: pages read on while a label brings namespaces.
	built := map[string]*nsCache{}
	var errs []error
	for _, ns := range add {
		c, err := newNSCache(d.cfg, d.scheme, ns, d.httpClient, d.mapper)
		if err != nil {
			errs = append(errs, fmt.Errorf("serving %s: %w", ns, err))
			continue
		}
		built[ns] = c
	}
	var gone []*nsCache
	d.mu.Lock()
	for ns, c := range d.caches {
		if !want[ns] {
			delete(d.caches, ns)
			gone = append(gone, c)
		}
	}
	for ns, c := range built {
		if err := d.hook(c); err != nil {
			errs = append(errs, fmt.Errorf("serving %s: %w", ns, err))
			continue
		}
		d.caches[ns] = c
	}
	d.namespaces = slices.Sorted(maps.Keys(d.caches))
	unserved := slices.Clone(d.onUnserved)
	d.mu.Unlock()
	// Out of the map first: no read, no Open, reaches it while its
	// links end.
	for _, c := range gone {
		if c.stop != nil {
			c.stop()
		}
		log.Printf("door: no longer serving %s", c.ns)
		for _, fn := range unserved {
			fn(c.ns)
		}
	}
	d.firstOnce.Do(func() { close(d.first) })
	return errors.Join(errs...)
}

// hook gives c every desktop hook, and starts it when the door runs.
// Under d.mu, so no hook added meanwhile is missed.
func (d *Desks) hook(c *nsCache) error {
	for _, fn := range d.onDesktop {
		if err := onDesktop(c, fn); err != nil {
			return err
		}
	}
	if d.run != nil {
		d.start(c)
	}
	return nil
}

// start runs c until the door stops or no longer serves its namespace.
// Under d.mu.
func (d *Desks) start(c *nsCache) {
	ctx, cancel := context.WithCancel(d.run)
	c.stop = cancel
	go func() {
		if err := c.Start(ctx); err != nil {
			log.Printf("door: cache of %s: %v", c.ns, err)
		}
	}()
	go func() {
		if c.WaitForCacheSync(ctx) {
			c.synced.Store(true)
			log.Printf("door: reading %s", c.ns)
		}
	}()
}

func newNSCache(
	cfg *rest.Config, scheme *runtime.Scheme, ns string, hc *http.Client, mapper meta.RESTMapper,
) (*nsCache, error) {
	managed, err := labels.Parse(discoveryv1.LabelManagedBy + "=" + sliceManager)
	if err != nil {
		return nil, err
	}
	c, err := cache.New(cfg, cache.Options{
		HTTPClient:        hc,
		Mapper:            mapper,
		Scheme:            scheme,
		DefaultNamespaces: map[string]cache.Config{ns: {}},
		DefaultTransform:  cache.TransformStripManagedFields(),
		// The slices the manager writes, not every Service's.
		ByObject: map[client.Object]cache.ByObject{&discoveryv1.EndpointSlice{}: {Label: managed}},
	})
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if err := c.IndexField(ctx, &vdiv1alpha1.VdiClaim{}, userField, func(o client.Object) []string {
		return []string{o.(*vdiv1alpha1.VdiClaim).Spec.User}
	}); err != nil {
		return nil, err
	}
	if err := c.IndexField(ctx, &vdiv1alpha1.VdiInstance{}, ownerField, func(o client.Object) []string {
		return []string{o.(*vdiv1alpha1.VdiInstance).Spec.Owner}
	}); err != nil {
		return nil, err
	}
	for _, obj := range []client.Object{
		&vdiv1alpha1.VdiPool{}, &vdiv1alpha1.VdiClaim{}, &vdiv1alpha1.VdiInstance{}, &discoveryv1.EndpointSlice{},
	} {
		if _, err := c.GetInformer(ctx, obj); err != nil {
			return nil, err
		}
	}
	return &nsCache{Cache: c, ns: ns}, nil
}

// synced are the caches of the namespaces read so far, sorted. A read
// of another would wait for its first list.
func (d *Desks) synced() []*nsCache {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]*nsCache, 0, len(d.namespaces))
	for _, ns := range d.namespaces {
		if c := d.caches[ns]; c.synced.Load() {
			out = append(out, c)
		}
	}
	return out
}

// syncedCache is ns's cache, nil unless the door serves and reads it.
func (d *Desks) syncedCache(ns string) *nsCache {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if c := d.caches[ns]; c != nil && c.synced.Load() {
		return c
	}
	return nil
}

// Synced reports whether the door reads ns yet.
func (d *Desks) Synced(ns string) bool { return d.syncedCache(ns) != nil }

// sliceManager marks the EndpointSlices the manager writes.
const sliceManager = "deskube.desku.be"

// Slice is the EndpointSlice ns/name the manager wrote, from the cache.
// What it proves is the caller's to check: it says no more than that it
// exists.
func (d *Desks) Slice(ctx context.Context, ns, name string) (*discoveryv1.EndpointSlice, bool) {
	s := &discoveryv1.EndpointSlice{}
	ok, _ := d.cached(ctx, ns, name, s)
	return s, ok
}

// Start runs every namespace's cache until ctx ends, and each served
// later. A namespace the door may not list keeps retrying, with
// backoff, and serves once it may.
func (d *Desks) Start(ctx context.Context) error {
	d.mu.Lock()
	d.run = ctx
	for _, c := range d.caches {
		d.start(c)
	}
	d.mu.Unlock()
	<-ctx.Done()
	return nil
}

// WaitForSync waits for the first list of every namespace's watches.
func (d *Desks) WaitForSync(ctx context.Context) bool {
	for {
		if len(d.synced()) == len(d.Namespaces()) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Settle waits up to grace for the namespaces to serve, then for each
// of them, and says which the door does not read yet: it serves the
// others meanwhile.
func (d *Desks) Settle(ctx context.Context, grace time.Duration) {
	wctx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	select {
	case <-d.first:
	case <-wctx.Done():
		log.Printf("door: its served Secret is not read yet: serving no namespace until it is")
		return
	}
	if d.WaitForSync(wctx) {
		return
	}
	for _, ns := range d.Namespaces() {
		if !d.Synced(ns) {
			log.Printf("door: cannot read %s yet: serving the others, and retrying", ns)
		}
	}
}

// Namespaces are the namespaces served, sorted.
func (d *Desks) Namespaces() []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return slices.Clone(d.namespaces)
}

// OnDesktop calls fn with every desktop the cache sees change, and nil
// for one deleted, in every namespace served now or later.
func (d *Desks) OnDesktop(fn func(key types.NamespacedName, now *vdiv1alpha1.VdiInstance)) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onDesktop = append(d.onDesktop, fn)
	for _, c := range d.caches {
		if err := onDesktop(c, fn); err != nil {
			return err
		}
	}
	return nil
}

// OnUnserved calls fn with each namespace the door stops serving, once
// no read reaches it.
func (d *Desks) OnUnserved(fn func(ns string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onUnserved = append(d.onUnserved, fn)
}

func onDesktop(c cache.Cache, fn func(key types.NamespacedName, now *vdiv1alpha1.VdiInstance)) error {
	inf, err := c.GetInformer(context.Background(), &vdiv1alpha1.VdiInstance{})
	if err != nil {
		return err
	}
	_, err = inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if v, ok := obj.(*vdiv1alpha1.VdiInstance); ok {
				fn(types.NamespacedName{Namespace: v.Namespace, Name: v.Name}, v)
			}
		},
		UpdateFunc: func(_, obj any) {
			if v, ok := obj.(*vdiv1alpha1.VdiInstance); ok {
				fn(types.NamespacedName{Namespace: v.Namespace, Name: v.Name}, v)
			}
		},
		DeleteFunc: func(obj any) {
			if t, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
				obj = t.Obj
			}
			if v, ok := obj.(*vdiv1alpha1.VdiInstance); ok {
				fn(types.NamespacedName{Namespace: v.Namespace, Name: v.Name}, nil)
			}
		},
	})
	return err
}

// users builds a client per person: their token, the apiserver's
// address and CA, nothing of the door's credentials.
// users keeps one client per token, so its rate limiter limits: a
// client made per call started each with a full bucket.
type users struct {
	base   *rest.Config
	scheme *runtime.Scheme
	mapper meta.RESTMapper

	mu      sync.Mutex
	clients map[string]*userClient
	swept   time.Time
}

type userClient struct {
	c    client.Client
	used time.Time
}

// clientIdle is how long a client outlives its last call: a session's
// token renews into a new one, and the old must go.
const clientIdle = 10 * time.Minute

func newUsers(cfg *rest.Config, scheme *runtime.Scheme) *users {
	// Static: a discovery per person would cost the apiserver more than
	// their calls.
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, kind := range []string{"VdiPool", "VdiClaim", "VdiInstance", "VdiPairing"} {
		mapper.Add(vdiv1alpha1.GroupVersion.WithKind(kind), meta.RESTScopeNamespace)
	}
	mapper.Add(authorizationv1.SchemeGroupVersion.WithKind("SelfSubjectAccessReview"), meta.RESTScopeRoot)
	mapper.Add(authorizationv1.SchemeGroupVersion.WithKind("SelfSubjectRulesReview"), meta.RESTScopeRoot)
	return &users{
		base: rest.AnonymousClientConfig(cfg), scheme: scheme, mapper: mapper, clients: map[string]*userClient{},
	}
}

func (u *users) client(token string) (client.Client, error) {
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	now := time.Now()
	u.mu.Lock()
	defer u.mu.Unlock()
	if now.Sub(u.swept) > time.Minute {
		for k, uc := range u.clients {
			if now.Sub(uc.used) > clientIdle {
				delete(u.clients, k)
			}
		}
		u.swept = now
	}
	if uc, ok := u.clients[key]; ok {
		uc.used = now
		return uc.c, nil
	}
	cfg := rest.CopyConfig(u.base)
	cfg.BearerToken = token
	// One bucket for every resource the client reaches.
	cfg.RateLimiter = flowcontrol.NewTokenBucketRateLimiter(20, 40)
	c, err := client.New(cfg, client.Options{Scheme: u.scheme, Mapper: u.mapper})
	if err != nil {
		return nil, err
	}
	u.clients[key] = &userClient{c: c, used: now}
	return c, nil
}

// as is the caller's token and client.
func (d *Desks) as(ctx context.Context, c Caller) (string, client.Client, error) {
	token, err := c.Token(ctx)
	if err != nil {
		return "", nil, ErrUnauthorized
	}
	cl, err := d.users.client(token)
	if err != nil {
		return "", nil, err
	}
	return token, cl, nil
}

// mapErr tells a token the apiserver refused from any other failure.
func mapErr(err error) error {
	if apierrors.IsUnauthorized(err) {
		return ErrUnauthorized
	}
	return err
}

// asking is how a right is asked: within the rights TTL from the cache,
// or of the apiserver now.
type asking bool

const (
	cachedRight asking = false
	rightNow    asking = true
)

// may asks the apiserver, as the caller, whether they may verb the
// resource, by name when one is given.
func (d *Desks) may(
	ctx context.Context, token string, cl client.Client, how asking, verb, resource, ns, name string,
) (bool, error) {
	attrs := authorizationv1.ResourceAttributes{
		Group: vdiv1alpha1.GroupVersion.Group, Resource: resource, Verb: verb, Namespace: ns, Name: name,
	}
	ask := func(ctx context.Context) (bool, error) {
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs},
		}
		if err := cl.Create(ctx, review); err != nil {
			return false, mapErr(err)
		}
		return review.Status.Allowed, nil
	}
	allowed := d.rights.Allowed
	if how == rightNow {
		allowed = d.rights.Fresh
	}
	ok, err := allowed(ctx, token, attrs, ask)
	if err != nil {
		return false, fmt.Errorf("asking whether you may %s %s: %w", verb, resource, err)
	}
	return ok, nil
}

// pooledBy is the pool a desktop belongs to, as the operator reads it:
// its controller reference, else its pool label.
func pooledBy(v *vdiv1alpha1.VdiInstance) string {
	for _, ref := range v.OwnerReferences {
		if ref.Kind == "VdiPool" && ref.Controller != nil && *ref.Controller {
			return ref.Name
		}
	}
	return v.Labels[labelPool]
}

// holds is whether claim holds a pool's desktop: the claim's status,
// which only the manager writes, names it, and the desktop's label
// names the claim's UID.
func holds(claim *vdiv1alpha1.VdiClaim, v *vdiv1alpha1.VdiInstance) bool {
	return claim.Spec.PoolName != "" && claim.Spec.PoolName == pooledBy(v) &&
		claim.Status.DesktopName == v.Name && v.Labels[labelClaimUID] == string(claim.UID)
}

func (d *Desks) claimsOf(ctx context.Context, user string) ([]vdiv1alpha1.VdiClaim, error) {
	var out []vdiv1alpha1.VdiClaim
	for _, nc := range d.synced() {
		list := &vdiv1alpha1.VdiClaimList{}
		if err := nc.List(ctx, list, client.MatchingFields{userField: user}); err != nil {
			return nil, err
		}
		for _, c := range list.Items {
			if c.Namespace == nc.ns && c.Spec.User == user && c.DeletionTimestamp.IsZero() {
				out = append(out, c)
			}
		}
	}
	slices.SortFunc(out, func(a, b vdiv1alpha1.VdiClaim) int {
		if a.Namespace != b.Namespace {
			return compare(a.Namespace, b.Namespace)
		}
		if t := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); t != 0 {
			return t
		}
		return compare(a.Name, b.Name)
	})
	return out, nil
}

func (d *Desks) desktopsOf(ctx context.Context, user string) ([]vdiv1alpha1.VdiInstance, error) {
	var out []vdiv1alpha1.VdiInstance
	for _, nc := range d.synced() {
		list := &vdiv1alpha1.VdiInstanceList{}
		if err := nc.List(ctx, list, client.MatchingFields{ownerField: user}); err != nil {
			return nil, err
		}
		for _, v := range list.Items {
			if v.Namespace == nc.ns && v.Spec.Owner == user {
				out = append(out, v)
			}
		}
	}
	slices.SortFunc(out, func(a, b vdiv1alpha1.VdiInstance) int {
		if a.Namespace != b.Namespace {
			return compare(a.Namespace, b.Namespace)
		}
		return compare(a.Name, b.Name)
	})
	return out, nil
}

func compare(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (d *Desks) cached(ctx context.Context, ns, name string, obj client.Object) (bool, error) {
	c := d.syncedCache(ns)
	if c == nil {
		return false, nil
	}
	err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// Desktop is the caller's desktop ns/name, checked as everything the
// door shows or acts on is: the cache says it is theirs, and the
// apiserver, asked as them, that they may get it. A pool's desktop also
// needs the claim that holds it to pass the same.
func (d *Desks) Desktop(ctx context.Context, c Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return nil, err
	}
	return d.desktop(ctx, c, token, cl, cachedRight, ns, name)
}

// DesktopNow is Desktop with every right asked of the apiserver now, past
// the rights cache: for what must not outlive a revoked binding by the
// cache's TTL, a clipboard call and a stream's re-check.
func (d *Desks) DesktopNow(ctx context.Context, c Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return nil, err
	}
	return d.desktop(ctx, c, token, cl, rightNow, ns, name)
}

func (d *Desks) desktop(
	ctx context.Context, c Caller, token string, cl client.Client, how asking, ns, name string,
) (*vdiv1alpha1.VdiInstance, error) {
	v := &vdiv1alpha1.VdiInstance{}
	found, err := d.cached(ctx, ns, name, v)
	if err != nil {
		return nil, err
	}
	if !found || v.Spec.Owner != c.Username() || !v.DeletionTimestamp.IsZero() {
		return nil, ErrNotYours
	}
	if pool := pooledBy(v); pool != "" {
		if _, err := d.holder(ctx, c, token, cl, how, v); err != nil {
			return nil, err
		}
	}
	ok, err := d.may(ctx, token, cl, how, "get", "vdiinstances", ns, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotYours
	}
	return v, nil
}

// holder is the caller's claim that holds a pool's desktop.
func (d *Desks) holder(
	ctx context.Context, c Caller, token string, cl client.Client, how asking, v *vdiv1alpha1.VdiInstance,
) (*vdiv1alpha1.VdiClaim, error) {
	claims, err := d.claimsOf(ctx, c.Username())
	if err != nil {
		return nil, err
	}
	for i := range claims {
		if claims[i].Namespace != v.Namespace || !holds(&claims[i], v) {
			continue
		}
		ok, err := d.may(ctx, token, cl, how, "get", "vdiclaims", v.Namespace, claims[i].Name)
		if err != nil {
			return nil, err
		}
		if ok {
			return &claims[i], nil
		}
	}
	return nil, ErrNotYours
}

// claim is the caller's claim ns/name, of that UID, after R5.
func (d *Desks) claim(
	ctx context.Context, c Caller, token string, cl client.Client, ns, name string, uid types.UID,
) (*vdiv1alpha1.VdiClaim, error) {
	claim := &vdiv1alpha1.VdiClaim{}
	found, err := d.cached(ctx, ns, name, claim)
	if err != nil {
		return nil, err
	}
	if !found || claim.Spec.User != c.Username() || claim.UID != uid || !claim.DeletionTimestamp.IsZero() {
		return nil, ErrNotYours
	}
	ok, err := d.may(ctx, token, cl, cachedRight, "get", "vdiclaims", ns, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotYours
	}
	return claim, nil
}
