# Configuration and container deployment

**Pulse runs without a Pulse configuration file.** It uses c2j tenant settings and Docker by default. Optional YAML overrides defaults or configures additional providers and tenants. `PULSE_CONFIG` contains YAML directly, using the same schema and validation as files, including in the distroless image.

## Source selection

| Priority | Source |
| --- | --- |
| 1 | File explicitly selected by `--config PATH`. |
| 2 | YAML contents in `PULSE_CONFIG`, if the variable is set. |
| 3 | `pulse.yaml` in the working directory, if present. |
| 4 | Built-in defaults. |

Only one source is used. There is no merging, and a selected source's failure does not trigger fallback. A set-but-empty or whitespace-only `PULSE_CONFIG` is an error; unset it to use the local file or built-in defaults. An explicit file ignores the inline value, even if that value is invalid. An explicit missing file fails instead of using the environment.

The value is raw YAML, not a filename, URL, or base64 string. Use real newlines for multiline YAML. Pulse performs no shell expansion or `${VARIABLE}` interpolation. Quoting and expansion performed by your host shell or deployment tooling happen before Pulse receives the value.

Configuration is read once at startup. Restart or deploy a new revision after changes. `check` and `run --once` use the same source selection; `version` needs no configuration. `/config` shows the parsed, redacted configuration regardless of its source, never the raw environment document. See [HTTP API](http-api.md).

Set `log_directory` to save live launch output locally. Pulse's REST API serves
provider archives and local log files. See [launch logs](http-api.md#launch-logs).

## Tenant selection and defaults

Pulse selects the tenant using `--jobdb`, an explicit Pulse target's `jobdb`, `C2J_JOBDB`, then `jobdb` in the nearest ancestor `.c2/config.yaml`. The c2j public settings loader handles both literal and command-valued project settings. Projects using the former `.c2j/config.yaml` location must move their settings to `.c2/config.yaml`; the old location is no longer read. No repository scope is needed: discovery lists all eligible recipe jobs in the tenant, across repositories. Remove obsolete target `cells` and top-level `c2j` settings when upgrading; validation rejects them.

```sh
export C2J_JOBDB=https://jobdb.example.com/acme
pulse
# Equivalent continuous command:
pulse run
pulse run --once
pulse check
pulse version
```

Pulse needs an HTTP(S) JobDB service with a tenant path. A missing tenant produces an error explaining these settings; c2j's `embed:///` database cannot serve remote container workers. Use `jobdb_token_env` on a target when the service needs a bearer token. Multiple targets remain supported through YAML; `--jobdb` can override only a single target. Missing `instance_id` values are stable hashes of the deployment URL, shared by tenants on that deployment.

| Setting | Default |
| --- | --- |
| Providers | Local Docker plus VZ on Apple Silicon with macOS 14 or later |
| Base selector | `ubuntu-26*` |
| Native image | `ghcr.io/colony-2/base2:latest` for Ubuntu 26.04 bases |
| CPU / memory / scratch | Unspecified; no implicit resource requirements |
| Architecture | Docker daemon native architecture first; explicit base requests override |
| Execution timeout | Managed by c2j; no Pulse cap |
| Docker capacity | Daemon CPU/memory capacity; `256Mi` accounting overhead per container |
| Docker `capacity.max_containers` | `0` (unlimited) |
| `max_jobs_per_tenant` | `100` per poll |
| `max_pages_per_tenant` | `1000` per poll |

Job execution requirements override explicitly configured allocation defaults. Omitted resources remain unspecified; Docker applies no corresponding CPU or memory limit, and creates a scratch tmpfs only when scratch is requested. `defaults` in optional YAML changes the fallback values. When providers are explicitly configured, targets specify their `launch_services`. For advanced deployments, keep `instance_id` explicit if it must survive changes to the deployment URL. Executor images still provide c2j and recipe dependencies.

## Base selection and capabilities

```yaml
defaults:
  base: 'ubuntu-26*'
  capabilities: []
```

The native catalog contains `ubuntu-26.04-arm64` and `ubuntu-26.04-amd64`, both
backed by `ghcr.io/colony-2/base2:latest` with an explicit matching platform.
Each `*` anywhere matches zero or more characters, so `ubuntu-26*arm64`
and `ubuntu*` work. Matching is case-sensitive against the entire concrete
name; all characters other than `*` are literal. There are no aliases:
`linux*` does not match an Ubuntu label. Any supported match satisfying the
other requirements is acceptable.
There is no newest-match ordering. Broad selectors can resolve differently across
providers or attempts. Concrete labels select OS/release/architecture together.

Jobs submitted by c2j v0.0.118 use demand schema v4 and require a compatible
worker in the executor image, even when they omit `base`. Pulse still accepts
v3 demands that omit image and platform requirements. Native providers pass the
concrete selected label as `C2J_EXECUTION_BASE`, which c2j compares with each
execution request. Updating Pulse does not update c2j inside an image.

The default allows either architecture. Docker advertises and selects the
daemon's native Linux architecture first, then verified emulated alternatives,
on both macOS and Linux. Explicit selectors such as `ubuntu-26.04-amd64` or
`ubuntu-26*arm64` override that preference. Docker's startup probes determine
which candidates it can execute. Cloud Run and Azure currently advertise AMD64.

`defaults.capabilities` and c2j's claimed capability requirements are combined.
Providers must supply all names exactly; capabilities are not glob selectors.
Current native/v1 transport adapters decline nonempty capability requirements
because they do not provision and verify those optional interfaces. Registered
Go providers can implement them; see [Go providers](implementing-a-go-provider.md).
VZ verifies its configured guest capabilities through the linked library. See [VZ configuration](macos-providers.md).

Select a base with `defaults.base` or the job's `base` requirement. To select an
architecture, use a base such as `ubuntu-26.04-amd64` or `ubuntu-26*arm64`.
Replace legacy image and platform selectors in Pulse configuration and job
requirements with a base offered by one of the target's providers.

Use repeatable `--exclude` flags to remove matching bases from every provider's
catalog for this Pulse process.

```sh
pulse run --exclude 'ubuntu*amd64' --exclude 'macos*17*arm64'
```

Patterns use the same case-sensitive matching as job base selectors. Pulse
skips listed jobs with no eligible base before claiming a lease. If a job
wildcard could still select an excluded base, Pulse submits the first matching
allowed base in provider order. For a wildcard that overlaps an exclusion,
Pulse waits until a provider advertises an allowed base.

On Apple Silicon with macOS 14 or later, an omitted or empty provider map enables
VZ alongside Docker. VZ defaults to two macOS and four Linux job VMs at 4 vCPU
and 8 GiB each. Linux VMs include Docker. Set `vm_counts` to override the per-OS
and shared limits. The default selector remains `ubuntu-26*`. Use
`defaults.base: 'macos*'` for macOS work. See [VZ settings and examples](macos-providers.md).

### Default provider flags

Use `--docker` and `--vz` to enable the corresponding default provider or
`--docker=false` and `--vz=false` to disable it. These flags apply to `pulse`,
`pulse run`, and `pulse check` when the selected configuration has an omitted
or empty `providers` map. At least one provider must be enabled. Explicit
`launch_services` must reference enabled providers. VZ requires Apple Silicon
with macOS 14 or later.

`--docker-config` accepts an inline YAML mapping with the fields from a Docker
provider entry, such as `socket`, `capacity`, and `dependency_cache`.
`--vz-config` accepts the fields under a VZ provider’s `config`, such as
`vm_counts` and `vz`. Use each config flag with its provider enabled.

```sh
pulse check --jobdb https://jobdb.example/acme --vz=false \
  --docker-config '{capacity: {max_containers: 4}}'

pulse check --jobdb https://jobdb.example/acme --docker=false --vz \
  --vz-config '{vm_counts: {macos: 1, linux: 2, total: 2}}'
```

## Execution lifetime

c2j enforces recipe and operation timeouts, cancels process trees, and stops work on lease-renewal failure. Pulse no longer adds a one-hour timer to every container. Docker runs c2j directly and sends the lease through native stdin; no helper or host bind mount is required. Remove obsolete Docker `helper` settings when upgrading.

`defaults.timeout`, if set, is an explicit infrastructure lifetime cap, from one second to one year. Providers must enforce a requested cap or decline it. Docker declines positive caps; use c2j recipe timeouts. Cloud Run and Azure require an explicit cap because their native job APIs require a task timeout. ECS and remote providers can use executor-managed timeouts without a Pulse cap. Cloud adapters still use `pulse-exec` as a stdin bridge; with no cap it applies no timer.

Remote provider protocol 1.2 makes `timeout_seconds` optional: absent or zero means executor-managed timeouts. Protocol 1.3 also allows zero resource quantities, meaning no requirement for those resources. Upgrade remote providers before sending these requests.

## Lease handoff and recovery

Pulse acquires an ordinary JobDB lease for the selected job before asking a provider to start compute. It exports the capability using JobDB's public API and supplies it to `c2j run with-lease --job-id … --lease-file -`. c2j validates and renews that exact lease before running work. It cannot claim a replacement job. Pulse does not heartbeat after acquisition, including during provisioning.

```yaml
poll_interval: 5s
lease_duration: 5m
claim_concurrency: 8
claim_timeout: 5s
batch_size: 100
cooldown: 60s
call_timeout: 2m
batch_timeout: 3m
```

`lease_duration` defaults to `5m` and accepts `1s` through `24h`. Allow enough time for lease acquisition of the batch, provider fallback, scheduling, image pulls, and c2j startup. A longer duration also delays recovery after a lost launch or runner crash; c2j renews with the inherited duration. `defaults.start_window`, when present, must be positive and no longer than `lease_duration`. It constrains actual startup; it does not extend the lease. Docker declines this option because it launches c2j directly; c2j validates the supplied lease on startup.

Claims run concurrently before provider submission, with these controls:

| Setting | Default | Meaning |
| --- | --- | --- |
| `claim_concurrency` | `8` | Maximum simultaneous claim/preparation calls per batch; range 1–100. Actual concurrency is also bounded by the candidate count. |
| `claim_timeout` | `5s` | How long to keep starting claims for a batch. In-flight calls finish normally under `call_timeout` and the remaining `batch_timeout`. |
| `batch_size` | `100` | Maximum candidate claim attempts and therefore maximum acquired leases per provider batch; range 1–100. Failed or unavailable claims count toward this limit. |

Pulse submits as soon as every candidate has been processed, without waiting out the window. Once the time or count limit is met, it stops starting claims, lets outstanding calls finish, and submits the successful subset. Unstarted candidates remain eligible for a later poll and receive no failure cooldown. Attempted claims that fail follow normal backoff; a timed-out claim whose capability was never returned recovers through JobDB lease expiry. A returned but unusable lease is released safely. Fallback reuses the already acquired leases.

`call_timeout` defaults to `2m`, and `batch_timeout` to `3m`. Cold Docker cache creation copies the image's Nix store into a volume and can take more than 30 seconds on VM-backed storage. Docker API requests honor the caller's deadline without a separate 30-second transport cutoff. These defaults leave time within the default five-minute lease for c2j to start and renew it. Explicit timeout settings still apply.

Leave room in `batch_timeout` for provider submission after the claim phase, and in `lease_duration` for claiming plus container startup. Increasing the count or concurrency raises instantaneous JobDB load; increasing the claim window consumes more of the earliest acquired leases' lifetime. The claim window does not cancel requests, so the claim phase can extend beyond it while in-flight calls finish.

`cooldown` is provisioning-failure backoff. After definite non-start, Pulse releases the unused lease by rescheduling the same route with a wait deadline, preserving the client payload and task coordinates for task routes. A job-only alternate is rescheduled without the prior input task coordinates. JobDB persists that wait across controller restarts. Pulse also keeps local failure backoff, including claim/preparation failures. Accepted and uncertain submissions have no local cooldown: they retain their lease until c2j releases it or it expires. A successful executor yield can therefore be scheduled on the next poll without waiting for an old cooldown.

The configured `jobdb_token_env` authorizes discovery and claiming on the controller. It is not copied into the job container. Use JobDB v0.0.70 and c2j v0.0.118 (or compatible versions), with a provider supporting sensitive stdin. Upgrade the server and worker as well as Pulse: workers must decode version 2 lease capabilities, and the server must enforce `ListJobsRequest.AvailableRoutes`. No activation API or lease transfer transaction is required. See [provider image and transport requirements](providers.md).

Discovery sends `defaults.routes` to JobDB as `AvailableRoutes` on every page. JobDB applies current lease eligibility, including due alternate routes, before pagination. Pulse does not infer eligibility from the stored `NextRoute`, status, or timestamps. A job-only route (empty task type) is not a wildcard. Acquisition rechecks the same supported routes atomically; a lost race launches nothing, and the acquired route and client payload govern execution. Local cooldown, duplicate suppression, resource validation, and provider admission still apply.

## Provider package advice

Set `accept_package_advice: true` on an individually configured provider only
when it supports optional package advice in the structured launch contract:

```yaml
providers:
  runners:
    type: plugin
    accept_package_advice: true
    plugin:
      command: /usr/local/bin/pulse-provider-example
```

The default is `false`. This setting applies only to SDK process plugins and
statically configured SDK reverse providers. Negotiating the SDK protocol is
not opt-in, and dynamically registered providers do not receive advice. Pulse
takes advice from the acquired lease for the selected allocation; absent or
unusable advice does not prevent a launch. Providers may ignore advice without
affecting placement or retry behavior.

A provider may set `PULSE_PREINSTALLED_PACKAGES` for the launched worker: unset
means no report, `[]` means none, and a nonempty JSON array reports the exact
refs it actually preinstalled for that launch. Pulse does not set or infer the
report. Neither the advice nor the report signals readiness or authorizes
preparation; c2j still owns recipe-authorized setup.

## Docker dependency caches

The Docker provider automatically creates shared dependency volumes for
`ghcr.io/colony-2/base2` images, including tags and pinned digests. No host Nix,
manual volume setup, or daemon is required. Other images run without these mounts.
Optional overrides:

```yaml
providers:
  docker:
    type: docker
    dependency_cache:
      enabled: true
      namespace: default
      generation: "1"
      max_age: 720h
```

These are the defaults. Set `enabled: false` to use container-local stores.
Change `generation` to get fresh stores. Cache identity includes the JobDB
instance, tenant, native platform, namespace, and generation, **not the image**.
Assume one Pulse instance per Docker host; Docker aliases must agree on cache
policy. `max_age` accepts positive Go durations up to `8760h` and measures age
since volume creation, not time since last use.

Pulse creates two local Docker volumes named `pulse-cache-v2-<key>-nix` and
`pulse-cache-v2-<key>-tools`. The new `base2` image supplies Nix outside an empty
`/nix`. Pulse mounts the Nix volume at `/nix` with Docker copy-up disabled, runs
`nix-store --init`, and writes `/nix/.pulse-ready` only after success. No image
contents are copied, no image capability labels or volume validation are required,
and no Nix daemon or host setup is needed.

Pulse checks the ready file with one temporary container on first use after each
restart and remembers readiness for subsequent jobs. The helper is removed after
completion; pruning stopped containers does not lose readiness. A missing marker
causes an unused cache pair to be discarded and initialized again. Other helper
failures leave existing volumes intact. Workers referencing the volumes prevent
removal. Initialization errors fail the launch; they do not silently fall back to
a private store.

All workers in the tenant scope share read/write access to the live Nix store and
its database, including across different `base2` image versions. The image must
keep its Nix store format compatible; bump `generation` for an incompatible Nix
upgrade. Profiles remain container-private. The tools volume
uses image-specific subdirectories under `/var/cache/pulse/images/<image-key>` for
c2j prepared environments, uv downloads, pnpm's store, and Nix's complete cache
directory ([`NIX_CACHE_HOME`](https://nix.dev/manual/nix/2.34/command-ref/env-common.html)=`<image-root>/nix`). This includes fetch metadata,
SQLite journals, downloaded source objects, and compatible evaluation caches.
`HOME` and `XDG_CACHE_HOME` are unchanged; unrelated caches remain private.
Changing the image starts a fresh fetch/evaluation cache, while retaining the
shared Nix store. This requires Nix's `NIX_CACHE_HOME` support, verified with the
supported base image's Nix 2.34.3.

Nix controls freshness using `tarball-ttl`, which defaults to **3600 seconds** in
the supported image. Pulse preserves explicit image and job `NIX_CONFIG` settings;
it does not force refresh, offline mode, or a TTL. The TTL is measured from Nix's
recorded fetch/check time. Warm reads do not extend it, and volume `max_age` is
an independent cleanup policy. A long-running job can therefore resolve a newer
branch revision after expiry; this cache does not pin a revision for a whole job.

Separate containers reuse fresh GitHub branch resolutions without another
upstream lookup when the associated cached data is available. Missing source
objects or metadata are fetched again on demand. Concurrent misses may each
contact upstream: two simultaneous cold or expired lookups produced two branch
requests in the Nix 2.34.3 integration test, while warm lookups produced none.
Pulse relies on Nix's concurrency support and does not coalesce simultaneous
refreshes. This is local Docker-volume reuse, not a cross-host cache.

The initializer creates the Nix cache directory for the base image's root runtime
user. It follows the tools volume's generation rotation, missing
volume recovery, and idle cleanup. Replacing an unready or
missing Nix store also clears its tools volume, preventing stale prepared records.

Workers use `NIX_REMOTE=local` with automatic GC disabled. The image-provided
Python is used; automatic interpreter downloads are disabled. Conflicting cache
environment settings and scratch paths overlapping these mounts are rejected.
Shared writable executable caches assume jobs within a tenant trust each other.
Workers must not run Nix GC, optimization, repair, or delete shared store contents.
Old `pulse-cache-v1-*` volumes are not reused or automatically migrated.

Pulse checks for expired pairs at startup and at most hourly during polling,
deleting only pairs with no container references and no uncertain creates. Active
workers continue using their stores when Pulse stops. Volumes have no disk quota.

For manual maintenance, **stop Pulse and wait for every worker using the store to
exit first**. Find its Nix volume name:

```sh
docker volume ls --filter label=pulse_cache_layout=2 --filter label=pulse_resource_role=nix
```

Set `NIX_VOLUME` to that name, then run GC:

```sh
NIX_VOLUME='pulse-cache-v2-<key>-nix'
docker run --rm \
  --mount "type=volume,src=$NIX_VOLUME,dst=/nix,volume-nocopy" \
  --env NIX_REMOTE=local --entrypoint nix-store \
  ghcr.io/colony-2/base2:latest --gc
```

To reset instead, remove both volumes; Pulse provisions them on next use:

```sh
docker volume rm "$NIX_VOLUME" "${NIX_VOLUME%-nix}-tools"
```

Verified on Linux ARM64 with `base2:latest` digest
`sha256:3b4142dc96d494e391e23d3486049e8c6b78cfa85a06a414d634265b7e794d5a`,
c2j `0.0.105`, and Nix `2.34.3`: coverage includes supplied-lease execution,
concurrent installs, offline warm reuse after restart, sharing across different
images, and fetch-cache TTL, isolation, concurrency, and recovery checks.
Native amd64 and macOS/Colima verification
remain for CI. The controller library is pinned separately in [go.mod](../go.mod).

## Docker or a native executable

Copy [container.yaml](../examples/container.yaml), edit the deployment settings, then load its contents on the host:

```sh
export PULSE_CONFIG="$(cat pulse.yaml)"
pulse check
pulse
```

For Docker, pass the environment variable by name:

```sh
docker run --rm --init --read-only --tmpfs /tmp -p 8080:8080 \
  -e PULSE_CONFIG -e PULSE_PROVIDER_TOKEN \
  ghcr.io/colony-2/pulse:latest
```

The host file is just an authoring convenience. You can instead store the entire YAML directly in your deployment's environment settings. The container needs no configuration mount, shell, or startup script. Credentials remain in separate secret/environment settings or cloud identities; fields such as `token_env` and `jobdb_token_env` name those variables.

For example, a shell can set the document directly using single quotes, which preserve literal dollar signs and newlines:

```sh
export PULSE_CONFIG='
defaults:
  base: ubuntu-26.04-amd64
  cpu: "1"
  memory: 1Gi
  scratch: 1Gi
providers:
  runners:
    type: remote
    endpoint: https://runners.example.com
    token_env: PULSE_PROVIDER_TOKEN
targets:
  - instance_id: production
    jobdb: https://jobdb.example.com/acme
    launch_services: [{name: runners, priority: 1}]
'
```

## Google Cloud Run

For a simple Cloud Run service deployment, add `PULSE_CONFIG` under **Containers → Variables & Secrets**, with the complete YAML as its value. Leave container arguments unset so an explicit `--config` does not override it. Environment settings belong to the service revision. Cloud Run limits each environment variable to 32 KB; larger configurations can use a mounted file. See [Cloud Run environment configuration](https://docs.cloud.google.com/run/docs/configuring/services/environment-variables).

If you already store the document in Secret Manager, Cloud Run can inject a selected version as the `PULSE_CONFIG` environment variable instead of mounting a file. See [secret injection](https://docs.cloud.google.com/run/docs/configuring/services/secrets). Use the controller's attached service account for cloud API access as described in [cloud authentication](cloud-authentication.md).

Pulse's continuous polling needs **instance-based billing and at least one minimum instance** so CPU remains available without HTTP traffic. See [background processing settings](https://docs.cloud.google.com/run/docs/configuring/billing-settings). Leave `http.listen` unset to use Cloud Run's `PORT` value.

## Mounted-file alternative

File configuration remains available for larger documents and deployments that already manage mounts:

```sh
docker run --rm --init --read-only --tmpfs /tmp -p 8080:8080 \
  --mount "type=bind,source=$PWD/pulse.yaml,target=/etc/pulse/pulse.yaml,readonly" \
  -e PULSE_PROVIDER_TOKEN \
  ghcr.io/colony-2/pulse:latest --config /etc/pulse/pulse.yaml
```

The file must be readable by UID/GID `65532:65532`. The image no longer supplies `--config /etc/pulse/pulse.yaml` as default arguments, so existing deployments using that mounted path must add the explicit arguments shown above. No source is baked into the image; environment-only deployments start it without arguments.

## Provider discovery and placement

Every provider implements `GetCapabilities`. Startup logs show its ordered base
labels and whether the catalog is complete, plus the VZ provider's configured slot count.
A separate message explains whether VZ was enabled automatically.
These describe configured support, not idle capacity or warmed images.

Before claiming a lease, Pulse checks the listed job requirements against the
target's launch services. One advertised base must match the selector and
supply every requested capability, even when the provider marks its catalog
partial. Pulse refreshes these catalogs each poll. Jobs skipped at this step
remain available in JobDB without a Pulse cooldown.

Unavailable, invalid, or unknown discovery leaves the provider eligible for
placement. Pulse defers unreadable listed requirements to the lease snapshot.
Jobs explicitly requesting an image, a platform, or an `oci:` selector are
skipped before lease acquisition.

Pulse refreshes capabilities per batch before submitting and checks the current
leased demand again. Providers check resources, deadlines, and current capacity
at admission. If all providers rule out the leased demand, Pulse releases the
unused lease with backoff. Accepted or uncertain submissions retain the lease.
