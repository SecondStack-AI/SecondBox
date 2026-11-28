# Downstream release integration

Choose a published stable release, read its deployment boundary, and use that
version consistently for binaries, SDKs, images, and standard bundles. In the
examples below, replace `VERSION` with the chosen numeric version. The tag and
attached files identify one release; the publishing workflow does not rebuild them.

For [v0.35.0](../releases/v0.35.0.md), v0.34.0 deployments update in place with migration 0045. Keep Public API v1, Runner protocol 8, and the existing standard Profiles and Firecracker bundles. Update all control-plane processes before sending absolute wait deadlines. Clients discover FIFO admission through the Subject capacity response and replay the same idempotency key and both wait fields. Verify and pin both published manifests and use the matching SDK version.

For [v0.32.4](../releases/v0.32.4.md), v0.32.1/v0.32.2 deployments update in place with no new migration, public API, Runner protocol, standard Profile or Firecracker bundle boundary. Keep the control plane, Runners, fleet controller and enrollment tools on the same build. The optional AWS pre-baked AMI path uses an explicitly pinned bundle and fresh enrollment per worker; its bundle command takes the published enrollment binary between the CA and output directory. Rebuild earlier bundles made from a mutable execution cache, inspect them for copied registry authentication and revoke credentials that were included. The AMI provisioner also needs scoped `ec2:GetConsoleOutput` and `ec2:StopInstances`; worker roles do not. Upgrades from v0.31.x or earlier must follow the complete [protocol-8 cutover procedure](../releases/v0.32.1.md#deployment-boundary), including object cleanup before recovery capture and enrollment/start verification before reopening service. Use the selected release's manifests and checksums and qualify its actual AMI and private network on the intended site. v0.32.3 was withdrawn before publication and must not be deployed.

For [v0.32.2](../releases/v0.32.2.md), deployments from v0.14.0 onward update in place with migrations 0039–0043 and a coordinated Runner protocol 7 → 8 cutover. Follow the release's quiescing procedure: pause admission, settle in-flight fleet evacuation and retirement before pausing fleet reconciliation, settle transfers and cleanup, stop Sandboxes and Runners, and preserve matching PostgreSQL, Runner storage and committed archive objects. Update the control plane, all Runners, fleet controller and enrollment tools to the exact same build. v0.32.0 was withdrawn before publication, and v0.32.1 published only the amd64 runtime set. Archive tiering remains explicitly configured. The public API retains version v1 with additive archive/fleet routes and residency fields; guest protocol 1, standard Profile revisions and Firecracker bundles are retained. Pin the new release manifests, image digests, binaries and SDKs before enabling tiering or elastic workers.

For [v0.31.0](../releases/v0.31.0.md), deployments from v0.14.0 onward update in place with no database migration; public API v1, Runner protocol 7 and standard Profile revisions are unchanged, so v0.30.0 and v0.31.0 peers connect in either update order. Before updating, make sure `SECONDBOX_DATA_PLANE_MAXIMUM_SESSION_BYTES` is unset or at least 65,536, and that every Profile with ports has `execution.streamWindowBytes` of at least 65,536; switch Sandboxes pinned to a smaller-window revision to a corrected one, or recreate them, before relying on proxied Ports. Pin the amd64 `microvm.bundleManifestDigest` from the artifact manifest, install the bundle, and materialize snapshot-resume templates from it before those Runners start; replace the gVisor materialization while each gVisor Runner is stopped and pin its new digest. The arm64 bundle is unchanged. Rebuild client-selected execution images with this release's image builder to carry the fixed guest agent. Move SDK pins to v0.31.0 and drop any caller-side Port write chunking: `PortTunnel.send` and `PortTunnel.Write` split writes within the 65,536-byte message bound, and a failed TypeScript `send` rejects every later one.

For [v0.30.0](../releases/v0.30.0.md), deployments from v0.14.0 onward update in place with no database migration; public API v1, Runner protocol 7, the Firecracker bundles, gVisor materialization inputs and standard Profile revisions are unchanged, so v0.29.0 and v0.30.0 peers connect in either update order. Update every control-plane process to receive `version` and `sourceCommit` from `GET /healthz`; v0.29.0 Runners need no update for this feature. A client that requires a server feature must treat a missing version as unknown support, and use the responding server's version rather than its own SDK version. The response identifies one control-plane process, not connected Runners or backend capabilities.

For [v0.29.0](../releases/v0.29.0.md), deployments from v0.14.0 onward update in place with no database migration; public API v1, Runner protocol 7, the Firecracker bundles and standard Profile revisions are unchanged, so v0.28.0 and v0.29.0 peers connect in either update order. The control plane, Runner, image fetcher, gVisor guest agent and CLI binaries are rebuilt with Go 1.26.10, which distrusts the compromised eMudhra intermediates, and the images ship `ca-certificates` `20250419~deb12u2`; update the control plane, every Runner, image fetchers and pinned CLI binaries, and do not rebuild old images in place. Pin the new gVisor materialization digest from the artifact manifest and replace the gVisor assets while each gVisor Runner is stopped. Firecracker guests on the default image keep the `secondbox-0.17.0` trust store and guest agent until a later bundle replaces it, and client-selected execution images keep their own CA bundle on either backend: a start that omits the image reuses the pinned digest, so select a rebuilt image explicitly.

For [v0.28.0](../releases/v0.28.0.md), deployments from v0.14.0 onward update in place; back up PostgreSQL first, because migration `0038_start_capacity_wait_deadline` makes rollback require the backup, and stop every v0.27.x control-plane process before v0.28.0 starts. Runner protocol 7, the Firecracker bundles, gVisor materialization inputs and standard Profile revisions are unchanged, so v0.27.1 Runners need no update. A consumer that waits for compute can send `capacityWaitMilliseconds` on start and create and handle `capacity_wait_expired` with a fresh Sandbox read and a new `Idempotency-Key`; an expired create leaves its Sandbox stopped, so start it rather than creating another. A compute-only `429 quota_exceeded` is now retryable with `retryAfterMilliseconds`, while a request that exceeds a compute limit on its own stays non-retryable. `getPoolCapacity` and `getTenantPoolCapacity` report aggregate RunnerPool capacity, pending starts, and storage-latched Runners.

For [v0.27.1](../releases/v0.27.1.md), deployments from v0.14.0 onward update in place with no database migration; public API v1, Runner protocol 7, the Firecracker bundles, gVisor materialization inputs and standard Profile revisions are unchanged, so v0.27.0 and v0.27.1 peers connect in either update order. Update the Runners to receive the fixes. A Workspace's next stop or fence after its guest deleted files attempts to reclaim the freed blocks, and a consumer that meters `exclusiveBytes` sees the reclaimed unshared extents leave it in the next storage observation; blocks shared with a Snapshot stay with the Snapshot. See the release notes for the conditions under which a pass declines.

For [v0.27.0](../releases/v0.27.0.md), deployments from v0.14.0 onward update in place with no database migration; public API v1 gains `unsealRunnerPoolBackend`, and Runner protocol 7, the Firecracker bundles, gVisor materialization inputs and standard Profile revisions are unchanged, so v0.26.1 and v0.27.0 peers connect in either update order. A consumer that switches a RunnerPool between Firecracker and gVisor stops every Sandbox of the pool through the lifecycle API and waits for its Operation, stops every Runner of the pool, unseals the pool, and starts the Runners on the other backend under the same `runner_id`; see the gVisor runtime guide.

For [v0.26.1](../releases/v0.26.1.md), which publishes the [v0.26.0](../releases/v0.26.0.md) changes, deployments from v0.14.0 onward update in place with no database migration; public API v1, Runner protocol 7, the Firecracker bundles and standard Profile revisions are unchanged. Every `[[runners]]` declaration must state `compute_backend`: add `compute_backend = 'firecracker'` before updating. A consumer that renders a same-host or remote gVisor Runner declares `compute_backend = 'gvisor'` with the `gvisor_*` settings, sets `deployment.runner_image` to the artifact manifest's `gvisor.runnerReference` for a same-host Runner, and materializes the `gvisor-artifacts` image; the deploy CLI takes the materialization digest from the artifact manifest. `secondbox-deploy runner-template` requires `--backend`.

For [v0.25.0](../releases/v0.25.0.md), deployments from v0.14.0 onward update in place with no database migration; public API v1 and standard Profile revisions are unchanged. Runner protocol generation 7 is required exactly, so replace the control plane and every Runner together. Drop every signing input: the `secondbox.toml` public-key fields, the `*_PUBLIC_KEY` and `*_PUBLIC_KEY_SHA256` variables of remote Runner and image-fetcher environments, and any pin of `microvm.signingKeyFingerprint`; pin `microvm.bundleManifestDigest` instead. Client execution images are no longer signed. Materialize snapshot-resume templates from the new bundle before the updated Runners start. Arm64 Runner hosts can consume the published `secondbox-0.25.0-arm64-artifact-manifest.json` and `v0.25.0-arm64` images.

For [v0.24.0](../releases/v0.24.0.md), deployments from v0.14.0 onward update in place; Runner protocol `[6,6]`, the Firecracker bundle, and standard Profile revisions are unchanged from v0.23.0. Runners stay protocol-compatible in either update order; update them to receive the direct File transport fix. Back up PostgreSQL first: migration `0037_subject_sandbox_policy_profiles` rewrites stored Subject Sandbox policies from `profile` to `profiles`, so rollback requires the backup. Subject policy writers must move with the control plane: `PUT /v1/subjects/{subjectRef}/sandbox-policy` takes `profiles` and `desired` returns it. Pause policy writes, stop every v0.23.0 control plane, start v0.24.0, deploy clients built on the v0.24.0 SDKs, then resume. A consumer that moves Sandboxes between Profiles with `switch-profile` should name every such Profile in one Subject policy and grant all of them to the Tenant and its application authorities.

For [v0.23.0](../releases/v0.23.0.md), deployments from v0.14.0 onward update in place with no database migration. Public API v1, Runner protocol `[6,6]`, the Firecracker bundle, and standard Profile revisions are unchanged from v0.22.0, so a consumer of the published amd64 release only moves its SDK and binary/image pins. Build automation that calls the image build scripts must set `SECONDBOX_CLIENT_IMAGE_ARCHITECTURE` or `SECONDBOX_RUNNER_MICROVM_ARCHITECTURE` and rebuild any prepared rootfs source. Upgrades from older releases must also follow their intervening requirements below.

For [v0.22.0](../releases/v0.22.0.md), deployments from v0.14.0 onward update in place. Public API v1, Runner protocol `[6,6]`, the Firecracker bundle, and standard Profile revisions are unchanged from v0.21.0. Back up PostgreSQL first: migrations `0035` and `0036` change quota bookkeeping, and rollback to v0.21.0 requires that backup. Update the control plane and all Runners to receive the cancellation fixes, then move the SDK and binary/image pins to v0.22.0. v0.21.0 and v0.22.0 peers can connect in either update order. Upgrades from older releases must also follow their intervening migration, attribution, gateway, and grant requirements below.

For [v0.21.0](../releases/v0.21.0.md), deployments from v0.14.0 onward update in place; update the control plane and all Runners together, because the Runner protocol window becomes `[6,6]`, and keep the pre-update database backup, because migration `0034_per_exec_attribution` makes rollback a database restore. `StartSandboxRequest.attributedExecution` is removed: clients pass `attributedExecution` on the buffered or streaming exec instead, and SDK coordinates must move with the control plane. Every Runner hosting Sandboxes of an attribution-permitting Profile, such as the standard `agent-compartment`, needs the `attributed_socket` route for its gateway before the update, or those Sandboxes no longer start. Configure the routes, pause attributed traffic and let in-flight attributed commands finish, update, deploy clients built on the v0.21.0 SDKs, then resume. Standard Profile revisions and the Firecracker bundle are unchanged from v0.19.0.

For [v0.20.0](../releases/v0.20.0.md), deployments from v0.14.0 onward update in place; update the control plane and all Runners together and keep the pre-update database backup, because the new migrations make rollback a database restore. Exec, Terminal, file, directory and Port session requests now require the Sandbox's Profile in the application authority's `profileGrants`. `extendTenantCeiling` and `extendApplicationAuthority` ship in v0.20.0 and do not exist on earlier control planes, so audit grants before updating, pause traffic that depends on a missing grant, update the control plane and Runners, add the missing grants with those routes without re-creating authorities, then resume. Client execution image builds must set `SECONDBOX_CLIENT_IMAGE_BROWSER_POLICY` (`forbid` keeps the previous behavior). Standard Profile revisions and the Firecracker bundle are unchanged from v0.19.0.

For [v0.19.0](../releases/v0.19.0.md), Profiles no longer pin execution bundles and deployments from v0.14.0 onward update in place; update the control plane and all Runners together. A bundle change no longer blocks an in-place update, and existing Sandboxes start on the new bundle with their Workspaces intact. Drop `runtimeBundleDigest` and `toolchainBundleDigest` from Profile specs and fixtures, recompute the spec digests of declarative resource documents as described in [declarative resources](declarative-resources.md), update pinned standard Profile spec digests from the new release's artifact manifest (revision numbers are unchanged), and remove `deployment.signed_asset_catalog` from `secondbox.toml`.

For [v0.18.0](../releases/v0.18.0.md), a v0.17.0 deployment updates in place: the Firecracker bundle, Runner protocol generation 5, and migration baseline are unchanged. gVisor consumers must deploy the image fetcher, a reflink-capable execution image cache, and registry configuration beside every gVisor Runner before updating; see the release notes for the settings.

For [v0.17.0](../releases/v0.17.0.md), the new Firecracker bundle changes runtime and toolchain identities. The guided updater refuses an in-place update. Retire Sandboxes, retain a coordinated backup, reinstall with a fresh database and separate Runner storage root, and recreate resources against the new bundle and standard revisions. The release keeps Runner protocol generation 5 and the v0.15.0 migration baseline.

Historically, [v0.16.0](../releases/v0.16.0.md) allowed v0.15.0 to update in place, and [v0.15.0](../releases/v0.15.0.md) accepted the exact v0.14.0 migration baseline. Other clean-install boundaries still require the procedure in their target release notes.
The Go module's `retract` directives identify withdrawn versions.

## Server feature checks

`GET /healthz` reports the release identity of the control-plane process that answered: `{"status":"healthy","version":"VERSION","sourceCommit":"COMMIT"}`. The probe needs no credential. A client that depends on a feature added after the release it was built against compares `version` with the release that introduced the feature, as named in the changelog, before it sends requests that use the feature. For example, `capacityWaitMilliseconds` on start and create needs `0.28.0` or later; an older control plane rejects the request member as unknown. Treat the feature as unsupported when the fields are absent (control planes released before this field) or when `version` is not a release number, such as `0.0.0-development` from a local build.

The value describes only the answering control-plane process. It does not report connected Runners: the Runner protocol generation is negotiated on each Runner connection, and the release notes state when a feature also needs updated Runners. Bounded start waits need only the control plane. Behind a load balancer each control-plane process answers for itself; the update procedures stop every older control-plane process before a newer one starts, so differing answers mean the update is incomplete.

## Workspace archive and elastic-fleet integration

Workspace archiving, residency observations and elastic-fleet APIs require
v0.32.1 or later and Runner protocol generation 8 on every connected Runner.
Check the answering control plane's release identity and the selected release's
protocol window; a newer SDK alone does not update the server or its fleet.

Configure the object-store tier and automatic per-Profile policies explicitly.
Applications should use bounded capacity waits for cold create/start, refresh
Sandbox observations through `archiving` and `restoring`, and handle a
`workspace_mutation_conflict` while an archive owns the mutation slot. Report
compressed archive bytes separately from resident allocated/exclusive bytes;
reading storage inventory must not start an archived Workspace.

Update the control plane, all Runners, fleet controller and enrollment tools
together as described by the release's upgrade notes. Pin the execution-image
builder revision and digest-pinned image alongside the selected release.
See [storage-tiering operations](workspace-storage-tiering.md) and
[AWS workers](../../deploy/aws-fleet/README.md) for operator-owned configuration
and recovery boundaries.

## Linux arm64 hosts

A release can also publish an arm64 artifact set under the same tag, described by `secondbox-VERSION-arm64-artifact-manifest.json`; check that the selected release carries it.
It names the arm64 Runner, microVM artifacts, control-plane and installer-tools images, and the standard Profile revisions of the `standard-arm64` RunnerPool.
Its SDK, binary, OpenAPI and install-bootstrap entries are identical to the amd64 manifest.
A consumer that deploys on both architectures pins both manifests and selects by host architecture; standard Profile revisions match, but their spec digests differ by RunnerPool.
Verify it the same way:

```text
secondbox-deploy verify artifact-manifest https://github.com/SecondStack-AI/SecondBox/releases/download/vVERSION/secondbox-VERSION-arm64-artifact-manifest.json
```

The guided installer and gVisor remain amd64-only.

## gVisor and the v7 artifact manifest

The current artifact manifest uses schema `secondbox.release/artifact-manifest/v7`, which identifies the Firecracker bundle by `microvm.bundleManifestDigest` and records no signing key; recorded v5 and v6 manifests still decode.
Downstream consumers that deploy the gVisor backend track its `gvisor` section in addition to the Firecracker `microvm` bundle:

- `ghcr.io/secondstack-ai/secondbox/runner-gvisor@sha256:...` (`gvisor.runnerReference`), the runner image. Since v0.18.0 it also runs the unprivileged `secondbox-image-fetcher` container that every gVisor Runner requires.
- `ghcr.io/secondstack-ai/secondbox/gvisor-artifacts@sha256:...` (`gvisor.imageReference`), the transport carrying the flat root, launch artifacts, verifiers, and materialization.
- `secondbox-VERSION-gvisor-materialization.json` (`gvisor.materialization`), with `gvisor.materializationDigest` and `gvisor.flatRootDigest` as the identities a node materialization must reproduce, and `gvisor.runscRelease`.
- `secondbox-VERSION-gvisor-qualification-evidence.json` and `secondbox-VERSION-gvisor-pod-qualification-evidence.json` (`gvisor.qualificationEvidence`, `gvisor.podQualificationEvidence`), the host evidence and, for a full release, pod evidence bound to the release commit. Default releases do not carry pod qualification; consumers requiring it must select a full release.

Recorded v5 manifests remain readable for legacy release verification. Schema readability alone does not imply update compatibility; check database, bundle, and protocol boundaries separately.

Download the `secondbox-deploy_VERSION_OS_ARCH` binary and verify it against the public `SHA256SUMS`. Then verify the published artifact manifest and every HTTP release object it references:

```text
secondbox-deploy verify artifact-manifest https://github.com/SecondStack-AI/SecondBox/releases/download/vVERSION/secondbox-VERSION-artifact-manifest.json
```

Keep an operator-reviewed production `secondbox.toml` input containing explicit database, platform and Runner authority, secret-file, ingress, Runner placement, workspace, network, gateway, capacity, and retention choices. It contains no application-authority file. Materialize the deployment with:

```text
secondbox-deploy init --mode production \
  --input /protected/operator.toml \
  --artifact-manifest https://github.com/SecondStack-AI/SecondBox/releases/download/vVERSION/secondbox-VERSION-artifact-manifest.json \
  /srv/secondbox/deployment
secondbox-deploy compose /srv/secondbox/deployment/secondbox.toml up
```

Select any explicit combination of `agent-compartment`, `durable-coding`, and `agent-compartment-isolated` in `[standard_resources]`; provide deployment inventory and only the gateway mappings required by the network-enabled selections. Do not copy their RunnerPool or Profile specifications. Reapplying the deployment validates the installed immutable lineage and appends only a missing release-owned revision.

For attributed execution, select an `agent-compartment` revision that declares
`attributedExecution`, and configure its gateway's `attributed_socket` on the
Runner host. Every Runner hosting such Sandboxes needs that route in the pinned context: an Assignment without it fails, and a home Runner without attributed routing cannot start them. Existing Sandboxes retain their pinned revision; each Assignment resolves the numeric connection grant from the current Profile head. Read the actual
revision and spec digest from the selected release's standard bundle rather
than deriving revision numbers from a version. The isolated Profile has no
attributed permission. Read the public API and Runner protocol windows from the selected manifest
(v0.18.0 uses version 1 and `[5,5]`; v0.21.0 introduces per-exec attribution with `[6,6]`; v0.25.0 uses `[7,7]`). Permitting Profiles also require the advertised `per-exec-attribution`
capability. See [Profiles and authorization](../design/profiles-and-authorization.md).

After readiness, log in with the platform token, create each Tenant and its tenant-controller authority, log in with the returned controller token, then create the Subject and application authority. Capture each bearer token from its successful creation response; it cannot be retrieved later. The source-free CLI sequence is documented in [SDK, CLI, and Flue integration](sdk-cli-and-flue.md). The repository scenario harness uses this same sequence and creates a separate application authority for the optional `sandbox:ports:direct` grant.

Import the existing SDKs at the same coordinated version:

```text
go get github.com/SecondStack-AI/SecondBox@vVERSION
npm install @secondstack-ai/secondbox@VERSION
```

Production configuration must retain the digest-pinned control-plane and Runner image references and the installed verified artifact manifest. The independently configured microVM trust and asset identity must remain consistent with that manifest. Never replace release facts with version tags, `latest`, local builds, a source checkout, copied SDK files, copied Compose files, or consumer-owned standard-resource reconciliation.

After publication, record the stable release and artifact-manifest URLs, the `SHA256SUMS` and artifact-manifest digests, npm integrity, OCI digests, binary checksums, standard Profile revision/spec digests, platform matrix, and protocol windows. Those immutable values are the canonical inputs to downstream SecondStack Agent Platform and Agent Claude integration work.

### Attributed connection policy adoption

Deploy a control plane and client with the delegated Subject connection contract,
then explicitly apply the updated standard `agent-compartment` bundle. Its appended
revision grants default 128 and ceiling 4096. Code deployment alone cannot raise an
operator-owned grant. Existing Sandboxes on permitting revisions, including old two-connection
pins, adopt the new numeric default on their next Assignment without recreation;
their pinned gateway and all other authority remain unchanged. Active Assignments
retain their admitted limit. The existing runner protocol already transports the
finite numeric bound; retain normal compatible control-plane/runner release pins.

CT writes the complete Subject Sandbox policy, preserving lifecycle and connection
selections when editing either. One policy names, in `profiles`, every Profile its
Sandboxes may be created in or switched between, so a switched Sandbox keeps the
same selection. Its first compatible upstream release must include
the unchanged-block allowance for both lifecycle and attributed selections: a saved
value for the same Profile remains valid in a complete PUT after operator tightening
or removal of attributed permission. Effective resolution still enforces the grant.
CT must not discard the saved desired value by clamping it before PUT.
It can display prospective default, effective value,
and ceiling from the policy read response, but must not label that value as active
generation state. Downstream proxy limits are independent. No release version,
artifact digest, or capacity claim is implied by this contract; use the actual
published and verified release when updating downstream pins.
