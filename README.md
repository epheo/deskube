# DeskuBe

Virtual desktops as pods, streamed with Sunshine and Moonlight.
No agent on the client beyond Moonlight itself.

DeskuBe is a Kubernetes operator. A desktop is a container: a Wayland
session and Sunshine, on the node's GPU when it has one and on the CPU
when it has none. The operator gives it a home volume, exposes the
seven Sunshine ports, and approves Moonlight pairing on the owner's
behalf.

## How it works

    VdiInstance --> Deployment (one desktop pod, or none when stopped)
                --> PersistentVolumeClaim (the home)
                --> Service (6 ports, 7 with the web UI; NodePort or LoadBalancer; none under None)
                --> Service <name>-bridge (the web bridge and the clipboard; ClusterIP)
                --> EndpointSlices (the desktop's own pod, for both Services)
                --> NetworkPolicy (the pod takes nothing else)
                --> Secret (Sunshine admin password, a read-only file in the pod)
                --> Role + RoleBinding for the owner
                --> RoleBinding of the owner to the claim verbs, no pool's desktop
                    (neither with --owner-bindings=false)

    VdiPool + VdiClaim --> VdiInstance (one per claim, and the warm ones)
    VdiPool            --> Role + RoleBindings for its subjects, when it names any
    VdiClaim           --> start and stop of its owner's VdiInstance, by desktopName
    VdiPairing         --> its owner's Moonlight client approved on the VdiInstance, then deleted
    VdiDoor            --> the door: Deployment, Service, ServiceAccount, session Secret, bindings
                       --> its pods let into the web bridge of the desktops it serves

The PIN in a VdiPairing goes to Sunshine's admin API, through the pod's relay: see
The relay.

Sunshine runs in the pod on a base port the operator allocates.
Every other port is derived from it, and RTSP tells Moonlight the UDP
ports, so the pod and the Service use the same numbers.

Base port 31989 gives: 31984 https, 31989 http, 31990 web UI,
31998 video, 31999 control, 32000 audio, 32010 rtsp.

## Install

A release is one manifest, `install.yaml`:

    oc apply -f https://github.com/epheo/deskube/releases/download/v0.1.0/install.yaml

- It holds the CRDs, the manager in `deskube-system`, its RBAC, the
  roles of `config/rbac`, and the admission policies of
  `config/policy`.
- The policies are not optional: without them owners pair with each
  other's desktops, see Pairing.
- They need Kubernetes 1.30 or later, OpenShift 4.17 or later.
- Every image in it is pinned by digest: the operator and the door
  built from the release's tag, the web bridge the code pins.
- The release checked, before it was published, that those images
  were built from its tag: its notes list them.
- `SHA256SUMS` sits beside it: `sha256sum -c SHA256SUMS` once both
  are downloaded.
- The release run attests the build provenance of the manifest and of
  the operator and door images:
  `gh attestation verify install.yaml --repo epheo/deskube`, and
  `gh attestation verify oci://<image>@sha256:<digest> --repo epheo/deskube`.
- Never `oc delete -f` it: deleting the CRDs deletes every desktop and
  pool, homes included.

To upgrade, read the next release's notes, then apply its manifest.
An install made with `make deploy` takes a release's manifest the same
way: same names, same namespace.

No OLM bundle: OLM can install neither the admission policies nor
DeskuBe's RBAC as it is. See `docs/release.md`.

## Quick start

From a release, install it as above and start at step 3.

1. Pick the operator image. For every commit on main, CI publishes
   `ghcr.io/epheo/deskube:sha-<first 7 characters of the commit>` and
   moves `:main` to it.
   For a branch, `gh workflow run images.yaml --ref <branch>` publishes
   its `sha-` tag alone: see `docs/release.md`.
   Deploy a `sha-` tag or a digest, not `:main`.
   The manager does not pull its image again when it restarts:
   a restart never waits on the registry, and a moving tag goes stale.
   To build your own:

       make docker-build docker-push CONTAINER_TOOL=podman IMG=<registry>/deskube:<tag>

   The desktop images (sway, Sunshine and the input shim on the newest
   Fedora release, plus a Steam variant) are built in their own
   repository; the operator only knows them by name.

2. Install the operator:

       make install
       make deploy

   `make deploy` takes the `sha-` image of the checked out commit.
   For a commit CI did not build, pass `IMG`.

   `make run` runs it outside the cluster, for development. It reaches
   every desktop as in the cluster, through the API server, as the
   kubeconfig's user: `relay-exec` names only the manager's account,
   and leaves that user's exec to RBAC.

3. Create a class, and a desktop of it:

       apiVersion: vdi.desku.be/v1alpha1
       kind: VdiClass
       metadata:
         name: desktop
       spec:
         image: ghcr.io/epheo/deskube-desktop:main
         # Its Chromium builds sandboxes of its own.
         nestedSandboxes: true
         resources:
           requests: {cpu: "2", memory: 4Gi}
           limits: {memory: 4Gi}
       ---
       apiVersion: vdi.desku.be/v1alpha1
       kind: VdiInstance
       metadata:
         name: alice-desk
       spec:
         className: desktop
         owner: alice

   `nestedSandboxes` goes on a class: on a desktop it asks create on
   classes. Naming the class asks `use` on it in the namespace.
   A cluster admin holds both; see Who may name a class.

4. Wait for `Ready` and read the address:

       $ oc get vdiinstance alice-desk
       NAME         PHASE   ADDRESS              SESSION   OWNER
       alice-desk   Ready   203.0.113.10:30016    free      alice

   By name: the owner may list no desktop.

5. In Moonlight, add the host `203.0.113.10:30016`. It shows a PIN.
   As the owner, hand it over in a VdiPairing, with `oc create`:

       oc create -f - <<EOF
       apiVersion: vdi.desku.be/v1alpha1
       kind: VdiPairing
       metadata:
         generateName: alice-desk-
       spec:
         desktopName: alice-desk
         user: alice
         pin: "4693"
         clientName: laptop
       EOF

   It prints the request's name, `alice-desk-x7k2q` say.
   Never `oc apply`: it reads the request first, and the owner may not.
   The operator approves the waiting client, then deletes the request.
   The outcome is on the desktop; read it again until `phase` is
   Paired or Failed, with `request` naming yours:

       oc get vdiinstance alice-desk -o jsonpath='{.status.pairing}{"\n"}'

   A PIN not used within ten minutes fails, as Moonlight's request does.
   See Pairing.

6. Moonlight lists `Desktop`. Connect.

The desktop takes the resolution and refresh rate Moonlight asks for,
applied when the app launches, and returns to 1920x1080 at 60 Hz when
the session ends. A stream that resumes a running app keeps its size:
see The player's size for how the door's player follows a window.

## Starting and stopping

`spec.running: false` removes the pod and keeps the home.
Git declares it, or an admin, and the owner may not write it.
The owner starts and stops their desktop on top of it, with a VdiClaim
that names it:

    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiClaim
    metadata:
      name: alice-desk
    spec:
      desktopName: alice-desk
      user: alice
      running: false

- The desktop runs while both `running` say so. With no claim it runs
  as declared.
- `running: true` on the claim starts it again.
- Deleting the claim leaves the desktop as it was: a stopped one stays
  stopped, kept in `status.idleStopped`, a running one runs as
  declared. `oc delete vdiclaims --all` starts nothing.
- `spec.idleTimeout: 30m` stops it after half an hour without a
  session: `running: false` on the claim. With no claim the stop is
  kept in `status.idleStopped`, and a claim with `running: true` starts
  it again. So does `spec.running` set to false, as a pass sees it,
  then true: from git, two syncs, off then on. No other change to the
  spec starts it, an image bump across every desktop included, nor its
  owner's pairing request.
- `status.stopAt` says when the idle stop acts: `lastActive` plus the
  timeout, from the rule the stop runs. It counts time without a
  session, not without input: a session open and untouched holds it.
- `idleTimeout: 0s` never stops a desktop, even when its class sets a
  timeout.
- Nothing writes the desktop's `spec.running`: Argo CD's self-heal has
  nothing to put back.
- Only the owner's claim counts, their oldest. Any other is `Refused`
  and says why, as is a claim on a pool's desktop.
- A claim on a desktop that does not exist waits for it.
- A claim on a desktop `spec.running` powers off says so: an admin
  turns it on, see Upgrading.
- `releaseAfter` is a pool's: a declared desktop is never released.
- A pool's desktop takes `running` and `idleTimeout` from its claim
  and its pool, see Pools.

A desktop made by hand, with `oc apply` and no git, goes the same way.
What its owner loses:

- `oc patch` of `spec.running` on the desktop: a claim takes its place,
  one more object to write;
- the idle stop no longer flips `spec.running`, so `running: true` on
  the desktop wakes nothing. A claim does.

The operator binds the owner of a desktop no pool controls to
`deskube-vdiclaim-user-role`, the claim verbs pools give their users.
The claim policy asks that `spec.user` is the requester's own, and
that they may update the desktop, which its owner's Role grants. A
policy cannot read the desktop: the operator checks its owner.

## Classes

A VdiClass is a kind of desktop an admin offers, as a StorageClass is
a kind of volume. It is cluster scoped and holds `image`,
`imagePullPolicy`, `imagePullSecrets`, `resources`, `home`,
`idleTimeout`, `expose` (`type`, `webUI`, `browser`, `clipboard`), `stream`,
`nestedSandboxes` and `placement`.

    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiClass
    metadata:
      name: desktop
    spec:
      image: ghcr.io/epheo/deskube-desktop:main
      idleTimeout: 1h
      resources:
        requests: {cpu: "2", memory: 4Gi}
        limits: {memory: 4Gi}
    ---
    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiInstance
    metadata:
      name: bob-desk
    spec:
      className: desktop
      owner: bob

- An instance needs `image`, `className`, or both.
- A field the instance sets wins; else the class's; else the default.
- `expose`, `stream`, `home` and `placement` merge field by field.
- `resources` come whole from one side, not merged per resource: a
  limit from one under a request from the other is refused.
- `webUI: false` or `nestedSandboxes: false` on an instance turns off
  what its class turns on. A class's `browser: false` or
  `clipboard: false` holds whatever its desktops set.
- `imagePullSecrets` name Secrets in the desktop's namespace.

A class change reaches every desktop naming it.
One that changes the pod restarts them, a desktop in a session once
the session ends: see Changes and sessions.
`home` reaches only desktops whose home does not exist yet.

A desktop whose class does not exist waits: phase Provisioning, Ready
False, reason `ClassNotFound`. It starts when the class appears.

A class in use cannot go away: the finalizer
`vdi.desku.be/class-in-use` holds it while any desktop names it.
Deleting it leaves it Terminating until the last desktop naming it is
deleted or names another class.
A class gone anyway, from before this release or with the finalizer
removed by hand, leaves its desktops `ClassNotFound`: their pods keep
running and `running: false` still stops them, nothing else works.

An instance made before classes may carry `expose.type: NodePort` or
`home.size: 20Gi`, written by the CRD defaults then; they beat the
class's until removed.

`config/rbac` has viewer and editor ClusterRoles for classes.
Owners need none: `className` and `placement` are admin fields.

### Placement

`spec.placement`, on a class or on one instance, goes to the pod as is:
`nodeSelector`, `tolerations`, `affinity`, `priorityClassName`,
`runtimeClassName`.

- `runtimeClassName` picks a runtime: the way to a GPU runtime, or to
  a VM, see VM desktops. While that RuntimeClass does not exist, the
  desktop waits.
- Each field comes whole from one side: nodeSelector keys and
  tolerations are not merged.
- Unset, the pod has none of them: desktops without placement keep
  their pod.
- `priorityClassName` can preempt other pods, and `tolerations` can
  land desktops on tainted nodes. Owners cannot set either.

### Who may name a class

A class decides a desktop's isolation: nested sandboxes, the runtime,
the nodes.
A policy from `config/policy` asks, of whoever sets or changes
`className` on a pool or a desktop, `use` on that class, by name, in
the object's namespace:

    apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRole
    metadata:
      name: kata-classes
    rules:
    - apiGroups: [vdi.desku.be]
      resources: [vdiclasses]
      resourceNames: [desktop-kata]
      verbs: [use]

- A RoleBinding grants those classes in its namespace; a
  ClusterRoleBinding, everywhere.
- `deskube-vdiclass-user-role` grants every class. Bound in a
  namespace, it opens sandbox and GPU classes there too.
- A platform with tiers writes one such role per tier, and binds it
  where the tier is on.
- `use` lists nothing: `get` and `list` on classes show them.
- A pool's desktops take its class unasked: its author was asked.
- Asked when written, never again: a pool or a desktop keeps its class
  after its writer loses `use`, and a re-apply that keeps it passes.
- The policy answers dry runs too: a GitOps tool's dry run sees the
  refusal before its sync.

On a desktop itself, `nestedSandboxes: true` or any `placement` field
asks `create` on VdiClasses, cluster wide: what writing them into a
class takes. Name a class that sets them instead.

- Kept, set false, or removed, they ask nothing.
- `image`, `resources`, `home`, `expose`, `stream` and the timeouts
  stay free: the pod's SCC and the namespace's quota hold those.

## Pools

A VdiPool is a set of desktops of one class that people claim.
Git holds the pool, never its desktops.
A person asks for a desktop with a VdiClaim, and DeskuBe makes it.
A claim lives in the cluster only: deleting it gives the desktop
back, and the desktop and its home are deleted.

    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiPool
    metadata:
      name: design
    spec:
      className: desktop
      seats: 10
      warm: 1
      assignment: Personal
      subjects:
      - {kind: Group, name: designers}
      idleTimeout: 30m
      releaseAfter: 720h
    ---
    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiClaim
    metadata:
      name: alice
    spec:
      poolName: design
      user: alice

    $ oc get vdipools
    NAME     CLASS     SEATS   HELD   WARM   FREE   WAITING   IN SESSION
    design   desktop   10      3      1      6      0         2
    $ oc get vdiclaims
    NAME    POOL     USER    PHASE   DESKTOP        POSITION   RUNNING
    alice   design   alice   Bound   design-alice              true

The claim's `status.desktopName` names a VdiInstance.
Its user owns it as any owner does: they read its address and pair
Moonlight on it, see Owners.

- `seats` counts every desktop the pool holds, stopped and warm ones
  included. Held, warm and free add up to it, less the desktops being
  deleted.
- A desktop given back leaves `HELD` at once, and keeps its seat until
  its pod and its home are gone: only then is the seat `FREE`. The
  next person waits those seconds, and no pod runs beyond the seats.
- One person holds one desktop per pool. Their oldest claim wins; the
  others are `Refused` and say why.
- A full pool keeps claims `Waiting`, oldest first.
  `status.position` is the place in the queue.
- `warm` desktops run ahead of claims, within the seats. A claim takes
  one before a new one is made, and the pool makes the next.
  Nobody sits idle at a warm desktop: it is not stopped.
- `Personal`: the desktop stays with the person, home included, until
  they delete their claim. Made for a claim it is named
  `<pool>-<user>`; a warm one keeps the name it got.
- `Shared`: any free desktop. An idle one is given back: the claim,
  the desktop and its home are deleted.
- `spec.running` on the claim is the person's start and stop. A
  stopped desktop keeps its seat and its home. On the desktop the
  policy refuses it to its owner, and written there by an admin it
  does not hold: the claim says.
- A pool reads which desktops are its own, and who holds each, from
  their labels `vdi.desku.be/pool`, `vdi.desku.be/claim` and
  `vdi.desku.be/claim-uid` and their VdiPool owner reference. A policy
  from `config/policy` keeps those, on create and on update, and the
  spec of a pool's desktop, to whoever holds the verb `seat` on the
  pool: the manager alone, and no role `config/rbac` ships. Neither a
  desktop editor nor an admin of claims can hand a desktop to another
  claim, change its spec, or plant one, of any image, as a pool's warm
  desktop.
- `idleTimeout` goes to the desktops, over the class's. On a Personal
  pool the idle stop writes `running: false` on the claim: no field
  git declares is written.
- `releaseAfter`, Personal only: no session for that long deletes the
  claim, the desktop and its home. A desktop nobody used yet counts
  from when the claim got it, a stopped one from when it was stopped:
  the claim's `status.lastUsed`. Its `status.releaseAt` says when.
  The clock does not run while the claim wants the desktop running
  and it is not Ready: nobody loses a home for a desktop they could
  not use, and the seat stays held. It starts again when the desktop
  gets Ready, or when its person stops the claim.
- Seats lowered below what is held take nobody's desktop. Nothing new
  is bound until the pool is under its seats.
- `closed: true` gives no desktop to a claim that holds none: it
  waits, and says the pool is closed. Those that hold one keep it.
  A closed pool keeps no warm desktop.
  Its `FREE` seats still show, though it gives none.
- A pool that holds desktops cannot be deleted, see Removing a pool.
- While its class does not exist the pool makes no desktop: Ready
  False, reason `ClassNotFound`. So waits a claim whose pool does not
  exist.
- A pool's name starts its desktops' names: a DNS label that starts
  with a letter, 40 characters at most.
- A username a DNS label cannot spell ends in a hash:
  `alice@example.com` gets `design-alice-example-com-ff8d9819`.

### Removing a pool

A pool's desktops go with it, homes included.
So a policy from `config/policy` refuses to delete a pool while it
holds desktops, `HELD` above 0: an admin's delete and a prune by
Argo CD alike.
Warm desktops and waiting claims do not hold it.
To remove a pool, in order:

1. Close it: `closed: true`, in git or by hand. Nobody gets a desktop
   of it any more; whoever holds one keeps it.
2. Its people delete their claims, or an admin does:

       oc get vdiclaims -o jsonpath='{range .items[?(@.spec.poolName=="design")]}{.metadata.name}{"\n"}{end}' \
         | xargs -r oc delete vdiclaim

   Each claim takes its desktop and its home with it.
3. Wait for `HELD` to read 0: `oc get vdipool design`. The operator
   counts on its next pass.
4. Delete the pool, or remove it from git and let Argo CD prune it.
   Its warm desktops and its waiting claims go with it.

The admin needs delete on pools and on claims: the claim policy lets
whoever may delete a pool delete its claims.
Deleting the namespace takes everything in it, desktops included.
Without the policy, deleting a pool deletes its desktops and their
homes.

### Who may claim

There are two ways to entitle people to a pool.

`spec.subjects` names Users and Groups.
The operator binds them, in the namespace, to a Role with the verb
`use` on this pool, and to the ClusterRole
`deskube-vdiclaim-user-role`: create, read, update, patch and delete
on claims.
Whoever sets or changes the list has those RoleBindings made for
them. A policy from `config/policy` asks of them what RBAC asks of
whoever makes such a binding: that they may create a RoleBinding in
the namespace, and that they hold what the list grants, `use` on the
pool and every claim verb in the namespace.
That goes for the account a GitOps tool applies the pool with. The
rest of a pool takes no more than the right to edit pools.
An admin who sets subjects needs three things in the namespace:

- the pool editor role, `deskube-vdipool-editor-role`, which carries
  `use`;
- the claim user role, `deskube-vdiclaim-user-role`, or its verbs;
- create on rolebindings.

Whoever may edit pools may use them: with the claim verbs, they can
claim a desktop of their own from a pool they edit.

Or leave `spec.subjects` empty and grant the same yourself, as a
platform does for its own users: `use` on the pool by name, and a
RoleBinding to that ClusterRole.
The operator then makes no Role and no RoleBinding for the pool, and
removes those it made when the list is emptied.

RBAC cannot keep a person to their own claims, nor to the pools they
may use. Another policy from `config/policy` does:

- `spec.user` is the requester's own username;
- the requester holds `use` on the named pool;
- an update changes `spec.running` and nothing else of the spec, nor
  the finalizers;
- only its user deletes a claim.

Whoever holds the verb `assign` on the pool is held to none of them:
admins, a sign-in component that acts for people, and the manager,
which stops and releases desktops.
Whoever may delete the pool may change and delete its claims, not
make one: the namespace controller empties a namespace that way, and
the garbage collector takes its finalizer off a claim.
A claim on a declared desktop is held to the same, with the desktop
in place of the pool: update on the desktop instead of `use`, delete
on the desktop, and `assign` on every pool of the namespace, as the
claim editor role grants.
`config/rbac` has viewer and editor ClusterRoles for pools and claims;
the pool editor carries `use`, the claim editor `assign`.
The viewer roles of pools, claims and desktops are aggregated into
`view`, so into `edit` and `admin` too. A desktop holds no PIN and no
client address.
Every viewer of the namespace reads `status.pairing.clientName`: name
a client without your own name in it if that matters.
Not the pairing viewer: a pending request carries its
PIN, and whoever reads it may pair first.
No role that writes is: who runs desktops, and of which class, is a
grant made per namespace.

Without the policy a pool's users can claim in each other's name, and
change and delete each other's claims.
A pool's users, and the owners of declared desktops, can list each
other's claims in the namespace.
Removing a subject does not take their desktop back, see Known gaps.

## Changes and sessions

A change to the pod restarts the desktop: image, resources, placement,
stream, webUI or nestedSandboxes, from the instance, its class, or an
operator upgrade.
While a session runs, the change waits for it to end:

- the desktop keeps its pod;
- condition `UpdatePending` is True and names what waits, for example
  `waiting for the session to end: image`;
- the change goes in a second after the manager sees the session end,
  or when the desktop stops;
- `running: false` stops a desktop at once, session or not;
- a restart request goes in at once too, the waiting change with it:
  see Restarting a desktop.

Before a restart the operator asks Sunshine again, so a session
started since the last probe keeps its pod too.
When Sunshine does not answer, the change waits as well: no answer is
no proof nobody watches.
`UpdatePending` then says `waiting for Sunshine to say whether a
session runs`, and the operator asks again within seconds.
A desktop without a ready pod has no session: it takes the change at
once.
The Service, NetworkPolicy and owner Role follow at once; only the pod
waits.

## Restarting a desktop

Annotation `vdi.desku.be/restart` asks for a restart: any non-empty
value up to 64 bytes, a new one per request, such as the time.

    oc annotate --overwrite vdiinstance alice-desk vdi.desku.be/restart=2026-11-28T10:00:00Z

A client that means this desktop and no other sends a merge patch
carrying `metadata.uid` with the annotation. A desktop deleted and
made again under the name refuses it, 422: the uid is immutable.

    oc patch vdiinstance alice-desk --type=merge -p '{"metadata":{"uid":"<uid>","annotations":{"vdi.desku.be/restart":"2026-11-28T10:00:00Z"}}}'

- Whoever may patch the desktop may: its owner, through the owner
  Role, and admins. A pool's desktop asks for no `seat`.
- A value longer than 64 bytes does nothing, but a line in the
  manager's log: the value is copied into the Deployment, its
  ReplicaSets and the pod.
- It ends a session: the restart goes in at once, as `running: false`
  does, and takes any change waiting for the session with it.
- A stopped desktop stays stopped: a restart never starts one.
- `status.restart` is the last value the operator rolled out. Until it
  matches the annotation, the restart is still to come.
- The operator never removes the annotation. The same value again
  restarts nothing, and nor does removing it.
- A request made while the desktop's class is missing, or while a
  pass fails before the Deployment, waits: it goes in once a pass
  gets there, and ends whatever session runs then.
- During a restart the old pod's object lingers a second or two
  after it ended: two pods listed then are not two desktops.
- Deleting the pod by hand is no restart: see Known gaps.

## Deleting

A desktop, `VdiInstance`:

- Its home, a PersistentVolumeClaim, is owned by it: a delete takes
  the home with it.
- The data outlives it only if the PersistentVolume's `reclaimPolicy`
  is `Retain`.
- With orphan propagation, `--cascade=orphan`, the home stays. Only a
  desktop made again under that name, for the same owner, takes it
  back: see A desktop made again under its name.

A pool, `VdiPool`:

- A delete is refused while it holds desktops, `HELD` above 0: an
  admin's delete and an Argo CD prune alike.
- Drain it first: `spec.closed: true`, then give back or release its
  claims. Delete it once `HELD` reads 0: see Removing a pool.

A class, `VdiClass`:

- A delete is accepted. The class stays Terminating, by its finalizer,
  until no desktop names it: a pool's desktops count.
- A pool with no desktop does not hold it: once gone, the pool says
  `ClassNotFound`.

A namespace:

- Deleting it takes everything in it: desktops, homes, pools and
  claims. The pool policy lets a namespace being deleted through.

## Owners

`spec.owner` names a Kubernetes user.
The operator gives that user a Role in the namespace: get, update and
patch on their own desktop, by name, get on its admin Secret while
`spec.expose.webUI` is on, and create on VdiPairings, see Pairing.
No list and no watch: both ignore the name, and would show the owner
every desktop of the namespace.
They read their desktop by name, and find their desktops through
their claims, which they may list.
On a desktop no pool controls the operator also binds them to the
claim verbs, to claim it.

`spec.owner` is set once: from unset or empty to a user, then never
changed nor removed. The API refuses it to everyone, cluster admins
and the operator included. The home keeps what its owner left there:
another person gets a new desktop, under another name in git, with a
fresh home.
A desktop made again under the name of one deleted with orphans takes
both bindings from the former owner on its first pass, even a pass a
refused home or a missing class ends. Bindings a manager before 2026-11-08 left
unlabeled included: until its first full pass, a desktop reads both
names past the cache.

An owner reads no other desktop, and no pending PIN, their own
included.
Whoever may read VdiPairings in the namespace, an admin or a holder
of `deskube-vdipairing-viewer-role`, reads every pending PIN, and can
pair a client of their own with it before the owner's Moonlight does.
A desktop carries no PIN: whoever reads it, in Argo CD's UI too, reads
none.

### Where User subjects are refused

A platform may refuse RoleBindings to User subjects, and give people
rights through groups alone. There a desktop with an owner stays
Provisioning, until the manager runs with `--owner-bindings=false`:

- It makes no `<desktop>-owner` Role or RoleBinding, and no
  `<desktop>-owner-claim`.
- It deletes those it made before. It only ever deletes them: a
  platform that refuses to create or change one does not stop it.
- A sandbox desktop's SCC binding stays: its subject is a
  ServiceAccount.

The platform binds its people's group instead, in each namespace where
they have desktops, to `deskube-vdiinstance-user-role`:

    oc -n design create rolebinding deskube-people \
      --clusterrole=deskube-vdiinstance-user-role --group=design-people

- It grants get, update and patch on desktops, create on VdiPairings,
  and the claim verbs, on the whole namespace.
- `spec.owner` alone says whose a desktop is: no RBAC rule does. The
  policies of `config/policy`, the operator and the door each read it:
  a member who is not the owner does not open, pair, restart, start or
  stop it, nor read its clipboard. Their claim on it is `Refused`,
  their pairing request Failed.
- Without `config/policy` a member restarts, stops and changes every
  desktop of the namespace. They also ask to pair in its owner's name,
  and take the desktop over: see [Pairing](#pairing).
- A member can get any desktop they can name: its owner, its address,
  its status, the name given to its paired client. They cannot list
  desktops. They can list the namespace's claims, and with them who
  claims which desktop.
- People who may not learn that of each other need namespaces of their
  own.
- Nobody gets the admin Secret, with `spec.expose.webUI` on either: an
  RBAC rule cannot follow an owner. An admin hands the password over.
- It is aggregated into no role.
- A pool's `spec.subjects` name Groups there. Its people need the role
  too: a pool grants no get on its desktops.
- Whoever sets `spec.owner` is asked the same as before: a policy
  cannot read the flag.

### An owner gets no clients they did not pair

Sunshine keeps the clients it paired in the home. Unremoved, they
stream and control the owner's sessions.

A first owner, on a desktop no owner had, a warm one say, may find
clients an admin paired, with `spec.admin` or through the web UI.
Sunshine's client list comes first:

- None: `status.clientsOf` takes the owner's mark at once, and the desktop
  never closes. A warm desktop's bind stays instant.
- Any: `status.clientsOf` takes `before-owner`, the desktop closes, and
  they go as below.
- Sunshine away: closed until it runs and the list is read.

A new desktop, whose Sunshine never ran, takes its owner as is.
A pool never moves a desktop from one person to another: it gives the
desktop back, home included.

`status.clientsOf` marks whose clients Sunshine holds: a hash keyed in
the admin Secret, not the name, as the owner, every viewer of the
namespace and Argo CD viewers read it. No condition or message names
anyone. While it marks another than `spec.owner`:

- from the pass that sees it, even one a missing class ends, the
  NetworkPolicy admits no one: no client reaches Sunshine, and the
  manager goes through the relay;
- once Sunshine answers, the operator closes the app, which ends every
  stream, unpairs every client, and lists them to check none is left;
- still closed, it changes Sunshine's admin password, which whoever
  paired them may have read with the web UI on;
- then it restarts the pod, session or not, once per unpair: programs
  started through those clients run on as the desktop user until it
  goes. The new pod copies the app list again, writes Sunshine's
  config, and mounts the new password;
- once that pod is Ready, its Sunshine takes the new password, and it
  lists no client, `status.clientsOf` takes the owner's mark, and the
  desktop reopens;
- meanwhile Ready is False, and the condition UnpairPending says why;
- the owner's VdiPairing waits, saying every paired client is being
  removed;
- the owner reads the admin Secret, web UI on, only once it reopens;
- a failure retries, the desktop closed;
- a stopped desktop stays closed until it runs and the unpair is done.

The new password goes to the admin Secret first, under `pending`,
then to Sunshine, then becomes `password`, the old one dropped in the
same write. A crash in between leaves both in the Secret; a pass that
finds Sunshine refusing `password` tries `pending`, and the Secret
takes it.

Deleting the admin Secret unpairs the owner's clients: the operator
makes a new one, with a new password and key, so the mark changes.
Sunshine refuses the new password; the operator restarts the pod once,
on it, and the unpair runs as above, its own restart included: two in
all. The owner then pairs again.

The admin password is mounted as one file, by subPath: the kubelet
never refreshes it, so a changed password reaches no running program.

### A desktop made again under its name

A desktop deleted with orphans leaves its home to the next desktop of
its name: Sunshine's state, and the former owner's files, autostart
entries and user units, which would run in the next owner's session.
The home carries the owner's mark: whoever may read the namespace's
volumes reads it.

- Made again for the same owner, the desktop takes the home back: no
  unpair, no restart.
- For anyone else, for no owner, with no mark, or once the admin
  Secret, and the mark's key with it, is gone: refused. The desktop stays closed,
  admitting nothing, a former pod still on the home included. It
  makes no Deployment, and leaves the home and the admin Secret as
  they are. PodReady, reason HomeRefused, and Phase Failed say what
  to do: delete the home, and the former desktop's Deployment if it
  still mounts it, for a fresh home; or make the desktop again for its
  owner.
- If the closed policy cannot be written, the former desktop's
  Deployment is scaled to zero, and the message says so; if that fails
  too, it says the former desktop may still take clients, and retries.
  Removing the policy instead would open the pod to everything.
- Measured on OpenShift with OVN-Kubernetes: the former owner's paired
  laptop got nothing from the former pod, by pod address or node port.
  Other network plugins may treat node port traffic otherwise.

Unmarked is no one's known: a home from before marks, from a desktop
with no owner, or one whose mark was removed. To keep its files, an
admin copies them out, then deletes it.

The admin Secret a former desktop left keeps its password and key only
with a home its owner's mark names. With a fresh home it gets new ones.

Whoever may read the admin Secret and patch volumes in a namespace can
write any owner's mark on a home, and could already plant a client in
it: give no tenant `edit` in a namespace that holds others' desktops.

Kubernetes' `edit` and `admin` roles grant create on pods,
`pods/exec`, `pods/portforward` and get on Secrets, the admin Secret
included: whoever holds them in a namespace holds its desktops
already, their sessions and homes. The web bridge adds nothing to
that. A provider decides who holds those roles.

### Who may name an owner

Whoever sets `spec.owner` has the operator make those RoleBindings
for them.
A policy from `config/policy` asks of them what RBAC asks of whoever
makes such a binding: that they may create a RoleBinding in the
namespace, and that they hold what the bindings grant.

- get, update and patch on the desktop;
- get on its admin Secret, `<desktop>-sunshine-admin`, web UI on or
  not: a class can turn it on later;
- create on VdiPairings in the namespace;
- on a desktop no pool controls, every verb of the claim user role on
  the namespace's claims.

Every other field of a desktop whose owner stays is free.
That goes for the account a GitOps tool applies desktops with. An
admin who declares desktops with owners needs, in the namespace:

- the desktop editor role, `deskube-vdiinstance-editor-role`;
- get on Secrets, as the stock `edit` and `admin` roles grant;
- create on rolebindings;
- create on vdipairings, as `deskube-vdipairing-editor-role` grants.
  With it the account can make a request in its own name only: on a
  desktop with an owner, each fails;
- the claim user role, `deskube-vdiclaim-user-role`, or its verbs.

The manager names the owner of every pool's desktop. It holds bind on
the claim user role, not its verbs: the policy asks none there, as it
binds none there.
It holds create on VdiPairings only to grant it: RBAC lets it write
into the owner Role only what it holds.

### What an owner may change

RBAC cannot tell one field from another.
A ValidatingAdmissionPolicy from `config/policy`, installed by
`make deploy`, narrows the writes.
Whoever may not create desktops in the namespace may change no spec
field, and writes no desktop but one whose `spec.owner` is their own
username: update on a desktop is no proof of owning it.
The owner pairs with a VdiPairing, see Pairing, and starts and stops
the desktop on a claim: `spec.running` is declared, see Starting and
stopping.
Annotations stay free, a restart request among them.
The spec, the labels, the owner references and the finalizers stay
with admins: whoever may create desktops there, the manager included.
A pool reads from the labels and owner references which desktops are
its own and who holds each.
Whoever may delete a desktop may change its finalizers and owner
references: the garbage collector does, and can create none.
The policy needs Kubernetes 1.30 or later, OpenShift 4.17 or later.

### The account a GitOps tool applies with

It must not hold `*` on vdipools.
`*` includes `seat`, the verb only the manager may hold: with it,
whoever writes the repository could relabel a pool's desktop to
another claim, change its image, or plant one of any image as a
pool's warm desktop, all through a sync.
Nor `*` on vdipairings: it reads every pending PIN, and whoever reads
one may pair first.
Argo CD's application controller holds `*` on everything by default.
Bind it to roles scoped to what it applies, the shipped editor roles
among them, or have it sync as such an account: Argo CD's sync
impersonation, `application.sync.impersonation.enabled` in
`argocd-cm` and `destinationServiceAccounts` on the AppProject.
A cluster admin holds `*` too, and may do all of that by hand.
It needs `use` on each class its pools and desktops name, in their
namespace: see Who may name a class.

## Pairing

A VdiPairing hands the PIN Moonlight shows to the operator, which
approves the waiting client through Sunshine's admin API.

    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiPairing
    metadata:
      generateName: alice-desk-
    spec:
      desktopName: alice-desk
      user: alice            # your own username
      pin: "4693"
      clientName: laptop     # moonlight when empty

- Its requester creates it, in their own name only. A policy from
  `config/policy` refuses any other `spec.user`, an admin's included:
  a client paired with another person's desktop takes it over, and
  help desk access takes that person's consent.
- The policy is not optional. Without it any owner of the namespace
  can ask in another owner's name, and pair with their desktop.
- The owner Role grants create on VdiPairings, and nothing else on
  them: no get, no list, no watch, their own included. A pending one
  carries its PIN.
- Create takes no name in RBAC: any owner of the namespace may name
  any desktop. The operator serves a request only when its
  `spec.user` is the desktop's `spec.owner`, or an admin's on a
  desktop with no owner, see below. Any other is Failed and deleted,
  and Sunshine is not asked.
- `oc create -f`, never `oc apply`: apply reads the request first.
  `generateName` gives each request a name of its own.
- One request per desktop at a time: a newer one supersedes an older
  one, which is Failed and deleted.
- Each pass settles the requests first, even one that ends early, at a
  missing class say: another person's and superseded ones go, and the
  owner's ten minutes after it was made.
- The spec is immutable. Another PIN takes another request.
- Paired or Failed, the operator deletes the request, at once: its PIN
  stays no longer than it serves. A request not used within ten
  minutes fails, as Moonlight's own does.
- The outcome stays on the desktop's `status.pairing`: the request's
  name, the client name, Pending, Paired or Failed, why, and when it
  was requested. Never the PIN.
- Nor the client's address, nor the name the client gives itself:
  Argo CD shows a declared desktop to whoever may view its
  Application, past RBAC, and an address says where a person is. The
  manager logs them, one line naming the desktop.
- Nor an error's text, which may hold the pod IP or the manager's
  user: the desktop says what failed, the request says why.
- The owner reads it by name. They may not watch, so neither
  `oc get -w` nor `oc wait`: read it again until `phase` is final and
  `request` names theirs.
- A request is live only, never in git: one in git puts its PIN
  there.
- Argo CD's orphaned resources view, `orphanedResources` on an
  AppProject, could list VdiPairings to whoever may view an
  Application of their namespace. Not verified. Never enable it on
  namespaces with desktops, or exclude the kind with
  `resource.exclusions` in `argocd-cm`.
- `config/rbac` has viewer and editor roles for admins, aggregated
  nowhere. Whoever holds them reads every pending PIN of the
  namespace.

### A desktop with no owner

A staff test or a bench desktop has no owner. An admin pairs it with
`spec.admin`, in their own name:

    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiPairing
    metadata:
      generateName: bench-
    spec:
      desktopName: bench
      user: root             # your own username
      admin: true
      pin: "4693"

- The policy asks of the requester, or their groups, create on
  VdiInstances in the namespace and update on that desktop.
- Update on it alone is no admin's: a desktop deleted with orphans
  leaves its owner Role, which matches one made again under its name
  until the operator's first pass revokes it.
- On a desktop with an owner it is Failed and deleted, Sunshine not
  asked, as another person's: a client paired there takes the desktop
  over.
- Without `spec.admin`, a request for a desktop with no owner is
  Failed.
- The clients it pairs are no one's. The desktop's first owner finds
  them unpaired, see An owner gets no clients they did not pair.
- A desktop a person will use names that person as owner, from the
  start, even one an admin makes for them.

## Browser play

Each desktop runs the web bridge beside it: moonlight-web-stream, a
Moonlight client that hands the stream to a browser.
A door, DeskuBe's portal, carries it to people over HTTPS: see The
door.

- On unless `expose.browser: false`, on a class or on one desktop.
  A class's false holds whatever its desktops set: a platform admin who
  turns browser play off is not overridden from a tenant's repository.
  Changing it restarts the desktop.
- The bridge reaches Sunshine on localhost: no Sunshine port changes.
  The video rides its WebSocket, no UDP.
- Its own container in the pod: no capability, no privilege
  escalation, a read-only root, no home and no admin password. The
  runtime's seccomp filter, on a sandbox desktop too.
- Its state, the private key of its pairing among it, is an emptyDir:
  a new pod pairs again, in seconds.
- Service `<desktop>-bridge`, ClusterIP, port 8090, paths under
  `/play`. `status.bridge` names it, empty while the bridge is off. A
  desktop name too long for it is cut, and ends in a hash. It selects
  no pod, see Endpoints.
- The bridge believes the user its header `X-Deskube-User` names, from
  any caller. Only the doors' pods reach it, see Doors. The desktop's
  own programs reach it on localhost, as they reach Sunshine.
- `--bridge-image` names its image, pinned by digest. The default is
  `ghcr.io/epheo/deskube-bridge` as deskube-images builds it: its
  config keeps `ice_servers` empty and `first_login_create_admin` off,
  and another image must too. A new image restarts every desktop, each
  once its session ends.

Per desktop: 50m CPU and 32Mi requested, 500m CPU and 128Mi of memory
at most, an emptyDir of 16Mi at most, one ClusterIP and its
EndpointSlice.
Measured on OpenShift, 1920x1080 at 60 fps of scrolling noise,
software encoded:

| Bitrate asked | Sunshine's target | CPU, mean | CPU, highest 10 s | Memory, most |
|---|---|---|---|---|
| 10 Mbit/s, the page's default | 7 Mbit/s | 29m | 55m | 4.8 MiB |
| 30 Mbit/s | 23 Mbit/s | 38m | 79m | 5.3 MiB |
| 100 Mbit/s | 79 Mbit/s | 62m | 119m | 5.5 MiB |

At 100 Mbit/s, read every 100 ms, the period a CPU limit throttles
in: 66m at the median, 86m at the 99th percentile, 104m at worst.
The limit is five times that: a GPU encoder sends more bytes than
this one did, and a throttled stream stutters.
The image is 38 MB, pulled once per node.

### Doors

A VdiDoor says where a door runs and whose desktops it serves.
It is cluster scoped, and a platform admin's:

    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiDoor
    metadata:
      name: door
    spec:
      namespace: deskube-door
      namespaces:
      - design
      namespaceSelector:
        matchLabels:
          vdi.desku.be/door: door

- It serves the namespaces it names and those its selector matches,
  either or both. `status.namespaces` says which it serves now.
- It names six namespaces at most: see Rights for why. More are
  selected.
- `podAnnotations` go on its pods: `k8s.v1.cni.cncf.io/networks`, say,
  attaches them to a network. A change rolls the door out, signing
  everyone out. Annotations others put on the pods, as
  `kubectl rollout restart`'s, stay.
- Pods of `deskube-door` labeled `vdi.desku.be/door: door` reach port
  8090 of every desktop it serves, and 8091 while its clipboard is on,
  and nothing more.
- By the door's name, not a label all doors share: another door in
  that namespace may serve other namespaces.
- No door reaches a closed desktop: a refused home, an unpair, a
  desktop with no window yet.
- A door changed, or a namespace labeled or unlabeled, reaches the
  policies of the desktops it serves, and of those it served, in
  seconds.
- Whoever may create pods in the door's namespace can label one so:
  keep that namespace to platform admins.
- A door serves no namespace it runs in: whoever creates pods there
  could label one as the door. A selector that matches it skips it.
- A selector must name a label the namespaces carry: a `matchLabels`
  entry, or an `In` or `Exists` expression. Empty, or `NotIn` and
  `DoesNotExist` alone, it would select nearly every namespace,
  kube-system included, and is refused. `In` and `NotIn` take values,
  `Exists` and `DoesNotExist` none.
- A selector that still does not parse, a label value with a space
  say, changes nothing served: NamespacesServed False,
  `SelectorInvalid`, until it is fixed.

The label is the authorization:

- Labeling a namespace serves it, with no change to the VdiDoor: the
  door author's policy never sees it.
- Namespaces are cluster scoped: only who may update a Namespace can
  label one. Cluster and platform admins, not OpenShift project
  admins.
- A tenant who opts in their own namespace exposes nothing of anyone
  else: the door shows and does, for each person, only what the
  apiserver lets them.
- `config/rbac` has viewer and editor ClusterRoles, aggregated
  nowhere.
- The operator runs the door's pods: see The door.

### The bridge's pairing

The bridge pairs as any client: a VdiPairing in the owner's name hands
its PIN over, see Pairing.

- The operator tells it by its address: the bridge reaches Sunshine
  from inside the pod, on loopback, and no Moonlight does. Not by its
  name: a person may name a client anything.
- Sunshine knows the bridge's client as `deskube-bridge-` and the
  first 8 characters of its pod's uid, whatever the request's
  `clientName`. The operator finds it by that name, records its uuid
  in `status.bridgeClient`, and unpairs the bridge client recorded
  before: pod restarts do not pile up certificates.
- Until both are done, condition BridgeClient is False and says why,
  the former client stays recorded and paired, and each pass tries
  again.
- `status.pairing` reads as for any client. No address reaches the
  desktop.
- A Moonlight through `oc port-forward` also comes from loopback: it
  passes for the bridge, and the next bridge pairing unpairs it.

### Copy and paste

The door's player moves text between a person's clipboard and their
desktop's, on a click.
Moonlight carries no clipboard: the text goes beside the stream.

- Paste into desktop: the page reads the browser's clipboard, as the
  browser allows, and puts it on the desktop's. Ctrl+V in the desktop
  pastes it.
- Copy from desktop: the desktop's clipboard comes back to the
  browser's.
- Text only, UTF-8, 1 MiB at most each way. Nothing moves unasked: no
  sync.
- On unless `expose.clipboard: false`, on a class or on one desktop,
  and only with `expose.browser`. A class's false holds whatever its
  desktops set.
- Providers with data-loss rules turn it off per class:
  `expose.clipboard: false`.
- The operator sets `DESKUBE_CLIPBOARD` in the desktop container, `on`
  or `off`, never unset. Off, the clipboard agent does not start, not
  merely out of reach. Changing it restarts the desktop, once its
  session ends.
- The agent runs in the desktop container, started by desk-session
  beside Sunshine, on port 8091. It asks nobody who calls: only the
  doors' pods reach it, as the bridge.
- Port `clipboard`, 8091 TCP, on the Service `status.bridge` names and
  on its EndpointSlice: no Service of its own.
- `status.clipboard` is true once that port is there and the desktop's
  pod runs the agent. The player offers the buttons then only.
- The buttons sit on the door's own page, around the player: its
  sandboxed frame gets no clipboard. The page hands the frame nothing,
  no message, nothing in its address.
- Each click asks as the person, at the time of the click: the desktop
  is theirs by `spec.owner`, and a SelfSubjectAccessReview says they
  may get it by name. Never the word of an earlier Open, nor a cached
  right: each click asks the apiserver anew.
- The door dials the endpoint the manager wrote, port `clipboard`,
  8091 TCP, as it does the bridge's: never the Service's DNS name.
- The text is never logged.

### The player's size

The desktop takes the size of the door's player, in device pixels.

- At the stream's start, then a second after the player last changed
  size: a window resized or zoomed, Full screen in or out. "Resizing to
  2560x1440." while it happens.
- 3840x2160 at most, the ratio kept, 320x200 at least.
- Each size is a reconnect of a few seconds. Its windows stay.
- Sunshine sets a desktop's size when it launches the app, not when a
  stream resumes it: the door closes the app first, through the
  bridge, as the owner. The app's programs run detached and stay.
- That ends every other stream of the desktop: another tab's, a native
  Moonlight's.
- Full screen is the door's button. The bridge's own does nothing: its
  frame may not go full screen, and a reload would end it.
- The frame gets the size alone, in its address.

## The door

The door is the portal for people: `cmd/door`, image
`ghcr.io/epheo/deskube-door`.
A person signs in, claims a desktop from a pool, starts, stops,
restarts and gives it back, and opens it in the browser.
Nothing to install, no address to type, no PIN.

A VdiDoor runs one, see Doors:

    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiDoor
    metadata:
      name: door
    spec:
      namespace: deskube-door
      namespaces: [design]
      publicURL: https://desks.example.com
      oauth:
        clientID: deskube-door

In `spec.namespace` the operator makes, each named after the door:

- a Deployment of one pod, labeled `vdi.desku.be/door: <door>`, which
  the desktops' policies admit to their bridges. Recreate: sessions and
  links live in the pod's memory, and two pods would each hold half;
- a ClusterIP Service, port 8080 named `door`, in `status.service`. Exposing
  it at `publicURL`, by Route, HTTPRoute or Ingress, with TLS, is the
  admin's;
- a ServiceAccount, bound to `deskube-door-reader-role` in each
  namespace served, by `deskube-door-<door>`, and to nothing cluster
  wide. See Rights;
- a Secret `<door>-session`, a random key for the cookie, CSRF tokens
  and links, kept: a new one signs everyone out;
- a Secret `<door>-served`, the namespaces it serves, one a line, as
  `status.namespaces` says them, and a Role and RoleBinding
  `deskube-door-<door>.served` that let its account get and watch that
  Secret alone;
- with `oidc.sharedClientSecret`, a Secret `<door>-oidc-client`, the
  copy: see One client secret for several doors.

The door reads its served Secret as it changes:

- A namespace named, or labeled to match the selector, is served
  without a roll out: nobody is signed out.
- The manager binds the door's account there first, then writes it to
  the Secret and the status: the door never reads where it may not yet.
- A namespace dropped, or unlabeled, leaves the Secret and the status
  first: the door stops reading it and ends its links at once. 5
  seconds later the manager takes the binding away. The desktops'
  policies follow the status.
- The Secret deleted, or the door, nothing is served. The manager
  writes the Secret back, and puts back one changed by hand.
- A named namespace that does not exist, or is being deleted, is not
  served: NamespacesServed False, `NotFound`, until it is.

- `--door-image` names the image, pinned by digest. A release's
  `install.yaml` sets it to the door built from its tag; unset, the
  code's pin, a door of main. CI publishes `ghcr.io/epheo/deskube-door`
  for each commit on main and prints its digest. Set empty, no door
  runs, and each says so: Ready False, `NoImage`.
- An object of a door's name it did not make is left alone: Ready
  False, `NameTaken`.
- A served namespace whose admin holds the binding's name is left
  unbound, and out of the status: NamespacesServed False, `NameTaken`.
  The door reads the others, and that one once the name is free, with
  no roll out.
- A namespace no longer served loses the door's binding; a door moved
  leaves nothing behind.
- Ready once its pod is. Per door: 50m CPU and 64Mi requested, 512Mi
  of memory at most, no CPU limit: it relays every stream, and a
  throttled stream stutters.

By hand, for development, with fixed namespaces in place of
`--served-from=<namespace>/<door>-served`:

    go run ./cmd/door --namespaces=team-a,team-b --public-url=https://desks.example.com

- Plain HTTP on `--listen`, `:8080`, behind TLS, or HTTPS with
  `--tls-cert-file` and `--tls-key-file`. HTTP/1.1 only.
- `--secret-file` keys its cookie, CSRF tokens and links: 32 bytes or
  more. Random when unset.
- `make build-door`, `make docker-build-door DOOR_IMG=<image>`.

### Set up a door on OpenShift

Once per cluster, by a cluster admin, outside git:
`config/samples/door-openshift/`. Its one input is the door's host.
It makes the namespace `deskube-door`, an OAuthClient
`deskube-door`, the VdiDoor `door`, and a Route at the host.

1. The host, under the cluster's apps domain:

       DOOR_HOST=desks.$(oc get ingresses.config/cluster -o jsonpath='{.spec.domain}')

2. The namespace:

       oc apply -f config/samples/door-openshift/namespace.yaml

3. The ingress CA: the OAuth server's route is served with the default
   ingress certificate, self-signed unless an admin replaced it, and
   the door must trust it:

       oc -n openshift-config-managed get configmap default-ingress-cert \
         -o jsonpath='{.data.ca-bundle\.crt}' > ca-bundle.crt
       oc -n deskube-door create configmap ingress-ca --from-file=ca-bundle.crt
       rm ca-bundle.crt

4. The OAuthClient, the VdiDoor and the Route, at the host:

       sed "s/desks.apps.example.com/$DOOR_HOST/g" config/samples/door-openshift/door.yaml \
         | oc apply -f -

5. Serve a namespace's desktops by labeling it:

       oc label namespace design vdi.desku.be/desktops=enabled

   The label names no door: a platform that turns desktops on per
   namespace sets it without reading VdiDoors. With several doors, give
   each its own label in its namespaceSelector.

6. Check: `oc get vdidoor door` reads Ready True and lists `design`
   under Serves. People sign in at `https://$DOOR_HOST`.

- The OAuthClient has no secret: a public client, see Signing in.
- A secret, if you want one, kept out of git:

      SECRET=$(openssl rand -hex 32)
      oc patch oauthclient deskube-door --type merge -p "{\"secret\":\"$SECRET\"}"
      oc -n deskube-door create secret generic deskube-door-oauth --from-literal=secret="$SECRET"
      oc patch vdidoor door --type merge \
        -p '{"spec":{"oauth":{"clientSecret":{"name":"deskube-door-oauth","key":"secret"}}}}'
      unset SECRET

- The Route ends TLS at the router, with its default certificate, and
  redirects plain HTTP. A certificate of your own goes in its `tls`.
- `grantMethod: auto`: a person's first sign-in grants the door
  `user:full`; `prompt` asks each person once.
- Removing a label stops serving that namespace at once, see Doors.

### Signing in

Any of three ways, each on by its fields of the VdiDoor, or by the
door's flags:

- OpenShift, `oauth`: an OAuthClient whose redirect URI is
  `<publicURL>/auth/callback`, and its name as `clientID`. The door
  finds the OAuth server in the apiserver's
  `/.well-known/oauth-authorization-server`. `ca`, a key of a ConfigMap
  there, trusts the oauth route's signer. Scopes `user:full`.
- OIDC, `oidc`: an issuer the apiserver trusts, with the door's client
  as audience, `issuer` and `clientID`; `clientSecret`, or
  `sharedClientSecret`, unless the client is public. The ID token is the bearer. With a refresh token,
  `offline_access`, the door renews it, server side.
- A pasted token, `oc whoami -t`, for admins and tests. On while no
  flow is set; with one, off unless `pasteToken: true`. Its sign-ins
  have a budget of their own, 2 a second: a pasted token is the
  cheapest thing to spray.

A flow needs `publicURL`: it comes back there.

On OpenShift the door's OAuthClient needs no secret:

    apiVersion: oauth.openshift.io/v1
    kind: OAuthClient
    metadata:
      name: deskube-door
    redirectURIs: [https://desks.example.com/auth/callback]
    grantMethod: auto

- A public client: PKCE binds each code to the browser that asked for
  it.
- The door presents the empty secret in a Basic header, as `oc login
  --web` does: OpenShift's OAuth server answers a token request with no
  client authentication 400 `invalid_request`.
- A secret works too: the OAuthClient's `secret`, and `clientSecret`, a
  key of a Secret in the door's namespace.
- `grantMethod: prompt` asks each person to grant the door `user:full`
  first.

The cluster says who a token is: the token itself asks, by a
SelfSubjectReview, which every signed-in user may make, and one the
cluster refuses answers 401. The door reads no name out of a token.
Every call made for the person presents it.

- The session is a cookie: `__Host-`, httpOnly, Secure,
  SameSite=Strict. It seals the session's id and a nonce of the
  sign-in, never the token: an ID token heavy with groups would pass a
  cookie's 4096 bytes, and a cookie taken would be a live bearer.
- It lasts `--session-max-age`, 12h, or as long as its token when the
  door can tell and nothing renews it.
- 15 minutes before it ends, the pages ask to sign in again. The player
  opens the sign-in in a popup: the stream goes on.
- Sign out ends it at once, its links and streams with it.
- A door restarted signs everyone out, and says so: a signed-out
  cookie never works again.
- Sign out asks the issuer to revoke the session's token where its
  discovery names a revocation endpoint, RFC 7009: the refresh token,
  else the access token. OpenShift's OAuth server names none: its
  access token lives until it expires, or `oc delete
  useroauthaccesstoken`. A pasted token is its owner's to revoke.
- An OIDC renewal keeps the refresh token the issuer rotated to as soon
  as it answers, even when the review after it fails: the old one is
  spent. Renewals have their own budget of reviews.

### One client secret for several doors

A platform with a door per project, all one client of the issuer,
keeps the client secret once, in the manager's namespace:

    apiVersion: v1
    kind: Secret
    metadata:
      name: doors
      namespace: deskube-system
      labels:
        vdi.desku.be/shared-client: enabled
      annotations:
        vdi.desku.be/oidc-issuer: https://id.example.com/realms/people
        vdi.desku.be/oidc-client-id: desks
        vdi.desku.be/door-namespaces: example.com/runs=door
    stringData:
      secret: <the client secret>

Each door names it, in place of `clientSecret`:

    oidc:
      issuer: https://id.example.com/realms/people
      clientID: desks
      sharedClientSecret: {name: doors, key: secret}

- The manager copies that one key into the door's namespace, Secret
  `<door>-oidc-client`, which the door owns.
- The label offers the Secret. The three annotations say what for, and
  a missing one refuses every door:
  - `oidc-issuer` and `oidc-client-id` equal the door's, to the letter:
    a door posts the secret to the issuer its spec names;
  - `door-namespaces` is a label selector on the namespace the door
    runs in, `kubernetes.io/metadata.name=deskube-door` for one by
    name. It names a label the namespace carries, with `=`, `in` or the
    key alone: with `!=`, `notin` or `!key` alone it refuses every door.
- Whoever may read Secrets, or run pods, in a door's namespace reads
  the copy. Select namespaces of the platform's own.
- Refused, the door is Ready False, `ClientSecretNotShared`, and the
  copy goes. The condition does not say whether such a Secret exists:
  the manager's log says what is missing.
- A door already running keeps the secret it read until its pod goes,
  and its former settings with it. To withdraw a secret, revoke it at
  the issuer.
- A new value rolls each door out, signing its people out. A change to
  anything else of the Secret rolls out nothing.
- The copy goes with the door, and once the door names another way.
- Naming both `clientSecret` and `sharedClientSecret` is refused.
- Whoever writes the door needs get on the shared Secret, see Rights.

### What a person sees and does

- Their claims, by `spec.user`, and their desktops, by `spec.owner`.
  Each only once the apiserver, asked as them, says they may get it
  by name. A revoked binding hides it within 15 seconds,
  `--rights-ttl`.
- A pool's desktop shows through the claim that holds it: dropped from
  the pool's subjects, a person sees neither.
- Pools where they hold `use`, as offers. Open is offered only where
  they may also create claims: it never leads to a refusal.
  Of a pool they see its name, Personal or Shared, closed, and whether
  it is ready: `use` is no `get`.
- Its free seats, "3 seats free", only where they may also get the
  pool, asked as them: a count is the pool's status. Free and warm
  seats, as a claim takes them.
- Each desktop, claim and offer is a tile: two letters of its name,
  its state, what happens next and when, one Open, and a menu.
- States are DeskuBe's phases. "Not read yet" before any, "Class
  missing" when the class does not exist, "Runtime missing" when its
  RuntimeClass does not exist, "restart requested" beside
  the phase until it rolls out. "Nth in line" for a claim that waits
  for a seat, "Cannot start" for a Failed desktop or a refused claim.
- Times on a tile, each from the object the tile shows, which they may
  get, read as the door reads it:
  - "In session since" from the desktop's `status.sessionSince`, "No
    session since" from its `status.lastActive`;
  - the idle stop from the desktop's `status.stopAt`: the tile turns to
    the warning color 5 minutes before. On a Shared pool it gives the
    desktop back, its files deleted, and says so;
  - the pool's release from the claim's `status.releaseAt`.
- The page says times in the browser's own zone; without its script,
  in UTC.
- Find a desktop filters the tiles by name and pool, in the page.
- Every write goes with the person's token: RBAC and `config/policy`
  decide. The door's own account may write nothing.

One Open per tile:

- On an offer it makes their claim at once, with no question, starts
  its desktop and plays it. Give back undoes it.
- On a stopped desktop it writes `running: true` on their claim, then
  plays. On a declared desktop with no claim of theirs, the door makes
  one.
- On a Ready desktop it plays.
- Anything not Ready yet goes to its start, see Starting.
- A full pool puts them in line: the tile says their place, from the
  claim's `status.position`. Leave the line deletes that claim, theirs,
  by name and uid, only while it holds no desktop: one seated since the
  page was read stays, and its delete is refused as changed.

The tile's menu:

- Open in its own window: a pop-up window per desktop, named after it.
  A second Open reuses it.
- Restart writes `vdi.desku.be/restart`, with the desktop's uid, on a
  starting or ready desktop: see Restarting a desktop. The page says
  what it ends first.
- Stop writes `running: false` on their claim.
- Give back deletes their claim, on a pool only: the desktop and its
  home go, and the page says so first. A claim on a declared desktop
  frees nothing: it is not offered. In line, Leave the line is it.

### Starting

    https://desks.example.com/desktops/starting?ns=<namespace>&claim=<claim>

A start, step by step, as status says it, read again every 2 seconds:

- A seat for them, on a pool: the claim, waiting or bound.
- Starting the desktop: its phase, until PodReady is True.
- Ready to stream: until its phase is Ready.
- Connecting this browser: the player's pairing.

Each step says how long it took, or has taken so far, from the times
the claim's and the desktop's status give: the claim's creation and
`status.lastUsed`, the PodReady and Ready conditions'
`lastTransitionTime`. A step no status dates shows no time. No
progress bar, no estimate: Kubernetes reports neither. The door reads
no Event as the person.

- Once Ready, the page opens the player itself.
- They may leave it: it keeps starting, and the list says when it is
  ready.
- A desktop that cannot start says why, in its own status's words: the
  condition that is False, its reason and message, in a box they copy
  for an admin. Never a link elsewhere: many have only the door.
- By `name=<desktop>` for a declared desktop. Not theirs, absent, or in
  a namespace the door does not serve: the same 404 as any address.

### Installing the door

- The door is an installable web app: its manifest names the door's
  title, `--title`, and nothing of anyone's. A browser fetches it with
  no cookie.
- The list offers Install only where the browser can install it:
  Chromium's `beforeinstallprompt`.
- Installed, the door opens in its own window; each desktop's own
  window opens from it.
- A pop-up window and the installed app are the door's own origin:
  the same session cookie, the same CSRF token, the same checks.

### A desktop's own address

    https://desks.example.com/desktops/<namespace>/<desktop>

- One desktop, its acts and Open, as the list shows it: a link an
  admin hands a person, or a GitOps UI's Open.
- Signed out, it signs in and lands back on it.
- Not theirs, absent, or in a namespace the door does not serve: one
  answer, 404, the same bytes. The address tells nothing RBAC does not
  let them list.
- Stop and Restart come back to it; Open goes to its start or its
  player, Give back and Leave the line to the list.

### Playing

- Open makes a link to the desktop: signed, bound to the session, the
  person, the desktop and its uid. Never logged.
- The player loads it in a frame, sandboxed. Every `/play` response
  says `Referrer-Policy: no-referrer` and, for a door at
  `https://desks.example.org`:

      Content-Security-Policy: sandbox allow-scripts allow-pointer-lock;
        default-src https://desks.example.org;
        connect-src https://desks.example.org wss://desks.example.org;
        script-src https://desks.example.org 'wasm-unsafe-eval';
        style-src https://desks.example.org 'unsafe-inline';
        frame-ancestors 'self'

  The bridge's page runs in an opaque origin, even loaded on its own,
  and fetches from the door alone: nothing it reads leaves for another
  host by fetch, socket, image or font. Its origin is named, not
  'self', whose meaning in an opaque origin differs between browsers.
  `--public-url` gives it; without one, the request's host.
- The frame's own `sandbox` says the same, `allow-scripts
  allow-pointer-lock`: both must allow what the page does.
- Pointer lock lets the page hide the cursor and take its motion,
  for games that capture the mouse. Nothing more comes with it: no
  navigation, pop-up, storage or origin. The page asks for it only on
  a click in it, the browser says so on screen, and Esc ends it.
- A link holds 3 minutes, `--play-ttl`, renewed while the player page
  is open; never past 12 hours, `--play-max`, nor past its session.
- While it holds, the door relays HTTP and WebSocket to that desktop's
  bridge only. The bridge gets no cookie and no token, and sets none.
- A stream is cut at sign out, when its link lapses, when a re-check
  every 30 seconds, `--recheck`, asked anew past the rights cache,
  finds the person may no longer get the desktop, and at once when the desktop is deleted or made again. The
  player says why and offers to open it again.
- Lapses are swept each second, apart from the re-checks, which run 16
  at a time: a slow apiserver delays no lapse.
- One WebSocket per link: a copy of it opens no stream beside its
  person's. Per person at most 4 streams, 8 links and 10 sessions; past
  them the oldest link or session ends, and says why.
- A link names its session by a hash, never the id the door keys it
  by. A `.` or `..` segment in its path is refused, escaped or not.
- The door dials a ready endpoint of the EndpointSlice the manager
  wrote for the Service `status.bridge` names, controlled by the
  desktop, port 8090: the desktop's own pod. Not the Service's DNS
  name: whoever may edit Services in the namespace could repoint it,
  an ExternalName say, and the door would carry sessions there. It
  maps its `/play/<link>/` to the bridge's `/play/`. No `status.bridge`,
  no Open.
- It names the link's person to the bridge in `X-Deskube-User`, the
  frame's own copy dropped: the bridge believes the header.
- Paste into desktop and Copy from desktop sit beside the frame, see
  Copy and paste. Each is a POST to the door's API, its CSRF token and
  Origin checked, its answer `no-store` and `nosniff`.
- It tells the bridge Sunshine is on 127.0.0.1, at the desktop's base
  port, and plays its Desktop app, the video over the WebSocket.
- The first Open pairs the bridge: the door asks it, from its own pod,
  for the PIN, and makes the VdiPairing in the person's name. The
  operator approves it, see The bridge's pairing.
- Every route but `/play` refuses an Origin of null or of another site,
  and a write that names none. Forms and calls carry a CSRF token.

The player's page:

- The frame takes the whole window. Its controls float over it at the
  top, and step aside 3 seconds after the pointer leaves them; the
  top edge brings them back. The frame's own events never reach the
  page: only the door's elements call the controls.
- Full screen holds the page's stage, the controls with it. Where the
  browser has Keyboard Lock, Chromium's, every key goes to the
  desktop, Super, Alt+Tab and Ctrl+W among them, and Esc is held to
  leave: the hint says so. Firefox and Safari go full screen without
  it, and the hint says Ctrl+W stays the browser's.
- Lock Mouse, in the stream's own side panel at its left edge,
  captures the mouse for games: the bridge's client sends its motion
  as relative moves, raw where the browser allows, and the cursor
  hides. Esc gives it back, held under Keyboard Lock, and leaving full
  screen with it; the hint says so. The desktop's cursor then follows
  the pointer again.
- Own window opens the desktop in its pop-up window, as a new link,
  and this page lets its own go.
- The link drops when the door's own calls for it get no answer from
  the door. The page dims the frame and says when it dropped and
  which try comes next: 5 in all, 2 to 16 seconds apart, then Try now. It
  cannot see into the frame, sandboxed: the door's calls are all it
  tells by. When they answer again, it loads the frame anew.
- No link quality: the frame says nothing to the page, by message or
  otherwise.

### Rights

The door's account reads:

- list and watch on vdipools, vdiclaims and vdiinstances, in each
  namespace it serves: a cache each, which serves every read, so no get;
- list and watch on endpointslices there, the cache holding only those
  the manager marks: the bridges' addresses;
- get and watch on its served Secret, by name, in its own namespace:
  the namespaces it serves, live. No list: no other Secret there.

Nothing else, and nothing cluster wide. No VdiDoor, no namespace: the
manager resolves the selector, and writes what the door needs to read.
Copy and paste adds no right:
the clipboard's address is in the slices it reads already, and each
click asks as the person. Not tokenreviews: a token says
who it is, by SelfSubjectReview, as its person. Not
subjectaccessreviews: a person's rights are asked as them, by
SelfSubjectAccessReview. Every signed-in user may make both.
Not vdipairings: a request is made in the person's name, as the policy
asks. People need what they need with `oc`: a pool's subjects hold
`use` and the claim verbs, an owner their owner Role, or their group
`deskube-vdiinstance-user-role`. The door shows and acts on a desktop
whose `spec.owner` is the person alone, whatever RBAC lets them get.

The manager, to run doors, gains update on the status and finalizers
of vdidoors. It binds the reader role with no bind on it: it holds every
rule of that role, which RBAC asks of whoever binds one.

Following namespaces adds no right to the manager:

- the selector matches namespaces' metadata, which it reads already
  for a desktop's group, from the same cache, every label kept;
- the served Secret, its Role and RoleBinding, in the door's
  namespace, with the rights it holds on Secrets, Roles and
  RoleBindings already. It holds get and watch on Secrets, which RBAC
  asks of whoever writes a Role granting them.
- Nothing on clusterroles or clusterrolebindings: it holds bind on the
  nested container SCC's role, and a binding cluster wide would grant
  it to an account in every namespace at once.

Nor does a shared client secret: the manager reads Secrets already. It
watches those labeled `vdi.desku.be/shared-client` in its own
namespace, and caches no other it did not make.

The manager writes a door with its own rights: a Deployment, a Secret
and more in `spec.namespace`, a client Secret mounted from there and
posted to the issuer the spec names, a binding of the reader role in
every namespace served. A policy from `config/policy` asks of whoever
sets or changes a door's spec what doing that by hand would take:

- create on Deployments, ServiceAccounts, Services and Secrets in
  `spec.namespace`, which `podAnnotations` take too;
- get on each Secret and ConfigMap the spec names there;
- get on the shared client Secret it names, in `deskube-system`. The
  policy cannot know the manager's namespace: an install that renames
  it renames it in `vdidoor_author.yaml` too, as in `relay_exec.yaml`.
  Until then get is asked in the wrong namespace, and what the Secret
  says it is for, which the manager checks, is all that holds.

A door with a `namespaceSelector` asks, in every namespace, cluster
wide:

- create on RoleBindings, and list and watch on every kind the reader
  role grants;
- create on NetworkPolicies: each pod of `spec.namespace` labeled with
  the door's name reaches the bridge of every desktop served, which
  believes the user its header names, and its clipboard agent, which
  asks nobody. By hand, letting pods in takes writing those policies.

A door that only lists `namespaces` asks the same in each one listed,
so its writer needs nothing cluster wide:

- create on RoleBindings, and bind on `deskube-door-reader-role`;
  bind is RBAC's own test for making that binding without holding the
  role's rules. A writer who holds the rules but not bind is refused:
  grant bind on that one role;
- create on NetworkPolicies.

Why six at most: an authorizer check costs CEL 350000, an expression
may spend 1000000 and a policy 10000000. That is two checks per
expression and about twenty-eight per policy: three in each of six
namespaces, beside the eight the door's own namespace may take.

A change to anything but the spec, the garbage collector's included,
is not asked. In practice VdiDoor is a platform admin's.
A namespace labeled later is not asked at all: the label is the
authorization, see Doors.
Without the policy, whoever may write VdiDoors runs pods of the
manager's making in any namespace, reads any Secret through an issuer
of their own, and reads every desktop and claim of the namespaces a
door serves.

### Load

- Per door: three watches per namespace served, and one of its served
  Secret. One SelfSubjectReview per sign-in, as the person.
- Per person on the desktops page, which refreshes every 5 seconds:
  one SelfSubjectRulesReview per namespace served, kept 15 seconds per
  token. The page shows what those rules allow, by name where a rule
  names its objects. 50 pools and 500 open pages cost about 33
  reviews a second on one namespace, where a review per pool and
  person cost 1.7 thousand.
- Rules a non-RBAC authorizer leaves incomplete fall back, for that
  namespace, to a SelfSubjectAccessReview by name per object, never to
  hiding it.
- A pool's free seats ask get on it from the same rules: no review
  more, but on incomplete rules, one by name per pool offered.
- A start's page reads again every 2 seconds: the list's reads, from
  the same caches.
- After Open, Stop and Leave the line, the door waits up to 3 seconds
  for its cache to show the write: the next page reads the cache.
- Before each act, and before each request to a bridge: a
  SelfSubjectAccessReview by name, kept 15 seconds. Per open desktop
  one or two every 30 seconds, the desktop and the claim that holds it,
  never cached.
- Copy and paste: one or two per click, the same reviews, never cached:
  clicks are rare. No watch added.
- Each person's calls share one client, and its limit of 20 a second.

## Limits per desktop

- CPU and memory: `spec.resources`, enforced by the kubelet. Request
  CPU rather than cap it: a throttled desktop stutters.
- GPU memory and GPU time have no limit in Kubernetes. A frame cap and
  a resolution cap per desktop are what bound them.

### When a quota refuses a desktop

A namespace's ResourceQuota may have no room for a desktop's home, its
pod, its Service, or, on a pool, the desktop itself.
A refused Service says so on NetworkReady, the rest on PodReady.
The desktop and its claim say so, in words its person may read:

- The desktop: PodReady and Ready False, reason `QuotaExceeded`, phase
  Provisioning. "The quota of namespace design has no room for this
  desktop's GPU. It starts once there is: when another desktop stops,
  or an admin raises the quota."
- A claim no desktop could be made for: Waiting, `status.reason`
  `QuotaExceeded`, "...has no room for another desktop. You get one
  once there is: when another is given back, or an admin raises the
  quota."
- A claim that holds such a desktop carries its reason and message.
- The door shows "Waiting for room", and the message.

A quota that asks each pod to set a limit or a request it leaves
unset: reason `QuotaUnmet`, phase Failed. An admin changes the class,
or the quota. The bridge sets both its own; a quota on `limits.cpu`
needs `resources.limits.cpu` on the desktop's class too.

A quota below what one desktop asks, with nothing else in use, never
makes room: reason `QuotaUnmet`, phase Failed.
"The quota of namespace design is too small for this desktop's node
ports: an admin changes its class or the quota."
A claim reads "...is too small for a desktop's node ports: an admin
changes the pool's class or the quota.", or, for desktops, "...allows
no desktop: an admin raises it."
A quota of no node ports is one: its desktops take expose type `None`,
see Exposure.

The person may get their desktop and claim, not list quotas. Status
names the kinds of resource alone: CPU, memory, GPU, storage,
desktops, pods, node ports, load balancers, services. The quota's name, its limits, the namespace's usage
and a storage class's name stay in the manager's log, as the
apiserver wrote them. A project admin reads their quota itself.

It clears by itself once the home, the pod or the desktop is made.
Nothing watches quotas: the manager tries a refused home or desktop
again after 30 s, 60 s, then every 2 minutes; a pod's ReplicaSet tries
again by itself.

## The desktop's group

The desktop's home and its admin password file belong to the pod's
`fsGroup`, which the manager always sets:

- the first group of the namespace's
  `openshift.io/sa.scc.supplemental-groups`, or of
  `openshift.io/sa.scc.uid-range` without it: the one OpenShift's
  restricted-v2 SCC assigns, so it admits the pod;
- without either, 1000, the image's group;
- on a desktop that runs sandboxes, 1000, see below.

The user stays the SCC's, or the image's 1000 where no SCC runs:
OpenShift's `default` namespace, or plain Kubernetes.
`fsGroupChangePolicy` is `OnRootMismatch`: the kubelet walks the home
only when its top is not the group's.

## Desktops that run sandboxes

Steam, Flatpak, and container engines build sandboxes of their own,
which an ordinary pod may not. `spec.nestedSandboxes: true` allows it
with as little as it takes:

- the pod runs in its own user namespace, as UID 1000 inside it;
- `/proc` is unmasked, so a sandbox can mount its own;
- a service account made for this one desktop is bound to the stock
  `nested-container` SCC on OpenShift, or to the SCC role
  `--sandbox-scc-role` names.

It stays unprivileged: no capability, no privilege escalation, no API
token. The runtime's default seccomp filter refuses nested namespaces,
so such a desktop needs another one. The manager picks the tightest
available and reports it in the `SeccompFiltered` condition:

1. `--sandbox-seccomp-profile=<path under the kubelet's seccomp
   directory>`, a profile an admin already put on the nodes.
2. Otherwise its built in profile, installed on the nodes by the
   [Security Profiles Operator](https://github.com/kubernetes-sigs/security-profiles-operator)
   when that operator is present. The desktop waits for it rather than
   start unfiltered. DeskuBe itself never touches a node.
3. Otherwise no filter, and the condition is False and says so.

The built in profile is podman's default on Fedora, resolved for a
container without capabilities by `hack/seccomp/flatten.py`.
One change: it allows `chroot`. The kernel checks its capability in
the caller's own user namespace, so it fails in the desktop's and
works only inside a nested one, where Chromium's sandbox needs it.

### A cloud's own sandbox SCC

MicroShift ships no `nested-container` SCC: a cloud writes its own,
and a ClusterRole granting `use` of it.
The manager binds that role with `--sandbox-scc-role=<ClusterRole>`.

- The manager gets and binds it by name. Its shipped role names
  OpenShift's alone; an install adds, for its account:

      apiVersion: rbac.authorization.k8s.io/v1
      kind: ClusterRole
      metadata:
        name: deskube-sandbox-scc-binder
      rules:
      - apiGroups: [rbac.authorization.k8s.io]
        resources: [clusterroles]
        resourceNames: [<ClusterRole>]
        verbs: [get, bind]

  and a ClusterRoleBinding of it to the ServiceAccount
  `deskube-controller-manager` in `deskube-system`.
- Named and missing, no sandbox desktop starts: phase Failed, PodReady
  False, reason `SandboxSCCRoleMissing`. Later passes retry.
- Unset, the manager binds OpenShift's role where it exists, nothing
  elsewhere.
- Renamed, each desktop's binding moves to the new role on its next
  pass.

## VM desktops

A desktop may run in a VM of its own, with Kata Containers for one:
the VM, not the node's kernel, is then its boundary.
Staff mark each RuntimeClass that starts a VM per pod:

    apiVersion: node.k8s.io/v1
    kind: RuntimeClass
    metadata:
      name: kata
      labels:
        vdi.desku.be/isolation: VM
    handler: kata
    overhead:
      podFixed: {cpu: 250m, memory: 320Mi}

A class names it:

    apiVersion: vdi.desku.be/v1alpha1
    kind: VdiClass
    metadata:
      name: desktop-vm
    spec:
      image: ghcr.io/epheo/deskube-desktop:main
      resources:
        requests: {cpu: "2", memory: 8Gi}
        limits: {cpu: "4", memory: 8Gi}
      placement:
        runtimeClassName: kata

- The label is the RuntimeClass's, not the class's: every desktop on
  that runtime is a VM desktop, whoever wrote its class.
- Without it, Kata or not, the runtime is a container one to DeskuBe.
- `status.isolation` is `VM` or `Container`.
- Setting or removing the label moves the desktops on it to the other
  tier, its price included, each checked again.
- Their pod changes, the bridge's memory request: each running desktop
  on it restarts once, when its session ends.
- Tested with Kata Containers 4.4, runtime-rs: about 50 fps at 1080p
  on 2.1 CPUs of a 4 CPU limit, software encoded; a 12 s warm start;
  the home volume works.

A VM desktop needs, and is refused without:

- CPU and memory limits: Kata sizes the VM from the pod's limits, the
  bridge's 500m and 128Mi included.
- Its memory request at its limit, or unset: memory the guest touched
  stays held on the node until the VM ends. The manager raises the
  bridge's request to its limit, so the pod's request is its limit.
- No `nestedSandboxes`: the VM gives its desktop sandboxes. The pod
  takes no user namespace, no unmasked `/proc`, no sandbox account:
  deskube-desktop runs at restricted-v2 in it.
- No GPU: none reaches a VM yet.

Refused: PodReady False, reason `VMSettingsRefused`, phase Failed, its
message saying what an admin changes.
The manager makes and changes nothing then: a running pod keeps its
session, and `running: false` still stops it.

What it costs:

- A VM desktop holds its whole memory limit for its life: count it so
  in quotas and in its price.
- Kubernetes adds the RuntimeClass's `overhead` to the pod: quotas
  count it too.

`SeccompFiltered` is Unknown, reason `VMBoundary`.
The pod keeps the runtime's default filter, for Pod Security
admission. Whether the runtime applies it inside the guest is its own
setting, which DeskuBe cannot see.

A RuntimeClass that does not exist, VM or not: PodReady and Ready
False, reason `RuntimeClassNotFound`, phase Provisioning.
Nothing is made or changed; a running pod stays.
The status does not name it: it may be the class's, which the owner
does not read. The manager's log does.
The RuntimeClass watch wakes the desktop once it exists.

`runtimeClassName` is placement: set on a desktop, it asks create on
VdiClasses, see Who may name a class. A VM class is a tier: grant
`use` on it as on any class.

## What an image needs

An image names the spec fields it needs true, comma separated, in its
label `vdi.desku.be/needs` and its variable `DESKUBE_NEEDS`.
deskube-images sets `nestedSandboxes` on Brave and Steam.
Its session checks each at start.
One unmet, it starts nothing, writes `unmet-needs: <fields>` as its
termination message, and exits.
The manager reads that from the pod's status alone, never from the
image or its registry:

- `status.unmetNeeds` lists the fields, those the manager knows:
  `nestedSandboxes` for now.
- PodReady is False, reason `ImageNeedsUnmet`, and its message says who
  acts: "the image needs nestedSandboxes: an admin sets it true on the
  desktop or its class", or "on its class" for a pool's desktop.
- The phase is Failed. The door shows that message to the desktop's
  person.

An admin acts on it, not the owner:

- The owner fields policy refuses an owner's change to
  `spec.nestedSandboxes`.
- A pool's desktop takes it from its class alone: the pool fields
  policy refuses it on the desktop.
- On any other desktop, the class use policy asks create on
  VdiClasses: see Who may name a class.

Before granting it:

- Check the image's `vdi.desku.be/needs` label, with
  `skopeo inspect` for one. Whatever runs in the desktop can write the
  termination message: a forged report could steer an admin into
  widening the pod.
- `nestedSandboxes` widens the pod: its own user namespace, an
  unmasked `/proc`, and on OpenShift the `nested-container` SCC. See
  Desktops that run sandboxes.

Then set it true on the desktop or its class. That restarts the
desktop.
The report clears once a pod is ready, or a new pod has not stopped.
An image that names nothing starts as before.

The check proves `unshare -U` alone.
A profile an admin gives with `--sandbox-seccomp-profile` that refuses
`chroot` passes it: Brave's sandbox still aborts behind a black stream,
and nothing reports it.
DeskuBe's built in profile allows `chroot`.

## Status

`status.phase` is Provisioning, Starting, Ready, Stopping, Stopped, or Failed.
Conditions: PodReady, NetworkReady, StreamingReady, Ready. PodReady
carries the kubelet's reason when a desktop does not start.
StreamingReady False, reason `ServerInfo`: Sunshine does not answer.
The manager's log holds the cause.
UnpairPending is True while clients not known to be the owner's are
removed.
PodReady is False, reason `NamespaceGroupsInvalid`, while the
namespace's groups annotation does not parse, see The desktop's group.
Until an admin fixes it the pod template stays as it is, and nothing
starts. A stop still goes through: the Deployment scales to 0, its
replicas alone changed.
PodReady is False, reason `ImageNeedsUnmet`, while the image needs a
field true that the desktop lacks, see What an image needs.
`status.unmetNeeds` lists those fields.
PodReady is False, reason `RuntimeClassNotFound`, while the desktop's
RuntimeClass does not exist, and reason `VMSettingsRefused` while a VM
desktop's settings cannot make a pod: see VM desktops.
`status.isolation` is `VM` or `Container`: see VM desktops.
SeccompFiltered says which seccomp filter the desktop runs under,
Unknown on a VM desktop.
Ready is False, reason `EndpointsPending`, until the Services'
endpoints name the desktop's pod.
BridgeClient is False while the web bridge's new client is not
recorded, or its former one not unpaired.
`status.sessionState` is `free` or `busy`, read from Sunshine.
`status.webUI` is the URL of Sunshine's web UI while it is published,
empty otherwise.
`status.lastActive` is the last time a session was seen.
`status.sessionSince`, `status.stream` and `status.gpu`: see Watching
desktops.
`status.stopAt` is when the idle stop acts: see Watching desktops.
`status.runningSince` and `status.homeSize`: see Billing.
`status.idleStopped` is when the idle stop turned off a desktop no
claim holds.
`status.pairing` is the owner's last pairing request: its name and
client, Pending, Paired or Failed, why, and when it was requested.
Never its PIN, nor the client's address.
`status.restart` is the last restart request rolled out.
`status.bridge` names the web bridge's Service, while the desktop runs
one.
`status.bridgeClient` is the uuid of the web bridge's paired client.
`status.clipboard` is true while a door may offer copy and paste.
`status.links` are the desktop's own address on each door that serves
its namespace and has a `publicURL`,
`<publicURL>/desktops/<namespace>/<desktop>`, sorted, each once.
Whoever may read the desktop reads them: a GitOps UI's Open. URLs
alone: an owner may not read a door, nor its name.
`status.clientsOf` marks the owner whose clients Sunshine holds
paired, by a keyed hash, never the name, or is `before-owner`.

## Watching desktops

What a dashboard draws, a GitOps UI's for one: status fields, read as
the person who looks. Each sits on an object its viewers read already.

- VdiInstance `status.sessionSince`: when the manager first read the
  session busy, up to one probe, 30 seconds, late. Absent while
  `sessionState` is not busy.
- VdiInstance `status.stream`: the session's stream, read once from
  Sunshine's log, through its admin API, when the session starts.
  Absent while `sessionState` is not busy.
  - `encoder`: the name Sunshine logs, `libx264` or `h264_nvenc` for
    two. `other` for a name Sunshine v2026.1128 does not log.
  - `gpu`: true for nvenc, vaapi, vulkan, qsv, amf, mf and vt; false
    for libx264, libx265, libsvtav1 and other.
  - `bitrate`: bits per second.
  - `width` and `height`: the output Sunshine captures.
  - `fps`: the rate the client asked for. Only the wlgrab capture logs
    it: absent under the wayland one.
- Not in `status.stream`: the client's kind, browser or Moonlight, and
  the frame rate delivered. Sunshine logs neither.
- Numbers and a known encoder name alone: the log's text, which
  carries client addresses and names, never reaches the status or the
  manager's log.
- A session caught busy before Sunshine logged its start, within its
  first second, shows no stream. A client that reconnects while the
  app runs keeps the first one's.
- VdiInstance `status.gpu`: the extended resources the desktop's pod
  requests, `nvidia.com/gpu.shared: 1` for one: its own resources,
  else its class's. Absent when it requests none.
- VdiClaim `status.releaseAt`: when the pool deletes the claim, its
  desktop and its home, from the rule the release runs. Absent while
  nothing would: no `releaseAfter`, a Shared pool, a session, or a
  desktop wanted running and not Ready.
- VdiInstance `status.stopAt`: when the idle stop acts, from the rule
  the stop runs: `lastActive` plus the `idleTimeout` that applies, in
  whole seconds. On a Shared pool's desktop the stop gives it back.
  Absent while nothing would: no timeout, a session, a desktop not
  running or not Ready, a pool's warm desktop. Past, the stop is under
  way.

The manager serves no Prometheus metrics of desktops: a namespace's
series reach whoever reads its metrics, `cluster-monitoring-view`
included, who may not read its desktops. They wait until a series
tells nobody more than the objects do. Billing reads status through a
kube-state-metrics of the provider's own, see Billing.

## Billing

What an hourly billing run counts, all in a desktop's status and spec,
read by whoever reads the desktop:

- `status.runningSince`: when the desktop's current pod was scheduled
  to a node, which holds its requests from then. Absent while no pod
  of it is. A new pod, after a restart or a stop and start, sets it
  anew: count the time it is present, not the time since.
- `status.gpu`: the GPUs or shares of one its pod requests.
- `status.isolation`: `VM` or `Container`. A VM desktop holds its
  whole memory limit while it runs, see VM desktops.
- `status.homeSize`: the home's size as bound, else as asked. Billed
  while the desktop exists, running or not.
- `spec.className` and the `vdi.desku.be/pool` label: what to price
  it as. A desktop made from an image alone names no class: a provider
  either prices "no class", or refuses such desktops in its project
  namespaces.

`config/samples/kube-state-metrics/vdiinstance-billing.yaml` gives
kube-state-metrics, with `--custom-resource-state-config-file`, these
series, each by namespace and name:

| Series | From |
|---|---|
| `deskube_vdiinstance_info{class,pool,isolation}` | spec.className, the pool label, status.isolation |
| `deskube_vdiinstance_phase{phase}` | status.phase, 1 for the one it is in |
| `deskube_vdiinstance_running_since_seconds` | status.runningSince, Unix seconds |
| `deskube_vdiinstance_gpu_requests{resource}` | status.gpu, one per resource |
| `deskube_vdiinstance_home_bytes` | status.homeSize |

- kube-state-metrics needs list and watch on `vdiinstances` and on
  `customresourcedefinitions`.
- No owner in any series: projects are billed, and the namespace says
  which. A person's name stays out of staff metrics.
- Whoever may scrape that kube-state-metrics reads every desktop's
  status: keep it to staff.
- Checked with kube-state-metrics v2.19.1, every series as above,
  before the info series gained `isolation`.

An hour's counts, with a 1 minute resolution, to start from:

    # seat hours, by namespace and class
    sum by (namespace, class) (
      count_over_time(deskube_vdiinstance_running_since_seconds[1h:1m])
      * on (namespace, name) group_left (class) deskube_vdiinstance_info
    ) / 60
    # GPU share hours, by namespace and resource
    sum by (namespace, resource) (sum_over_time(
      (deskube_vdiinstance_gpu_requests
        and on (namespace, name) deskube_vdiinstance_running_since_seconds)[1h:1m]
    )) / 60
    # home GiB hours, by namespace
    sum by (namespace) (sum_over_time(deskube_vdiinstance_home_bytes[1h:1m])) / 60 / 2^30

The queries are not run here: no Prometheus took part in the check.

## Exposure

- `NodePort` (default): one 27 port window per desktop on every node IP.
  86 desktops fit one cluster. The node firewall must allow 30000-32767
  TCP and UDP.
- `LoadBalancer`: one IP per desktop, Moonlight's default port 47989.
  Its Service takes no node ports: random ones would split the windows
  NodePort desktops need. Cost: a load balancer that forwards to node
  ports, as some cloud ones do, has nowhere to send traffic. MetalLB
  does not need them.
- `None`: no Service for the stream, no node port, no address. A door's
  browser is the one way in, through the bridge's own Service. For a
  namespace whose quota allows no node port or load balancer.
  - Moonlight cannot reach it: `status.address` stays empty, and its
    stream ports take no source.
  - Port 47989, or the pinned one: each pod has its own IP.
  - `webUI` and `host` have no effect.
  - NetworkReady is True, reason `DoorOnly`. With `browser: false` it
    has no way in: False, reason `NoWayIn`, and the desktop is not Ready.
  - Changing to another type makes the Service again; a base outside
    30000-32767 gets a window first.

The operator skips any window where another desktop or any Service in
the cluster holds one of the seven ports.
`spec.expose.basePort` pins a window, on the 32 port grid or not.
A pinned window that overlaps one already held is refused:
NetworkReady is False, reason `PortConflict`, and the message names
the holder.

Each desktop has a NetworkPolicy:

- Moonlight's six ports take any source: NodePort and load balancer
  traffic arrives SNATed from node addresses. The kubelet's readiness
  probe is on one of them, base.
  Under `None` they take none.
- The web UI port, base+1, takes no source unless the web UI is
  published.
- The web bridge's port, 8090, takes only the pods of the doors that
  serve the namespace, see Doors. So does the clipboard's, 8091, while
  on; the closed policy admits neither.
- Nothing else reaches the pod. Egress stays open: a desktop browses
  the internet.

Sunshine's admin web UI, on base+1, stays off the Service by default.
The operator reaches Sunshine through the relay and needs no port for it.
`spec.expose.webUI: true` publishes the web UI and lets it answer any
address; without it, private addresses only.
`status.webUI` then holds its URL, `https://<address host>:<base+1>`.
Changing `webUI` restarts the desktop.
Behind a LoadBalancer the web UI also needs `spec.expose.host`, set to
the address browsers use: Sunshine refuses changes from an origin it
was not started with, and the operator never restarts a desktop for an
address that arrives later.

### The relay

Every desktop pod runs `deskube-relay`, from the door's image. The
manager reaches Sunshine through it, never on the pod's address: on a
namespace's own network it routes to none, and a Kata pod takes no
port-forward.

- For each request to Sunshine the manager execs `/relay http` or
  `/relay web` in it: one connection to 127.0.0.1 at base or base+1,
  over the exec's stdin and stdout.
- The manager holds create and get on `pods/exec`. The policy
  `relay-exec`, from `config/policy`, refuses its account any other
  container, command, or a terminal. Others' exec stays with RBAC.
- Restricted Pod Security. 5m CPU and 16Mi requested, 100m CPU and
  32Mi at most.
- `--relay-image` names its image, pinned by digest: by default the
  door's, which a release's `install.yaml` pins to the door of its tag.

### Endpoints

The desktop's Services select no pod.
Whoever may create pods in the namespace may give one the desktop's
label: selected, it would take a share of the desktop's clients,
Moonlight's and a door's sessions, keystrokes and all.
The operator writes their EndpointSlices from the desktop's own pod
alone: one a ReplicaSet controls, which the desktop's Deployment
controls, running the Deployment's template, Ready, not terminating,
in the desktop's namespace.

- A restart moves the endpoint to the new pod once it is Ready: the
  manager follows the desktop's pods.
- In a namespace on its own primary network, an OVN-Kubernetes
  user-defined network, labeled `k8s.ovn.org/primary-user-defined-network`,
  the slice holds the pod's address there, from its
  `k8s.ovn.org/pod-networks`. Doors dial that address, never the
  Service's ClusterIP, which nothing backs on such a network.
- There, whoever may patch the pod could write that annotation, and
  doors would carry sessions to the address written. A policy from
  `config/policy`, `pod-networks-annotation`, guards it: on a pod
  labeled `vdi.desku.be/instance`, nobody sets, changes or removes it
  through `pods`, cluster admins included.
  OVN-Kubernetes writes it through `pods/status`, as the node, which
  `edit` and `admin` cannot write. Elsewhere the slice takes the pod's
  status, which no tenant writes.
- Until the slices name the pod, the desktop is not Ready.
- The manager talks to Sunshine on that pod alone too: it hands it the
  admin password.
- Each slice is named after its Service, and labeled
  `kubernetes.io/service-name` and
  `endpointslice.kubernetes.io/managed-by: deskube.desku.be`: the
  endpointslice controller neither adopts nor prunes it.
- A slice another wrote for these Services, that the manager's cache
  sees, is deleted.
- On OpenShift the manager needs create on `endpointslices/restricted`:
  RestrictedEndpointsAdmission refuses it an address in the pod
  network otherwise. Tenants do not hold it.
- A Deployment the desktop does not control serves nothing: a label
  says it is a former desktop's, and whoever may write Deployments can
  set one. The pass that takes a former desktop's Deployment writes
  its template, then names its pod: a session on it goes on.
- Whoever may write EndpointSlices or Endpoints in the namespace can
  still add an address: Kubernetes mirrors Endpoints into slices for a
  Service with no selector. Kubernetes' `edit` and `admin` roles grant
  neither since 1.22, on a cluster made since; OpenShift refuses
  tenants any address in the pod network. Grant them to no tenant.

A policy from `config/policy`, `pod-instance-label`, keeps a desktop's
pod to the ReplicaSet that made it. On a pod labeled
`vdi.desku.be/instance`, for everyone, cluster admins included:

- only the ReplicaSet controller creates one, its controller reference
  with it;
- an update adds or changes no controller reference: no ReplicaSet
  adopts one. Removing one stays free: the garbage collector orphans;
- an update adds, changes or removes no label, through `pods` or
  `pods/status`: a NetworkPolicy selecting a label added later would
  admit callers to the pod's bridge, which believes the user a header
  names;
- an update changes no spec: an image changed in place would run what
  no ReplicaSet made. Change the desktop instead.

So neither a pod made by hand, nor one with a forged controller
reference, nor one another ReplicaSet made and left orphaned, gets
under the desktop's ReplicaSet. The policy and the owner chain close
the way to the desktop's clients together; the manager keeps checking
the chain. `kubectl debug --copy-to --keep-labels` of a desktop's pod
is refused too.
The ReplicaSet controller is
`system:serviceaccount:kube-system:replicaset-controller` where
kube-controller-manager runs with `--use-service-account-credentials`,
as OpenShift and kubeadm do, and `system:kube-controller-manager`
where it does not. MicroShift's is still to check.

A desktop's pod is made with two labels, `vdi.desku.be/instance` and
`pod-template-hash`, and keeps them. One way adds labels and
annotations after creation, and no pod policy sees it: a create of
`pods/binding`, or of `bindings`, its older form, copies the Binding's
onto a pod until it is bound.

- The scheduler's binding copies the node's
  `topology.kubernetes.io/zone` and `topology.kubernetes.io/region`:
  Kubernetes' PodTopologyLabels, on by default since 1.35.
- A provider writing NetworkPolicy rules around desktop pods counts
  these two among a desktop pod's keys.
- Whoever may create `pods/binding` or `bindings` can set any label and
  annotation on a desktop's pod until it is bound, the instance label
  included. That is a
  platform right, never a tenant's: schedulers, secondary ones
  included, the DaemonSet controller, cluster admins.
- Weighed and dropped: a policy on bindings. It sees the Binding, not
  the pod, so it would hold every binding in the cluster, and refuse
  secondary schedulers that label through them.


## Upgrading to VdiPairing

- `spec.pairing` is gone. One left on a desktop at upgrade is
  dropped: pair again with a VdiPairing.
- `status.pairing.pin` is gone too. The first pass rewrites the status
  without it.
- A client that wrote `spec.pairing` creates a VdiPairing instead, and
  matches `status.pairing.request` to its name where it matched
  `status.pairing.pin`.
- The owner of every desktop now holds create on VdiPairings in its
  namespace, and nobody was asked for it when the owner was set: the
  owner grants policy asks from now on.
- The account a GitOps tool names owners with needs create on
  vdipairings, see Who may name an owner.
- The CRD and `config/policy` go together: `make deploy` applies both.

## Upgrading to the web bridge

Every desktop gets the web bridge: its pod template changes once, and
it restarts when its session ends. Meanwhile `UpdatePending` says
`waiting for the session to end: bridge, volumes`.
To keep a class's desktops as they are, set `expose.browser: false` on
it first.
Each desktop gets one Service more, `<desktop>-bridge`.

The desktop's Services lose their selector, and the slices Kubernetes
kept for it go. The manager writes its own first, in the same pass:
no session breaks.
The Endpoints object Kubernetes kept stays, stale: kube-proxy,
OVN-Kubernetes and CoreDNS read slices, not it.
Deploy `config/rbac` with the manager: it lists ReplicaSets, writes
EndpointSlices, and on OpenShift creates `endpointslices/restricted`.
`make deploy` installs `config/policy` too, the pod policy with it. Pods
already running stay; from then on their label, controller and spec
are kept.

## Upgrading to copy and paste

Every desktop's container gets `DESKUBE_CLIPBOARD`, `on` or `off`: its
pod template changes once, and it restarts when its session ends.
Meanwhile `UpdatePending` says `waiting for the session to end: env`,
and `status.clipboard` stays false.
The bridge Service gains port 8091, and the policy admits the doors to
it, at once: a pod before the agent answers nothing there.
A door before this release offers no button.
Desktop images before the agent run none: each click says the
desktop's clipboard does not answer.

## Upgrading to clientsOf

Each desktop with an owner takes it into `status.clientsOf` on its
first pass, unpairing nothing: its clients are taken for its owner's.
An owner changed before the upgrade is not unpaired by it: the former
owner's clients stay paired, and the admin password stays one they may
have read.
A desktop with no owner at upgrade lists its clients when it gets one.
An admin unpairs every client of such a desktop by hand. It closes the
running app too, ending its session:

    oc -n <namespace> exec deploy/<desktop> -c desktop -- sh -c \
      'curl -sk -u admin:"$(cat "$DESKUBE_ADMIN_PASSWORD_FILE")" -X POST \
        "https://127.0.0.1:$((DESKUBE_PORT + 1))/api/clients/unpair-all"'

It answers `{"status":true}`. Its owner then pairs again.

The admin password's mount changes to one file: each desktop's pod
template changes once, and its pod restarts when its session ends.

## Upgrading to an owner set once

Desktops keep the owner they have.
The API refuses to change or remove a set `spec.owner`, to anyone. A
GitOps tool that applies another owner to a desktop gets that refusal:
give the new owner a desktop under another name instead.
A home a desktop deleted with orphans left before the upgrade has no
mark: a desktop made again under its name after the upgrade is
refused it. To keep its files, copy them out, then delete it.
A desktop that took such a home before the upgrade, and ran on it,
keeps it: at the upgrade it lists its clients, and unpairs them,
password and restart included, when there are any. The files stay.

## Upgrading to claims on declared desktops

At start, the manager labels once the owner bindings and sandbox
identities a manager before 2026-11-08 left unlabeled: from then on a
desktop's pass revokes a former owner's binding, and deletes an
identity a desktop no longer needs.

Before them, the idle stop and owners wrote `spec.running: false` on
desktops no pool made. Owners may no longer write it, and their claim
does not start such a desktop: it says the desktop is powered off by
its `spec.running`, and that an admin turns it on.
The operator writes nothing: an old idle stop and a power off git
declares look the same.

Once, after the upgrade, an admin lists them:

    oc get vdiinstances -A -l '!vdi.desku.be/pool' \
      -o jsonpath='{range .items[?(@.spec.running==false)]}{.metadata.namespace}{" "}{.metadata.name}{"\n"}{end}'

and turns on each that git does not declare off:

    oc -n <namespace> patch vdiinstance <name> --type=merge -p '{"spec":{"running":true}}'

One git declares is turned on in git.

The owner of every desktop no pool controls now gets the claim verbs,
`<desktop>-owner-claim`, and nobody was asked for them when the owner
was set: the owner grants policy asks from now on. Review the owners
once:

    oc get vdiinstances -A -l '!vdi.desku.be/pool' \
      -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,OWNER:.spec.owner

## Upgrading to a desktop's own group

Every desktop gets `fsGroupChangePolicy: OnRootMismatch`, and one that
runs no sandboxes an `fsGroup` too: its pod template changes once, and
it restarts when its session ends. Meanwhile `UpdatePending` says
`waiting for the session to end: securityContext`.
A sandbox desktop keeps its group, 1000.
In an OpenShift project the group is the one the SCC gave already: the
home keeps its owner.
A desktop that crash looped where no SCC runs, unable to read its admin
password, starts.
Deploy `config/rbac` with the manager: it reads namespaces, their
metadata.

## Upgrading to doors that follow their namespaces

- Each door's Deployment changes once, `--served-from` in place of
  `--namespaces`: its pod restarts, and signs everyone out. Never
  again for a namespace added or removed.
- The door image and the manager go together: an older door does not
  know `--served-from`. A release's `install.yaml` pins both.
- Each door gets, in its namespace, a Secret `<door>-served` and a
  Role and RoleBinding `deskube-door-<door>.served`. One of those
  names made by hand: Ready False, `NameTaken`.
- The CRD comes first: `status.namespaces` is new, and the desktops'
  policies follow it. Until the manager writes it, no door reaches a
  bridge.
- The manager gains no right. See Rights.

## Upgrading to classes by use

- Pools and desktops that exist keep their class and run on.
- From then on, setting or changing `className` asks `use` on the
  class, a GitOps tool's sync included. Cluster admins hold it.
- To keep today's behaviour in a namespace, bind
  `deskube-vdiclass-user-role` there to whoever writes pools and
  desktops. Or bind a role per class: see Who may name a class.
- `nestedSandboxes: true` or `placement` set on a desktop asks create
  on VdiClasses: move them to a class and name it.
- `make deploy` adds the policy, its binding and the role. The manager
  gains no right.

## Upgrading to a bridge with a CPU limit

- The bridge asks 50m CPU, up from 25m, and may use 500m at most, where
  it had no limit. Its pod changes: every desktop with a bridge
  restarts once, each once its session ends.
- A namespace whose quota counts `requests.cpu` takes 25m more per
  such desktop.

## Upgrading to VM desktops

- The manager gets, lists and watches RuntimeClasses: their metadata
  alone, cluster scoped, few.
- A desktop naming a RuntimeClass that does not exist now waits,
  reason `RuntimeClassNotFound`, where its pod stayed Pending.
- No desktop changes until staff label a RuntimeClass. Then each
  running desktop on it restarts once, when its session ends, and bills
  as VM: see VM desktops.
- The door says "Runtime missing" for a desktop whose RuntimeClass does
  not exist.

## Upgrading to doors asked per namespace

- A door that lists its namespaces, with no selector, now asks its
  writer in each one listed, not cluster wide: see Rights.
- That asks bind on `deskube-door-reader-role` where the reader rules
  were asked. An account that held the rules but not bind is refused:
  grant it bind on that role. Cluster admins hold it.
- A door listing more than six namespaces keeps running. Its next spec
  write is refused until it lists six or selects them.
- Doors that exist are not asked again until their spec is written.

## Upgrading to the relay

- Every desktop's pod gains a container, `deskube-relay`: each
  restarts once, when its session ends.
- Until then the manager reaches a pod made before on its address, and
  its NetworkPolicy still admits the manager there. On a namespace's
  own network that pod never answers: annotate the desktop
  `vdi.desku.be/restart` to replace it.
- Deploy `config/rbac` and `config/policy` with the manager: it gains
  create and get on `pods/exec`, and `relay-exec` limits them to the
  relay. Without the policy the manager may exec anything anywhere.
- `config/policy` brings `pod-networks-annotation` too. A pod already
  running keeps the `k8s.ovn.org/pod-networks` it carries; from then on
  only OVN-Kubernetes writes it.
- `--probe-external` is gone.

## Upgrading to fixed pod labels

- Deploy `config/policy`: `pod-instance-label` now refuses any label
  change on a desktop's pod, to cluster admins and GitOps tools too.
- A label added to a desktop's pod before stays: removing it is
  refused too. Restart the desktop, `vdi.desku.be/restart`, for a pod
  with its own labels alone.
- Desktop pods with labels beyond their own and the scheduler's:

      oc get pods -A -l vdi.desku.be/instance -o json | jq -r '.items[]
        | ((.metadata.labels | keys) - ["vdi.desku.be/instance", "pod-template-hash",
            "topology.kubernetes.io/zone", "topology.kubernetes.io/region"]) as $extra
        | select($extra != []) | "\(.metadata.namespace)/\(.metadata.name) \($extra | join(","))"'

## Upgrading to desktops written by their owner alone

- A cluster admin deploys `config/policy`: `vdiinstance-owner-fields`
  now refuses any write to a desktop by whoever may neither create nor
  delete desktops there, and is not its `spec.owner`.
- An account that restarts other people's desktops on patch alone, a
  help desk's say, is refused: grant it create on desktops, as the
  editor role does.
- Nothing changes for owners, admins and the manager.
- `config/rbac` gains `deskube-vdiinstance-user-role`, bound to nobody.
- `--owner-bindings` is true unless set. Before setting it to false,
  deploy this `config/policy`, then bind the group role: owners lose
  their own Roles at once. See Where User subjects are refused.
- Set back to true, the manager binds each owner again on its next
  pass. The group binding stays, and what it grants, until the platform
  removes it.

## Upgrading to a shared client secret

- Doors that exist change in nothing, and none rolls out.
- A cluster admin deploys the CRDs, then `config/policy`:
  `vdidoor-author` asks get on the shared Secret. Without it, whoever
  may write a door uses any shared secret as that Secret allows.
- The manager gains no right. It needs `POD_NAMESPACE`, which
  `config/manager` sets.

## Development

    make test                  # envtest
    make lint
    hack/e2e-operator.sh       # a desktop, pairing, a stream, a claim's stop and start, on a cluster
                               # CLASS=desktop-vm ISOLATION=VM: the same, on a VM desktop
    make build-installer IMG=<image>@sha256:<digest> DOOR_IMG=<image>@sha256:<digest>
                               # dist/install.yaml, as a release renders it

Releasing: `docs/release.md`.

Desktop images: github.com/epheo/deskube-images.
`hack/e2e-operator.sh` streams with its `deskube-moonlight-cli` image.
Design notes: `docs/design.md`; by hand results with podman, no
cluster: the deskube-images README.

## Known gaps

- The garbage collector is known by its name,
  `system:serviceaccount:kube-system:generic-garbage-collector`, to
  orphan a pool's desktops: the controller manager runs it so with
  `--use-service-account-credentials`. OpenShift, MicroShift and
  kubeadm do; upstream's default does not. Without it, only a pool's
  delete with orphan propagation hangs, until an admin drops the
  reference. Rare: a pool that holds desktops is not deleted, so only
  warm ones are orphaned. Give-backs, foreground prunes and namespace
  deletions complete: whoever may delete a desktop removes the
  finalizers a delete put there.
- `use` covers a class whole, as it is and as it becomes: an admin
  who later adds `nestedSandboxes` or `placement` to a class widens
  every desktop naming it, and nobody is asked. Class authors own
  that: a wider tier is a new class.
- A pending VdiPairing's PIN is read by whoever may read VdiPairings
  in the namespace, for up to ten minutes, and pairs the first client
  that presents it: admins, and the pairing viewer and editor roles.
- An owner may make requests without end: each wakes the desktop it
  names for a pass. A ResourceQuota on
  `count/vdipairings.vdi.desku.be` bounds them.
- GPU desktops ran on one cluster, MicroShift on a shared RTX 3080:
  three idle at 1080p60 at once, under an operator older than 0.1.0.
  None under load yet, a game or a video, nor through the door.
  A GPU is asked for in `spec.resources.limits`, such as
  `nvidia.com/gpu.shared: 1`. An NVIDIA node needs the changes in
  `docs/gpu-nvidia.md` first.
- The gaming images also need a GPU, see the GPU gap.
- VM desktops ran on one cluster, MicroShift with Kata 4.4, by hand:
  the manager's VM mode has no cluster run yet. They take no GPU.
- A home on storage that ignores `fsGroup`, such as NFS, hostPath, or
  a CSI driver whose `fsGroupPolicy` is `None`, is writable only if
  the storage makes it so for the desktop's user.
- The admin password reaches the pod as a file named by
  `DESKUBE_ADMIN_PASSWORD_FILE`, no longer as an environment variable.
  An image whose desk-session does not read it fails to pair, and its
  web UI takes the first password anyone sets.
- A private registry needs a pull secret in every namespace that runs
  desktops, linked to its default service account or named in
  `spec.imagePullSecrets` of the desktop or its class.
- A PIN approves the first waiting client Sunshine accepts it for.
  Whoever can read it can race the owner's Moonlight: see Pairing.
- Pools ran on one cluster, a single node OpenShift, CPU only.
- Deleting the VdiPool or VdiInstance CRD deletes every pool or
  desktop, homes included: the API server's cleanup of a CRD asks no
  admission policy. Keep the CRDs out of what a GitOps tool prunes.
- With the operator down, a pool emptied of its claims still reads
  `HELD` above 0, and cannot be deleted until it runs.
- A subject removed from a pool keeps their desktop, and the owner
  Role on it, until their claim is deleted or `releaseAfter` runs.
  With the list they lose `use` and the claim verbs: unless something
  else grants those, they can neither start, stop nor give back, and
  an admin deletes the claim.
  Asking the API server whether each claim's user still holds `use`
  would catch a removed User, not a Group: its members are not known.
- A desktop handed to another person leaves the former owner's claim
  on its name: `Waiting` while no desktop has the name, `Refused` once
  one is made again under it for another. An admin deletes it.
- `oc get vdiclaims --field-selector spec.desktopName=<name>` needs
  Kubernetes 1.31; the operator does not.
- A door serves six listed namespaces at most: a project with more
  desktop namespaces needs a selector, and so cluster wide rights, or
  several doors.
- `hack/e2e-operator.sh` stops and starts its desktop through a claim,
  not run on a cluster yet.
- A desktop deleted and made again under its name reports `HomeApply`
  until garbage collection has removed the old home.
- The web bridge ran with podman only, on no cluster yet.
- Without the pod policy, a pod made with the labels of a desktop's
  ReplicaSet, `pod-template-hash` included, is adopted by it, and passes
  for the desktop's own: see Endpoints.
- Whoever may create `pods/binding` or `bindings` can label and
  annotate a desktop's pod until it is bound: see Endpoints. No tenant
  holds either.
- With `--owner-bindings=false` a group's member can get any desktop of
  the namespace they can name, its owner and address included.
- MicroShift's ReplicaSet controller name is not checked yet: were it
  neither of the two, the pod policy would refuse every desktop's pod
  there.
- The web bridge listens on IPv4 only: an IPv6 only cluster's doors
  reach none.
- A web bridge that does not run leaves its pod not Ready, and the
  desktop with it: a pod is Ready once all its containers are.
- Desktops named `<name>` and `<name>-bridge` in one namespace take one
  Service name, the first's bridge and the second's own: the one made
  last fails on its Service.
- Deleting a desktop's pod by hand can run two pods on one home for up
  to 10 seconds: its ReplicaSet starts the next one while the old one
  terminates, and on one node both mount the ReadWriteOnce home.
  Restart with `vdi.desku.be/restart` instead.
- The door ran on one cluster: a single node OpenShift, CPU only,
  driven in headless Chromium.
- The door runs one replica: two would each hold their own sessions.
- A proxy in front of the door that logs paths logs the player's
  links: who opened which desktop, and a link copied from that log
  plays until it lapses, 3 minutes after its page closes, one stream at
  a time. Whoever runs the ingress keeps `/play` paths out of its access
  logs. OpenShift's router logs none by default.
- Copy and paste moves text alone: no image, no file. A browser
  without the asynchronous clipboard API, or one that refuses it,
  moves nothing, and the player says so.
- The player's sandbox allows no pointer lock: a game that captures
  the mouse does not get it.
- In the sandbox's opaque origin no Worker starts: the bridge's client
  decodes on the player page's own thread. Its settings last as long
  as the page.
- The player's fetches carry no credentials, yet its page, scripts and
  WebSocket do, as the browser decides: a SameSite=None cookie for the
  door's host, or a client certificate the ingress asks for, rides on
  them. The door strips Cookie and Authorization before the bridge.
- No OLM bundle, see `docs/release.md`. A release's images carry a
  build provenance attestation but no cosign signature, which a node's
  signature policy would read. They are built for linux/amd64 only.

## License

Apache 2.0, see LICENSE.
