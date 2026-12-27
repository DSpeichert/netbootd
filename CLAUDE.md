# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

```sh
go build -o netbootd .                 # build (pure Go; sqlite is modernc.org/sqlite, no cgo)
go test ./...                          # all tests (api, manifest, store have tests)
go test ./store -run TestStore_Contract -v   # single test
go test -race ./store                  # store has concurrency tests; use -race when touching it
go vet ./...
./netbootd --trace server -m ./examples/     # run locally (DHCP/TFTP need root / CAP_NET_BIND_SERVICE)
test/e2e/run.sh                        # end-to-end: netbootd in a network namespace + QEMU PXE boot (sudo, qemu, KVM)
test/e2e/run.sh --no-boot              # end-to-end service checks only
```

CI (`.github/workflows/test.yml`) runs vet, `go test -race` and the end-to-end test. Add an end-to-end check in `test/e2e/checks.py` when changing protocol behavior.

No Makefile or lint config. Releases are built by GoReleaser on `v*` tags (`.goreleaser.yml`); version info is injected via ldflags into `cmd.version`/`cmd.commit`/`cmd.date`.

## Architecture

netbootd is a single binary that runs DHCP, TFTP, HTTP, Syslog and an HTTP management API concurrently. `cmd/server.go` wires everything: it builds a `store.Store`, optionally imports a manifest directory (`-m`), then starts each protocol server as a goroutine with the same store.

**Manifests are the central concept** (`manifest/schema.go`). Each manifest describes one machine (MACs, static IPv4, DHCP options, `mounts`, `vars`). Every protocol server looks up the manifest per request:
- `dhcpd` — by client MAC (`FindByMAC`); unknown MACs are ignored. It does no lease management — the IP comes from the manifest. iPXE chainloading: if `ipxe: true` and the client's user-class isn't `iPXE`, it hands out the embedded iPXE binary (`undionly.kpxe`/`ipxe.efi`/`ipxe_arm64.efi` by arch, `bootFile`); once iPXE re-DHCPs it gets `bootFilename`. UEFI HTTP boot clients (vendor class `HTTPClient`) get it as a URL on the HTTP server (`bootURL`); the e2e test boots one with OVMF. `Suspended` manifests get no boot info.
- `tftpd` / `httpd` — by source IP (`FindByIP`; HTTP also accepts `?spoof=<ip>`, which needs the API token when one is set). Both call `serve.Resolve`, which returns what to send for a path: with iPXE enabled the embedded binaries in `static/` (go:embed) first, then the best mount from `Manifest.GetMount()` — `content` (Go `text/template` + Sprig, rendered with `manifest.ContentContext`), `proxy` (`Mount.ProxyURL`, optional `appendSuffix`; the caller fetches it), or `localDir` (files on disk, relative to `--root` if not absolute, validated against path traversal via `Mount.HostPath`/`ValidateHostPath`). Resolve's errors wrap `serve.ErrNotFound`/`ErrForbidden` for client mistakes. Change mount behavior in `serve/`, not in the protocol handlers.
- `syslogd` — collects logs from booting machines, attributed via the store. It runs its own UDP/TCP loops and RFC 6587 framing and calls go-syslog's parsers only behind a recover (go-syslog's server panics the process on malformed input).
- `api` — gorilla/mux CRUD on manifests (`/api/manifests/{id}`) plus `/api/self/*` endpoints keyed by requester IP (no auth on self endpoints). Optional static `Authorization` header and TLS.

Every unauthenticated listener is bounded: TFTP (`tftpd/server.go`: transfer caps, short retries, proxy timeouts), boot HTTP (`httpd/limit.go` connection caps; `http.Server.WriteTimeout` arms a write deadline for every request once read (handler or not), which `statusRecorder` moves on per write, so long downloads to a reading client survive), syslog TCP (connection caps, idle timeout); the caps are config keys (`tftp.maxTransfers`, `http.maxConns`, `syslog.maxConns` and their `PerIP` forms, set through each server's `SetLimits`). Keep new servers or code paths inside such limits.

**Profiles** (`manifest/profile.go`): a manifest can name a `Profile` and inherits what it leaves unset (`Manifest.WithProfile`). The store keeps manifests as written; lookups that serve a machine go through `store.Effective` (DHCP, TFTP, HTTP, `/api/self/manifest`), while the manifest CRUD API returns the stored form (`?effective=true` for the merged one). Stores reject a manifest naming a missing profile (`ErrInvalidManifest`) and the deletion of a profile in use (`ErrProfileInUse`). A profile's `Pool` feeds `store.NextFreeIP`.

**Discovery** (`discovery/`): a bounded in-memory `Registry` of DHCP clients whose MAC no manifest has, fed by `dhcpd` and listed at `/api/discovered`. `POST /api/discovered/{mac}/attach` (`api/discovery.go`) makes a manifest from a profile and its pool, serialized with manifest PUTs by `Server.writeMu`.

**Metrics** (`metrics/`): Prometheus counters in a registry of their own, served at `/metrics` on the API port. Like `Events`, every server has a nil-safe `Metrics` field that `cmd/server.go` sets.

**Events** (`events/`): an in-memory `Journal` of what each manifest's machine did (DHCP replies, TFTP/HTTP requests, syslog lines, self API calls), bounded per manifest (`events.limit`, separately for syslog and everything else), with a global `Seq` and a `Wait` for long polls. `cmd/server.go` sets the same journal as the `Events` field of every server; a nil journal records nothing. Served by `/api/manifests/{id}/events` and `/logs` (`api/events.go`).

**Store** (`store/`): the `Store` interface is the only dependency the servers have on manifest storage. Backends: `memory` (default, `RWMutex` indexes by ID/IP/MAC), `disk` (wraps a `memoryStore` and mirrors writes to one YAML file per ID; writes disk first so a failure leaves memory untouched), `sqlite`. Shared helpers in `store.go`: manifests are serialized as **YAML, not JSON** (custom types `IPWithNet`/`HardwareAddr` don't round-trip through JSON); `validateManifest` errors wrap `ErrInvalidManifest` so the API returns 400 vs 500; `manifestFilename` restricts IDs to `[A-Za-z0-9._-]`; each backend's `SetSuspended` changes only the flag, atomically with other writes, and stores a new value because Find returns shared pointers read without locks (content templates get `Manifest.Clone()` for the same reason). New backends must pass `TestStore_Contract` and `TestStore_Profiles` (add them to `allBackends` in `store/store_test.go`).

**ctl** (`cmd/ctl.go`, `client/`): `netbootd ctl …` subcommands talk to a running server's API through the typed client in `client/` (also what the dashboard, `tui/` on Bubble Tea, uses: `netbootd dashboard`, `cmd/dashboard.go`; its tests drive `Model.Update` against a real API server, running the returned commands inline); `GET /api/status` and `POST /api/manifests/{id}/(un)suspend-boot` (`api/admin.go`) exist for them. `config.Redacted` is the config the status shows, secrets replaced.

**Config** (`config/`): Viper + Cobra. Flags are bound to viper keys (e.g. `--http-port` → `http.port`, `--store-backend` → `store.backend`); config file `netbootd.yml` is read from `/etc/netbootd/`, `~/.config/netbootd/` or CWD; for ctl and the dashboard (`config.Strict`) only if owned by them or root and not writable by others, checked on the opened file. `config.ServerHints` passes ports to template rendering (`ApiBaseUrl`, `SyslogHost`). Logging is zerolog (console/JSON/journald, auto-detected).

**DHCP reply addressing** (`dhcpd/handler.go`, after the `response:` label): relayed requests go back to giaddr (`relayPeer`, RFC 8357 source port), answered as the address the relay sent to unless `--address` is set (`relayedTo`). When unicasting to a client without an IP, it injects an ARP entry via `dhcpd/arp` (Linux ioctl; broadcast fallback elsewhere). `dhcpd/arp/ANALYSIS.md` concludes this is an optimization, not required for correctness. The DHCP handler is derived from coredhcp.

## Docs

The README documents the manifest format, HTTP API and CLI flags — update it when changing any of those. Example manifests live in `examples/`.
