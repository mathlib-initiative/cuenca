# Documentation

## Users of a cluster

- [Getting started](users/getting-started.md): install the client, log in and
  run a first build.
- [HTTP API](../go/docs/REQUEST-API.md) for integrations and [GitHub login routes](../go/docs/AUTH.md).
- [Client reference](users/client.md): commands, options, exit codes, the
  result, logs, retries and caches.
- [Local changes and build sessions](users/local-changes.md): patch builds,
  build sessions and agent loops.
- [Builds from CI](users/ci.md): GitHub workload identity, tokens and cache
  restoration with Lake.

## Machine owners

- [Lend a machine to a Cuenca cluster](owner-managed-workers.md): check the trust
  requirements, enroll the machine, monitor jobs and remove the worker.

## Operators

- [Self-host a first cluster](../examples/first-cluster.md) with two hosts and a private bucket.
- [Add a worker and inspect a distributed build](../examples/distributed-build.md) with the dashboard.
- [Install a cluster](operators/install.md): from blank hosts to a checked
  installation, with a deployment repository that holds every setting.
- [Deployment repository template](../examples/deployment/README.md): the
  layout of a cluster directory and its CI check.
- [Operations](operators/operations.md): capacity, cleanup and recovery,
  machine changes, upgrades, backups and the control node.
- [Diagnose stalled publication](operators/operations.md#publication-does-not-finish).
- [Add a build machine](operators/workers.md#operator-managed-workers) or
  [enroll an owner-managed worker](operators/workers.md#enrollment).
- [GitHub login](operators/github-login.md): the GitHub App and the login
  configuration.
- [Releases](operators/releases.md): build, check and publish a release.
- [Change the build frontend](operators/operations.md#change-the-build-frontend) for a project.
- [Public release origin](../deploy/integrations/cloudflare/releases/README.md):
  configure the optional Cloudflare reader for software downloads.

## Architecture and development

- [Design principles](architecture.md#design-principles) explain which decisions belong to Lake, the build frontend and Cuenca.
- [Cluster diagram](architecture.md#topology-and-networks) shows how the machines communicate.
- [Build diagrams](architecture.md#one-compiler-job) follow one module from a tool invocation to its published cache entry.
- [Execution protocol](../go/docs/SPEC.md) defines job assignment, file transfer, output acceptance and retries.
- [Build frontend protocol](../go/docs/BUILD-FRONTEND.md) defines the executable interface.
- [Lake driver](../lake/README.md) covers supported projects, packaging and tests.
- [Lake integration](../lake/SEMANTICS.md) explains which decisions Lake makes and what to check on each release.
- [Service contracts](../go/docs/SERVICE-CONTRACTS.md) connect the controller, hosts, executor and cache service.
- [Go runtime](../go/README.md): build and test, the code map and the index of
  the contracts and protocols in `go/docs`.
- [Code architecture](../go/docs/ARCHITECTURE.md): programs and packages.
