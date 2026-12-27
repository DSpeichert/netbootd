# netbootd

netbootd is a lightweight network boot server, designed for maximum flexibility
and with "batteries included" approach in mind, serving as a DHCP, TFTP, Syslog and HTTP server.
It includes a basic templating functionality, designed to allow generating e.g. preseed
files for unattended OS installation.

It can be compared to [Foreman](https://github.com/theforeman/foreman) or [Cobbler](https://github.com/cobbler/cobbler),
as the goal is to PXE-boot a machine into an operating system or installation environment.

Unlike Foreman and Cobbler, netbootd is actually a DHCP, TFTP and HTTP server.
It does not require any other software to be used.

netbootd aims to provide maximum flexibility and unlike Foreman or Cobbler makes
no attempt to simplify the process of network booting. The results will be only
as good as the configuration (the manifest in this case).

netbootd's configuration consists of a set of manifests, with each manifest representing a machine
to be provisioned. Netbootd also provides a simple HTTP API for managing manifests, so that netbootd
can become part of a larger automation workflow.

**Note: This software is highly experimental, at proof-of-concept stage. It works
but a lot of critical features are missing.**

## DHCP

netbootd includes a DHCP server that will respond ONLY to MAC addresses found in
one of the manifests. It does not implement the concept of leases as IPs are implied
to be statically allocated via manifest configuration.

Multiple options are supported, such as router, hostname, domain, DNS, NTP,
and naturally NBP.

## TFTP and HTTP

netbootd exposes all "mounts" via both TFTP and HTTP simultaneously.
Naturally, it's not a good idea to transfer really large files over TFTP but PXE generally
requires use of TFTP in most cases.

TFTP and HTTP content can either be static text (embedded in the manifest), generated content (using
Go's `text/template` templating engine) or proxied to upstream HTTP(S). This last feature is mainly intended to proxy
TFTP to HTTP(S) but very well may be used to reverse-proxy HTTP in otherwise isolated environments and can use a proxy
itself
(`HTTP_PROXY` and `NO_PROXY` is honored automatically by Go).

netbootd can serve local files using the `path.localDir` configuration option.
netbootd also contains a bundled version of [iPXE](https://ipxe.org/), which allows
downloading (typically) kernel and initrd over HTTP instead of TFTP.

Limits, so that no client (all of these are unauthenticated) can tie the server up:

* TFTP: at most 128 transfers at a time, 8 per client address; a request over either gets the error `server busy`
  (and is logged, not added to the machine's events). A client that stops answering is given up on after 3 retries
  of 2 s. A proxy mount's upstream has 10 s to connect and 15 s to send its headers, and a transfer ends when its
  body sends nothing for 30 s. TFTP addresses can be forged, so a flood of requests with one machine's address can
  keep that machine's slots busy for as long as it lasts: boot it over HTTP (iPXE) where that matters.
* HTTP: at most 512 connections, 32 per client address (more are closed at once, logged at most every 10 s). A
  client that stops reading is dropped after 30 s; one that keeps reading may take as long as it needs. Request
  headers must arrive within 10 s. A proxy mount's upstream has the same limits as for TFTP: 10 s to connect, 15 s
  to send its headers, and a request ends when its body sends nothing for 30 s. A connection upgraded through a
  proxy mount (101 Switching Protocols) has no time limit; only the connection caps bound it.

The caps can be changed in netbootd.yml: `tftp.maxTransfers`, `tftp.maxTransfersPerIP`, `http.maxConns`,
`http.maxConnsPerIP`, `syslog.maxConns` and `syslog.maxConnsPerIP` (see the sample `netbootd.yml`). Raise the TFTP ones
for many machines booting at once over plain TFTP, since PXE ROMs usually do not retry after `server busy`, and the
HTTP per-address one for clients behind one NAT address.

### Boot files by client

With `ipxe: true`, a client that is not iPXE gets the bundled iPXE build for its architecture (DHCP option 93):
`undionly.kpxe` for BIOS, `ipxe_arm64.efi` for ARM64 UEFI, `ipxe.efi` for other UEFI clients. iPXE, recognized by its
user class, and any client of a manifest with `ipxe: false`, gets `bootFilename`. The boot file goes in option 67 when the client
asks for it and, if it fits (127 bytes), in the BOOTP `file` field, which U-Boot and some PXE ROMs read instead and
need not ask for: for PXE and UEFI HTTP boot firmware (by vendor class) and iPXE, and for any client of a manifest
with `ipxe: false`, such as U-Boot booting `bootFilename` (not for an installed OS's DHCP client of an iPXE manifest). netbootd sends PXE
ROMs a plain DHCP offer, without option 60 (`PXEClient`) and 43, as a DHCP server without ProxyDHCP should: those
would make it a PXE offer, after which some ROMs look for a boot server.

UEFI firmware doing **HTTP boot** (vendor class `HTTPClient...`) gets the boot file as a URL on netbootd's HTTP server,
e.g. `http://10.0.0.1:8080/ipxe.efi`, and the `HTTPClient` vendor class back, as the UEFI specification requires;
a `bootFilename` that is already an `http(s)://` URL is given as it is, and one with another scheme (`tftp://...`), or
none, gives the client no boot file. The firmware so needs no TFTP; iPXE, which it then runs, fetches `bootFilename` by
TFTP unless that is an `http://` URL. The HTTP server answers `HEAD` as well as `GET`, as the firmware asks for the
image size first. Under UEFI, an EFI-stub Linux kernel
booted by the bundled iPXE needs `initrd=<name>` on its command line (the name of the `initrd` iPXE loaded) to use it.

### DHCP relays

netbootd answers requests a DHCP relay forwards (giaddr set) to the relay: on port 67, or, if the relay includes the
Relay Source Port sub-option in option 82 ([RFC 8357](https://www.rfc-editor.org/rfc/rfc8357)), on the UDP port it sent
from. Option 82 is copied into the reply. Without `--address`, netbootd answers relayed clients as the address the relay
sent to (server identifier, next server, HTTP boot URL), which is the one they can reach, if it is one of the host's
addresses (on any interface, such as a service address on a loopback or dummy interface; not a broadcast one, which
gets the first address of the interface the request came in on); with it, as `--address`. Replies to a relay are sent
from the address it sent to.

Anyone who can send to netbootd's port 67 can set giaddr, and with the sub-option the port, that a reply to a known MAC
goes to (one reply per request, of about its size: a few hundred bytes). Where untrusted networks can reach it, allow
port 67 only from the local segment and your relays.

## Syslog

netbootd includes a syslog server to allow collecting and displaying a machine's logs during installation.
Messages from the address of a manifest are kept with that manifest's events and can be read over the API
(`GET /api/manifests/{id}/logs`). It takes RFC 3164 and RFC 5424 messages over UDP and TCP (one per line, or with
RFC 6587 octet counting, up to 64 KiB). TCP connections are closed after an hour without data, and limited to
256 at a time, 8 per client address (`syslog.maxConns`, `syslog.maxConnsPerIP`).

## Events

netbootd keeps, per manifest, what the machine did: DHCP replies sent to it (`dhcp`), TFTP and HTTP requests
(`tftp`, `http`, with path, bytes sent, mount kind, an error if it failed and, for HTTP, the status and the method
when it is not GET: UEFI HTTP boot firmware sends `HEAD` before its `GET`), syslog messages
(`syslog`), suspend and unsuspend calls (`suspend`, `unsuspend`), statuses the machine reports itself (`report`,
see `/api/self/report`), and its manifest being made for a discovered client (`attach`). Every event has a sequence number (`seq`) that increases across all manifests.

Events are attributed by source address (MAC for DHCP, IP otherwise), like the rest of netbootd: anything that can
send from a machine's address can add events for it. HTTP requests made for a machine with `?spoof=` are not recorded;
spoofed suspend, unsuspend and report calls are, with a `spoofedBy` field. Messages and field values are stored as
UTF-8 (invalid bytes become U+FFFD) and cut to 2048 bytes.

Events live in memory only, are lost on restart (sequence numbers then start over; an `after` greater than any
current `seq` returns from the oldest event kept) and are dropped with their manifest. Per manifest, the newest 1000 syslog messages
and, separately, the newest 1000 other events are kept, so a chatty installer cannot push the DHCP, transfer and report
events out; set `events.limit` in the config file to change the 1000.

The events API can long-poll, so a provisioning script can wait for a machine to get to a given step:

```sh
API=http://netbootd:8081/api/manifests/host1
after=$(curl -s -o /dev/null -D - "$API/events?after=now" | awk 'tolower($1)=="x-netbootd-next-after:" {print $2}' | tr -d '\r')
# ... power the machine on; its installer ends with: curl "$ApiBaseUrl/api/self/report?status=installed"
curl "$API/events?after=$after&type=report&message=installed&wait=10m"
```

## Manifests

A manifest represents a machine to be provisioned/served. The behavior of built-in DHCP, TFTP and HTTP server is
specific to a manifest, meaning that it varies based on source MAC/IP. Each host may see different content
at `/something` path.

Note that this is not a security feature, and you should not host any sensitive content. MAC and IPs can be easily
spoofed. In fact, netbootd includes a convenience feature to spoof source IP for troubleshooting purposes.
Append `?spoof=<ip-address>` to HTTP request to see the response for a particular host; when `api.authorization` is set,
the request must carry that `Authorization` header too (it is not passed on to proxy upstreams). Boot HTTP has no TLS,
so that header crosses the network in the clear: send spoofed requests from the netbootd host itself or over a network
you trust, never from the segment the booting machines are on. There is no TFTP counterpart of this feature.

Example manifests are included in the `examples/` directory.

### Anatomy of a manifest

```yaml
---
# ID can be anything unique, URL-safe, used to identify it for HTTP API
id: ubuntu-1804

### DHCP options - used for DHCP responses from netbootd
# IP address with subnet (CIDR) to give out
ipv4: 192.168.17.101/24
# Hostname (without domain part) (Option 12)
hostname: ubuntu-machine-1804
# Domain part (used for hostname) (Option 15)
domain: test.local
# Lease duration is used as Option 51
# Note that netbootd is a static-assignment server, which does not prevent IP conflicts.
leaseDuration: 1h
# The MAC addresses which map to this manifest
# List multiple for machine with multiple NICs, if not sure which one boots first
mac:
  - 00:15:5d:bd:be:15
  - aa:bb:cc:dd:ee:fc
# Domain name servers (DNS) in the order of preference (Option 6)
dns:
  - 1.2.3.4
  - 3.4.5.6
# Routers in the order of preference (Option 3), more than one is rare
router:
  - 192.168.17.1
# NTP servers in the order of preference (Option 42), IP address required
ntp:
  - 192.168.17.1
# Whether a bundled iPXE bootloader should be served first (before bootFilename).
# When iPXE is loaded, it does DHCP again and netbootd detects its client string
# to break the boot loop and serve bootFilename instead.
ipxe: true
# The name of NBP file name, server over TFTP from "next server",
# which netbootd automatically points to be itself.
# This should map to a "mount" below.
bootFilename: install.ipxe
# Arbitrary mapping of key/value pairs that can be substituted
# in mount content templates below using {{ .Manifest.Vars.xxx }}
vars:
  gfxpayload: 800x600x16,800x600
  auto: true

# Mounts define virtual per-host (per-manifest) paths that are acessible
# over both TFTP and HTTP but only from the IP address of in this manifest.
# Each mount can be either a proxy mount (HTTP/HTTPS proxy) or a content mount (static).
mounts:
  - path: /netboot
    # When true, all paths starting with this prefix use this mount.
    pathIsPrefix: true
    # When proxy is defined, these requests are proxied to a HTTP/HTTPS address.
    proxy: http://archive.ubuntu.com/ubuntu/dists/bionic-updates/main/installer-amd64/current/images/hwe-netboot/ubuntu-installer/amd64/
    # When true, the proxy path defined above gets a suffix to the Path prefix appended to it.
    appendSuffix: true

  - path: /subdir
    # When true, all paths starting with this prefix use this mount.
    pathIsPrefix: true
    # Provides a path on the host to find the files.
    # So that localDir: /tftpboot path: /subdir and client request: /subdir/file.x so that the host
    # path becomes /tfptboot/file.x
    localDir: /tftpboot
    # When true, the localDir path defined above gets a suffix to the Path prefix appended to it.
    appendSuffix: true

  - path: /install.ipxe
    # The templating context provides access to: .LocalIP, .RemoteIP, .HttpBaseUrl, .ApiBaseUrl, .SyslogHost and .Manifest.
    # Sprig functions are available: masterminds.github.io/sprig
    content: |
      #!ipxe
      # See https://ipxe.org/scripting for iPXE commands/scripting documentation

      set base {{ .HttpBaseUrl }}/netboot

      {{ $hostnameParts := splitList "." .Manifest.Hostname }}
      kernel ${base}/linux gfxpayload={{ .Manifest.Vars.gfxpayload }} initrd=initrd.gz auto={{ .Manifest.Vars.auto }} url={{ .HttpBaseUrl.String }}/preseed.txt netcfg/get_ipaddress={{ .Manifest.IPv4.IP }} netcfg/get_netmask={{ .Manifest.IPv4.Netmask }} netcfg/get_gateway={{ first .Manifest.Router }} netcfg/get_nameservers="{{ .Manifest.DNS | join " " }}" netcfg/disable_autoconfig=true hostname={{ first $hostnameParts }} domain={{ rest $hostnameParts | join "." }} DEBCONF_DEBUG=developer
      initrd ${base}/initrd.gz
      boot
```

## Profiles

A profile holds settings that many manifests share. A manifest names it with `profile: <id>` and inherits whatever it
leaves unset; the manifest stays the source of truth for everything it sets itself:

* `domain`, `leaseDuration`, `bootFilename`: the profile's value when the manifest has none;
* `dns`, `router`, `ntp`: the profile's list when the manifest has none;
* `ipxe`: on when either turns it on (a manifest cannot turn it off again);
* `mounts`: the manifest's, then the profile's, except those for a path the manifest already mounts (same `path`
  and `pathIsPrefix`);
* `vars`: the profile's, with the manifest's set over them, key by key.

`id`, `ipv4`, `hostname`, `mac` and `suspended` are always the manifest's. Templates see the merged manifest as
`.Manifest`. A change to a profile applies to its manifests at once. A manifest cannot name a profile that does not
exist, and a profile cannot be deleted while a manifest names it.

A profile can have an address pool, a range in one network, from which new machines attached to it get their address
(the next one that no manifest uses). In networks larger than /31 the pool cannot include the network or broadcast
address. Unknown keys in a profile (from `-m` or the API, in YAML or JSON) are an error, so a misspelt setting is not
silently ignored; profiles restored from the `disk` store are read leniently, so that one key does not lose a profile.

```yaml
---
id: workers
description: Ubuntu workers in rack 3
pool:
  start: 192.168.17.100/24   # the prefix length is the one given to the machines
  end: 192.168.17.199
domain: test.local
leaseDuration: 1h
dns: [192.168.17.1]
router: [192.168.17.1]
ipxe: true
bootFilename: install.ipxe
vars:
  role: worker
mounts:
  - path: /install.ipxe
    content: |
      #!ipxe
      echo {{ .Manifest.Hostname }} is a {{ .Manifest.Vars.role }}
```

With `-m <dir>`, profiles are read from `<dir>/profiles/` before the manifests in `<dir>`. The `disk` store keeps them in
`profiles/` under `store.diskPath`. See `examples/profiles/`.

## Discovered clients

netbootd answers only MACs that a manifest has. It remembers the others (Ethernet MACs only), up to 256 (`discovery.limit`; the one seen
longest ago makes room, among those not network booting first: clients without a `PXEClient`/`HTTPClient` vendor class or
the `iPXE` user class; when all are booting, a client that is not is not kept), with when and how often it saw them and what they sent: hostname, vendor class (e.g.
`PXEClient:...`), user class, architecture, relay address and interface; control and formatting characters are dropped
from what the client sent. The list is in memory only.

`POST /api/discovered/{mac}/attach` makes a manifest for such a client from a profile, with an address from the
profile's pool unless one is given; the client gets an offer on its next DHCP request:

```shell
curl -X POST -H 'Content-Type: application/json' -d '{"profile": "workers"}' \
  "http://netbootd:8081/api/discovered/52:54:00:12:34:56/attach"
```

## Metrics

`GET /metrics` on the API port serves Prometheus metrics. It needs the `Authorization` header like the rest of the API
when `api.authorization` is set; with `authorization: "Bearer <token>"` in netbootd's config, a scrape config with
`authorization: {type: Bearer, credentials: <token>}` sends exactly that.

| Metric | Labels | What |
|---|---|---|
| `netbootd_dhcp_replies_total` | `type` (OFFER, ACK) | DHCP replies sent |
| `netbootd_dhcp_ignored_total` | `reason` (`unknown_mac`, `other_server`, `no_interface`, `unsupported`, `send_failed`) | DHCP requests not answered: from an unknown MAC, meant for another server, on an interface netbootd cannot tell, of a type netbootd does not answer (such as RELEASE), or whose reply could not be sent |
| `netbootd_transfers_total` | `protocol` (tftp, http), `kind` (mount kind, `none` if nothing was resolved), `result` (ok, error) | TFTP and HTTP requests |
| `netbootd_transfer_bytes_total` | `protocol`, `kind` | Bytes sent |
| `netbootd_http_responses_total` | `code` | HTTP responses (0: none was written) |
| `netbootd_syslog_messages_total` | `attributed` (true, false) | Syslog messages, by whether a manifest has the sender's address |
| `netbootd_reports_total` | | Statuses reported through `/api/self/report` |
| `netbootd_boot_to_report_seconds` | | Histogram: time from the start of a network boot to the machine's next report. A boot starts with the last DHCP reply that gave the machine's PXE, UEFI HTTP boot or U-Boot firmware a boot file, or that gave iPXE one when no boot was being timed or the timed one started more than 2 minutes earlier (a machine whose boot ROM is iPXE); iPXE chainloaded by the firmware is the same boot. A report with no boot since the previous one is not observed |
| `netbootd_manifests`, `netbootd_manifests_suspended`, `netbootd_profiles`, `netbootd_discovered_clients` | | Current counts (discovered clients: those `GET /api/discovered` lists) |

Spoofed HTTP requests (`?spoof=`) are counted, though they are not recorded as events. The Go runtime and process
metrics (`go_*`, `process_*`) are included.

## HTTP API

When `api.authorization` is set, every endpoint except `/api/self/*` requires an `Authorization` header with exactly
that value. So do `?spoof=` requests, to `/api/self/*` and to the boot HTTP server.

<details>
<summary>GET /api/manifests</summary>
Returns a dictionary of all manifests keyed by their ID.

Supports `Accept` header (if provided) that allows selecting a json output (`Accept: application/json`).
</details>

<details>
<summary>GET /api/manifests/{id}</summary>
Returns a single manifest with ID provided in the URL path, as it was stored. With `?effective=true`, returns it as the
servers use it, merged with its profile.

Supports `Accept` header (if provided) that allows selecting a json output (`Accept: application/json`).

Returns:

* 200 for successful response
* 404 if manifest with provided ID does not exist

</details>

<details>
<summary>PUT /api/manifests/{id}</summary>
Accepts a manifest in either JSON (`Content-type: application/json`) or YAML (default) format, of at most 1 MiB.
Its `id` must be the one in the path.

Returns:

* 201 Created on success
* 400 for malformed request (invalid manifest, an `id` other than the path's, or one naming a profile that does not
  exist)
* 413 for a body over 1 MiB

</details>

<details>
<summary>DELETE /api/manifests/{id}</summary>
Ensures that manifest with provided ID does not exist.

Always returns 204, even if manifest already did not exist. The manifest's events are dropped too.
</details>

<details>
<summary>POST /api/manifests/{id}/suspend-boot, POST /api/manifests/{id}/unsuspend-boot</summary>
Suspends or unsuspends a manifest's boot by ID, as `/api/self/suspend-boot` does for the requester's own
manifest; recorded as a `suspend` or `unsuspend` event with `by=api`. Returns 204, or 404 for an unknown ID.
</details>

<details>
<summary>GET /api/status</summary>
The server's version and start time; counts of manifests, suspended manifests, profiles and discovered clients; and
its configuration (`config`: netbootd.yml, flags, environment and defaults merged, keys in lower case; `configFile` is
the file it read). Only the keys netbootd reads are shown; `api.authorization` and `ctl.authorization` as `(set)`, and
URLs without their user and password.
</details>

<details>
<summary>GET /api/profiles</summary>
Returns a dictionary of all profiles keyed by their ID. Supports `Accept: application/json`.
</details>

<details>
<summary>GET /api/profiles/{id}</summary>
Returns a single profile; 404 if it does not exist. Supports `Accept: application/json`.
</details>

<details>
<summary>PUT /api/profiles/{id}</summary>
Accepts a profile in either JSON (`Content-type: application/json`) or YAML (default) format. The body may leave out
the ID; if it has one, it must be the one in the path. Unknown keys are refused, in JSON and YAML (which also catches
JSON sent without its `Content-Type`), and so is anything after the JSON object or a second YAML document. An empty body or `null` is refused
(400), so a PUT that lost its body cannot empty a profile; send `{}` or `id: <id>` to store an empty one.

Returns 201 on success, 400 for an invalid profile (e.g. a pool whose end is outside its network), 413 for a body over
1 MiB.
</details>

<details>
<summary>DELETE /api/profiles/{id}</summary>
Ensures that the profile does not exist. Returns 204, or 409 while a manifest names it (the body names one).
</details>

<details>
<summary>GET /api/profiles/{id}/next-ip</summary>
Returns `{"ip": "192.168.17.100/24"}`, the first address of the profile's pool that no manifest uses. It is not
reserved. Returns 404 for an unknown profile and 409 if the profile has no pool or its pool is used up.
</details>

<details>
<summary>GET /api/discovered</summary>
Returns the DHCP clients no manifest has, most recently seen first, as a list of `mac`, `firstSeen`, `lastSeen`,
`count`, `messageType`, and if known `hostname`, `vendorClass`, `userClass`, `arch`, `relay` and `interface`. Supports
`Accept: application/json`.
</details>

<details>
<summary>DELETE /api/discovered/{mac}</summary>
Forgets a discovered client (it is listed again when it next sends DHCP). Returns 204; 400 for an invalid MAC.
</details>

<details>
<summary>POST /api/discovered/{mac}/attach</summary>
Makes a manifest for the 6-byte (Ethernet) MAC, which need not have been discovered, from a profile. The body, JSON
(`Content-type: application/json`) or YAML, has (other keys, data after the JSON object, or a second YAML document are an error):

* `profile` (required): the profile the manifest names;
* `id`: default the hostname, if it is a valid ID of at most 63 characters, else `mac-` and the MAC's hex digits;
* `hostname`: default the one the client sent, if it is a valid ID, else the ID;
* `ipv4`: with or without a prefix length; without one it must be in the network of the profile's pool, whose prefix
  it gets. Default: the next free address of the pool.

Returns 201 with the manifest; 400 for an invalid request or MAC, an unknown profile, or an address a machine cannot have (the
network or broadcast address of its network, multicast, loopback); and 409 when the MAC, the ID or the address already
belongs to a manifest, or no address was given and the profile has no pool or its pool is used up; 413 for a body over
1 MiB. Attaches and
manifest PUTs are serialized, so the checks still hold when the manifest is stored. An `attach` event is recorded for the new manifest.
</details>

<details>
<summary>GET /api/manifests/{id}/events</summary>
Returns the manifest's events, oldest first, as a list with `seq`, `time`, `manifest`, `type`, `message` and
`fields`. YAML by default; JSON with `Accept: application/json`. 404 if there is no such manifest.

Query parameters, all optional:

* `after` — only events with a greater `seq`; `now` for only events that happen after the request.
* `type` — only these types, comma-separated or repeated (e.g. `type=dhcp,tftp`).
* `message` — only events with exactly this message (e.g. `type=http&message=/boot.ipxe`).
* `limit` — at most this many events (the oldest that match).
* `wait` — if nothing matches yet, wait up to this long (`30s`, `5m` or a number of seconds; at most 10 minutes)
  for something to, then return it; or an empty list on timeout.

The `X-Netbootd-Next-After` response header holds the value to pass as `after` next time to get only newer events
for the same query.
</details>

<details>
<summary>GET /api/manifests/{id}/logs</summary>
The manifest's syslog messages, one per line as `<time> <hostname> <app>: <message>` (`text/plain`), or as events
with `Accept: application/json`. Accepts `after`, `limit` and `wait` like `/events`, so it can be followed:
pass back `X-Netbootd-Next-After` with `wait` set.
</details>

<details>
<summary>GET|POST /api/self/suspend-boot</summary>
Allows a provisioned host to ask not to be booted again.
This does not block DHCP, TFTP or HTTP requests, it only removes NBP information from DHCP responses.

This operation looks for a manifest matching the IP address of the requester. It is possible to spoof it
with `?spoof=1.2.3.4` query parameter; when `api.authorization` is set, spoofing requires the `Authorization` header.
</details>

<details>
<summary>GET|POST /api/self/unsuspend-boot</summary>
Re-enables booting for a provisioned host.

This operation looks for a manifest matching the IP address of the requester. It is possible to spoof it
with `?spoof=1.2.3.4` query parameter; when `api.authorization` is set, spoofing requires the `Authorization` header.
</details>

<details>
<summary>GET /api/self/manifest</summary>
The manifest is returned as the servers use it, merged with its profile.

Returns a manifest matching requester's IP Address.

Supports `Accept` header (if provided) that allows selecting a json output (`Accept: application/json`).

This operation looks for a manifest matching the IP address of the requester. It is possible to spoof it
with `?spoof=1.2.3.4` query parameter; when `api.authorization` is set, spoofing requires the `Authorization` header.
</details>

<details>
<summary>GET|POST /api/self/report?status=...</summary>
Records a `report` event with the given status (1 to 1024 bytes) for the requester's manifest, e.g. from the
end of an installer, so that `/api/manifests/{id}/events` callers can wait for it.

This operation looks for a manifest matching the IP address of the requester. It is possible to spoof it
with `?spoof=1.2.3.4` query parameter; when `api.authorization` is set, spoofing requires the `Authorization` header.
</details>

## Usage

```
Usage:
  netbootd server [flags]

Flags:
  -a, --address string         IP address to listen on (DHCP, TFTP, HTTP)
  -r, --api-port int           HTTP API port to listen on (default 8081)
      --api-tls-cert string    Path to TLS certificate API
      --api-tls-key string     Path to TLS certificate for API
      --disk-path string       directory for the disk store backend
  -h, --help                   help for server
  -p, --http-port int          HTTP port to listen on (default 8080)
  -i, --interface string       interface to listen on, e.g. eth0 (DHCP)
  -m, --manifests string       optional directory of manifests to import into the store once at startup
      --root string            if not given as an absolute path, a mount's path.localDir is relative to this directory
      --sqlite-path string     database file for the sqlite store backend
      --store-backend string   store backend: memory (default), disk or sqlite
  -s, --syslog-port int        Syslog port to listen on (default 514)

Global Flags:
  -c, --config string            config file to read instead of searching for netbootd.yml (format from its extension, YAML without one)
  -d, --debug                    enable debug logging
      --disable-journal-logger   disable zerolog journald logger
      --enable-json-logger       enable JSON logging
      --no-color                 disable colored logging
      --trace                    enable trace logging
```

Run e.g. `./netbootd --trace server -m ./examples/`

Without `--config`, the config file `netbootd.yml` (or `netbootd.yaml`) is read from the first of `/etc/netbootd/`,
`$HOME/.config/netbootd/` and the current directory that has one. Other formats need `--config` (its extension picks
the format). A config file that is given or found but cannot be read or parsed is an error, as running without it
(without its API token, say) would be worse. One there that this user may not read (or whose directory they may not
search) stops the server; `netbootd ctl` and `netbootd dashboard` read the next one found instead (such as the user's
own `~/.config/netbootd/netbootd.yml` when the server's in `/etc/netbootd/` is not theirs), or, with none, say so and go
on without one. `netbootd ctl` and `netbootd dashboard` also skip a netbootd.yml found this way that someone other
than them or root owns, or that others (or a group other than their own) may write: it names the API that a token
given with `--authorization` or `$NETBOOTD_AUTHORIZATION` is sent to, so one planted in a shared directory must not
be read. They say so on stderr, and read the next one found. `--config` is read as given, and the server reads the
file it finds whoever owns it.

`--address` sets the IP that TFTP, HTTP, Syslog and the API bind to, and that DHCP announces as the server
identifier. DHCP itself always listens on `0.0.0.0:67` (clients without an address broadcast), bound to the interface
given with `--interface`, or else to the interface that owns `--address`.

## Command line client

`netbootd ctl` manages a running netbootd through its HTTP API, from its own host or another one:

```
netbootd ctl status                                     # version, counts, configuration (secrets left out)
netbootd ctl manifests list | get <id> [--effective] | apply -f <file> | delete <id>
netbootd ctl manifests suspend <id> | unsuspend <id>
netbootd ctl profiles list | get <id> | apply -f <file> [--id <id>] | delete <id> | next-ip <id>
netbootd ctl discovered list | forget <mac>
netbootd ctl discovered attach <mac> --profile <profile> [--id <id>] [--hostname <name>] [--ipv4 <address>]
netbootd ctl events <manifest> [-t dhcp,http,...] [-n <count>] [-f]
netbootd ctl logs <manifest> [-n <count>] [-f]
```

Lists print a table, single items YAML; `-o json` or `-o yaml` changes that, for programs: values as the server sent
them. `events` and `logs` print a line per event, or with `-o json` a JSON object per line (also with `-f`). `-n` shows
only the latest lines; `-f` keeps printing new events as they come, until interrupted. `apply` takes YAML or JSON
(`.json`, or stdin starting with `{`) and stores it under the file's `id`; a profile file may leave it to `--id`.
Otherwise, text that machines sent (hostnames, syslog lines) is printed without control and Unicode format characters,
so that it cannot drive the terminal or reorder what it shows. Errors go to stderr, with a non-zero exit status.

The API is found from `--api-url`, else `$NETBOOTD_API_URL`, else `ctl.url` in netbootd.yml, else `api.port` (and
https, if the API's TLS certificate and key are set) on `address`'s IP or 127.0.0.1: the server's own API. The
`Authorization` header comes from `--authorization`, else `$NETBOOTD_AUTHORIZATION`; else, from netbootd.yml, only
for the API it is for: `ctl.authorization` for `ctl.url`, and `api.authorization` (else `ctl.authorization`) for the
server's own API. So on the server's host its netbootd.yml is enough, and a token in it is not sent to an API named by
`--api-url` or `$NETBOOTD_API_URL`. `--ca-cert` names a PEM file of CA certificates to trust for an https API; the
client does not use `$HTTP_PROXY`. A request times out after 30 seconds (a long poll, its wait more).

## Dashboard

`netbootd dashboard` is an interactive terminal dashboard of a running netbootd, through its API, found (with its
token) as for `netbootd ctl`. It shows the server's status and four tabs (`1`-`4`, or tab):

* **Manifests**: `enter` opens one: its effective form and its events as they come (`L`: its syslog lines instead;
  `f` stops or resumes following; it closes if the manifest is deleted). `s` suspends or unsuspends its boot, `e`
  edits it in `$VISUAL` or `$EDITOR` (`vi` by default), `n` makes a new one from a template (left as it is, nothing is
  made; one of an ID that exists is refused), `d` deletes it (after `y`). An edit the server refuses is kept: `E` opens
  it again (its temporary file is removed once saved, replaced or on quit).
* **Discovered**: DHCP clients no manifest has. `a` (or `enter`) attaches one to a profile: `←`/`→` picks the profile,
  whose pool's next free address is filled in, and can be replaced by one typed in; the ID and hostname default as
  for `POST /api/discovered/{mac}/attach`. `f` forgets one.
* **Profiles**: `e` edits, `n` makes, `d` deletes.
* **Config**: the server's configuration, as `GET /api/status` shows it, read only: change netbootd.yml or the flags
  on the server and restart it.

The lists refresh every 3 seconds (`r`: now); `q` quits. Text that machines sent is shown without control and format
characters.

## Manifest store

Manifests and profiles live in a pluggable store, selected with `store.backend`:

* `memory` (default) — manifests exist only in RAM and are lost on restart.
* `disk` — one YAML file per manifest under `store.diskPath`
  (`/var/lib/netbootd/manifests/` by default); restored on startup.
* `sqlite` — a SQLite database at `store.sqlitePath`
  (`/var/lib/netbootd/manifests.sqlite3` by default).

With `disk` or `sqlite`, manifests created or modified over the HTTP API
persist across restarts. The `-m/--manifests` flag is an optional one-time
import of a directory into the store at startup (no default); imported
manifests are mutable via the API afterwards.

> **Breaking change:** the default manifest location moved from
> `/etc/netbootd/manifests` to `/var/lib/netbootd/manifests`, and manifests are
> now mutable via the API. To keep loading an existing directory, pass it with
> `-m` or point `store.diskPath` at it.

## Roadmap / TODOs

* [x] API TLS & Authentication
* [x] Manifest persistence (API-configured manifests can persist to disk or sqlite)
* [x] Pluggable store backends (memory, disk, sqlite; e.g. Redis/Etcd can follow)
* [x] Profiles: settings shared by many manifests, with address pools
* [x] Prometheus metrics
* [x] Notifications (long-polling events API; machines can report their own status)
* [x] Per-manifest logs available over API
