# DeskuBe design

Restarted 2026-09-23 on KubeVirt VMs, moved to pods only on 2026-10-05.

## Why pods

- A pod shares the node's GPU through its render node. No vGPU exists
  for most integrated GPUs; a VM would get none, or the whole card.
- Hardware encoding costs 2 to 3 ms per frame. The VM encoded on the
  CPU in about 15 ms.
- A desktop starts in seconds from an image pull, with no disk clone.
- What a VM would still do better: Windows guests, and a hard wall
  between tenants. Neither is a goal now.

## What was proven

- sway on the wlroots headless backend, Sunshine capturing it, in an
  unprivileged container. The deskube-images README has the numbers.
- With a GPU: wlr capture and VAAPI, 120 fps at 2560x1440 delivered.
- Without one: the compositor draws on the CPU, capture goes through
  the screen cast portal, libx264 encodes, 60 fps at 1920x1080.
- Input without kernel devices: a preload library answers Sunshine's
  uinput calls and replays them into the compositor.
- Pairing needs no human at the desktop: `GET /api/pin` lists pending
  requests, `POST /api/pin` approves one.
- Sunshine on a base port inside the NodePort range keeps every derived
  port in it. RTSP advertises the UDP ports, so a Service cannot remap
  them: the pod port must equal the external port.

## Rules for images

- The newest Fedora release, not a pinned one.
- Wayland sessions only. No Xorg server, no X11 capture.
- Xwayland only in the gaming image: Steam and Proton games are X11.
- Runs as any UID in group 0, as OpenShift assigns one, or as 1000
  where nothing assigns one.
- Names the spec fields it needs true in its label
  `vdi.desku.be/needs` and its variable `DESKUBE_NEEDS`. Its session
  checks them at start, see What an image needs below.

## Resources

### VdiInstance

One desktop for one owner.

    spec:
      className:   desktop                       a VdiClass; image, className or both
      image:       registry/desktop:tag
      resources:   {requests, limits}            CPU and memory of the pod
      home:        {size: 20Gi, storageClassName}
      owner:       alice                         Kubernetes user, gets RBAC on this object
      running:     true                          declared power state; a claim stops it on top
      idleTimeout: 30m                           optional
      expose:      {type: NodePort | LoadBalancer, basePort, host, webUI, browser, clipboard}
      stream:      {encoder: software | vaapi | nvenc, keyboardLayout}
      nestedSandboxes: false                    let Steam, Flatpak, podman sandbox themselves
      placement:   {nodeSelector, tolerations, affinity, priorityClassName, runtimeClassName}

    status:
      phase:        Provisioning | Starting | Ready | Stopping | Stopped | Failed
      address:      203.0.113.10:31989            what to type in Moonlight
      webUI:        https://203.0.113.10:31990    only while expose.webUI publishes it
      basePort:     31989
      adminSecret:  <name>-sunshine-admin
      sessionState: free | busy                  from /serverinfo
      sessionSince: time                         busy first read; absent while not busy
      stream:       {encoder, gpu, bitrate, width, height, fps}   Sunshine's log, once a session
      gpu:          {nvidia.com/gpu.shared: 1}   extended resources the pod requests
      lastActive:   time                         busy seen, or became Ready
      stopAt:       time                         when the idle stop acts; absent while nothing would
      idleStopped:  time                         the idle stop of a desktop no claim holds
      pairing:      {request, clientName, phase: Pending | Paired | Failed, message, requestedAt, pairedAt}
      restart:      2026-11-28T10:00:00Z         the last vdi.desku.be/restart rolled out
      bridge:       alice-desk-bridge            the web bridge's Service, empty while off
      bridgeClient: <uuid>                       the web bridge's paired client
      clipboard:    true                         a door may offer copy and paste
      unmetNeeds:   [nestedSandboxes]            spec fields the image needs true and the pod lacks
      conditions:   PodReady, StreamingReady, NetworkReady, Ready, SeccompFiltered, UpdatePending

The controller owns, per instance:

- a Secret with the Sunshine admin password,
- a PersistentVolumeClaim for the home, kept while the desktop is stopped,
- a Deployment with one replica, zero when stopped, strategy Recreate
  because the home and the ports belong to one pod at a time,
- a Service with six ports, the web UI port only with `expose.webUI`,
- EndpointSlices for its Services, which select no pod: see Endpoints
  below,
- a ClusterIP Service for the web bridge, unless `expose.browser` is
  false: see Browser play below,
- a NetworkPolicy on the pod, ingress only: see Network below,
- a Role and RoleBinding for the owner: get, update and patch this
  one, by name, get the admin Secret while `expose.webUI` is on, and
  create on VdiPairings.
  A pass first deletes the bindings that name a former owner: those a
  desktop of this name, deleted with orphans, left, and those of an
  owner changed in place before spec.owner was set once. A refused
  home, a missing class, or a child that fails, ends a pass before the
  rest, and the former owner would read and restart the new one's
  desktop. It runs before the admin Secret, as it needs no key. It
  drops `status.pairing` with them: the former owner's last pairing is
  theirs;
- for a desktop no pool controls, a RoleBinding of the owner to the
  claim user role.

list and watch ignore resourceNames: an owner Role that granted them
showed every owner every desktop of the namespace.
The owner Role grants get on the one desktop, by name, and neither.
An owner finds their desktops through their claims, which they may
list, and reads each by name. `kubectl get -w` and `kubectl wait`
watch, so they are an admin's.

The pod gets no service account token, drops every capability, and
runs under the default seccomp profile. Its readiness probe is
Sunshine's `/serverinfo`.

The admin password reaches the pod as a read-only file named by
`DESKUBE_ADMIN_PASSWORD_FILE`.
As an environment variable it sat in PID 1's environment and in the
runtime's container config.
The file is 0440, read through the pod's fsGroup.
The desktop's own programs can still read it, as they could PID 1's
environment.
An image whose desk-session does not read the file gets no password:
its pairing fails and its web UI takes the first password anyone sets.

The manager always sets the pod's fsGroup, which owns the home too:

- An ordinary desktop's is the first group of the namespace's
  `openshift.io/sa.scc.supplemental-groups`, or of
  `openshift.io/sa.scc.uid-range` without it, as OpenShift's SCC
  admission reads them: restricted-v2 assigns that one, and admits no
  other.
- Without either annotation, 1000, the image's group.
- A sandbox desktop's is 1000, its user's inside its user namespace.

Left to the SCC, it was unset where no SCC runs: OpenShift's `default`
namespace, plain Kubernetes. The image's user 1000 then read no admin
password, its Secret file root's and 0440, and wrote no fresh home.
runAsUser and runAsGroup stay unset on an ordinary desktop: the SCC
gives the user, or the image does.
`fsGroupChangePolicy: OnRootMismatch` on every desktop, sandboxes too:
the default walks the whole home at every start, and some CSI drivers
fail it.
The other volumes need no group: `/dev/shm`, a tmpfs, and the bridge's
emptyDir are writable by every user.
An annotation that does not parse fails the SCC too: PodReady False,
`NamespaceGroupsInvalid`, the pass ends with an error, and its backoff
retries.
Meanwhile the template is not touched and nothing starts. A stop is
never refused: spec.running or a claim off scales the Deployment to 0,
its replicas alone patched, and the pod's GPU share and CPU go.
An idle stop is decided by a pass that reads the session, which ends
early here: none is decided while the annotation does not parse.
The manager reads namespaces as metadata, from its cache, and keeps
their labels and these two annotations alone. A change of either wakes the namespace's
desktops.

### What an image needs

On OpenShift a Brave desktop without nestedSandboxes showed a cursor on
black: `unshare -U` failed under the runtime's default seccomp filter,
Brave's sandbox aborted, and deskube-app started it again every few
seconds. Nothing said why.

The image says what it needs, and its session checks it:

- `vdi.desku.be/needs` and `DESKUBE_NEEDS` hold the same list: spec
  fields that must be true, comma separated. The session reads the
  variable; whoever inspects the image reads the label.
- `nestedSandboxes` is met when `unshare -U true` succeeds.
- One unmet, the session writes `unmet-needs: <fields>` to
  `/dev/termination-log`, logs a line, and exits 1 before it starts
  anything. A name it does not know it logs and ignores: a later
  session may check it.

The manager reads it from the pod it already watches:

- The desktop container's termination message policy is `File`, the
  API server's default, spelled out; the path stays the default.
  `FallbackToLogsOnError` would bring any program's log lines into
  the status.
- The desktop container's latest stop, the current one or the last:
  the first line of its message, when it starts with `unmet-needs:`.
- Only fields in the manager's list pass, each once, as written:
  anything in the desktop can write that file.
- While the pod is not ready: `status.unmetNeeds`, PodReady False with
  reason `ImageNeedsUnmet` and a message that names the fields, phase
  Failed. Between two restarts the container runs a moment, and the
  phase stays Failed.
- A ready pod met them, whatever its last stop said. A new pod has no
  stop. Either empties the list.

Who acts on it:

- On phase Failed the door shows the first False condition's message
  to the desktop's person. That person may not set these fields: the
  owner fields policy refuses spec.nestedSandboxes to an owner, and
  the pool fields policy refuses it on a pool's desktop, which takes it
  from its class.
- So the message names an admin, and where: "the image needs
  nestedSandboxes: an admin sets it true on the desktop or its class",
  "on its class" for a pool's desktop.
- Granting it widens the pod: its own user namespace, an unmasked
  `/proc`, and on OpenShift the nested-container SCC.
- A forged report could steer an admin there. The admin checks the
  image's `vdi.desku.be/needs` label before granting it: the label is
  the image's word, the report the desktop's.

What the check misses: it proves `unshare -U` alone. An admin's
profile, `--sandbox-seccomp-profile`, that refuses `chroot` passes it,
and Brave's sandbox still aborts behind a black stream, unreported.
The managed profile allows `chroot`.

Neither the manager nor a door reads image configs from registries:
that takes pull secrets and a way out to every registry a class names.
The report comes after a first start, not before.

### Pairing

    VdiPairing spec, immutable:
      desktopName: alice-desk                 a VdiInstance in the namespace
      user:        alice                      the requester, the desktop's owner
      admin:       false                      true: an admin's, on a desktop with no owner
      pin:         "4693"                     the PIN Moonlight shows
      clientName:  laptop                     moonlight when empty

    VdiPairing status:
      phase:       Pending | Paired | Failed
      message:     why

The PIN lives on a request of its own, never on the desktop.
On the desktop, in spec.pairing until 2026-11-28, it was read by
whoever may read the desktop. Argo CD's UI shows each child's live
spec and status to whoever may view the Application, and masks only
Secret data. RBAC cannot hide one field.

Who may create one:

- The owner Role grants create on vdipairings, and no other verb.
  create takes no resourceNames, so it is namespace wide.
- The requester policy, `config/policy/vdipairing_requester.yaml`,
  holds `spec.user` to the requester's own username, on create.
  Nobody is exempt, admins included: a client paired with another
  person's desktop takes it over, and help desk access takes that
  person's consent.
- A policy cannot read the desktop. A pass serves a request only when
  its `spec.user` is the desktop's `spec.owner`. Another fails and is
  deleted; Sunshine is not asked, and its message names nobody.
- A desktop with no owner, a staff test or a bench, is paired by an
  admin, with `spec.admin`. The policy asks of its requester, of the
  authorizer, with their groups: create on desktops in the namespace,
  and update on this one, by name. A SubjectAccessReview from the
  manager would know `spec.user` alone.
- Update by name alone is not an admin's: a desktop deleted with
  orphans leaves its owner Role, and one made again under its name,
  with no owner, matches it until its first pass revokes it. No owner
  Role grants create, and the owner fields policy takes it for an
  admin's mark too.
- A pass serves an admin request on a desktop with no owner alone. On
  one with an owner, the admin's own included, it fails as another
  person's: a client paired there takes it over. A plain request fails
  on a desktop with no owner.
- Clients paired so are no one's: a first owner's pass lists and
  unpairs them, see An owner is set once. A pool's warm desktop an
  admin paired restarts for its first holder.
- A desktop a person will use names that person as owner, an admin's
  made for them included: `spec.admin` is for desktops nobody owns.
- The first VdiPairing, before 2026-11-08, had neither check: any
  owner paired with any desktop of a shared namespace.

Who may read one: admins, through roles aggregated nowhere. Owners
read none, their own included. A pending one pairs whoever presents
its PIN first.

The manager holds get, list, watch and delete on requests, update on
their status, and create. create only to grant it: RBAC lets the
manager write into the owner Role only what it holds. A request the
manager made would name the manager, which owns no desktop.
`TestManagerPairingVerbs` holds that list.

A request event wakes its desktop's pass, through a cached index on
`spec.desktopName`. Only creation and deletion: the spec is immutable,
and the status is the manager's.
Before anything else, as a pass may end early, at a missing class say:

- the newest open request it may serve is the one served: the owner's,
  or an admin's on a desktop with no owner. creationTimestamp
  counts in seconds; of two made in one second, the one no pass served
  yet came later;
- the others fail and go: another person's, an admin's on a desktop
  with an owner, a plain one on a desktop with none, or an older one,
  superseded;
- the served one fails and goes too ten minutes after it was made;
- the pass asks to come back by then, whatever ends it: the class
  watch alone would not.

Kept, a request holds its PIN for admins and wildcard accounts to
read, for as long as passes end early.
A desktop being deleted, or gone, fails all its requests.

The rest waits for a full pass, after the desktop's status is written:

- while the desktop is Ready, lists pending requests with
  `GET /api/pin` through the relay and submits the PIN to each with
  `POST /api/pin`. The first one Sunshine accepts is paired;
- ten minutes after `status.pairing.requestedAt`, fails the request,
  as Moonlight's own does;
- writes the outcome to the desktop's `status.pairing` by merge patch:
  a conflict there cannot lose an approval Sunshine accepted. Then
  the request's final phase, then deletes it. A final request is
  never served again, so its outcome reaches the desktop first.

`status.pairing.message` names no address, no user, and no client but
by the name its owner chose: Argo CD shows a declared desktop to
whoever may view its Application, past RBAC, and an address says
where a person is. The manager logs the paired client's name and
address, one line naming the desktop. An error's text may hold the
pod IP or the manager's user: the desktop gets a fixed phrase, and
the request, which only admins read, the error.

`status.pairing` names the request it is about, by name and uid, and
when it was first seen. A name alone would not tell a request made
again under the name of one already served; times count in seconds,
and could not either within one.

No grace before the delete: owners cannot read a request, an admin's
watch sees its final phase, and the desktop keeps the outcome. Kept,
a request keeps its PIN.

### What an owner may change

RBAC grants update by object, not by field.
Without more, an owner could set `image` and `nestedSandboxes` and run
anything under the nested-container SCC.
A ValidatingAdmissionPolicy in `config/policy` applies to updates of
VdiInstances by whoever may not create one in the namespace, asked of
CEL's `authorizer`.
Every spec field and `metadata.finalizers` must stay as they were:
the owner pairs with a VdiPairing.
`spec.running` too, on every desktop: a stop written there was put
back, after the pod and its session were gone. By the pool a pass
later on its own desktop, by Argo CD's self-heal on one in git.
The owner starts and stops it on a claim instead: see Declared
desktops.
So must `metadata.labels` and `metadata.ownerReferences`: a pool reads
from them which desktops are its own and who holds each.
Whoever may delete the desktop may change its finalizers and owner
references. The garbage collector may delete any desktop and create
none: held like an owner, it could not take its finalizer off a
desktop deleted in the foreground, and the desktop never went.
`className` too: a class brings an image and sandboxes of its own.
`placement` too: it can preempt pods and reach tainted nodes.
Admins and the manager can create, so the policy skips them.
Whoever it does hold writes only a desktop whose spec.owner is their
username. The owner Role names one desktop, but a platform may bind
update to a group, and an annotation is a restart: it ends another
person's session.
In every install, not only without owner bindings: a policy cannot
read the manager's flag, and one rule is one to test. Its cost: an
account that restarts desktops on patch alone now needs create.
Whoever may delete the desktop passes: the garbage collector writes
finalizers and owner references, and a delete ends the session anyway.
So does a write that changes nothing: the API server's storage
migration patches every object so, and holds neither verb.
The policy compares each spec field by name.
A unit test fails when a field of VdiInstanceSpec is neither compared
nor listed as owner mutable.
ValidatingAdmissionPolicy v1 needs Kubernetes 1.30.

### VdiClass

A kind of desktop an admin offers, cluster scoped, like a StorageClass.

    spec:
      image:           registry/desktop:tag     required
      imagePullPolicy: IfNotPresent
      imagePullSecrets: [{name}]                Secrets in each desktop's namespace
      resources:       {requests, limits}
      home:            {size, storageClassName}
      idleTimeout:     1h
      expose:          {type, webUI, browser, clipboard}   basePort and host belong to one desktop
      stream:          {encoder, keyboardLayout}
      nestedSandboxes: false
      placement:       {nodeSelector, tolerations, affinity, priorityClassName, runtimeClassName}

No status: nothing about a class needs reporting yet.

One function, `resolve`, works out a desktop's settings once per pass:
each field the instance sets, else the class's, else the default.
Every reader takes its result; reading `vdi.Spec` would miss the class.
basePort, host, owner and running exist on the instance only.

- expose, stream, home and placement merge field by field.
- resources come whole: a limit from one side under a request from the
  other is a pod the API server refuses.
- A placement field comes whole too: two nodeSelectors merged by key
  are a choice nobody made.
- webUI, browser, clipboard and nestedSandboxes are pointers, so false
  on an instance overrides a class's true. A class's browser or
  clipboard false holds: see Browser play.
- expose.type and home.size have no CRD default: a default reads as
  set on the instance and would beat the class. The operator applies
  NodePort and 20Gi.
- Port allocation resolves the other desktops too: a desktop that is a
  LoadBalancer through its class holds no NodePort window.

A field index on `spec.className` maps a class event to the instances
naming it, and to no other.
A change that alters the pod template restarts those desktops, each
when it has no session: see Changes and sessions.
home applies only to a claim not made yet.

A missing class: phase Provisioning, Ready False, reason
ClassNotFound, and nothing else touched. No requeue: the class watch
wakes the instance when the class appears.

So a class in use cannot go away. A second controller puts the
finalizer `vdi.desku.be/class-in-use` on a class while any instance
names it, and removes it once none does.
It watches instances and maps an update's old object too, so a class
an instance leaves hears of it.
Before removing the finalizer it lists instances past the cache: one
the cache has not seen yet would lose its class.
A class gone anyway, made before the finalizer or with it removed by
hand: its desktops keep their pods and report ClassNotFound, and
`running: false` still scales the Deployment to zero.
Cost: patch on vdiclasses. RBAC cannot narrow it to the finalizer, so
the manager could change any class. A test proves patch suffices and
update is not granted.

Placement goes to the pod as is. Unset is nil, as before placement
existed, so a desktop without one keeps its pod.
runtimeClassName is how a GPU runtime gets picked, or a VM one: see
VM isolation.

Cost: the manager gets, lists and watches every VdiClass. A class holds
no secret, only the names of pull secrets.
`config/rbac` has viewer and editor ClusterRoles. Owners get nothing.
The pool, claim and desktop viewer roles are aggregated, into `view`.
A desktop holds no PIN and no client address: `status.pairing` names
the request, the client's name and the outcome.
The client's name is the owner's choice, and every viewer reads it.
Its address may name a node's external IP, which `view` does not read
on Node objects: what every client dials, not a secret.
Not the pairing viewer: it would hand every viewer each pending PIN.
Aggregated into
`admin`, the editor roles would let every namespace admin name any
class, and have the manager bind a desktop to the nested-container
SCC. `TestOnlyReadIsAggregated` holds that.

### VM isolation

A RuntimeClass labeled `vdi.desku.be/isolation: VM` starts a VM per
pod; its desktops report `status.isolation: VM`, every other
`Container`.

Why a label on the RuntimeClass, not a field on the class:

- Whether a runtime starts a VM is a fact of the runtime, not of each
  class naming it.
- With a class field, a class naming kata without it would run in a
  VM while status said Container: no limits asked, sandboxes applied,
  the wrong price.
- With the label, every desktop on that runtime gets the tier, whoever
  wrote its class. Runtime neutral: any VM runtime takes it.

How the pass reads it:

- After `resolve`, before the base port: the RuntimeClass's metadata,
  from the cache.
- Missing: the pass holds, phase Provisioning, reason
  RuntimeClassNotFound. The tier stays the one last read, the one a
  pod still running has.
- VM, with settings a VM cannot honour: the pass holds, phase Failed,
  reason VMSettingsRefused.
- Holding makes and changes nothing; a desktop not meant to run is
  scaled to zero, as for a missing class.
- The message never names the RuntimeClass: it may be the class's,
  which an owner does not read. The log names it.

A VM desktop is refused:

- `nestedSandboxes`: the VM gives sandboxes; the user namespace,
  unmasked `/proc` and the SCC binding all follow that field, so all
  go with it.
- Without CPU and memory limits: Kata sizes the guest from the pod's
  limits.
- With a memory request below its limit: touched guest memory stays
  held on the node, so the scheduler must count it all. The bridge's
  memory request is raised to its limit in VM mode for the same reason.
- With an extended resource: no GPU reaches a VM yet.

SeccompFiltered is Unknown, reason VMBoundary: the pod keeps
RuntimeDefault for Pod Security admission, and whether the guest
applies it is the runtime's setting, which the manager cannot see.

Waking:

- A field index on `spec.placement.runtimeClassName`, on desktops and
  on classes.
- A RuntimeClass event wakes the desktops naming it, and those whose
  class does: its creation, its deletion, a label change.
- The watch is metadata only: the label and the name are all it reads.
- Cost: get, list and watch on runtimeclasses, cluster scoped, few.

### VdiPool and VdiClaim

Git holds a pool, never its desktops.
A person asks for a desktop with a claim, a live object, and the pool
makes the desktop for it.

    VdiPool spec:
      className:    desktop                   the VdiClass of its desktops
      seats:        10                        every desktop it holds, stopped and warm too
      warm:         1                         running ahead of claims, within seats
      assignment:   Personal | Shared
      subjects:     [{kind: User | Group, name}]   who may claim
      idleTimeout:  30m                       over the class's
      releaseAfter: 720h                      Personal only; unset never
      closed:       false                     true: no desktop for a new claim, no warm one

    VdiPool status:
      held, warm, free                        add up to seats, less the desktops being deleted
      inSession, ready, stopped, waiting      every count there from the first pass, 0 included
      conditions:   Ready, False with ClassNotFound

    VdiClaim spec:
      poolName:     design                    immutable; or desktopName, not both
      desktopName:  alice-desk                immutable, a declared desktop
      user:         alice                     immutable, the Kubernetes username
      running:      true                      the person's start and stop

    VdiClaim status:
      phase:        Waiting | Bound | Refused
      desktopName:  design-alice
      position:     2                         while it waits for a seat
      lastUsed:     time                      where releaseAfter counts from
      releaseAt:    time                      when releaseAfter takes it; absent while nothing would
      message:      why it waits or was refused

Stop is not power.
A person's start and stop, and the idle stop, are written on the
claim, which nobody declares in git.
The pool carries the claim's `running` to the desktop: a pool's
desktop is never in git either.
A desktop declared one by one takes its claim's `running` without it
being written anywhere: see Declared desktops.

A pool's desktop is a VdiInstance:

- controlled by the pool through its owner reference, so deleting the
  pool would delete it, home included: see Deleting a pool;
- labeled `vdi.desku.be/pool`, and `vdi.desku.be/claim` and
  `vdi.desku.be/claim-uid` once held. The UID, not the name: a claim
  made under the name of a deleted one gets no desktop of its
  predecessor;
- `className` and `idleTimeout` from the pool, `owner` and `running`
  from the claim. The pool writes those four and leaves the rest:
  the window, and nothing else: only the manager may write more;
- named `<pool>-<user>` when made for a Personal claim, the user as a
  DNS label. A username the label cannot spell whole, or that is too
  long, ends in 8 hex digits of its SHA-256, so two people never
  share a name. A name already taken, by a desktop made by hand or by
  another pool, falls back to a generated one;
- named by generateName `<pool>-` when warm or Shared.

The desktop's labels are the record of who holds it; the claim's
status follows them.
So the owner policy holds labels and owner references: an owner who
dropped the claim label would see their desktop, paired with their
Moonlight, handed to the next person.
The pool counts a desktop only when it controls it: the pool label on
a desktop made by hand is no proof.

The owner policy skips whoever may create desktops, and that was not
enough. A desktop editor who held none of what an owner is granted:

- relabeled a held desktop to their own claim's name and UID: the
  next pass handed it, its home and its paired clients to them, named
  them its owner, and the owner Role gave them its admin Secret;
- made a desktop with the pool label and a controller reference to
  the pool, whose UID the view role reads, of any image: the pool
  took it for warm and handed it to the next claim;
- changed the image of a pool's desktop under its person.

Kubernetes' own check of owner references stops none of it: any
reference passes on create, and on update it asks delete, which
editors hold.
The pool fields policy, `config/policy/vdiinstance_pool_fields.yaml`,
applies to create and update of desktops, by anyone:

- the pool, claim and claim-uid labels, and a VdiPool owner reference,
  are set, changed or removed only by whoever holds `seat` on the pool
  named: the manager. Claim labels with no pool label name no pool:
  they take `seat` on every pool of the namespace, which only the
  manager holds, and it writes none such;
- the spec of a desktop a pool's label or reference names changes
  only by them too.
- the garbage collector drops the reference of a pool deleted with
  orphan propagation. It adds none, and nobody else drops one.
  It is named, `system:serviceaccount:kube-system:generic-garbage-collector`:
  a role of its verbs, delete and no create, is no proof. Dropped by
  such a role on a live pool, a held desktop was no longer the pool's
  to serve: the pool made its person a second desktop, while the
  first kept their home and owner Role.
  The bootstrap policy binds the collector's role to that service
  account, and kube-controller-manager runs it so with
  `--use-service-account-credentials`, which kubeadm and OpenShift's
  kube-controller-manager operator both set.
  The deletion policy refuses a pool's deletion while it holds a
  desktop, so the collector orphans warm desktops alone.
- `metadata.finalizers` of a pool's desktop change only by the manager,
  and by whoever may delete the desktop removing those a delete put
  there, foregroundDeletion and orphan: that only completes a delete
  they could have sent in the background. A finalizer an editor added
  to a held desktop hung its foreground delete at give back: the seat
  stayed leaving and the home stayed. The owner fields policy holds
  them for owners, not for whoever may create desktops. Annotations
  stay free.
  Not by the collector's name: a controller manager without
  `--use-service-account-credentials`, upstream's default, runs every
  controller as `system:kube-controller-manager`. Read by name, its
  collector hung every give-back, Argo CD's foreground prune of a
  pool, and a namespace deletion that held such desktops. Its name
  is kept for dropping a VdiPool reference alone.

`seat` is a verb on pools only this policy reads, and only the
manager's role grants. It changes nothing else, so the manager holding
it gains no right: `TestOnlyTheManagerSeats` fails when any other role
of `config/rbac` holds it.
A wildcard holds it too: `*` on vdipools, as cluster admins and Argo
CD's default application controller hold. Code cannot tell such an
account from the manager. README asks that the account a GitOps tool
applies with hold no `*` there, or git's authors could relabel, plant
and edit a pool's desktops through it.
Not `assign`: the claim editor role holds it, to start, stop and
release other people's claims. With it a claim admin relabeled alice's
desktop to a claim of their own, and took her home, her paired clients
and, with the web UI, its admin Secret; or changed its image. For the
same reason the owner grants policy does not take `assign` for the
manager.
The manager names one pool alike in a desktop's label and reference.
The policy asks `seat` on that one, and refuses names that disagree:
an authorizer check per name exceeds CEL's cost limit at four.
A unit test fails when a spec field is neither compared nor the
owner's.
Cost: no admin, but a cluster admin, edits a pool's desktop or adds a
host to it. They change the pool or its class instead.

One pass serves a whole pool, so two claims never race for a seat.

- Claims are served by creationTimestamp, then name.
- One desktop per person: among a user's claims the one that holds a
  desktop wins, else the oldest. The others are Refused. Timestamps
  count in seconds, so "oldest" alone could move a desktop between
  two claims made in one second.
- A claim without a desktop takes a warm one, a ready one first.
  Else a new one is made while held, warm and leaving desktops are
  under seats. Else it waits, and reports its position.
- Then warm desktops are made or deleted to reach `warm`, never above
  seats.
- A desktop whose claim is gone is deleted. That is how a desktop is
  given back.
- Seats lowered: held desktops stay, warm ones go first, and nothing
  is bound while held is at or above seats.

The pass reads the cache.
When it would bind, make or delete a desktop it reads claims and
desktops again past the cache and decides on that: a stale read hands
a desktop out twice, makes one too many, or deletes a home under a
claim the cache had not seen.
Binding patches the desktop with its resourceVersion, so two passes
cannot give one warm desktop to two claims.
The claim list is not indexed: a pass lists the namespace's claims.

Warm desktops stay up.
The instance controller exempts a pool's desktop that no claim holds
from the idle stop and keeps no `lastActive` on it: nobody is there to
be idle.
The idle clock starts when a claim takes it; with the old
`lastActive` a desktop warm for an hour would stop the moment it is
handed over.

Idle stop, for a desktop a claim holds: the instance controller
writes the claim, Personal `running: false`, Shared a delete.
It first checks that the claim's status names the desktop.
Only the manager writes that status; a label alone is no proof.

releaseAfter deletes a Personal claim whose desktop saw no session for
that long.

The clock does not run while the claim wants the desktop running and
the desktop is not Ready.
A bad class image, a lost node, a crash loop are not its person's
doing: nobody loses a home for a desktop they could not use. The seat
stays held, and the pool's status shows it not Ready.
The clock starts again when the desktop gets Ready, or when its
person stops the claim.

When it runs, the clock is the latest of three times.

- The claim's `status.lastUsed`. The pool sets it to now when the
  claim gets its desktop, and when the claim's generation moves: its
  user, or the idle stop, started or stopped it. So a desktop nobody
  used yet counts from when the claim got it, and a stopped one from
  when it was stopped.
- The desktop's `status.lastActive`, its last session. It is live
  while the desktop runs and cleared when it stops, so that the idle
  clock restarts on resume: once stopped, the claim's stamp is what
  is left.
- The time the desktop's Ready condition turned True, while the claim
  wants it running: a desktop back from days without its node counts
  from its return, not from the session before.

Why it is read this way:

- The stamp is written with observedGeneration, in one patch. A pass
  that fails stamps again, later, never earlier.
- A stop is dated by that stamp, not by when Ready turned False: a
  desktop that lost Ready days before its person stopped it would be
  dated from then, and its claim and home deleted on the next pass.
  Ready turning True is another matter: it is when the desktop could
  be used again.
- Not Ready is read from the phase, not from the condition. A desktop
  that is stopping has dropped its lastActive, and its condition
  stays True for as long as its pod. Stopped on the desktop by an
  admin's hand, with the claim still asking for it, it would be dated
  from the claim's old stamp for those seconds, and taken.
- On the claim, not on the desktop: the claim is the person's side.
  When the pool makes a desktop again for a claim, the clock restarts
  there, and nothing of the lost desktop dates the new one.
- Only the pool writes the claim's status.
- Before it deletes the claim the pass reads claim and desktop past
  the cache and, when the desktop is Ready, asks Sunshine again, as a
  pod change does. A session, no answer, or a claim its user wrote
  meanwhile, keeps the claim.
- Cost: a desktop that never gets Ready holds its seat until its
  person stops or deletes the claim, or an admin does.
- Cost: every return to Ready restarts the clock, a probe that failed
  once included. A desktop that flaps is released late, not early.

Giving back is deletion, in the foreground.
The desktop stays, being deleted, until garbage collection has
removed what it owns, its pod and its home included. Until then it
keeps its seat and its name.
In the background the desktop would be gone at once, and the next
person's pod would start beside the old one for its grace period: one
pod more than the seats, and one left Pending where a GPU is the
limit.
A desktop the pass is about to delete counts the same way: nothing is
made in its place in that pass.
A person who claims again while their old desktop goes gets a
generated name: theirs is still taken.
Cost: the garbage collector must take its finalizer off the desktop.
The owner policy lets it; a cluster whose collector is stuck keeps the
seat taken.

A desktop deleted by hand goes in the background, and may be made
again under its name before its home is collected.
Mounted by the new desktop, the old home would vanish under it when
collection reaches it.
ensureHome refuses a home another desktop controls and reports
HomeApply until it is gone. The Deployment comes after the home, so
the old pod is not kept either.

Deleting a pool.
Its desktops, Role and RoleBindings carry its owner reference: they
would go with it, the desktops' homes included.
A prune by Argo CD, or any delete, would take people's files as a
side effect.
So a pool that holds desktops is not deleted. Its people give them
back, or an admin deletes its claims, first: destroying people's files
takes an explicit act on each.

The deletion policy, `config/policy/vdipool_deletion.yaml`, refuses a
delete while `status.held` is above 0.

- Held counts the claims Bound, stopped ones included.
- Warm desktops and waiting or refused claims hold nobody's files and
  do not count.
- A pool no pass has served has no status, and goes.
- Only the manager writes status: the shipped roles read it.
- Nobody is exempt by a verb, cluster admins included.
- An orphaning delete is refused too: it would leave desktops nothing
  counts, and claims no pool serves.
- The message names the pool, what it holds, and the next step: set
  spec.closed, delete its VdiClaims, then the pool.
- A finalizer would not hold. Argo CD prunes in the foreground, and
  the garbage collector deletes the dependents of a pool deleted in
  the foreground first, whatever other finalizer it carries. It would
  also cost patch on pools.

The carve-out: a namespace being deleted,
`namespaceObject.status.phase == 'Terminating'`.
Everything in it goes anyway.
The namespace controller deletes in no order. Refused, it would wait
on the manager to count the claims it deleted, and forever were the
manager gone.
A variable, not a matchCondition: those get no namespaceObject.
The policy reads the namespace from the API server's cache: the first
deletes may be refused, and the namespace controller tries again.
A spec plays the namespace controller and the garbage collector:
pools, claims or desktops first, and with the manager gone, the
namespace empties.

The count is written before the bind.
Written after, a delete that read the old count would pass, and the
garbage collector take the desktop just given: a warm one is ready to
dial the moment it is handed over.
A pass that gives a desktop to a claim first writes `status.held`,
with the pool's resourceVersion as a precondition.
The API server checks a delete against the pool as stored, in one
compare and swap. So one of two:

- the count lands first, and the delete is refused;
- the delete lands first: the pool is gone or being deleted, the
  write fails, and nothing is bound.

The write is sent even when the count stands: the cache may hold a
count the pool no longer has, and only the lock tells.
What is left: a claim not yet seen when its pool goes. It holds
nothing, and waits, "VdiPool <name> does not exist".

`spec.closed` is how a pool is emptied for good.
Without it, an admin who deletes claims races people who claim again:
emptying `subjects` does not stop those entitled elsewhere, and
`seats` cannot go below 1.
Closed, the pool gives no desktop to a claim that holds none, and
keeps no warm desktop. Those that hold one keep it, and their start
and stop.
Enforced where claims are seated, not at admission: a claim on a
closed pool waits in its place in the queue, as on a full pool.

Once a pool is gone the controller deletes its claims, after reading
past the cache that it is: claims carry no owner reference, people
make them.
Under the policy those are the waiting and refused ones, unless the
namespace goes too.
A claim no pool ever saw, `status.observedGeneration` unset, is kept
and waits: its pool may be yet to come.
A claim whose desktop outlived the pool is kept too, and says the
pool is gone: the claim is its person's record of the desktop.
A desktop outlives its pool

- orphaned, where the policy is not deployed, or once a cluster admin
  wrote the count;
- for as long as the garbage collector takes.

The claim goes on the pass after its desktop does. A collected desktop's
deletion wakes its pool by owner reference; an orphaned one's does
not, and its claim waits for its person or an admin.

Costs:

- `status.held` falls on the pass after the claims go. With the manager down a
  drained pool waits for it, unless its namespace goes.
- One more status write for each pass that binds. On a cache behind
  the pool, the bind waits a second.
- A pass that fails after the count leaves it high until the next: the
  pool is refused a little longer.
- A pool deleted and made again within the same moment may serve
  claims of its predecessor.
- The API server's cleanup of a deleted CRD asks no admission policy:
  deleting the VdiPool CRD deletes every pool, and their desktops.

Entitlement, for a pool with subjects:

- a Role `<pool>-users`, `use` on that pool by name, and a RoleBinding
  of the subjects to it;
- a RoleBinding `<pool>-claims` of the subjects to the shipped
  ClusterRole `vdiclaim-user-role`: create, get, list, watch, update,
  patch and delete on the namespace's claims.

RBAC names no claim before it exists, so it cannot keep a person to
their own. The claim policy does, see below.
A pool without subjects gets none of the three: its users are
entitled by RBAC granted elsewhere, by a platform for its own users.
A binding of nobody would still say DeskuBe decides who they are.
When the list is emptied the pool deletes what it made, and no other
object of those names.

RBAC lets the manager hand out only what it holds, or what it may
bind.
- The claim verbs: it holds `bind` on that one ClusterRole, by name,
  and so neither `create` nor `update` on claims. It makes no claim.
- `use`: a ClusterRole cannot name one pool per namespace, so `use`
  takes a Role, and the manager must hold what it writes into one.
  It holds `use` on pools for that alone. Without `create` on claims
  it buys nothing.
- kustomize prefixes the ClusterRole's name, not the one in the
  manager's rule. Both spell `deskube-vdiclaim-user-role`, and a unit
  test holds them to the prefix of `config/default`. Deployed under
  another prefix, change the rule and pass `--claim-user-role`.
- A binding keeps its role for life: told another role, the manager
  deletes the binding it made and makes it again.

The subjects policy, `config/policy/vdipool_subjects.yaml`, applies to
create and update of pools.
The manager binds whoever `spec.subjects` names, with its own rights.
Unchecked, the right to edit a pool was the right to entitle anyone
to the pool and to every claim verb of the namespace: the manager as
a confused deputy.
Setting or changing the list takes what RBAC asks of whoever makes a
RoleBinding, asked of the authorizer:

- `create` on rolebindings in the namespace;
- what the bindings grant: `use` on this pool, by name, and each verb
  of the claim user role on the namespace's claims.

A namespace admin, who may create RoleBindings and holds nothing of
DeskuBe's, is refused: they would grant through the manager what RBAC
refuses them to grant.
An emptied list counts as a change. Any other field, and a pool whose
list stays as it was, takes no more than the right to write pools.
RBAC also takes `bind` on a role in place of holding its verbs. The
policy asks for the verbs alone: the role's name carries the prefix a
deployment chooses, which a policy cannot know, and the verbs are the
same under any prefix.
Cost: someone who holds `bind` on the role and not its verbs is
refused here, where RBAC would let them bind.
A unit test fails when the verbs the policy asks for and those the
role grants differ.

The shipped pool editor role carries `use`.
An admin bound to it and to the claim user role, who may create
RoleBindings, then sets subjects with shipped roles alone. On create
the pool does not exist yet: only a rule that names no pool grants
`use` on it.
What the verb brings its holder besides:

- with the claim verbs, a desktop of their own from the pools they
  edit, whether the subjects name them or not. Seats and one desktop
  per person hold for them as for anyone;
- nothing in another's name, which takes `assign`;
- nothing without the claim verbs: only the two policies read `use`;
- as with any right, RBAC lets them grant it on.

They could already stop and delete the claims of a pool they may
delete, given the claim verbs.

The claim policy, `config/policy/vdiclaim_entitlement.yaml`, applies
to create, update and delete of claims.

- `spec.user` is the requester's username.
- The requester holds `use` on the named pool.
- An update keeps every spec field but `running`, and the finalizers.
  The same unit test as for owners fails on a spec field left out.
  Labels and annotations stay free: `kubectl apply` writes one, and
  nothing reads them.
- A delete is by the claim's user. RBAC grants delete on every claim
  of the namespace; this is what keeps one person off another's.
- Whoever holds `assign` on the pool skips all four. The manager holds
  it: that is how the policy tells it from a person. It holds no
  `create` on claims, so it claims for nobody.
- Whoever may delete the pool may change and delete its claims, not
  make one. The namespace controller empties a namespace that way,
  and the garbage collector takes its finalizer off a claim deleted
  in the foreground. Neither holds a verb of DeskuBe's.
- Status writes go to the status subresource and are not matched.
- A claim on a declared desktop takes the desktop in place of the
  pool: update on the desktop in place of `use`, delete on the desktop
  in place of delete on the pool. See Declared desktops.

The manager's cache holds pools and claims whole, as it does
instances: claims are made by people and carry no label.
The Role and RoleBindings carry `app.kubernetes.io/managed-by`, or the
cache would not hold them.

Not done:

- A subject removed from a pool keeps the desktop they hold, and the
  owner Role on it, until their claim is deleted or releaseAfter runs.
  They lose the claim verbs with `use`, so giving back is an admin's
  to do unless something else grants them.
  The pool does not look at entitlement after a claim is bound. A
  SubjectAccessReview for `use`, per claim, would catch a removed
  User. Not a Group: the review needs the user's groups, which only
  their requests carry.
- A Shared claim stopped by its user holds its seat until deleted.
- Nothing ran on a cluster. envtest runs no garbage collector: that a
  deleted desktop's home goes, and a deleted pool's desktops, rests on
  their owner references.

### Declared desktops

Git declares power; people's use is live only.
A desktop declared one by one, a VdiInstance in git with spec.owner,
takes its owner's start and stop from a claim that names it in
`spec.desktopName`, as a pool's desktop takes them from its claim.

- It runs while its spec.running and the claim's both say so. With no
  claim it runs as declared.
- releaseAfter stays a pool's: a declared desktop is never released.
- Deleting the claim leaves the desktop as it was. While a claim holds
  it stopped, the stop is kept in `status.idleStopped` too, and stays
  once the claim goes: `oc delete vdiclaims --all` would otherwise
  start every stopped desktop. A desktop that never had a claim runs
  as declared.

The idle stop writes no desktop's spec.running, of any desktop.
Written there, Argo CD's self-heal put it back, and started the
desktop again.

- With a claim, it writes `running: false` on the claim, as for a
  Personal pool's desktop.
- With none, it records `status.idleStopped` and the next pass scales
  the pod to 0. A claim that holds the desktop clears it: one with
  `running: true`, made or set by the owner, wakes it.
- spec.running false, as a pass sees it, clears it too: the declared
  power turned off and on again is how a desktop without an owner
  wakes.
- No other change to the spec clears it. Read from any change, one
  commit bumping the image of many desktops started every stopped one
  at once, the mass start a stopped claim deleted no longer makes.
  Cost: an admin's power cycle from git takes two syncs, off then on.
  An off and an on that Argo CD writes back to back, before a pass
  sees the off, start nothing.
- Only the manager writes the status. A pass reads it before the
  Deployment, so the stop holds across passes and restarts.

A policy cannot read the desktop, so the checks split.
At admission, the claim policy:

- spec.user is the requester's own;
- the requester may update the desktop. The owner Role grants it by
  name: a stranger in the namespace cannot make the claim at all. A
  group's member can, see No owner bindings: the manager refuses it.
- whoever may assign on every pool of the namespace acts for anyone.
  The claim editor role grants that, and the manager holds it.
- whoever may delete the desktop may change and delete its claims.

The manager, on each pass of the desktop:

- the claim's user is the desktop's spec.owner. An admin passes
  admission for anyone, a first owner may come after the claim, and
  a desktop may be made again under its name for another;
- the desktop is no pool's: two claims would start and stop it;
- of the owner's claims the oldest counts, unless a younger one holds
  the desktop already: creationTimestamp counts in seconds.

Every other claim is Refused, and says why.
The claim that holds a desktop whose spec.running is false says it is
powered off there, and that an admin turns it on. Before claims, the
idle stop and owners wrote that false; the operator does not undo it,
since a power off git declares reads the same. README has the
upgrade's one listing and patch.
A claim whose desktop does not exist waits, "VdiInstance <name> does
not exist": it may be yet to come.
The status is the manager's alone to write, as for a pool's claims.

The owner of a desktop no pool controls is bound to the claim user
role by the RoleBinding `<desktop>-owner-claim`, as a pool binds its
subjects. The manager holds bind on that role and no claim verb more.
Not `-claims`: a pool named `<desktop>-owner` binds its subjects under
that name.
A pool's desktop's owner is not bound: they claim from the pool, with
what its entitlement grants. Bound twice they would keep the claim
verbs after their removal from the pool's subjects.
Cost: the owner can list every claim of the namespace, as a pool's
users can.

A desktop finds its claims through `spec.desktopName`, indexed in the
manager's cache: a pass reads its own claims, not the namespace's.
The CRD declares the field selectable, so the API server answers the
same field selector, from Kubernetes 1.31. The manager reads claims
through its cache only, so it needs no such version.
The claim watch maps a claim to the desktop it names; a claim on a
desktop wakes no pool. As the claims of a pool named "" they would
pass for the claims of a pool that is gone, and be deleted.

### Who may name an owner

The manager binds spec.owner to the owner Role and, on a desktop no
pool controls, to the claim user role, with its own rights.
Unchecked, the right to write a desktop was the right to grant anyone
update on it, its admin Secret, and the claim verbs of the namespace:
the confused deputy the subjects policy closes for pools.

The owner grants policy, `config/policy/vdiinstance_owner_grants.yaml`,
applies to create and update of desktops. Setting the owner takes
what RBAC asks of whoever makes a RoleBinding, asked of the
authorizer:

- `create` on rolebindings in the namespace;
- what the owner Role grants: get, update and patch on this desktop,
  by name;
- get on its admin Secret, by name, whether the web UI is on or not:
  a class can turn it on later, and the Role follows at once;
- create on vdipairings in the namespace;
- on a desktop no pool controls, each verb of the claim user role on
  the namespace's claims. The verbs, as for pools: the role's name
  carries a prefix the policy cannot know.

A set owner never changes: a CRD rule refuses it to anyone, before
any policy.
A unit test fails when the verbs asked and those ownerRules and the
claim user role grant differ.

The manager names the owner of every pool's desktop, and holds bind
on the claim user role, not its verbs.
On a pool's desktop the policy asks no claim verb because the manager
binds none there: no exemption, the policy asks what is granted.
A pool's desktop is one with the pool label, or a VdiPool controller
reference of any version of the group. Only the manager, which holds
`seat` on the pool, writes either, see the pool fields policy above,
so neither is forged.
Losing both grants the claim verbs, so the policy asks for them then
too, with the owner unchanged.
The label alone counts: a desktop orphaned with its pool keeps it.
It stays the pool's for the policies alone: its owner gets no claim
verb from it, and the garbage collector that orphans it is asked
none. The pool serves only the desktops it controls, so an orphan is
no longer counted, seated or released by it. Read by the reference alone, its orphaning
was refused, and the pool stayed deleting until that desktop went.
The two must read the same desktops as a pool's: pooledBy in the
controller reads them so, and a unit test holds it.
What else the manager holds that the policy asks, it holds anyway:
create on rolebindings, get on Secrets, update and patch on desktops,
and create on vdipairings, held to grant it.

`assign` on pools was the other way out, and is not taken: the claim
editor role holds it too, and it would let its holders skip every
check on any desktop that names a pool.

### No owner bindings

A platform may refuse RoleBindings to User subjects. `ensureOwnerRBAC`
failed there on every pass, before the status said Ready.
`--owner-bindings=false` makes none, and deletes those made before.

- Deletes alone: the platform's refusal covers create and update. The
  sweep at start labels what an older manager left; under the flag it
  deletes the owner's instead, as labeling one would be refused, and
  end the sweep before the sandbox identities.
- The owner's own binding deleted keeps `status.pairing`: it is theirs.
- People hold `config/rbac/vdiinstance_user_role.yaml` through a
  group: ownerRules with no name, and the claim user role's verbs.
  `TestInstanceUserRole` holds it to both. Not aggregated: who has
  desktops is a grant per namespace.
- No get on admin Secrets, which a group would hold on everyone's.
- get, update and create by RBAC then prove nothing of ownership.
  What reads spec.owner in their place:
  - a write to the desktop: the owner fields policy;
  - a claim: the manager, `desktopClaim`. Refused, it moves nothing of
    the desktop, and names no person;
  - a pairing request: the manager, `servable`. Failed, Sunshine not
    asked;
  - the door: `desks.desktop`, before every act, each stream's re-check
    and each clipboard call, and its list, by the cache's owner index.
- A member reads what get gives: any desktop they can name, and every
  claim. The door shows them less.
- `vdiinstance-owner-grants` asks as before: it cannot read the flag.

### An owner is set once, and gets no clients they did not pair

Sunshine keeps paired clients in the home,
`$HOME/.config/sunshine/sunshine_state.json` as desk-session sets it.
A declared desktop given another owner in place kept its home:
unremoved, the former owner's laptop streamed and controlled the new
owner's sessions.

spec.owner is now set once. A transition rule on VdiInstanceSpec
admits unset or "" to a user, and no other change, for everyone,
cluster admins and the manager included. Another person gets a new
desktop, under another name in git: a fresh home. The rule tests ""
with size(): gofmt turns two apostrophes in a doc comment into a
smart quote.

A home a desktop deleted with orphans left goes to its own owner
alone, below. So one case is left of clients the owner did not pair:
a first owner, on a desktop where an admin paired clients, by hand or
with an admin request. A mark that changed with the admin Secret's
key is another, below: whose clients they are is then unknown.

`status.clientsOf` is whose clients Sunshine holds, as a mark: the
first 128 bits of an HMAC-SHA256 of the owner's name, keyed by
`clients-key` in the admin Secret. Never the name: the namespace's
viewers read the desktop, and Argo CD shows a declared one past RBAC.
The admin Secret is made before the first comparison, which needs the
key. Every comparison is between marks; no condition or message names
anyone. `before-owner`, which no hex mark equals, marks the clients a
first owner's list found. While clientsOf is set and differs from
`spec.owner`'s mark:

- before any step that may end the pass, right after the revoke of
  a former owner's bindings, a NetworkPolicy admits no one: the
  manager reads serverinfo and calls the admin API through the relay,
  see The relay. A pod made before the relay admits the manager on
  those two ports until it is replaced;
- once StreamingReady, the operator calls `POST /api/apps/close`,
  which ends every stream, `POST /api/clients/unpair-all`, then
  `GET /api/clients/list`, and goes on only on an empty list. The
  three are in the pinned Sunshine, v2026.1107.185223, at f787dcf;
- still closed, the operator changes Sunshine's admin password with
  `POST /api/password`, which stores and reloads it, no restart:
  whoever paired those clients may have read it with the web UI on.
  The new one goes to the admin Secret under `pending` first, then to
  Sunshine, then becomes `password` in one write that drops the old
  one. A crash before Sunshine has it leaves `pending`, which the next
  pass reuses. One after leaves Sunshine refusing `password`: on any
  pass while `pending` is there, a refused login tries it, and the
  Secret takes it; with no unpair under way, a `pending` Sunshine
  never got goes. The pod mounts `password` alone;
- then the condition reads Restarting, and the next pass stamps the
  pod template with `vdi.desku.be/unpaired`, the time the desktop
  closed: whoever may read pods reads it, so no name. Recreate replaces
  the pod, session or not, once per unpair. Closing the app ends the
  stream, not the programs a client started: they could watch the next
  screen, pair a client through the admin API on 127.0.0.1, which no
  NetworkPolicy covers, rewrite the app list, or kill Sunshine. Until
  the new pod nothing asks the old pod's Sunshine anything: one whose
  container restarted on the old password cannot lock the manager
  out;
- once the pod carrying the stamp is Ready, its Sunshine takes the
  new password, and it lists no client, one a program of the old pod
  paired in between unpaired, the unpair is done. Every reason on the
  way is Restarting: another would start the unpair over;
- a login Sunshine refuses, with no `pending` to try, restarts the pod
  once per unpair, reason RestartingForLogin: the new pod mounts the
  current password, and the unpair starts over on it. Its stamp is the
  closing time with `-login`: that time stays while the desktop stays
  closed, and the rotation's restart, later in the same unpair, would
  otherwise change nothing;
- then clientsOf takes `spec.owner` in a version checked write, and
  only after it the NetworkPolicy reopens: reopened first, a lost
  write would close the app again, the owner's session in it;
- Ready is False with reason UnpairPending, and the condition
  UnpairPending carries a fixed phrase: an error's text may hold the
  pod IP, and goes to the log;
- the served VdiPairing waits;
- the owner Role grants get on the admin Secret only once clientsOf is
  `spec.owner` and the desktop is open: bound in the pass that closes
  it, the owner read the password the unpair still had to change;
- the condition True keeps a first owner's desktop closed until its
  list is read.

The admin password mounts by subPath, one file the kubelet never
refreshes: a rotated password reaches no running program, and the
restarted pod mounts it fresh.

Deleting the admin Secret changes the key, so the mark, and Sunshine
keeps the old password: every login is refused. The restart above
gives the pod the new one, and the unpair runs, its own restart
included: two in all, and the owner pairs again.

A desktop deleted with orphans leaves its home to a desktop of the
same name: Sunshine's state, and the former owner's files, autostart
entries, dotfiles and user units, which would run in the next owner's
session. The unpair cleans no home. The manager writes on the home
`vdi.desku.be/clients-of` the same mark as clientsOf, while the
desktop is open: a name would show to whoever may read volumes, view
included. A home under its name the desktop does not control, read
past the cache until its first full pass:

- marked with the owner's mark, made with the current key: taken,
  clientsOf the owner's, no unpair, no restart;
- marked otherwise, the key gone with the admin Secret, any mark to a
  desktop with no owner, or no mark: refused, failing closed. The pass
  revokes the former owner's bindings, settles the claims, writes a
  closed NetworkPolicy, which admits nothing before a window, a
  former pod still on the home included, and ends there: no
  Deployment made or taken, the home and the admin Secret untouched,
  clientsOf not read from the home. PodReady, reason HomeRefused, and
  Phase Failed tell an admin to delete the home, and the Deployment
  that still mounts it, for a fresh one, or to make the desktop again
  for its owner. Every pass while refused ends there; an orphaned
  home's deletion wakes no desktop, so it looks again every 30
  seconds. A policy it cannot write fails closed: the former
  Deployment, no controller and managed by DeskuBe, is scaled to zero
  by a replicas patch, no owner reference changed, and the condition
  says so, or that the former desktop may still take clients when
  that fails too. Deleting the policy would fail open: a pod no policy
  selects takes all traffic;
- unmarked, but taken by a full pass of this desktop before marks,
  when a taken home got no controller: kept, and listed first when
  the desktop has an owner, as a first owner's. A desktop made again
  has had no full pass, observedGeneration still 0, and a refused one
  never gets one: whoever may patch volumes cannot open it by
  stripping the mark.

Unmarked is otherwise no one's known: from before marks, from a
desktop with no owner, or stripped. An admin who wants its files
copies them out, then deletes it.
Whoever may read the admin Secret and patch volumes can write the
owner's mark with its key; they could already plant a client in the
home directly. The README says: no tenant `edit` in a namespace that
holds others' desktops.
A taken home gets the desktop as controller, and goes with it.
Every child a former desktop left is taken the same way. OpenShift's
OwnerReferencesPermissionEnforcement lets only who may delete an
object change its owner references, so the manager holds delete on
every kind it makes, NetworkPolicies included: without it the pass
failed at the policy, and the former pod's stayed open.
`TestManagerDeletesWhatItAdopts` holds that. Delete on policies adds
no power: update already rewrites any.
The admin Secret a former desktop left keeps its password and key
only with a home its owner's mark names, taken along. With a fresh
home it gets new ones: whoever owned it may have read them, and the
new Sunshine would start on them. So does one a deleted desktop still controls:
SetControllerReference matches the name, not the UID, and would hand
it over.

clientsOf moves from empty, or at the unpair's end.
Empty, with an owner, it is a first owner, and an admin may have
paired clients, by hand or with an admin request. Sunshine's list
comes first: none, clientsOf takes the owner at once, the desktop
never closed, so a warm desktop's bind stays instant; any, clientsOf
takes `before-owner` and the desktop closes, stored in one write
before any stream ends, and the unpair path runs to its end. Left
empty, a retry that listed none, the clients gone, opened the desktop
with no new password and no restart. While Sunshine does not answer,
the first step closes it, a pass a missing class ends included, until
it runs and is listed. The UnpairPending condition, True, keeps it
closed across passes.
A desktop no pass of this operator wrote UnpairPending on takes its
owner as is, stored at once: a new one, whose Sunshine never ran, one
on its owner's own home, and one from before clientsOf, whose clients
are taken for its owner's. An admin request leaves no such desktop:
its pass stores the condition before Sunshine is asked. A pool never
gives a held desktop to another person: release deletes it, home
included.

### What a manager before labels left

A manager before 2026-11-08 made a desktop's children without
`app.kubernetes.io/managed-by`, and the cache never holds them.
A pass labels the children it writes, through createOrUpdate, but
three it may only delete: the owner's Role and bindings, `<desktop>-owner`
and `<desktop>-owner-claim`, and the sandbox identity, ServiceAccount
and RoleBinding `<desktop>-desktop`. Unseen, a former owner kept their
binding, and a desktop turned from sandboxed kept its identity.

A sweep labels those once, at manager start: one read past the cache
per kind, Roles, RoleBindings and ServiceAccounts without the label,
a page of 500 at a time. It labels only what a desktop controls under
the names it gives them, and nothing of another's of the same name.
Labeled, they reach the cache, and each wakes its desktop, whose pass
then revokes or deletes them as it does any.

- On the leader alone, once the cache has synced: it writes.
- It fails on what the API server answers, and tries again, from a
  second up to a minute apart, until it succeeds or the manager
  stops. Until then a former owner whose binding was left unlabeled
  keeps it, and nothing else changes.
- It needs no right more: the manager lists and patches all three
  kinds already.
- Read per pass instead, as before, it cost two uncached reads for
  every desktop without an owner, every pass, for good: about 7 a
  second at 100 such desktops. The set it serves is finite.
- Pools came on 2026-11-28, after labels: no pool's desktop needs it.
- A desktop deleted with orphans leaves its bindings with no
  controller, and the sweep never labels them. A desktop made again
  under its name reads both owner binding names past the cache until
  its first full pass, `status.observedGeneration` still 0. It revokes
  one with no controller that is labeled, or that binds the role it
  would bind. An admin's of the same name, to another role, stays.
  Cost: two uncached reads per new desktop, on its first passes only.

## Port allocation

NodePort exposure needs one window of 27 ports per desktop:
base-5, base, base+1, base+9, base+10, base+11, base+21.
Bases start at 30016 and step by 32, so 86 desktops fit one cluster.
LoadBalancer exposure uses base 47989 and one IP per desktop.
None uses base 47989 too, on the pod IP, and holds no window.
Its Service sets `allocateLoadBalancerNodePorts: false`. By default
each of its ports takes a random node port, and those split the
windows. Load balancers that forward to node ports, some cloud ones,
need them; MetalLB does not. A Service an older manager made gives its
node ports back on the next pass.

A window is free only when none of its seven ports is held by another
desktop, allocated or pinned, or is any Service's NodePort.
A desktop made again under the name of one deleted with orphans takes
the window of the Service that one left, while no one else holds it:
the former pod, taken with its Deployment, listens there. Another
window named, in the status and the policy, ports nothing answered on,
and the change moving the pod waited on a session it could not read.
The manager lists Services cluster wide past its cache, at allocation
only: its cache holds DeskuBe's objects alone.
A pinned base need not sit on the grid, so it is checked port by port.
It yields only to windows already allocated: two equal pins would
otherwise refuse each other forever. The first one keeps the window.
A refused pin reports NetworkReady False, reason PortConflict, naming
the holder.

The Service is created before the pod, so the API server's own check
on NodePorts comes first. When it refuses one, a desktop whose Service
does not exist yet drops its window: an unpinned one takes the next
free window, a pinned one reports PortConflict.
A Service that exists keeps its window even then: a stale cache makes
the manager create it again, and its own ports read as taken.

A desktop that changes to NodePort with a base outside the node port
range, 47989 from LoadBalancer or None, drops it and takes a window.
Kept, its Service was refused on every pass.

### No address

Expose type None makes no Service for the stream. Nothing but a native
client read it:

- The manager reads Sunshine through the relay: serverinfo, the admin
  API, pairing.
- The bridge reaches Sunshine on 127.0.0.1, in the pod.
- Doors dial the bridge's own Service, which stays.

A ClusterIP Service would only have named the stream ports to every
pod in the cluster, other tenants' included. Its stream ports take no
source instead, see Network.
It is for namespaces whose quota allows no node port or load balancer,
as a public cloud's tenant projects. Changing to None deletes the
Service, its node ports with it.

## The web UI

Sunshine's admin web UI can change anything in the desktop, so it is
not published by default.
The manager reaches /serverinfo and the admin API through the relay,
and needs no port on the Service for them.
`expose.webUI` publishes the web port and passes
DESKUBE_WEB_UI_ALLOWED=wan; otherwise the value is lan.
desk-session writes it to Sunshine's origin_web_ui_allowed. Pod IPs
count as lan for Sunshine, and the relay dials 127.0.0.1: the manager
gets in either way.
The window keeps the web port while it is unpublished, so turning
webUI on never collides.

status.webUI is the URL a browser opens: the address's host, base+1.
It follows expose.webUI as resolved.
A client offers the web UI from status.webUI alone: owners cannot
read classes, so they could not resolve webUI themselves.

Changing env restarts the desktop, so changing webUI does too.
The operator never changes env for an address that arrives later, like
a LoadBalancer IP. Sunshine only accepts web UI changes from origins it
was started with, so the web UI behind a LoadBalancer needs
`expose.host`.

## Browser play

The web bridge, moonlight-web-stream as deskube-images builds it, runs
in each desktop's pod as a second container. A door carries its page
and its WebSocket to a browser: see The door.

- In the pod: it reaches Sunshine on localhost, so no Sunshine port
  changes, and nothing between the two crosses the network.
- `expose.browser`, a pointer as webUI is: on when unset. A class's
  false is a ceiling, whatever its desktops set: a platform admin who
  turns browser play off for a class is not overridden from a tenant's
  repository.
- Drop ALL, no privilege escalation, a read-only root, as proven with
  podman. No CPU limit: a throttled stream stutters.
- The runtime's seccomp filter, set on the container: the pod's is a
  sandbox desktop's, which lets nested namespaces in.
- Its state, `/moonlight-web/server`, is an emptyDir. `data.json`
  there holds the private key of its pairing: in the home, the
  desktop's programs would read it, and could stream from wherever the
  node ports reach. A new pod pairs again, in seconds.
- No admin Secret: the bridge pairs through its owner's request, as
  any client.
- No probe of its own. A container without one is ready once it runs:
  a bridge that does not run leaves the pod not Ready, the desktop
  with it.
- BIND_ADDRESS `0.0.0.0:8090`, IPv4 as proven; the image's own port is
  8080. FORWARDED_HEADER `X-Deskube-User`, PATH_PREFIX `/play`. The
  image's config, outside its state volume, keeps ice_servers empty
  and first_login_create_admin off; the environment overrides neither.
  The values a door needs are constants of the API package.
- `--bridge-image`, its default pinned by digest: a restart never
  waits on the registry, and a moving tag goes stale. A new one is a
  pod change, held while a session runs.
- templateChanges names the desktop container's fields, and another
  container by its name: an upgrade waits on `bridge, volumes`.

Its Service, `<desktop>-bridge`:

- ClusterIP, the one port. Not a port of the desktop's Service: every
  port there is reached from outside the cluster, a NodePort one would
  take a node port out of the windows, and the bridge believes its
  header from any caller.
- No selector: see Endpoints.
- A Service name is a DNS label of 63 characters at most. A desktop
  name over 56, as a pool's may be, is cut and ends in 8 hex digits of
  its SHA-256.
- `status.bridge` names it. Neither owners nor doors read classes, so
  they cannot resolve browser themselves: status.webUI is read so too.
- Desktops named `<name>` and `<name>-bridge` take one Service name:
  the second pass to reach it fails, and its message names the other.

Cost per desktop: 50m CPU and 32Mi requested, 500m CPU and 128Mi of
memory at most, an emptyDir of 16Mi at most, a ClusterIP and its
EndpointSlice. Measured on OpenShift at 1080p60 over the WebSocket:
29m at 10 Mbit/s, 62m at 100 Mbit/s whose worst 100 ms took 104m,
5.5 MiB at most; see the README. The image is 38 MB.

### Doors

    VdiDoor spec, cluster scoped:
      namespace:   deskube-door               where its pods run
      namespaces:  [design]                   whose desktops it serves, by name
      namespaceSelector: {matchLabels}        and those whose labels match; either or both
      publicURL:   https://desks.example.com  where browsers reach it; a sign-in flow needs it
      title:       Studio                     its pages' name
      oauth:       {clientID, clientSecret, scopes, ca, label}           OpenShift's OAuth server
      oidc:        {issuer, clientID, clientSecret, scopes, ca, label}   an issuer the apiserver trusts
                   sharedClientSecret: {name, key}   in place of clientSecret, beside the manager
      pasteToken:  true                       a pasted token; on when unset

    VdiDoor status:
      service:     door                       the Service to expose
      namespaces:  [design, team-a]           those it serves now: named or selected, and bound
      conditions:  Ready, False with NoImage, NameTaken, ClientSecretNotShared, Failed or Starting
                   NamespacesServed, False with NameTaken or NotFound

A door's pods reach desktops of other namespaces: VdiDoor is a
platform admin's. Its viewer and editor roles are aggregated nowhere,
and `TestOnlyReadIsAggregated` holds that. The door controller runs
each one: see The door.

- The desktop's own policy admits each door that serves its namespace
  to the bridge port: a peer per door, its namespace by
  `kubernetes.io/metadata.name`, which the API server sets, and its
  pods by `vdi.desku.be/door: <door>`.
- The door's name, not a label all doors share: two doors in one
  namespace, serving different namespaces, would reach each other's.
  So its name is a DNS label.
- In the desktop's policy, in the same write. A second policy would
  stay open while this one closes: policies only add. The closed
  policy admits no door: a refused home, an unpair, no window yet.
- No door, no rule: an ingress rule with no peer admits every source.
- The pass lists every door from the cache and keeps those whose
  `status.namespaces` names the namespace: a list is no selectable
  field, and doors are few.
- From the same doors, those with a `publicURL`, the desktop's
  `status.links`: the door's address of that desktop,
  `<publicURL>/desktops/<namespace>/<desktop>`. A GitOps UI shows Open
  from it, to whoever may read the desktop: nobody needs to read doors.
  URLs alone, a set: a door's name would tell an owner what RBAC does
  not let them get. Sorted, so a pass writes no new order, and each
  once: two doors at one publicURL would repeat it, and the API server
  refuses a set with a repeat, the whole status write with it. It
  follows the same events as the policy: a new generation, a publicURL
  changed say, or a new `status.namespaces`.
- The status, not the spec: the door controller resolves names and
  selector there, once bound, and the door reads the same list. One
  resolver, one answer.
- A door event wakes the desktops of the namespaces it serves, old
  object and new: a namespace it stops serving loses its rule. On a
  new generation, or a new `status.namespaces`: no other status write
  wakes anyone.
- Cost: list and watch on vdidoors, for the manager, from the cache.
  get only to grant it, see The door controller.
- Whoever may create pods in a door's namespace can label one: that
  namespace is a platform admin's.
- A CEL rule keeps spec.namespace out of spec.namespaces: a door that
  served the namespace it runs in would let that namespace's pod
  creators label a pod as the door. A selector matching it skips it,
  for the same reason.
- CEL: a selector names a label the namespaces carry, a `matchLabels`
  entry or an `In` or `Exists` expression. Empty, `NotIn` or
  `DoesNotExist` alone select nearly every namespace, kube-system
  included, a binding in each. `In` and `NotIn` take values, `Exists`
  and `DoesNotExist` none: the schema admits either, and the selector
  would not parse.

The label is the authorization:

- `namespaceSelector` serves a namespace labeled later, with no write
  to the VdiDoor: the author policy cannot vet it, and does not try.
- Namespaces are cluster scoped: only who may update a Namespace can
  label one. Cluster and platform admins, not OpenShift project
  admins.
- A tenant opting in their own namespace exposes nothing of anyone
  else's: the door gates every read and act per person, as the
  apiserver answers them.
- dotvirt turns a team's desktops on by labeling its namespace: no
  VdiDoor in git, no OAuthClient.

### The bridge's pairing

- The door, as the user, has the bridge ask to pair, reads its PIN,
  and makes the VdiPairing in the user's name. The operator approves
  it as any client's.
- Sunshine's pending request carries its address, normalized, no
  port. The bridge's is loopback, and a Moonlight's never is: it comes
  through a node port, a load balancer, or the pod network. Not by the
  client's name: a person may name a client anything. A client through
  `oc port-forward` lands on loopback too, and passes for the bridge.
- Sunshine gives a new client a random uuid, not the request's id. A
  loopback request is approved under `deskube-bridge-` and 8
  characters of the pod's uid, whatever its clientName: the bridge
  runs in the pod the manager talks to. That name tells its client in
  Sunshine's list, on this pass or a later one; a list taken before
  the approval would be lost with the pass. `status.pairing` keeps the
  request's clientName. A loopback request costs one list more.
- That uuid goes to `status.bridgeClient`, and the one recorded before
  is unpaired, `POST /api/clients/unpair`: its key went with its pod.
  After the approval: Sunshine closes the app once it holds no client.
- Nothing there fails the pairing Sunshine accepted. Until both are
  done the former stays recorded, condition BridgeClient is False,
  reason Unidentified or FormerPaired, and each pass of a Ready, open
  desktop tries again: an empty record would let certificates pile up.
  Cost: one list a pass while it lasts.
- A pod gone before its client was told leaves that client paired,
  of no use without its key.
- The unpair of every client clears `status.bridgeClient` too, and the
  condition.
- A uuid Sunshine made: no address, no name reaches the desktop.
- A desktop made again for its owner takes the home, and Sunshine's
  clients with it, not the former status: the former bridge's client
  stays paired, its key gone.

### Copy and paste

Moonlight's protocol carries no clipboard, so text goes beside the
stream: from the door's page, through the door, to an agent in the
desktop. Text only, UTF-8, 1 MiB at most each way, on a click: no sync.

- The agent is in the desktop image, started by desk-session beside
  Sunshine: it needs the session's Wayland socket, which desk-session
  holds. A sidecar sharing XDG_RUNTIME_DIR would also see PipeWire and
  D-Bus, and on wlroots any Wayland client may capture or inject.
- It listens on 8091, its own port: the bridge is upstream's image.
  A named port `clipboard` on the bridge Service and on its slice, not
  a Service of its own: no ClusterIP more per desktop, and the door
  reads the one slice it reads already.
- It asks nobody who calls, as the bridge believes its header: only
  the doors' pods reach it. The desktop's policy admits them to 8091
  in the bridge's rule, the same peers; the closed policy admits
  neither. Off, no port, no rule.
- A desktop's programs read and write their clipboard already: the
  agent adds no reach into the desktop. It buffers through /dev/shm,
  and refuses a set where that is no tmpfs: the pod's Memory emptyDir
  there stays.
- `expose.clipboard`, a pointer: on when unset, a class's false a
  ceiling, as browser. With browser play alone: the door's player is
  its one client.
- `DESKUBE_CLIPBOARD` in the desktop container, `on` or `off`, always
  set: the agent starts on `on` alone, so no default decides. Off, it
  does not start, not merely out of reach. A pod change, held while a
  session runs.
- `status.clipboard` follows the Deployment's template as it stands,
  as status.restart does: turned on during a session, it stays false
  until the pod runs the agent. Turned off, the port, the rule and the
  status go at once; the agent with the next pod.
- Neither owners nor doors read classes: the door offers the buttons
  from `status.clipboard`, never an address.

The door:

- Two routes on its API, `POST /api/clipboard/<ns>/<name>/set` and
  `.../read`, under the session's cookie, the CSRF header and the
  Origin check of every route. Read is a POST too: an answer that
  carries a password is no GET.
- Their answers carry the door pages' headers: no-store, nosniff,
  frame-ancestors 'none', the same CSP.
- The body is bounded at 1 MiB before it is read, never parsed as a
  form, and taken as text/plain in UTF-8 alone. So is the agent's
  answer, whatever it says. No log line carries the text.
- Each call asks as the person, then: the desktop's `spec.owner` is the
  SelfSubjectReview's username, and a SelfSubjectAccessReview get on
  it by name allows, asked of the apiserver past the rights cache.
  A read returns passwords: a revoked binding refuses the next click,
  not 15 seconds later. Never on the word of an earlier Open either.
- It dials the endpoint of the slice the manager wrote, its port
  `clipboard`, 8091 TCP, IPv4 or IPv6: Address picks the bridge's
  port by name and number the same way.
- A call to the agent lasts 10 seconds at most: a program that owns
  the clipboard may stream into it without end. The agent bounds its
  own at 5.
- The buttons are on the door's page, outside the frame: the frame's
  opaque origin gets no clipboard permission. The page reads and
  writes the browser's clipboard on the click, and hands the frame
  nothing: no postMessage, nothing in its address.
- Copy writes within the click, the text to come, by a ClipboardItem
  of a promise: a browser lets a page write the clipboard only while a
  click is fresh. writeText after the answer where ClipboardItem is
  missing.

Tests: envtest for the operator's port, rule, variable and status;
Go tests for the routes; Chromium through the real page with a fake
agent, paste and copy, then, once the owner's binding goes, Copy from
desktop refused and the stream ended within one re-check. Its door
keeps rights an hour: either answer from the cache fails it. Owners
are set once: losing a desktop is losing its binding.

Cost: one or two SelfSubjectAccessReviews per click, the desktop and
the claim that holds it, never cached: clicks are rare. No watch, no
right added. Per desktop: a port of a Service and of its slice, a port of a
policy rule.

## Endpoints

A Service that selects pods by `vdi.desku.be/instance` sends clients
to any pod with it. Whoever may create pods in the namespace may set
it: `edit`, and a GitOps tool's account, so whoever writes its
repository. A planted pod took a share of the desktop's Moonlight
clients, and a door's sessions: keystrokes, typed passwords, a player
of its own.

So the desktop's Services select no pod, and the manager writes their
EndpointSlices from the desktop's own pod alone:

- controlled, by uid, by a ReplicaSet that the desktop's Deployment
  controls, by uid. The label only finds the candidates;
- that ReplicaSet runs the Deployment's template, the pod template
  hash aside: a ReplicaSet made with the Deployment's labels is
  adopted by it, and runs what its maker chose;
- Ready, and not terminating;
- in the desktop's namespace, which the list already holds to.

findPod, where the manager reads serverinfo and calls the admin API
with the password, takes the same chain, with no readiness asked: a
pod not up still says why. It prefers a pod not terminating, then one
of the template.

The slices are written at the start of each pass, after the former
owner's revoke and the close to former clients: a pod gone leaves its
address to whatever pod the network gives it next, and a pass that
ends early, at a missing class say, must not leave it named. And again
after the Deployment.
Only a Deployment and Services the desktop controls serve. A label
alone would say one is a former desktop's, and whoever may write
Deployments can set it: made ahead of a desktop, with a step before the
Deployment made to fail, a conflicting home say, it was served from the
first pass, and for good. One a former desktop of this name really
left serves from the pass that takes it and writes its template, after
the Deployment: the same template keeps the pod, and the session on
it. Until then the former slices stay as they were.

The desktop is not Ready, reason EndpointsPending, until the slices
name the pod findPod reads: before, no client reaches it.

Each slice:

- is named after its Service, and controlled by the desktop;
- carries `kubernetes.io/service-name`, which kube-proxy reads, and
  `endpointslice.kubernetes.io/managed-by: deskube.desku.be`, so the
  endpointslice controller neither adopts nor prunes it;
- carries the desktop's labels, for the cache;
- takes the Service's first IP family, immutable, and its ports by
  name, as kube-proxy matches them;
- names the pod in targetRef, by uid, and its node;
- holds the pod's address on its primary network: see below.

On a namespace's own primary network status.podIP is the default
network's address, which only the kubelet reaches. There the slice
takes the address of the network whose role is primary in the pod's
`k8s.ovn.org/pod-networks`, exactly one such, else status.podIPs. It
is read from the pod the chain above found, never from network-status,
which another pod's annotations or a NetworkAttachmentDefinition could
shape.
Elsewhere the slice takes status.podIPs, as before: should the policy
below be missing, only a namespace on its own network trusts the
annotation. The namespace label
`k8s.ovn.org/primary-user-defined-network` says which namespaces are
on their own network, and OVN-Kubernetes admits it at a namespace's
creation alone. Measured on OpenShift: without the policy an `edit`
holder patches the annotation; nobody, cluster admins included, adds
or removes the label. The slice carries no OVN-Kubernetes label: on
such a network no ClusterIP route backs it, and doors dial the slice's
address, never the ClusterIP.

The pod networks policy, `config/policy/pod_networks_annotation.yaml`,
`pod-networks-annotation`, keeps that annotation to OVN-Kubernetes.
Without it, a tenant owning a desktop in one namespace writes another
namespace's desktop address on its own pod, and a door serving both
carries its sessions there, clipboard included.
It matches CREATE and UPDATE of pods labeled `vdi.desku.be/instance`,
by objectSelector as the pod policy, so an update that adds the label
matches too:

- a create carries no annotation, nor an update that adds the label;
- an update adds, changes or removes none.

It names nobody: cluster admins are refused too.
OVN-Kubernetes writes the annotation through pods/status, as the node;
`edit` and `admin` hold no write there. Measured on OpenShift 5.0.
So the policy matches pods, never pods/status: matching it would
refuse OVN-Kubernetes its own writes. failurePolicy Fail.
A unit test holds it to pods alone, for everyone. envtest proves the
refusals, and that an account holding the node's role writes the
annotation through pods/status.

The endpointslice controller copies a Service's labels to the slices
it writes, so those it kept for the selector an older manager set are
in the cache: the pass deletes every slice of the Services it did not
write, once the selector is gone. Before, the controller would write
them back. The endpoints controller's Endpoints object stays, stale:
it carries skip-mirror, and kube-proxy, OVN-Kubernetes and CoreDNS
read slices.

The manager wakes on the desktop's pods, cached by label already: a
change of readiness, address, deletion or controller. And on the
slices carrying the desktop's label, its own and those it deletes.

Rights, in config/rbac:

- endpointslices: get, list, watch, create, update, patch, delete. It
  adopts a former desktop's slice, and deletes another's;
- endpointslices/restricted, create, OpenShift's: its
  RestrictedEndpointsAdmission refuses an address in the pod network
  to whoever lacks it. Measured on a single-node OpenShift cluster
  with a limited account: refused without it, create on
  endpoints/restricted does not unblock slices, with it create and an
  address update pass. OpenShift
  withholds it from tenants; the manager holds it only to write each
  desktop's own pod into that desktop's own Services. Harmless on
  plain Kubernetes;
- replicasets: get, list, watch, to tell the desktop's own pod. A
  direct read, as the specs make with the manager's role, needs get.

The chain alone does not hold. runsTemplate reads the ReplicaSet's
template, never the pod's, so any way a foreign pod gets under the
desktop's ReplicaSet passes it:

- a pod made by hand with the ReplicaSet's labels, pod-template-hash
  included, both readable: the ReplicaSet adopts it, and with a higher
  `controller.kubernetes.io/pod-deletion-cost` deletes the desktop's
  pod instead;
- a pod a tenant's own ReplicaSet made, with the desktop's labels and
  hash, free on a ReplicaSet made directly, then deleted with
  --cascade=orphan: the desktop's ReplicaSet adopts the orphan by an
  update that only adds an owner reference;
- a pod whose image is changed in place, which a pod's spec allows.

The pod policy, `config/policy/pod_instance_label.yaml`, matches pods
labeled `vdi.desku.be/instance` by objectSelector, which an update
meets on the old pod or the new. For everyone, cluster admins
included:

- create by the ReplicaSet controller alone. That refuses a hand-made
  pod, a forged controller reference with it;
- an update adds or changes no controller reference, by uid. Removing
  one stays free: the garbage collector orphans;
- an update adds, changes or removes no label. Removed, the instance
  label would orphan a pod still on the home. Added, any label may
  bring the pod under a NetworkPolicy that admits callers to its bridge
  and clipboard: the bridge believes the user a header names, from any
  caller admitted. A provider writes its NetworkPolicy allow-list on
  the keys a desktop pod carries: its own two, and the topology labels
  the scheduler's binding adds, see below;
- an update changes no spec. Not asked by the review: an image changed
  in place ran what no ReplicaSet made;
- pods/status too: its strategy keeps the spec and the owner
  references, not the labels.

Then a desktop's pod is the one its ReplicaSet made, from that
ReplicaSet's template, and the chain checks that template against the
Deployment's. The two together close the hole; the manager keeps
checking the chain, as the policy may be missing.
The ReplicaSet controller's name:
`system:serviceaccount:kube-system:replicaset-controller` with
`--use-service-account-credentials`, as OpenShift and kubeadm run it,
measured on a single-node OpenShift cluster;
`system:kube-controller-manager` without, upstream's default, as the
garbage collector carve-out notes.
MicroShift's is still to check, on a MicroShift node.
envtest runs no controller manager: the specs make desktop pods under
the ReplicaSet controller's name, which its bootstrap binding grants.

What it leaves:

- Labels and annotations a binding adds. Creating pods/binding, or
  bindings, its older form, copies the Binding's onto a pod until it is
  bound, straight to storage: no pod admission runs. Its labels by the
  gate PodTopologyLabelsAdmission, beta and on since Kubernetes 1.35.
  - The scheduler's Binding carries the node's
    topology.kubernetes.io/zone and region, which the PodTopologyLabels
    admission plugin copies onto it. A desktop pod on a zoned node
    carries four keys; a provider counts all four as desktop keys.
    Measured in envtest 1.35.
  - Whoever may create pods/binding or bindings can set any label or
    annotation until the pod is bound, the instance label included:
    schedulers, secondary ones too, the DaemonSet controller, cluster
    admins. Edit and admin hold none, on Kubernetes and on OpenShift.
  - Pending is no bound on it: a bound pod stays Pending while its
    images pull, and takes no other binding.
  - Weighed and dropped: a policy on either. It sees the Binding,
    not the pod, and no expression reads the pod: it would hold every
    binding in the cluster, and refuse secondary schedulers that label
    through bindings;
- Whoever may write Endpoints in the namespace can add an address:
  Kubernetes mirrors Endpoints into slices for a Service with no
  selector, and the cache does not see one without the desktop's
  labels. Kubernetes' edit and admin roles grant it on no cluster made
  since 1.22; on OpenShift RestrictedEndpointsAdmission refuses tenants
  an address in the pod network.

## Load

The relay costs one exec a request to Sunshine: serverinfo each pass
of a starting or Ready desktop, every 10 or 30 seconds, and the admin
API once a session, at pairing, at unpair and at a password change.
Each exec is a stream through the API server and the kubelet.
Measured on OpenShift, single node:

- two relay desktops took 22 execs in 345 seconds: one a pass, as
  above. A thousand Ready desktops make about 33 a second;
- serverinfo through an exec, from outside the cluster: 148 ms at the
  median, 157 ms at p90, 234 ms at most over 20, each on a new TLS
  connection to the API server.

The watches browser play adds to the manager:

- VdiDoors, cluster wide and few. A door's new generation wakes the
  desktops of the namespaces it serves, old and new.
- The desktops' pods, cached by label before. Their readiness,
  address, deletion and controller changes now wake the desktop: a few
  passes a restart. A pod a creator labels wakes it too, for a pass
  that names nothing of it.
- EndpointSlices with the desktop's labels: two a desktop, and those
  the endpointslice controller kept until a pass deletes them.
- ReplicaSets with the instance label: up to 11 a desktop, the
  Deployment's default revisionHistoryLimit of 10 and the current one.

## Watching

A dashboard reads status fields as its person, never a store of its
own.

- No Prometheus metrics yet. A gauge's value, a desktop's phase, its
  session, its stream or a namespace's seats, reaches whoever reads
  the namespace's metrics, `cluster-monitoring-view` included, who may
  not read desktops. Metrics wait until a series tells nobody more
  than the objects do.
- releaseAt and the release read one function, releaseAt, which
  returns whole seconds: the status names the very time the release
  acts on, and an unchanged one is no write.
- stopAt and the idle stop read one function, idleStopAt, the same
  way. It counts time without a session, as Sunshine reports one: a
  session open and untouched holds it.
- gpu is read from the settings the pass resolves, class and desktop,
  not from the pod: a held change shows before it rolls out.
- sessionSince is set by the first pass that reads busy. Sunshine
  says no start time.
- The stream is read once, on that pass, from GET /api/logs: the
  whole log since Sunshine started, which grows. Only the lines after
  the last "New streaming session started" count, unless "CLIENT
  DISCONNECTED" follows: then no stream. The size is the last one
  logged, as the launch's probe logs it before the session.
- Fixed patterns, whole lines in Sunshine's log format, info level.
  Integers within bounds, an encoder from a known set, else other: the
  log carries client addresses and names, and view reads the status.
- Cost: a session caught before Sunshine logged its start shows no
  stream; a client that reconnects while the app runs keeps the
  first one's.

## Network

Without a policy any pod in the cluster reached any desktop on its pod
IP, the admin API on base+1 included.
Each desktop has a NetworkPolicy on its pod, ingress only:

- The six Moonlight ports from any source. NodePort and load balancer
  traffic arrives SNATed from node addresses; no ipBlock names clients.
  Under None from no source: no client may reach them.
- The readiness probe is HTTP on base, one of the six. Kubernetes
  admits the pod's own node regardless.
- The web port from any source with `expose.webUI`, else from none:
  the manager comes through the relay.
- On a pod made before the relay, base and base+1 from pods labeled
  `control-plane: controller-manager` in the manager's namespace, until
  the pod is replaced: see The relay.
- The bridge port, 8090, from the pods of the doors that serve the
  namespace: see Doors. The clipboard's, 8091, in the same rule while
  on: see Copy and paste.

kustomize prefixes the manager's namespace, so the manager reads it
from `POD_NAMESPACE`, set through the downward API, for that rule.
A unit test holds `config/manager` to that variable and the pod label.
Egress stays open: a desktop browses the internet.
The policy is made before the Deployment: a new desktop never runs open.
Cost: the manager may write any NetworkPolicy in the cluster, as it
already may Roles. It has no delete; garbage collection removes them.
envtest enforces no policy. Its tests prove the shape, a cluster the
effect.

On a namespace's own primary network, a user-defined network of
OVN-Kubernetes, the same policy holds: measured on OpenShift with a
cluster UDN of the kind a public cloud gives each project. The pods of
other namespaces, the manager's and the doors' included, have no route
to the pod; its default network address is the kubelet's alone, for
probes.

### The relay

The manager reached Sunshine on the pod IP. On a namespace's own
network it has none it can route to, and port-forward fails on Kata:
CRI-O's VM runtime does not implement it. exec works on both.

So every desktop pod runs a second container, `deskube-relay`, from
the door's image: `/relay wait`, which waits for SIGTERM. For each
request to Sunshine the manager execs `/relay http` or `/relay web`
in it: the relay dials 127.0.0.1 at base or base+1, from
DESKUBE_PORT, and copies stdin and stdout to that one connection.
No shell, no other port, no terminal.

- Restricted Pod Security: non-root, no privilege escalation, every
  capability dropped, RuntimeDefault seccomp, a read-only root.
- It refuses a base outside 1024 to 65534.
- 5m CPU and 16Mi requested, 100m and 32Mi at most. On a VM desktop
  memory requests equal limits, as for its other containers.
- It runs with the browser off too: the bridge is the browser's alone.
- `--relay-image`, the door's of the same release by default; a
  release's manifest pins it to that door's digest.

Rights: create and get on pods/exec, get the WebSocket upgrade's,
create SPDY's. client-go tries WebSocket first. No portforward.
Alone that right would let the manager run anything in any pod.
`config/policy/relay_exec.yaml`, `relay-exec`, matches CONNECT on
pods/exec by the manager's account alone, and admits only container
`deskube-relay`, an argv of exactly `/relay http` or `/relay web`, and
no terminal. failurePolicy Fail: an exec it cannot judge is refused.
A field left unset is absent from the options, so each reads through
`?`: tty when false, container when the pod's first is meant.
Others' exec stays with RBAC. A unit test holds its username to
config/default's namespace and prefix and config/rbac's account; envtest
proves the refusals.

A pod an older manager made has no relay. Its template change is held
while Sunshine cannot say whether a session runs, and Sunshine would
never answer through a relay that is not there. So the manager reaches
such a pod on its address, and its policy admits the manager there,
until the pod is replaced. On a namespace's own network that pod never
answers: a restart request replaces it.

Each request is its own exec, for the same reason the HTTP client
keeps no connection: one exec carries one connection.

## Changes and sessions

A new pod template restarts the desktop: Recreate ends the pod and the
session in it. VDI users expect changes at their next logoff, so a
desktop in a session keeps its pod.

- ensureDeployment copies the current template, fills the wanted one
  in place, and compares the two with semantic equality, as
  CreateOrUpdate does: a field the API server defaulted is no change.
- While running, with a ready pod and maybe a session, it puts the
  copy back. Replicas still apply: stopping always works.
- UpdatePending is True, its message the changed fields, the desktop
  container's by their own name.
- Busy as of the previous pass's probe holds the change without asking
  again. The pass that sees the session end requeues in a second.
- Anything else, free included, may be 30 seconds stale. Before
  changing the pod the pass asks Sunshine again, through the same
  probe function and host.
- Only a change asks: an unchanged desktop makes no extra call.
- The status takes that answer instead of asking again: a pass asks
  Sunshine once at most, and the status shows what the change was
  decided on.
- Busy now holds the change, and status.sessionState says busy.
- No answer holds it too, reason SessionUnknown: an unreachable
  Sunshine is no proof nobody watches. The pass requeues in 5 seconds.
- Without a ready pod there is no session: the change goes in at once.
  So it does on a stopped desktop, or one about to stop.
- The Service, NetworkPolicy and owner Role are not held. A webUI
  change thus opens or closes the port at once while Sunshine keeps its
  old origin rule until the restart.
- Cost: a Sunshine the manager cannot reach while its pod stays ready
  holds every pod change, an operator upgrade's too, until the desktop
  stops.
- A restart request is held by none of this: see Restart requests.

## Restart requests

A restart cannot be a pod deleted by hand.
Its ReplicaSet makes the next pod at once, while the old one
terminates for up to 10 seconds.
On one node both mount the ReadWriteOnce home, and both desktops
write it.
Recreate ends the old pod before the new one starts, but only on a
template change.
It waits for the old pod to be terminal, not for its object to go:
on a single-node OpenShift cluster the old pod was Succeeded before
the new one was made, and its object was deleted 2 seconds later.
So a restart is a template change the operator makes.

- `vdi.desku.be/restart` on the desktop asks for one: any non-empty
  value, a new one per request.
- ensureDeployment stamps a new value into the pod template's
  annotations.
- A new stamp skips the session hold, and the Sunshine probe before a
  restart: ending the session is what was asked.
- The whole wanted template goes in, held changes included;
  UpdatePending clears.
- At zero replicas the stamp goes in and nothing starts: a restart
  never powers a desktop on.
- A value over 64 bytes is logged and not stamped. It would be copied
  into the Deployment, up to 10 ReplicaSets and the pod: an owner
  churning big values would load etcd for everyone.
- status.restart is the stamp the Deployment carries, read after the
  write. A client shows the restart as requested until the two match.
- The controller has no predicate on VdiInstance: an annotation change
  starts a pass.

An annotation, not a spec field:

- Neither the owner fields policy nor the pool fields policy holds
  annotations. An owner restarts their own desktop, a desktop editor a
  pool's, with no exception in either policy, nor in the tests that
  make each hold every spec field.
- The operator compares the value with the stamp, and never removes
  it. A GitOps tool that keeps it, drops it or applies it again causes
  no loop. A field the operator cleared would be put back by self-heal,
  and restart the desktop on each sync.
- Removed, it leaves the last stamp in the template: no restart.
- Cost: a sync that puts an older value back restarts the desktop once
  more. Keep the annotation out of git.
- Cost: a pass that stops before the Deployment, a class missing for
  one, keeps the request. It goes in when the pass gets there, and
  ends the session running then. A client should not offer a
  restart on such a desktop.
- Cost: on a pool's desktop, a desktop editor without seat may end the
  session this way. They may delete the desktop as well.

## The door

The portal for people, `cmd/door`: sign in, your desktops, the player.
Server-rendered templates and one small script, no web toolchain.

### Reads

The door reads as its own account and shows as the person.

- One cache of pools, claims and desktops of the namespaces it serves:
  three watches a namespace, whatever the number of people. Per person
  it would be a watch each, and people may not list desktops: the owner
  Role names one.
- A cache per namespace, started and stopped as its served Secret
  changes, `<door>-served` in its own namespace: a get, then a watch of
  it by name, the two verbs its account holds there. A namespace in
  arguments rolled the door out for each one added, signing everyone
  out: sessions live in its memory.
- A Secret the manager writes, not the VdiDoor: reading the door, a
  cluster scoped kind, took a binding cluster wide. The Secret mirrors
  `status.namespaces`, and is written as the status is: once the
  door's binding is, and without a namespace before its binding goes.
  The door never starts a cache it may not fill, nor reads past its
  right.
- A Secret, not a ConfigMap: RBAC asks of whoever writes a Role
  granting get and watch to hold both. The manager holds them on
  Secrets already; on ConfigMaps it would gain reading every one in the
  cluster.
- Caches are built outside the lock the pages read under, sharing one
  HTTP client and one RESTMapper: a label that brings ten namespaces
  stalls no page, and makes no ten discoveries. One that could not be
  built is served again with backoff, up to 30 seconds: the next change
  of the Secret may be an hour away.
- A namespace taken out is out of the map before its cache stops, then
  every link to its desktops ends: no read, no Open, reaches it after.
- Its Secret deleted, or its VdiDoor, it serves nothing. Unreadable, it
  keeps the last list it read and retries: the manager's bindings and
  the desktops' policies follow the same list.
- `--namespaces` stays, fixed, for development without a VdiDoor.
- A person's claims by an index on `spec.user`, their desktops on
  `spec.owner`. That alone is the door's word, from its own rights.
- So before showing or acting on one, it asks the apiserver, with the
  person's token, a SelfSubjectAccessReview: get, by name. A revoked
  owner binding, or a person dropped from a pool, hides it.
- A pool's desktop shows only through the claim that holds it, read as
  the operator reads it: the claim's status names the desktop, the
  desktop's label the claim's uid. Dropped from the subjects, the
  person loses get on claims, and the known gap leaves them the owner
  Role: the desktop would show alone, with nothing they can do on it.
- SelfSubjectAccessReview, not SubjectAccessReview as the door: the
  review carries what the token carries, scopes included, and the door
  needs no right to ask. The groups a review answers are never used.
- Matched against the SelfSubjectReview's username, never a token's claim: OIDC
  prefixes differ per apiserver configuration.
- Answers are kept 15 seconds per token, and concurrent misses share
  one review. A page refresh costs the apiserver nothing within it.
- What the page shows is filtered by one SelfSubjectRulesReview per
  namespace and token: a review per object grew as pools times people,
  1.7 thousand a second for 50 pools and 500 pages. A rule with names
  covers those names, one without every name, none an object not yet
  named. Incomplete rules, a webhook authorizer's, fall back to reviews
  by name for that namespace. An act still asks by name first: the
  rules are 15 seconds old at most, and the apiserver decides.
- One client per token, its rate limiter shared by every resource: a
  client per call started each with a full bucket, and limited
  nothing.
- Pools offered: `use` on the pool by name, and create on claims in
  the namespace. On `use` alone the Claim button led to RBAC's 403.
- Of a pool the door shows what a claim needs: name, assignment,
  closed, ready. The person holds `use`, not `get`.
- Its free seats only where the rules also say get, by name: a count
  is the pool's status, its readers' alone. No review more.
- Every time a tile shows comes from the object the tile shows, as the
  door read it: the desktop's stopAt, sessionSince and lastActive, the
  claim's releaseAt and position. A start's steps: the claim's
  creation and lastUsed, the desktop's PodReady and Ready transitions.
  Never Events: those would be a list as the person.
- The reader role has list and watch, no get: the cache serves every
  read. `TestDoorRoles` holds both roles' rules.

### Writes

Every write goes with the person's token, the door's account holds
none. RBAC and the policies of `config/policy` decide, as for `oc`.

- Claim: `generateName` `<pool>-`, `spec.user` their own. The claim
  policy refuses any other user.
- Start and Stop: a merge patch of `spec.running`, carrying the claim's
  uid: a claim made again under the name refuses it, 422.
- On a declared desktop with no claim of theirs, Start or Stop makes
  one, `generateName` `<desktop>-`. Their own oldest counts.
- Restart: the annotation, with the desktop's uid, as README says.
  Offered on a starting or ready desktop whose class exists: else it
  would wait and end the session running when it goes in.
- Give back: a delete with the claim's uid as precondition. Pools only:
  a declared desktop's claim frees nothing.
- Leave the line: the same delete, also on the resourceVersion the
  check read, of a claim that holds no desktop. A seat given since is
  a conflict: Leave the line never deletes a desktop.
- Open: Claim on an offer, Start on a stopped desktop, then the start's
  page; on a Ready one, the player.
- After Claim, Start, Stop and Leave the line the door waits, up to 3
  seconds, for its cache to show the write: the next page reads it.
- A refusal shows the apiserver's message: the request was the
  person's, so is its answer. A token refused, 401, signs them out.
- The envtest suite runs the operator and the shipped policies, and
  signs people in with tokens through SelfSubjectReview, beside the door's
  account, holding the door's roles alone.

### Pages

- One Open per tile; Restart, Stop, Give back and its own window in
  the tile's menu. A `details` element: no script needed to open it.
- A start's page lists what status says, and times each step by what
  status dates. Kubernetes reports no image pull progress: no bar, no
  estimate.
- Times go to the page in UTC, in `time` elements; the script says
  them in the browser's zone.
- The player's controls float over the frame. The frame's events never
  reach the page, so the controls answer the door's own elements: the
  controls themselves, and a handle at the top edge.
- Full screen holds the stage, not the frame: the controls float over
  it there too, and the frame needs no fullscreen permission.
  `navigator.keyboard.lock()` where the browser has it.
- The link drops when the door's own calls get no answer from it. The
  page cannot see into its sandboxed frame, and the frame posts it
  nothing: no link quality to show.
- Its own window is a named pop-up per desktop; the installed app, a
  web manifest. Both are the door's origin: the same cookie and checks.
- The manifest is served to anyone: a browser fetches it with no
  cookie. It names the door's title, as the sign-in page does.
- CSP gains `manifest-src 'self'` alone: no inline script or style, no
  other origin.

### Sessions

- Token, OAuth code flow or OIDC code flow: only how the token is had
  differs. Each ends in a SelfSubjectReview, as the token, and a
  session.
- A client with no secret is public: PKCE binds each code to the
  sign-in that asked for it. On OpenShift the door's OAuthClient holds
  none:

      OAuthClient deskube-door, no secret field:
        redirectURIs: [https://desks.example.com/auth/callback]
        grantMethod:  auto

- OpenShift's OAuth server, osin, takes no token request without
  client authentication: `client_id` alone answered 400
  `invalid_request` at every sign-in. A public OAuthClient presents an
  empty secret in a Basic header, and osin matches it to the empty one
  the client holds. `oc login --web` does the same.
- Basic, not an empty `client_secret` field: osin reads the field only
  with AllowClientSecretInParams, the header always.
- An OIDC public client sends `client_id` alone, RFC 6749 2.3.1: an
  issuer may refuse an empty secret.
- A client with a secret sends it in Basic, either flow.
- The style is set, never probed: a retry in the other style would
  present a single-use code or refresh token twice.
- SelfSubjectReview, not TokenReview: the token asks who it is, so the
  door's account needs nothing cluster wide, and its manager no
  ClusterRoleBinding to make. A refused token answers 401. GA since
  Kubernetes 1.28; every authenticated user may create one, on
  OpenShift too.
- The session lives in memory; the cookie seals its id and a random
  nonce of its last sign-in. A cookie of an earlier sign-in opens
  nothing. The token stays in memory: in the cookie, a group-heavy ID
  token passed 4096 bytes, the browser dropped it and the sign-in
  looped, and a cookie taken was a live bearer.
- Memory only: a restart ends every session. Kept on disk or in the
  cookie alone, a sign-out would be forgotten, and the cookie work
  again. The door's account may write nothing to keep it in.
- An ended session leaves its reason for an hour, so the sign-in page
  says why: signed out, sign-in ended, token refused, restarted.
- OIDC tokens stay in memory: a refresh token may be good for one use,
  and every request of the session shares one renewal, at three
  quarters of the ID token's life. A renewal must name the same person.
- The OpenShift OAuth server issues no refresh token. The session ends
  with the access token, and the pages ask for a new sign-in 15 minutes
  before.
- A new sign-in of the same person carries into their session: same
  id, new token, new end. The player's streams hold on.
- SameSite=Strict: a cross-site request never carries the session.
  The issuer's redirect back is cross-site, so the callback answers a
  page that navigates on from the door: a redirect would arrive
  without the cookie. For the same reason the sign-in's sealed state
  carries the session it started from.

### Requests

- Every route but `/play` refuses an Origin of null or of another site.
  A POST must name the door's: browsers always do.
- Forms carry a CSRF token, an HMAC of the session id; the player's
  calls carry it in a header. The sign-in form, before any session,
  binds its token to a cookie of its own.
- The door's pages: `frame-ancestors 'none'`, scripts and styles from
  the door only.

### A desktop's address

`GET /desktops/{ns}/{name}`: a link per desktop, for an admin to hand
out and for a GitOps UI's Open.

- The person's whole list, read as the list is, then filtered to that
  desktop's rows: its own, and a claim of theirs that names it. Same
  checks, same card, same acts.
- Read whole whatever the address names: not theirs, absent, and a
  namespace not served cost the same, and answer the same 404 page.
  The page echoes nothing of the address.
- Signed out, the sign-in's return is the address, kept on the door as
  every return is.
- Its script reads `/desktops/list?ns=&name=`, the same filter. Signed
  out there, its sign-in returns to the page.
- Its forms carry `back=desktop`: Start, Stop and Restart come back to
  it, by a path of the escaped namespace and name, two segments of the
  door's whatever a form says. Give back goes to the list: nothing is
  left to come back to.

### Play

- The player frame is sandboxed without allow-same-origin: an opaque
  origin, which sends no cookie. Its link is its credential: an HMAC
  over the session, person, desktop, uid, and a ceiling.
- The header sandboxes the bridge's page even loaded top-level, where
  the frame's attribute would not: it can read no cookie of the door,
  call none of its routes as the person, register no service worker.
- The same policy confines its fetches to the door: default-src and
  connect-src name the door's origin, https and wss, from
  `--public-url` or the request. Not 'self': in an opaque-origin
  document browsers read it differently. What the client needs besides,
  seen in Chromium against moonlight-web: 'wasm-unsafe-eval', and
  inline styles, as its script writes its stylesheet; refused, its
  controls lay over the stream. A style loads nothing past the door.
  Its one inline script, a language hint, stays refused.
- An origin a CSP source cannot name, an IPv6 literal say, gets 'none':
  the player then plays nothing, rather than anything anywhere.
- Navigation is out of CSP's reach: the frame may still navigate
  itself elsewhere, carrying what it read. The sandbox keeps it from
  the top window and from popups.
- Short-lived, yet a stream lasts hours: the link holds 3 minutes, and
  the player page renews it every 20 seconds while it is open. A link
  copied out of the page dies 3 minutes after the page closes.
  Throttled background timers still fire once a minute.
- The bridge's web client expects a same origin; the door bridges the
  gap, the sandbox kept. Seen on a test cluster: without it no frame
  played.
  - Its API paths are absolute, from `config.js`: the door gives it
    the link's prefix, or every call would drop the link.
  - Before that config, a shim: storage in memory, as reading
    localStorage throws; Worker hidden, as an opaque origin starts
    none, so the client decodes on the page.
  - Its fetches are cross origin, and ask for credentials. The link
    is the only credential `/play` honours. What holds that, whatever
    the page runs:
    - `/play` answers `Access-Control-Allow-Origin: null` without
      Allow-Credentials, so an answer to a request sent with
      credentials stays unreadable to the page;
    - the door strips Cookie and Authorization before the bridge, and
      `/play` reads neither;
    - connect-src and default-src name the door's origin alone.
  - The shim is best effort on top: fetch omits credentials,
    XMLHttpRequest keeps withCredentials false. A script can still
    reach an unwrapped fetch through a child about:blank frame in the
    same sandbox, or send credentials with sendBeacon or EventSource:
    those fall under the guarantees above.
  - What no shim reaches asks with credentials by the browser's rules:
    the frame's page, its scripts and styles, and the WebSocket, which
    has no credentials mode. Chromium sends a SameSite=None host
    cookie on all of them, and an ingress's client certificate rides
    along. Only another origin for `/play` would keep them in the
    browser.
- The door relays to the bridge under a context the link ends: ending
  it cancels every request, and ReverseProxy then closes the bridge's
  side of a WebSocket, and the browser's.
- Cut at sign-out, by the session's end hook; at lapse, by the
  watchdog; on a failed re-check, every 30 seconds, the same get as
  the person, past the rights cache: a stream ends within one re-check
  of a lost right, not one plus the cache's 15 seconds; at once on the cache's event for a desktop deleted, being
  deleted, made again under its name, or of another owner.
- A re-check the apiserver does not answer keeps the stream for two
  periods: a blip is no proof the person lost the desktop, a minute of
  silence no proof they kept it.
- The bridge gets no cookie, no Authorization and no Referer, and its
  Set-Cookie is dropped: it would land on the door's origin.
- HTTP/1.1 only: ReverseProxy relays a WebSocket by hijacking the
  connection, which HTTP/2 has not.
- An ended link keeps its reason 10 minutes, for the player to say.
- The sweep of lapses and ceilings ticks each second, apart from the
  re-checks: N links behind one slow answer once outlived their link.
  Re-checks run 16 at a time.
- One WebSocket per link, 4 per person, 8 links per person, 10 sessions
  per person: the oldest goes. The pairing and host locks are counted
  and leave their maps when free.
- `/play` is served before the mux: its path cleaning answered a 301
  of its own, without the sandbox. Dot segments are refused instead,
  escaped ones too: the bridge would step past its prefix.

### The bridge

Behind the `Bridge` interface of `cmd/door/internal/play`: where the
bridge listens, whether it is paired, a pairing begun, and the page
that plays. `Bridges` speaks moonlight-web-stream's API, as
deskube-images' `hack/bridge-e2e.sh` drives it.

- The door dials an endpoint of the bridge Service's EndpointSlice:
  named as the Service, labeled with its name and
  `endpointslice.kubernetes.io/managed-by: deskube.desku.be`, and
  controlled by the desktop, by uid. The manager writes it from the
  desktop's own pod alone. The Service's DNS name would take whatever
  the Service's editor made it, an ExternalName to elsewhere included.
  The name comes from `status.bridge`, never computed: a long desktop
  name is cut and hashed. Empty, the desktop offers no Open.
- The door's cache holds only the slices the manager marks, by a label
  selector: not every Service's of the namespaces served.
- `/play/<link>/...` is the bridge's `/play/...`, its fixed prefix.
- The bridge keeps hosts and pairings per user, by `X-Deskube-User`,
  which it believes from any caller. The door sets the desktop's owner,
  the link's person, and drops the frame's copy.
- One host per owner: Sunshine on 127.0.0.1 at the desktop's base port.
  Listed first, added when none: two adds make two hosts.
- The player loads the bridge's `stream.html` for the app titled
  Desktop, `dataTransport=websocket`.

### The player's size

The desktop takes the size of the player's frame: at a stream's start,
then once its changes settle, a window resized or zoomed, the door's
Full screen in or out, the sign-in banner shown or gone. "Resizing to
2560x1440." while it happens.

- Device pixels: the frame's box times devicePixelRatio, even, held
  within 3840x2160 with its ratio kept, 320x200 at least. A size held
  back shows letterboxed: the bridge draws its video `contain`.
- A ResizeObserver on the frame, a second after its last change: a drag
  makes one reconnect, not one per step.
- The bridge's page reads its size from its address,
  `videoSize=custom&videoSizeCustom.width=W&videoSizeCustom.height=H`,
  once: a new size is a new page. Its address gets that and nothing
  else; no message goes to the frame.
- Sunshine runs its prep commands, deskube-resize among them, when it
  launches the app, never when a stream resumes it: a new stream of a
  running app kept the size it was launched at. So before each stream,
  the first included, the player asks `POST /api/play/<link>/resize`,
  and the door closes the app through the bridge, as its owner
  (`/api/host/cancel`). The next stream launches it at its size.
- The app's programs run detached, or it has none: Sunshine closes the
  app, not them, and the desktop's windows stay. desk-session closes
  idle apps the same way.
- A close ends every stream of the desktop: another tab's, a native
  Moonlight's. Accepted: a desktop plays to one person at a time.
- The route asks as the person, as `/play` does, and closes nothing of
  a link of another session, a link still pairing or ended, or a
  desktop made again. A failed close still plays, at the former size,
  and says why.
- Full screen is the door's button alone: the frame's `allow` names no
  fullscreen. The frame is then the full screen element, and stays it
  through a reload. Full screen from within the frame would end with
  the reload its new size asks.
- Cost: a reconnect reloads the bridge's page, about 5.6 MB, as /play
  is no-store, and Sunshine probes its encoders at each launch.

Tests: Go for the route and the close; Chromium through the real page
for the first size, the banner, three resizes within a second making
one close and one load, in device pixels and capped, the Full screen
button in and out, and the frame's address holding the size alone.
Headless Chromium fires nothing on a device scale change alone: a zoom
is tested only as the CSS box it changes.

### Pairing

- On Open, when the bridge is not paired, the door begins a pairing,
  from its own pod, and makes the VdiPairing as the person: the
  requester policy refuses any other name. Client name `browser`: every
  viewer of the namespace reads it.
- The bridge's answer streams the PIN, then the outcome. The door
  reads the PIN and holds the answer open until the pairing ends: a
  caller that leaves may take the pairing with it.
- It never reads the request back: the person may not. It waits for the
  bridge to say paired, or the desktop's `status.pairing` to name the
  request Failed, and gives up after 2 minutes.
- One pairing per desktop at a time: a second request would supersede
  the first, which would fail.

### The door controller

Each VdiDoor gets, in `spec.namespace`, a Deployment, a Service, a
ServiceAccount and a session Secret, all named after it, and a binding
of the account to the reader role in each namespace served,
`deskube-door-<door>`. Its served Secret, `<door>-served`, and a Role
and RoleBinding `deskube-door-<door>.served` there: get and watch on
that Secret, by name. Nothing cluster wide.

- The pod carries `vdi.desku.be/door: <door>`: the desktops' policies
  admit exactly that, in exactly that namespace.
- One replica, Recreate: sessions and links live in its memory. Two pods
  would split them, and a rolling update would run both.
- The session key is made once and kept: a new one signs everyone out,
  and ends every link.
- Client secrets and CAs reach the pod as files, never as arguments.
- Read-only root, no capability, no privilege escalation. No CPU limit:
  every stream goes through it.
- Exposure is the admin's: TLS, a name and a router are theirs to
  choose. `status.service` names what to expose.
- On OpenShift, `config/samples/door-openshift` is that admin's once:
  the namespace, a public OAuthClient, the ingress CA the door trusts
  the OAuth route by, the VdiDoor with a namespace selector, and a
  Route, edge TLS. Applied with the admin's own rights, outside git:
  the manager writes no Route, which would take reading every Route's
  TLS key cluster wide, and an OAuthClient is cluster scoped.
- The manager holds every rule of the reader role, so RBAC lets it bind
  the role with no bind on it. `TestDoorRoleNames` holds the name to
  config/default's prefix, and both.
- The door's own Role names its served Secret: resourceNames are
  written in a role, never in a binding, so a Role per door, in its
  namespace. The manager writes it with the rights it holds on Roles
  and RoleBindings, and RBAC lets it: it holds get and watch on
  Secrets.
- Nothing cluster wide, by design: the manager holds bind on the
  nested container SCC's role, and create on clusterrolebindings would
  let it grant that SCC to an account in every namespace at once, where
  a RoleBinding grants it in one. `TestDoorRoleNames` holds the manager
  to nothing on clusterrolebindings, no write on clusterroles, and no
  get on vdidoors.
- `.served`: a dot, which no door's name holds. `deskube-door-<door>`
  is a reader binding, which another door may hold in this namespace.
- Changed or deleted by hand, the Secret and the Role are written back
  on the next pass: they are in the manager's cache, and wake the door.
- The door's arguments name its Secret, `--served-from`, never a
  namespace: an argument changed rolls the door out.
- Served is resolved here: the names that exist, not ending, and the
  namespaces the selector matches, never `spec.namespace`. From
  Namespaces' metadata, the cache a desktop's group reads too, every
  label kept: no right more on namespaces. A
  namespace made, deleted, ending or labeled wakes the doors that name
  it, select it, old labels or new, or serve it.
- The namespaces not read, or a selector that does not parse after
  CEL, a label value with a space say: served as before,
  NamespacesServed False, `NamespacesUnread` or `SelectorInvalid`. One
  bad edit must not empty the list, end every stream and close every
  policy.
- A named namespace absent or ending is left out, NamespacesServed
  False, `NotFound`: its binding would fail, and hold up every other.
- Order: bindings, then the served Secret, then the status, then the
  bindings of namespaces no longer served deleted. A namespace enters
  the Secret and the status once bound, and leaves both before its
  binding goes. A failed pass adds nothing, and still drops what is no
  longer resolved. The Secret not written, the status keeps its list
  and no binding goes.
- A binding goes 5 seconds after its namespace left the Secret, not in
  the same pass: the door reads the Secret, then loses its right, never
  the other way round. Held in the manager's memory, as the Secret's
  own write brings a pass at once. A manager rolled out takes over in
  about a second and forgets it: a namespace dropped just before is
  unbound at once. That fails closed, the door's reads refused until it
  reads the Secret, milliseconds later.
- The author policy, `config/policy/vdidoor_author.yaml`, applies to
  create and update of doors whose spec changes. The manager writes
  into `spec.namespace` and the served namespaces with its own rights,
  so the policy asks what writing them by hand takes: create on the
  four kinds there, get on each named Secret and ConfigMap, create on
  RoleBindings and every rule of the reader role, and create on
  NetworkPolicies: the desktops' policies admit every pod of
  `spec.namespace` labeled with the door's name to their bridges,
  which believe the user header. An author who may make pods there,
  and RoleBindings, streamed any desktop as anyone. The served
  namespaces cluster wide: an authorizer check costs about a third of
  an expression's budget, so one per namespace would cap the list at
  two. `TestDoorPolicyAsksWhatTheReaderRoleGrants` holds the policy to
  the role. A metadata change, as the garbage collector's, is not
  asked: it holds none of it. A selector is asked as names are, cluster
  wide already; a namespace labeled later is never asked: the label is
  the authorization, see Doors. The door's own Role is not asked: it
  reads no VdiDoor, only get and watch on the one Secret the manager
  writes.
- A client secret several doors share stays beside the manager, which
  copies it to each. A door's writer names the Secret, the issuer it is
  posted to and the namespace its copy lands in: any of the three could
  hand it over. So the Secret opts in by a label, and pins issuer,
  client ID and namespaces by annotations. The manager checks them on
  each pass, and copies one key.
- The namespaces are pinned too: whoever runs pods in the door's
  namespace reads the copy. By a label selector, so a platform's new
  door takes no write to the Secret, and none by default. It names a
  label the namespace carries, as a door's namespaceSelector does.
- `oidc.ca` and `podAnnotations` are not pinned: with both, and a
  network of their own, a writer could stand in for the issuer. They
  hold create on Deployments in `spec.namespace` already, and mount the
  copy.
- One refusal for every cause, `ClientSecretNotShared`: told apart, a
  writer would learn which Secrets exist beside the manager. The cause
  is in the manager's log.
- Refused, the copy goes and the Deployment stays: a spec that names
  another issuer never reaches a pod that holds the secret, and a slip
  in an annotation ends no stream.
- The door reads the file once, so its pod template carries a mark of
  the value, an HMAC under the door's session key. A bare hash would
  let whoever reads Deployments try guesses; the Secret's version would
  roll the doors out on a label.
- A cache of its own holds the offered Secrets: the label, in the
  manager's namespace. The manager's own cache selects one label, and
  selectors take no or. No right more: the manager held Secrets.
- The author policy asks get on the shared Secret, what copying it by
  hand takes, in `deskube-system`: it cannot know a renamed one.
  Weighed: a verb of DeskuBe's own on vdidoors, which no name breaks,
  but which says nothing of the Secret and nobody holds yet. The name
  was chosen, as `relay_exec.yaml` does, and
  `TestDoorPolicyNamesTheManagersNamespace` holds it to config/default.
  Wrong, the manager's check still stands.
- An object of the door's name it does not control is refused,
  `NameTaken`: otherwise a VdiDoor would take over an admin's
  Deployment. Read past the cache, which holds only what DeskuBe made.
- A binding's name taken in one served namespace leaves that one
  unbound and out of the status; the others serve. The name given
  back, it is bound and served on the next pass, a minute at most,
  with no roll out.
- A namespace dropped or unlabeled loses its binding; a door moved to
  another namespace leaves nothing in the former one.
- Deleted, its children go by their owner reference to it, cluster
  scoped.
- `--door-image`, pinned by digest, as the bridge's: by default the
  door CI published from main. Set empty, no door runs, and each says
  `NoImage`.
- Status writes bump no generation, and the controller watches
  generations: no loop.
- The specs run the controller in a manager with config/rbac's
  rights, its cache included, and ask the API server what the door's
  account may do: the served namespaces' list and watch, get and watch
  on its served Secret, nothing else. They label, unlabel and label again a
  namespace with the desktops' controller running, and watch the order:
  never served before bound, never unbound while served, and the
  Deployment never rolled out.

## Order of work

1. Done: VdiInstance as a pod, pairing, owner RBAC, idle shutdown.
   Proven on OpenShift 4.22 without a GPU on 2026-10-05: 59 fps at
   1920x1080 delivered through a NodePort, three sessions in a row.
2. Done: classes and placement, VdiClass and `spec.placement`.
   Proven in envtest only, on no cluster yet.
3. GPU in the pod: a device plugin or DRA handing out the render node,
   with a fixed number of desktops per GPU. A class's placement and
   runtimeClassName pick the GPU nodes and runtime.
   On NVIDIA: [gpu-nvidia.md](gpu-nvidia.md), the design and the
   experiments that prove it, none run yet.
4. Sandboxes inside a desktop, which Steam needs: done as
   `spec.nestedSandboxes`, proven on OpenShift 4.22 on 2026-10-05. The
   pod gets `hostUsers: false`, UID 1000 inside its namespace,
   `procMount: Unmasked`, no privilege escalation, no capability, and a
   service account of its own bound to the stock `nested-container`
   SCC. That SCC sets SELinux type container_engine_t; under
   container_t the /proc mount is denied. The runtime's default
   seccomp filter refuses nested namespaces, so the manager has the
   Security Profiles Operator install its own: podman's default,
   resolved for no capabilities. DeskuBe never writes on a node.
   Without that operator the desktop runs unfiltered and its status
   says so. Gamepads are set aside.
   Steam itself ran in such a pod, filter on, no GPU: its sandbox
   started and the client reached its sign in window.
5. Limits the kubelet does not know: GPU memory through the dmem cgroup
   controller, a frame cap per desktop.
6. Done: pools, VdiPool and VdiClaim. Templates are classes, item 2.
   Proven in envtest only, on no cluster yet.
7. Browser play: the web bridge beside each desktop, and the doors'
   way in. Proven in envtest, the bridge with podman; the door, item 8.
8. The door: sign in, your desktops, the player, and the operator
   running it for each VdiDoor. Proven in envtest, against a fake of
   the bridge's API; on no cluster yet.
9. Copy and paste through the door, text only. Proven in envtest and
   in Chromium against a fake agent; the agent in deskube-images.
   Images and files later.
