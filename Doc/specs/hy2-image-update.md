# Hysteria 2 image maintenance in v2

Passim-managed Hysteria 2 instances default to automatic stable image installation in the daily 03:00–04:00 UTC window. Administrators can disable automatic installation per instance, change its window, or manually check and confirm a pinned digest at any time. Instance settings show the running version and image, checked target, last check and attempt history.

Only Passim-owned Hysteria instances qualify. The service must establish the old container identity, resolve the official stable version to an immutable image reference, pull and validate it, and verify the baseline before taking the old instance offline. It must preserve configuration, authentication, certificates, published ports and subscription identity. An authenticated Hysteria client must work over IPv4 and also over IPv6 for dual-stack instances. A failed verification requires a rollback and another client verification. The result distinguishes a verified recovery from an unsuccessful rollback. Interrupted switches require inspection.

## Operation

Open the owning node’s Web interface and select **Hysteria → Settings → Hysteria 2 image updates**. A check accepts the upstream stable `app/v2.x.y` GitHub release and the matching Docker Hub `tobyxdd/hysteria:v2.x.y` manifest digest. The server compares it with the binary version in the running container. A manual install confirms the displayed digest. The worker pulls by digest and checks the local image identity before changing the active container. Same-version rebuilds and downgrades are held back. Config edits reuse the verified image pin or the legacy running image’s repository digest.

The scheduler checks once per UTC date during the window, including running instances whose settings have never been opened. Only a newer stable release qualifies. Before enqueueing an automatic install, it verifies the exact local rollback image and container and probes the existing instance with a real Hysteria client. The worker rechecks the baseline. After the pull it revalidates the original client path and rollback assets, then checks the policy and window under the same instance lock used to start the switch. Settings show why installation was skipped when the probe or rollback preflight fails or the digest failed previously. A failed digest requires an explicit check and manual retry. Closing the window or turning off automatic installation defers automatic work that has not started switching.

New instances and existing instances without a maintenance record inherit the default. Existing stored policy values and window hours are preserved. Early versions stored the same disabled flag for viewing settings and explicitly opting out; migration preserves disabled in both cases. The new schema tracks saved policy separately, so opening settings does not change the switch. The status API returns the latest 50 attempts; SQLite retains instance history.

## Connectivity and recovery

Each sample authenticates over QUIC and opens a Hysteria TCP stream to the instance’s own statistics service. The response must confirm that the probe account is online. The probe uses the current enabled `admin` account and the instance statistics credential. It checks the TLS name and mounted leaf certificate. Trusted deployments also require a valid system trust chain. A compatible self-signed single-stack instance can use its mounted certificate as the trust anchor. Verification uses the advertised IPv4 endpoint or, for dual stack, one A and one AAAA address of the subscription hostname. See the [protocol](https://v2.hysteria.network/docs/developers/Protocol/) and [statistics API](https://v2.hysteria.network/docs/advanced/Traffic-Stats-API/).

If the initial QUIC handshake drops, each health check may retry for at most 20 seconds within its existing overall deadline. Authentication, certificate, and tunneled response failures are not retried. A candidate still needs three successful samples. The worker samples before the pull, then takes three fresh samples after activation, ten seconds apart, with a 90-second overall candidate verification deadline. The first failure initiates rollback. Recovery has its own 90-second deadline and requires a fresh successful sample against the original container and image. These checks measure the route from the Passim process through the published UDP port, authentication and TCP payload transfer. Forwarded UDP payloads are not covered. External client routes, general Internet egress and failures after the observation period need separate monitoring.

A successful switch leaves the exact previous container stopped under the original name plus `-previous-<attempt-id>`. A failed candidate stays stopped under `-candidate-<attempt-id>` when rollback succeeds. The history identifies both objects. A restart during an unresolved attempt or a failed rollback blocks normal writes to that instance. Inspect both Docker IDs, stop the attempt’s candidate if it holds the published port, and return the exact original container to its canonical name and running state. Use **Verify restored original** in Settings. An interrupted prepare can leave a stopped candidate identified by its attempt label before its ID has been journaled. Explicit instance removal cleans up identified retained containers. Retained images and containers consume local disk until cleanup.

## Local acceptance

The opt-in Go tests `TestHy2LocalDocker` (tag `localdocker`) and `TestHy2DockerLifecycle` (tag `dockertest`) use a local Docker Unix socket and the upstream v2.13.0 and v2.14.0 image digests listed in the tests. The API test uses synthetic user/password authentication, a pinned release fixture, a private bridge and a published IPv4 loopback port. It compares subscription contents and exercises manual installation, failed candidate authentication with recovery, failed authentication after rollback, and explicit undeploy of the fixture and its retained container, followed by default-window automatic installation. Separate tests exercise a real dual-stack client round trip, the v2 HTTP-auth callback protocol, Docker dual-stack bindings, policy migration, explicit opt-out, preflight failures and failed-digest suppression. Public routing and production nodes are outside this acceptance run.

Run the two Docker tests from `passim/` with `DOCKER_HOST` set to the local Unix socket. Cache the v2.13.0 reference from the test first. The new release is pulled by digest during the test.

```sh
go test ./...
go test -tags=localdocker -count=1 -run '^TestHy2LocalDocker$/^(installed|restored|rollback_failed)$' ./internal/api
go test -tags=localdocker -count=1 -run '^TestHy2LocalDocker$/^automatic$' ./internal/api
go test -tags=dockertest -count=1 -run '^TestHy2DockerLifecycle$' ./internal/docker
```

Run the Web checks from the repository root.

```sh
pnpm --filter web test:run
pnpm --filter web exec tsc -b
pnpm --filter web lint
```

## Implementation files

| Area | Repository paths |
|---|---|
| Startup and modules | `passim/cmd/passim/main.go`, `passim/go.mod` |
| Instance API and worker | Under `passim/internal/api/`: `hy2_http.go`, `hy2_maintenance.go`, `hy2_probe.go`, `app.go`, `router.go`, `task_handlers.go` |
| Instance, task and history storage | `passim/internal/db/{migrations,queries}.go`, `passim/internal/task/{queue,types,worker}.go` |
| Release, container and probe | Under `passim/internal/`: `hy2release/release.go`, `docker/hy2.go`, `hy2probe/probe.go`, `ssl/domain.go` |
| Go verification | Under `passim/internal/`: `api/hy2_{maintenance,probe,localdocker}_test.go`, `docker/{hy2,hy2_docker,hy2_rollback}_test.go`, `hy2probe/probe_test.go`, `hy2release/release_test.go` |
| Web | `web/src/features/apps/{app-detail-page,app-image-update-settings,app-image-update-settings.test}.tsx`, `web/src/lib/api-client.ts`, `web/src/locales/{en-US,zh-CN}.json` |
| Specification and index | `Doc/specs/hy2-image-update.md`, `Doc/specs/hy2-image-update.zh.md`, `Doc/README.md`, `Doc/design/roadmap.md` |
