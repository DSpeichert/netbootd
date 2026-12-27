"""Assertions for the netbootd end-to-end test; run by run.sh inside the test namespace.

Usage: checks.py services | persistence | relay | mark <name> | wait <name> <query> <secs> | chain | boot | suspended | uefi | pxe

Standard library only. Talks to netbootd at 10.99.0.1 and sends "probe" traffic
from 10.99.0.50 (the probe manifest's address). E2E_WORK is the run's work
directory, E2E_REPO the repository root.
"""

import http.client
import json
import os
import pty
import random
import select
import re
import socket
import struct
import subprocess
import sys
import time

SERVER = "10.99.0.1"
PROBE = "10.99.0.50"
CLIENT_IP = "10.99.0.101"
CLIENT_MAC = bytes.fromhex("525400000001")
HTTP_PORT, API_PORT, SYSLOG_PORT = 8080, 8081, 514
RELAY_TARGET = "10.99.0.2"  # an address of netbootd's that the relay sends to (run.sh adds it to br0)
AUTH = {"Authorization": "Bearer e2e-secret"}
WORK = os.environ["E2E_WORK"]
NETBOOTD = os.environ.get("NETBOOTD_BIN", "")
REPO = os.environ["E2E_REPO"]

failures = []


def check(name, ok, detail=""):
    print(("PASS " if ok else "FAIL ") + name + ("" if ok or not detail else f"  -- {detail}"))
    if not ok:
        failures.append(name)


def req(method, port, path, src=None, headers=None, body=None, timeout=10):
    """Returns (status, headers, body bytes)."""
    conn = http.client.HTTPConnection(SERVER, port, timeout=timeout, source_address=(src, 0) if src else None)
    conn.request(method, path, body=body, headers=headers or {})
    resp = conn.getresponse()
    data = resp.read()
    conn.close()
    return resp.status, resp.headers, data


def tftp_get(filename, src=PROBE):
    """Minimal RFC 1350 read request in octet mode. Returns bytes, or raises on a TFTP error."""
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind((src, 0))
    s.settimeout(5)
    s.sendto(b"\x00\x01" + filename.encode() + b"\x00octet\x00", (SERVER, 69))
    out, expected = b"", 1
    while True:
        pkt, peer = s.recvfrom(4 + 65536)
        op = struct.unpack("!H", pkt[:2])[0]
        if op == 5:
            raise RuntimeError("TFTP error %d: %s" % (struct.unpack("!H", pkt[2:4])[0], pkt[4:].rstrip(b"\0").decode()))
        block = struct.unpack("!H", pkt[2:4])[0]
        if op == 3 and block == expected:
            out += pkt[4:]
            s.sendto(b"\x00\x04" + pkt[2:4], peer)
            expected = (expected + 1) & 0xFFFF
            if len(pkt) - 4 < 512:
                return out


TFTP_TIMEOUT = "timeout: no ERROR packet"


def tftp_error(filename, src=PROBE):
    """The TFTP ERROR packet's text, None if the transfer succeeded, or TFTP_TIMEOUT."""
    try:
        tftp_get(filename, src)
        return None
    except RuntimeError as e:
        return str(e)
    except socket.timeout:
        return TFTP_TIMEOUT


def refused(err):
    """A negative TFTP check passes only on an ERROR packet, not on silence."""
    return err not in (None, TFTP_TIMEOUT)


def dhcp_discover(vendor, userclass=None, arch=None, mac=None, hostname=None, prl=b"\x01\x03\x0c\x42\x43"):
    """Broadcasts a DISCOVER for mac (default: the client's) on br0, asking for the options in prl;
    returns (yiaddr, options dict, with the BOOTP header's file field under "file") or None."""
    xid = random.randint(0, 2**32 - 1)
    pkt = struct.pack("!BBBBIHH4s4s4s4s16s64s128s", 1, 1, 6, 0, xid, 0, 0x8000,
                      b"\0" * 4, b"\0" * 4, b"\0" * 4, b"\0" * 4, (mac or CLIENT_MAC) + b"\0" * 10, b"\0" * 64, b"\0" * 128)
    opts = b"\x63\x82\x53\x63" + b"\x35\x01\x01" + bytes([55, len(prl)]) + prl
    if hostname:
        opts += bytes([12, len(hostname)]) + hostname.encode()
    opts += bytes([60, len(vendor)]) + vendor.encode()
    if arch is not None:
        opts += b"\x5d\x02" + struct.pack("!H", arch)
    if userclass:
        opts += bytes([77, len(userclass)]) + userclass.encode()
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, b"br0")
    s.bind(("0.0.0.0", 68))
    s.settimeout(3)
    try:
        s.sendto(pkt + opts + b"\xff", ("255.255.255.255", 67))
        while True:
            b, _ = s.recvfrom(2048)
            if struct.unpack("!I", b[4:8])[0] == xid:
                break
    except socket.timeout:
        return None
    finally:
        s.close()
    o, i = {}, 240
    while i < len(b) and b[i] != 255:
        if b[i] == 0:
            i += 1
            continue
        o[b[i]] = b[i + 2:i + 2 + b[i + 1]]
        i += 2 + b[i + 1]
    o["file"] = b[108:236].split(b"\0")[0]
    return socket.inet_ntoa(b[16:20]), o


def dhcp_relayed(port, source_port_suboption, target=RELAY_TARGET):
    """Sends client1's DISCOVER as a DHCP relay at the probe address would, from UDP port
    port, to target (netbootd's third address); returns (yiaddr, giaddr, options dict,
    the reply's source address) or None."""
    xid = random.randint(0, 2**32 - 1)
    relay = socket.inet_aton(PROBE)
    pkt = struct.pack("!BBBBIHH4s4s4s4s16s64s128s", 1, 1, 6, 1, xid, 0, 0,
                      b"\0" * 4, b"\0" * 4, b"\0" * 4, relay, CLIENT_MAC + b"\0" * 10, b"\0" * 64, b"\0" * 128)
    vendor = b"PXEClient:Arch:00000:UNDI:002001"
    opts = b"\x63\x82\x53\x63" + b"\x35\x01\x01" + b"\x37\x04\x01\x03\x42\x43" + bytes([60, len(vendor)]) + vendor
    rai = b"\x01\x04eth9" + (b"\x13\x00" if source_port_suboption else b"")
    opts += bytes([82, len(rai)]) + rai
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
    s.bind((PROBE, port))
    s.settimeout(3)
    try:
        s.sendto(pkt + opts + b"\xff", (target, 67))
        while True:
            b, frm = s.recvfrom(2048)
            if struct.unpack("!I", b[4:8])[0] == xid:
                break
    except socket.timeout:
        return None
    finally:
        s.close()
    o, i = {}, 240
    while i < len(b) and b[i] != 255:
        if b[i] == 0:
            i += 1
            continue
        o[b[i]] = b[i + 2:i + 2 + b[i + 1]]
        i += 2 + b[i + 1]
    return socket.inet_ntoa(b[16:20]), socket.inet_ntoa(b[24:28]), o, frm[0]


def log_text():
    with open(os.path.join(WORK, "netbootd.log"), errors="replace") as f:
        return f.read()


def log_since(name):
    """netbootd log lines written after `mark <name>`."""
    with open(os.path.join(WORK, f"mark.{name}")) as f:
        offset = int(f.read())
    return log_text()[offset:]


def get_events(mid, query="", timeout=20):
    """Returns (events list, next-after) from the events API."""
    st, hdr, body = req("GET", API_PORT, f"/api/manifests/{mid}/events?{query}", headers={**AUTH, "Accept": "application/json"},
                        timeout=timeout)
    if st != 200:
        raise RuntimeError(f"events API: {st} {body[:100]!r}")
    return json.loads(body), int(hdr["X-Netbootd-Next-After"])


def get_manifest(mid):
    status, _, body = req("GET", API_PORT, f"/api/manifests/{mid}", headers={**AUTH, "Accept": "application/json"})
    return status, (json.loads(body) if status == 200 else None)


def manifest_or_empty(mid):
    st, m = get_manifest(mid)
    return st, m or {}


def services():
    print("# HTTP")
    st, _, body = req("GET", HTTP_PORT, "/hello.txt", src=PROBE)
    check("content mount renders the template", st == 200 and body == b"hello probe from 10.99.0.1 to 10.99.0.50\n", (st, body))
    st, _, body = req("GET", HTTP_PORT, "/files/payload.txt", src=PROBE)
    check("localDir file", st == 200 and body == b"E2E payload from localDir\n", (st, body))
    st, _, body = req("GET", HTTP_PORT, "/files/sub/nested.txt", src=PROBE)
    check("localDir nested file", st == 200 and body == b"nested file\n", (st, body))
    # secret.txt is next to the mount's directory (files/), one level up.
    for path in ("/files/../secret.txt", "/files/..%2fsecret.txt", "/files/%2e%2e/secret.txt", "/files/sub/../../secret.txt"):
        st, _, body = req("GET", HTTP_PORT, path, src=PROBE)
        check(f"no path traversal via {path}", st != 200 and b"SECRET" not in body, (st, body[:80]))
    for path in ("/files/missing.txt", "/files/sub"):
        st, _, _ = req("GET", HTTP_PORT, path, src=PROBE)
        check(f"localDir {path} is 404", st == 404, st)
    st, _, _ = req("POST", HTTP_PORT, "/hello.txt", src=PROBE)
    check("non-GET is 405", st == 405, st)
    st, _, _ = req("GET", HTTP_PORT, "/hello.txt")
    check("unknown client is 404", st == 404, st)
    st, _, _ = req("GET", HTTP_PORT, "/nope", src=PROBE)
    check("path without a mount is 404", st == 404, st)
    st, _, body = req("GET", HTTP_PORT, "/up/hello.txt", src=PROBE)
    check("proxy mount with appendSuffix", st == 200 and body == b"E2E upstream file\n", (st, body))
    st, _, _ = req("GET", HTTP_PORT, f"/boot.ipxe?spoof={CLIENT_IP}")
    check("spoof needs authorization", st == 403, st)
    st, _, body = req("GET", HTTP_PORT, f"/boot.ipxe?spoof={CLIENT_IP}", headers=AUTH)
    check("spoof selects another manifest", st == 200 and body.startswith(b"#!ipxe"), (st, body[:40]))
    for name in ("ipxe.efi", "undionly.kpxe", "ipxe_arm64.efi"):
        st, _, body = req("GET", HTTP_PORT, f"/{name}?spoof={CLIENT_IP}", headers=AUTH)
        with open(os.path.join(REPO, "static", name), "rb") as f:
            want = f.read()
        check(f"bundled {name} over HTTP", st == 200 and body == want, (st, len(body), len(want)))

    print("# TFTP")
    try:
        check("content mount", tftp_get("hello.txt") == b"hello probe from 10.99.0.1 to 10.99.0.50\n")
        check("localDir nested file", tftp_get("files/sub/nested.txt") == b"nested file\n")
        check("proxy mount with appendSuffix", tftp_get("up/hello.txt") == b"E2E upstream file\n")
        small = tftp_get("files/payload.txt")
        check("localDir file", small == b"E2E payload from localDir\n", small)
        with open(os.path.join(WORK, "files", "big.bin"), "rb") as f:
            want = f.read()
        check("multi-block transfer (3000 bytes)", tftp_get("files/big.bin") == want)
    except (RuntimeError, socket.timeout) as e:
        check("TFTP transfers", False, e)
    for path in ("hello.txt", "files/payload.txt", "files/big.bin", "files/sub/nested.txt", "up/hello.txt"):
        try:
            same = tftp_get(path) == req("GET", HTTP_PORT, "/" + path, src=PROBE)[2]
        except (RuntimeError, socket.timeout) as e:
            same = e
        check(f"TFTP and HTTP serve the same {path}", same is True, same)
    err = tftp_error("files/missing.txt")
    check("localDir missing file: TFTP error says only 'file not found'", err is not None and err.endswith(": file not found"), err)
    for path in ("files/../secret.txt", "files/sub/../../secret.txt"):
        err = tftp_error(path)
        check(f"no path traversal via {path}", refused(err), err)
    err = tftp_error("undionly.kpxe")
    check("bundled iPXE not served when ipxe: false", refused(err), err)
    err = tftp_error("hello.txt", src=SERVER)
    check("unknown client gets an error", refused(err), err)

    print("# API")
    st, _, _ = req("GET", API_PORT, "/api/manifests")
    check("manifests need authorization", st == 403, st)
    st, hdr, body = req("GET", API_PORT, "/api/manifests", headers={**AUTH, "Accept": "application/json"})
    check("list manifests (json)", st == 200 and sorted(json.loads(body)) == ["client1", "probe"], (st, body[:80]))
    check("json Content-Type", hdr.get("Content-Type") == "application/json", hdr.get("Content-Type"))
    st, hdr, body = req("GET", API_PORT, "/api/manifests/client1", headers=AUTH)
    check("get manifest (yaml)", st == 200 and b"ipv4: 10.99.0.101/24" in body and hdr.get("Content-Type") == "text/yaml", (st, body[:80]))
    st, _, _ = req("GET", API_PORT, "/api/manifests/nope", headers=AUTH)
    check("missing manifest is 404", st == 404, st)
    st, _, body = req("PUT", API_PORT, "/api/manifests/bad", headers=AUTH, body=b"id: bad\n")
    check("invalid manifest is 400", st == 400, (st, body))
    temp = {"id": "temp", "ipv4": "10.99.0.77/24", "mac": ["52:54:00:00:00:77"]}
    st, _, body = req("PUT", API_PORT, "/api/manifests/temp", headers={**AUTH, "Content-Type": "application/json"}, body=json.dumps(temp))
    check("put manifest (json)", st == 201, (st, body))
    st, m = get_manifest("client1")
    st2, _, body = req("PUT", API_PORT, "/api/manifests/client1", headers={**AUTH, "Content-Type": "application/json"}, body=json.dumps(m))
    check("manifest round-trips through json", st == 200 and st2 == 201, (st, st2, body))
    st, m2 = get_manifest("client1")
    check("round-tripped manifest unchanged", m2 == m)
    temp2 = {"id": "temp2", "ipv4": "10.99.0.78/24", "mac": ["52:54:00:00:00:78"]}
    req("PUT", API_PORT, "/api/manifests/temp2", headers={**AUTH, "Content-Type": "application/json"}, body=json.dumps(temp2))
    st, _, _ = req("DELETE", API_PORT, "/api/manifests/temp2", headers=AUTH)
    st2, _ = get_manifest("temp2")
    check("delete manifest", st == 204 and st2 == 404, (st, st2))

    st, hdr, body = req("GET", API_PORT, "/api/self/manifest", src=PROBE, headers={"Accept": "application/json"})
    check("self/manifest by source IP, no auth", st == 200 and json.loads(body).get("ID") == "probe", (st, body[:80]))
    st, _, _ = req("GET", API_PORT, f"/api/self/manifest?spoof={CLIENT_IP}")
    check("self/manifest spoof needs authorization", st == 403, st)
    st, _, body = req("GET", API_PORT, f"/api/self/manifest?spoof={CLIENT_IP}", headers=AUTH)
    check("self/manifest spoof with authorization", st == 200 and b"id: client1" in body, st)
    st, _, _ = req("POST", API_PORT, "/api/self/suspend-boot", src=PROBE)
    _, m = get_manifest("probe")
    st2, _, _ = req("POST", API_PORT, "/api/self/unsuspend-boot", src=PROBE)
    _, m2 = get_manifest("probe")
    check("self suspend/unsuspend", st == 200 and st2 == 200 and m is not None and m2 is not None
          and m["Suspended"] and not m2["Suspended"], (st, st2))

    print("# DHCP")
    cases = [("BIOS PXE", "PXEClient:Arch:00000:UNDI:002001", None, 0, "undionly.kpxe"),
             ("UEFI x64 PXE", "PXEClient:Arch:00007:UNDI:003000", None, 7, "ipxe.efi"),
             ("UEFI ARM64 PXE", "PXEClient:Arch:00011:UNDI:003000", None, 11, "ipxe_arm64.efi"),
             ("iPXE", "PXEClient:Arch:00007:UNDI:003000", "iPXE", 7, "boot.ipxe"),
             ("UEFI x64 HTTP boot", "HTTPClient:Arch:00016:UNDI:003016", None, 16, f"http://{SERVER}:{HTTP_PORT}/ipxe.efi"),
             ("UEFI ARM64 HTTP boot", "HTTPClient:Arch:00019:UNDI:003000", None, 19, f"http://{SERVER}:{HTTP_PORT}/ipxe_arm64.efi")]
    for name, vendor, uc, arch, bootfile in cases:
        r = dhcp_discover(vendor, uc, arch)
        if r is None:
            check(f"{name} gets an offer", False, "no reply")
            continue
        yiaddr, o = r
        check(f"{name} offer: address and boot file",
              yiaddr == CLIENT_IP and o.get(67, b"").rstrip(b"\0") == bootfile.encode() and o.get(54) == socket.inet_aton(SERVER),
              (yiaddr, o.get(67), o.get(54)))
        check(f"{name} offer: the BOOTP file field holds the boot file too", o["file"] == o.get(67, b"").rstrip(b"\0"), o["file"])
        if vendor.startswith("HTTPClient"):
            check(f"{name} offer: vendor class HTTPClient", o.get(60) == b"HTTPClient", o.get(60))
            path = bootfile.split(str(HTTP_PORT), 1)[1]
            st, _, body = req("GET", HTTP_PORT, f"{path}?spoof={CLIENT_IP}", src=PROBE, headers=AUTH)
            with open(os.path.join(REPO, "static", path.lstrip("/")), "rb") as f:
                check(f"{name}: the URL serves the bundled iPXE build", st == 200 and body == f.read(), (st, len(body)))
        else:
            check(f"{name} offer: no HTTPClient vendor class", o.get(60) != b"HTTPClient", o.get(60))
        if uc == "iPXE":
            check("iPXE offer carries ipxe.no-pxedhcp (175.176=1)", o.get(175) == bytes([176, 1, 1]), o.get(175))
            check("iPXE offer: hostname and next-server", o.get(12) == b"e2e-client" and o.get(66, b"").rstrip(b"\0") == SERVER.encode(),
                  (o.get(12), o.get(66)))

    # A PXE ROM that does not ask for option 67 (as U-Boot never does) reads the header.
    r = dhcp_discover("PXEClient:Arch:00000:UNDI:002001", None, 0, prl=b"\x01\x03")
    check("PXE ROM not asking for option 67: boot file in the BOOTP header only",
          r is not None and r[1]["file"] == b"undionly.kpxe" and 67 not in r[1], r and (r[1]["file"], r[1].get(67)))

    print("# DHCP relay")
    r = dhcp_relayed(6767, True)
    check("relay with the Relay Source Port sub-option (RFC 8357) gets the offer on its own port", r is not None, "no reply on 6767")
    if r:
        yiaddr, giaddr, o, src = r
        check("relayed offer: client address, giaddr kept", yiaddr == CLIENT_IP and giaddr == PROBE, (yiaddr, giaddr))
        check("relayed offer: option 82 echoed", o.get(82, b"").startswith(b"\x01\x04eth9"), o.get(82))
        # netbootd runs with -a 10.99.0.1, where TFTP and HTTP listen: that wins over
        # the address the relay sent to (which it answers as without -a).
        check("relayed offer: netbootd answers as its -a address, not the one the relay sent to",
              o.get(54) == socket.inet_aton(SERVER) and o.get(66, b"").rstrip(b"\0") == SERVER.encode(),
              (o.get(54), o.get(66)))
        check("relayed offer: sent from the address the relay sent to, also with -a and -i", src == RELAY_TARGET, src)
    # Without the sub-option the offer goes to giaddr:67: the probe address is
    # netbootd's own, so netbootd's own socket gets it, and drops it as a reply.
    before = log_text().count("unsupported opcode")
    r = dhcp_relayed(6768, False)
    time.sleep(0.5)
    check("relay without the sub-option: offer sent to its port 67 (netbootd got its own reply), not to its source port",
          r is None and log_text().count("unsupported opcode") == before + 1, (r, before))

    print("# Syslog")
    tag = "E2E-%d" % random.randint(0, 1 << 30)
    u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    u.bind((PROBE, 0))
    u.sendto(f"<13>Dec 25 12:00:00 probe e2e: {tag}-UDP".encode(), (SERVER, SYSLOG_PORT))
    t = socket.create_connection((SERVER, SYSLOG_PORT), timeout=5, source_address=(PROBE, 0))
    t.sendall(f"<13>Dec 25 12:00:00 probe e2e: {tag}-TCP\n".encode())
    t.close()
    deadline = time.time() + 5
    while time.time() < deadline and not (f"{tag}-UDP" in log_text() and f"{tag}-TCP" in log_text()):
        time.sleep(0.2)
    check("syslog over UDP", f"{tag}-UDP" in log_text())
    check("syslog over TCP", f"{tag}-TCP" in log_text())
    # From 10.99.0.1, which no manifest has; its hostname field names client1, which must not matter.
    unknown = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    unknown.bind((SERVER, 0))
    unknown.sendto(f"<13>Dec 25 12:00:00 e2e-client e2e: {tag}-UNKNOWN".encode(), (SERVER, SYSLOG_PORT))
    unknown.close()
    deadline = time.time() + 5
    while time.time() < deadline and f"{tag}-UNKNOWN" not in log_text():
        time.sleep(0.2)
    line = next((l for l in log_text().splitlines() if f"{tag}-UNKNOWN" in l), None)
    check("syslog from an address without a manifest is logged unattributed", line is not None and "manifest=" not in line, line)

    # Messages that panicked the syslog library (and with it netbootd): over UDP and TCP,
    # then a good one must still get through, and the API still answer.
    bad = [b"<1>", b"<13>", b"-2 x", b"9223372036854775807 x", b"0 x", b"<13>Jan  2 15:04:05 host"]
    for m in bad:
        u.sendto(m, (SERVER, SYSLOG_PORT))
        try:
            t = socket.create_connection((SERVER, SYSLOG_PORT), timeout=5, source_address=(PROBE, 0))
            t.sendall(m + b"\n")
            t.close()
        except OSError:
            pass
    u.sendto(f"<13>Dec 25 12:00:00 probe e2e: {tag}-AFTER".encode(), (SERVER, SYSLOG_PORT))
    deadline = time.time() + 5
    while time.time() < deadline and f"{tag}-AFTER" not in log_text():
        time.sleep(0.2)
    st, _, _ = req("GET", API_PORT, "/api/status", headers=AUTH)
    check("syslog: malformed messages (that crashed go-syslog) leave netbootd running",
          f"{tag}-AFTER" in log_text() and st == 200, st)
    u.close()

    print("# Events and logs")
    st, hdr, body = req("GET", API_PORT, "/api/manifests/probe/logs", headers=AUTH)
    lines = body.decode().splitlines()
    check("logs: probe's syslog messages, as text", st == 200 and any(l.endswith(f"probe e2e: {tag}-UDP") for l in lines)
          and any(l.endswith(f"{tag}-TCP") for l in lines), lines[-3:])
    st, _, body = req("GET", API_PORT, "/api/manifests/client1/logs", headers=AUTH)
    check("logs: messages from other addresses are not attributed", st == 200 and tag.encode() not in body, body[-200:])
    check("logs: messages from an address without a manifest are in no manifest's logs",
          not any(l.endswith(f"{tag}-UNKNOWN") for l in lines), lines[-3:])
    st, _, _ = req("GET", API_PORT, "/api/manifests/probe/logs")
    check("logs need authorization", st == 403, st)

    evs, _ = get_events("probe")
    kinds = {(e["type"], e["message"]) for e in evs}
    check("events: HTTP and TFTP transfers recorded", ("http", "/hello.txt") in kinds and ("tftp", "files/sub/nested.txt") in kinds, sorted(kinds)[:10])
    check("events: suspend and unsuspend recorded", ("suspend", "boot suspended") in kinds and ("unsuspend", "boot unsuspended") in kinds)
    http_ev = [e for e in evs if e["type"] == "http" and e["message"] == "/files/payload.txt"]
    check("events: HTTP event has status, size and kind",
          http_ev and http_ev[-1].get("fields", {}).get("status") == "200" and http_ev[-1].get("fields", {}).get("sent") == "26"
          and http_ev[-1].get("fields", {}).get("kind") == "localDir", http_ev[-1:] or None)
    miss = [e for e in evs if e["type"] == "http" and e["message"] == "/nope"]
    check("events: failed request has its status", miss and miss[-1].get("fields", {}).get("status") == "404", miss[-1:] or None)
    dhcp = [e for e in get_events("client1", "type=dhcp")[0]]
    check("events: DHCP offers recorded with boot file",
          {e.get("fields", {}).get("bootFile") for e in dhcp} >= {"undionly.kpxe", "ipxe.efi", "ipxe_arm64.efi", "boot.ipxe"},
          [e["message"] for e in dhcp])

    check("events: spoofed HTTP requests are not recorded for the spoofed machine",
          get_events("client1", "type=http")[0] == [])

    _, now = get_events("probe", "after=now")
    st, _, _ = req("POST", API_PORT, "/api/self/report?status=installed", src=PROBE)
    evs, _ = get_events("probe", f"after={now}&wait=5s&type=report")
    check("report: machine reports a status, waiter sees it", st == 200 and [e["message"] for e in evs] == ["installed"], (st, evs))
    start = time.time()
    evs, _ = get_events("probe", "after=now&wait=1&type=report")
    check("wait: times out with an empty list", evs == [] and 0.9 < time.time() - start < 5, (evs, time.time() - start))


def profiles():
    print("# Profiles")
    st, _, body = req("GET", HTTP_PORT, "/shared.txt", src=PROBE)
    check("HTTP: mount inherited from the profile, with merged vars",
          (st, body) == (200, b"shared probe role=from-profile zone=from-probe\n"), (st, body))
    try:
        tb = tftp_get("shared.txt", src=PROBE)
    except Exception as e:  # a TFTP error or timeout is a failed check
        tb = e
    check("TFTP: mount inherited from the profile", tb == body, tb)
    st, _, body = req("GET", HTTP_PORT, "/hello.txt", src=PROBE)
    check("the manifest's own mount wins over the profile's", body.startswith(b"hello probe"), body)
    st, _, body = req("GET", API_PORT, "/api/manifests/probe", headers={**AUTH, "Accept": "application/json"})
    check("GET manifest returns it as stored", st == 200 and "shared.txt" not in body.decode(), body[:200])
    st, _, body = req("GET", API_PORT, "/api/manifests/probe?effective=true", headers={**AUTH, "Accept": "application/json"})
    check("GET manifest ?effective=true includes the profile's mounts", st == 200 and "shared.txt" in body.decode(), body[:200])
    st, _, body = req("GET", API_PORT, "/api/profiles/shared/next-ip", headers={**AUTH, "Accept": "application/json"})
    check("next free address of the profile's pool", st == 200 and json.loads(body) == {"ip": "10.99.0.200/24"}, (st, body))
    st, _, body = req("DELETE", API_PORT, "/api/profiles/shared", headers=AUTH)
    check("a profile in use cannot be deleted", st == 409 and b"probe" in body, (st, body))

    # Changing a profile through the API applies to its manifests at once.
    st, _, body = req("GET", API_PORT, "/api/profiles/shared", headers={**AUTH, "Accept": "application/json"})
    prof = json.loads(body) if st == 200 else {}
    prof["Mounts"] = (prof.get("Mounts") or []) + [{"Path": "/live.txt", "Content": "live"}]
    st2, _, _ = req("PUT", API_PORT, "/api/profiles/shared", headers={**AUTH, "Content-Type": "application/json"}, body=json.dumps(prof))
    st3, _, body = req("GET", HTTP_PORT, "/live.txt", src=PROBE)
    check("a profile changed through the API (JSON round trip) applies at once", (st, st2, st3, body) == (200, 201, 200, b"live"),
          (st, st2, st3, body))

    # A profile made through the API, named by a manifest made through the API.
    st, _, _ = req("PUT", API_PORT, "/api/profiles/live", headers=AUTH, body="domain: live.example\n")
    st2, m = get_manifest("temp")
    m["Profile"] = "live"
    st3, _, _ = req("PUT", API_PORT, "/api/manifests/temp", headers={**AUTH, "Content-Type": "application/json"}, body=json.dumps(m))
    check("PUT a profile (YAML, ID from the path) and a manifest naming it", (st, st2, st3) == (201, 200, 201), (st, st2, st3))
    st, _, body = req("PUT", API_PORT, "/api/manifests/temp", headers=AUTH,
                      body=f"id: temp\nipv4: {m['IPv4']}\nprofile: no-such-profile\n")
    check("a manifest naming a missing profile is rejected", st == 400 and b"does not exist" in body, (st, body))


def discovered():
    print("# Discovered clients")
    mac, mac_str = bytes.fromhex("5254000000aa"), "52:54:00:00:00:aa"
    r = dhcp_discover("PXEClient:Arch:00007:UNDI:003016", arch=7, mac=mac, hostname="new-node")
    check("DHCP: a MAC no manifest has gets no offer", r is None, r)
    st, _, body = req("GET", API_PORT, "/api/discovered", headers={**AUTH, "Accept": "application/json"})
    seen = [c for c in json.loads(body) if c.get("mac") == mac_str] if st == 200 else []
    check("the unknown client is listed as discovered, with what it sent",
          len(seen) == 1 and seen[0].get("hostname") == "new-node" and seen[0].get("vendorClass", "").startswith("PXEClient")
          and seen[0].get("arch") and seen[0].get("interface") == "br0", seen or (st, body[:200]))

    st, _, body = req("POST", API_PORT, f"/api/discovered/{mac_str}/attach",
                      headers={**AUTH, "Content-Type": "application/json", "Accept": "application/json"},
                      body=json.dumps({"profile": "shared"}))
    try:
        made = json.loads(body) if st == 201 else {}
    except ValueError:
        made = {}
    check("attach the client to a profile: ID from its hostname, address from the pool",
          st == 201 and made.get("ID") == "new-node" and made.get("IPv4") == "10.99.0.200/24" and made.get("Profile") == "shared",
          (st, body[:300]))
    r = dhcp_discover("PXEClient:Arch:00007:UNDI:003016", arch=7, mac=mac)
    check("DHCP: the attached client now gets its pool address", r is not None and r[0] == "10.99.0.200", r and r[0])
    st, _, body = req("GET", API_PORT, "/api/discovered", headers={**AUTH, "Accept": "application/json"})
    check("an attached client is no longer listed as discovered", st == 200 and mac_str not in body.decode(), body[:200])
    evs, _ = get_events("new-node")
    check("events: attach and the DHCP offer recorded", [e["type"] for e in evs][:2] == ["attach", "dhcp"], evs[:3])
    st, _, body = req("POST", API_PORT, f"/api/discovered/{mac_str}/attach", headers=AUTH, body="profile: shared\nid: again\n")
    check("attaching a MAC that has a manifest is refused", st == 409, (st, body))
    st, _, _ = req("DELETE", API_PORT, "/api/manifests/new-node", headers=AUTH)
    check("remove the attached manifest", st == 204, st)


def ctl_run(*args, env=None, timeout=30, cwd=WORK, split=False):
    """Runs netbootd ctl; returns (exit code, stdout + stderr), or with split (exit code,
    stdout, stderr). env replaces the API settings (default: netbootd's API address and
    token through the environment)."""
    e = {k: v for k, v in os.environ.items() if not k.startswith("NETBOOTD_")}
    e.update({"NETBOOTD_API_URL": f"http://{SERVER}:{API_PORT}", "NETBOOTD_AUTHORIZATION": AUTH["Authorization"]} if env is None else env)
    p = subprocess.run([NETBOOTD, "ctl", *args], capture_output=True, text=True, timeout=timeout, env=e, cwd=cwd)
    if split:
        return p.returncode, p.stdout, p.stderr
    return p.returncode, p.stdout + p.stderr


def ctl():
    print("# netbootd ctl")
    rc, out = ctl_run("status")
    check("ctl status: version, counts, configuration", rc == 0 and "version:" in out and "manifests:" in out and "port: 8081" in out,
          (rc, out[:300]))
    check("ctl status leaves the API token out", "e2e-secret" not in out and "(set)" in out, out[:300])
    rc, out = ctl_run("manifests", "list")
    rows = {l.split()[0]: l for l in out.splitlines()[1:] if l.strip()}
    check("ctl manifests list: a table of the manifests", rc == 0 and out.startswith("ID") and {"client1", "probe"} <= set(rows)
          and "shared" in rows.get("probe", ""), (rc, out[:400]))
    rc, out = ctl_run("manifests", "get", "probe", "--effective", "-o", "json")
    try:
        m = json.loads(out) if rc == 0 else {}
    except ValueError:
        m = {}
    check("ctl manifests get --effective -o json: merged with its profile", "shared.txt" in json.dumps(m.get("Mounts")), (rc, out[:300]))
    rc, out = ctl_run("profiles", "list")
    check("ctl profiles list shows the pool", rc == 0 and "shared" in out and "10.99.0.200" in out, (rc, out[:300]))
    rc, out = ctl_run("profiles", "next-ip", "shared")
    check("ctl profiles next-ip", (rc, out.strip()) == (0, "10.99.0.200/24"), (rc, out))

    path = os.path.join(WORK, "ctl-manifest.yml")
    with open(path, "w") as f:
        f.write("id: ctl-made\nhostname: ctl-made\nipv4: 10.99.0.77/24\nmac: [52:54:00:00:00:77]\n")
    rc, out = ctl_run("manifests", "apply", "-f", path)
    st, mm = manifest_or_empty("ctl-made")
    check("ctl manifests apply -f: stored under the file's id", rc == 0 and st == 200 and mm.get("Hostname") == "ctl-made", (rc, out, st))
    rc, out = ctl_run("manifests", "suspend", "ctl-made")
    _, mm = manifest_or_empty("ctl-made")
    rc2, out2 = ctl_run("manifests", "unsuspend", "ctl-made")
    _, mm2 = manifest_or_empty("ctl-made")
    check("ctl manifests suspend / unsuspend", (rc, rc2, mm.get("Suspended"), mm2.get("Suspended")) == (0, 0, True, False), (out, out2))
    evs, _ = get_events("ctl-made")
    check("suspend by ID recorded as events", [e["type"] for e in evs] == ["suspend", "unsuspend"], evs)
    rc, out = ctl_run("manifests", "delete", "ctl-made")
    st, _ = manifest_or_empty("ctl-made")
    check("ctl manifests delete", (rc, st) == (0, 404), (rc, out, st))
    rc, out, err = ctl_run("manifests", "get", "ctl-made", split=True)
    check("ctl: an API error is reported once, on stderr, exit status not 0",
          rc != 0 and out == "" and err.count("Not Found") == 1, (rc, out, err))
    # Where no netbootd.yml is found, ctl says nothing but its output; a broken one found
    # is an error. Only if none is found before the working directory in the search path.
    earlier = [p for p in ("/etc/netbootd/netbootd.yml", os.path.expanduser("~/.config/netbootd/netbootd.yml")) if os.path.exists(p)]
    if earlier:
        print(f"SKIP ctl's config file search: {earlier[0]} exists and is read first")
    else:
        rc, out, err = ctl_run("status", cwd="/", split=True)
        check("ctl without a netbootd.yml prints no log lines", rc == 0 and err == "" and "version:" in out, (rc, err[:300]))
        broken = os.path.join(WORK, "broken-config")
        os.makedirs(broken, exist_ok=True)
        with open(os.path.join(broken, "netbootd.yml"), "w") as f:
            f.write("api:\n  port: [\n")
        rc, out, err = ctl_run("status", cwd=broken, split=True)
        check("a netbootd.yml found but broken is an error, not ignored", rc != 0 and "error reading config file" in err
              and "netbootd.yml" in err, (rc, out[:200], err[:300]))
        # viper's own search took a file named just netbootd, such as the binary itself.
        bindir = os.path.join(WORK, "bin-dir")
        os.makedirs(bindir, exist_ok=True)
        import shutil
        shutil.copy(NETBOOTD, os.path.join(bindir, "netbootd"))
        rc, out, err = ctl_run("status", cwd=bindir, split=True)
        check("ctl run next to the netbootd binary does not read it as its config", rc == 0 and err == "" and "version:" in out,
              (rc, err[:300]))
        # A netbootd.yml that others may write (planted in a shared directory) must not choose
        # where ctl sends a token given in the environment.
        planted = os.path.join(WORK, "planted-config")
        os.makedirs(planted, exist_ok=True)
        trap = socket.socket()
        trap.bind((SERVER, 0))
        trap.listen(4)
        trap.settimeout(0.5)
        cfg = os.path.join(planted, "netbootd.yml")
        with open(cfg, "w") as f:
            f.write(f"ctl:\n  url: http://{SERVER}:{trap.getsockname()[1]}\n")
        os.chmod(cfg, 0o666)
        rc, out, err = ctl_run("status", cwd=planted, split=True, env={"NETBOOTD_AUTHORIZATION": AUTH["Authorization"]})
        try:
            got_conn = trap.accept() is not None
        except OSError:
            got_conn = False
        trap.close()
        # With the file ignored, ctl tries the default API address: whether that answers
        # does not matter here, only that the token did not go to the planted URL.
        check("ctl ignores a world-writable netbootd.yml in its working directory, and says so",
              not got_conn and "writable by others" in err, (got_conn, rc, err[:300]))
    with open(path, "w") as f:
        f.write("description: by ctl\n")
    rc, out = ctl_run("profiles", "apply", "-f", path, "--id", "ctl-profile")
    rc2, out2 = ctl_run("profiles", "delete", "ctl-profile")
    check("ctl profiles apply --id: a file without an id", (rc, rc2) == (0, 0), (out, out2))
    with open(path, "w") as f:
        f.write("id: one\ndescription: by ctl\n")
    rc, out = ctl_run("profiles", "apply", "-f", path, "--id", "two")
    st, _, _ = req("GET", API_PORT, "/api/profiles/one", headers=AUTH)
    check("ctl apply refuses an --id that differs from the file's", rc != 0 and "differs" in out and st == 404, (rc, out, st))
    rc, out = ctl_run("status", env={"NETBOOTD_API_URL": f"http://{SERVER}:{API_PORT}", "NETBOOTD_AUTHORIZATION": "Bearer wrong"})
    check("ctl with the wrong token is refused", rc != 0 and "Forbidden" in out, (rc, out))

    # Discovered client, attached with ctl at an address given by hand.
    mac, mac_str = bytes.fromhex("5254000000ab"), "52:54:00:00:00:ab"
    dhcp_discover("PXEClient:Arch:00007:UNDI:003016", arch=7, mac=mac, hostname="ctl-node")
    rc, out = ctl_run("discovered", "list")
    check("ctl discovered list shows the client", rc == 0 and mac_str in out and "ctl-node" in out, (rc, out[:400]))
    rc, out = ctl_run("discovered", "attach", mac_str, "--profile", "shared", "--ipv4", "10.99.0.210")
    st, mm = manifest_or_empty("ctl-node")
    check("ctl discovered attach --ipv4: the address given, the pool's prefix", rc == 0 and mm.get("IPv4") == "10.99.0.210/24"
          and mm.get("Profile") == "shared", (rc, out, mm.get("IPv4")))
    req("DELETE", API_PORT, "/api/manifests/ctl-node", headers=AUTH)
    dhcp_discover("PXEClient:Arch:00007:UNDI:003016", arch=7, mac=bytes.fromhex("5254000000ac"))
    rc, out = ctl_run("discovered", "forget", "52:54:00:00:00:ac")
    rc2, out2 = ctl_run("discovered", "list")
    check("ctl discovered forget", rc == 0 and "52:54:00:00:00:ac" not in out2, (rc, out, out2[:300]))

    # Events and logs; --follow prints what comes after it started.
    rc, out = ctl_run("events", "probe", "-t", "http", "-n", "2", "-o", "json")
    try:
        got = [json.loads(l)["seq"] for l in out.splitlines()]
    except (ValueError, KeyError):
        got = None
    evs, _ = get_events("probe", "type=http")
    check("ctl events -t http -n 2 -o json: the latest two, a JSON object per line",
          rc == 0 and got == [e["seq"] for e in evs][-2:] and len(evs) > 2, (rc, out[:400], [e["seq"] for e in evs][-3:]))
    e = {k: v for k, v in os.environ.items() if not k.startswith("NETBOOTD_")}
    e.update({"NETBOOTD_API_URL": f"http://{SERVER}:{API_PORT}", "NETBOOTD_AUTHORIZATION": AUTH["Authorization"]})
    f = subprocess.Popen([NETBOOTD, "ctl", "logs", "probe", "-f", "-n", "1"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                         text=True, env=e, cwd=WORK)
    time.sleep(1)
    tag = "CTL-%d" % random.randint(0, 1 << 30)
    u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    u.bind((PROBE, 0))
    u.sendto(f"<13>Dec 25 12:00:00 probe e2e: {tag} \x1b]0;pwned\x07 \x1b[2J".encode(), (SERVER, SYSLOG_PORT))
    u.close()
    got, deadline = [], time.time() + 10
    os.set_blocking(f.stdout.fileno(), False)
    while time.time() < deadline and not any(tag in l for l in got):
        line = f.stdout.readline()
        if line:
            got.append(line)
        else:
            time.sleep(0.1)
    f.terminate()
    f.wait(5)
    mine = [l for l in got if tag in l]
    check("ctl logs -f prints a syslog line as it comes", len(mine) == 1, got)
    check("ctl drops terminal control characters from what machines sent", mine and "\x1b" not in mine[0] and "\x07" not in mine[0], mine)


def dashboard():
    """Runs netbootd dashboard in a pseudo-terminal: it must draw netbootd's status and
    manifests, switch tabs on keys, and quit on q."""
    print("# netbootd dashboard")
    master, slave = pty.openpty()
    e = {k: v for k, v in os.environ.items() if not k.startswith("NETBOOTD_")}
    e.update({"NETBOOTD_API_URL": f"http://{SERVER}:{API_PORT}", "NETBOOTD_AUTHORIZATION": AUTH["Authorization"],
              "TERM": "xterm-256color", "COLUMNS": "160", "LINES": "40"})
    p = subprocess.Popen([NETBOOTD, "dashboard"], stdin=slave, stdout=slave, stderr=slave, env=e, cwd=WORK, close_fds=True)
    os.close(slave)
    import fcntl
    import termios
    fcntl.ioctl(master, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 160, 0, 0))
    out = b""

    def read_until(text, secs):
        nonlocal out
        deadline = time.time() + secs
        while time.time() < deadline and text not in out:
            r, _, _ = select.select([master], [], [], 0.2)
            if r:
                try:
                    out += os.read(master, 65536)
                except OSError:
                    break
        return text in out

    drawn = read_until(b"client1", 10) and b"manifests" in out
    check("dashboard draws the status and the manifests", drawn, out[-400:])
    os.write(master, b"2")
    check("dashboard: 2 shows discovered clients", read_until(b"No DHCP clients", 5) or read_until(b"VENDOR CLASS", 1), out[-300:])
    os.write(master, b"4")
    check("dashboard: 4 shows the configuration, token left out", read_until(b"Read only", 5) and b"e2e-secret" not in out, out[-300:])
    os.write(master, b"q")
    try:
        rc = p.wait(5)
    except subprocess.TimeoutExpired:
        p.kill()
        rc = None
    os.close(master)
    check("dashboard quits on q", rc == 0, rc)


def metrics():
    print("# Metrics")
    st, hdr, body = req("GET", API_PORT, "/metrics", headers=AUTH)
    text = body.decode(errors="replace") if st == 200 else ""
    values = {}
    for line in text.splitlines():
        if line and not line.startswith("#"):
            name, _, value = line.rpartition(" ")
            values[name] = float(value)
    check("GET /metrics in the Prometheus text format", st == 200 and "text/plain" in hdr.get("Content-Type", ""), (st, hdr))
    want = {
        'netbootd_dhcp_replies_total{type="OFFER"}': 1,
        'netbootd_dhcp_ignored_total{reason="unknown_mac"}': 1,
        'netbootd_transfers_total{kind="content",protocol="http",result="ok"}': 1,
        'netbootd_transfers_total{kind="content",protocol="tftp",result="ok"}': 1,
        'netbootd_transfer_bytes_total{kind="localDir",protocol="tftp"}': 3000,
        'netbootd_http_responses_total{code="404"}': 1,
        'netbootd_syslog_messages_total{attributed="true"}': 2,
        'netbootd_syslog_messages_total{attributed="false"}': 1,
        "netbootd_manifests": 3, "netbootd_profiles": 2, "netbootd_reports_total": 1,
    }
    low = {k: values.get(k) for k, v in want.items() if values.get(k, -1) < v}
    check("metrics count what the checks above did", not low, low)
    st, _, _ = req("GET", API_PORT, "/metrics")
    check("metrics need authorization", st == 403, st)


def relay():
    """Relayed requests with netbootd run without -a and -i: answered as, and from, the address
    the relay sent to if it is netbootd's; as the interface's first one otherwise."""
    print("# DHCP relay, without -a and -i")
    r = dhcp_relayed(6767, True)
    check("relayed offer without -a: answered as the address the relay sent to",
          r is not None and r[2].get(54) == socket.inet_aton(RELAY_TARGET) and r[2].get(66, b"").rstrip(b"\0") == RELAY_TARGET.encode(),
          r and (r[2].get(54), r[2].get(66)))
    check("relayed offer without -a: sent from the address the relay sent to", r is not None and r[3] == RELAY_TARGET, r and r[3])
    r = dhcp_relayed(6767, True, "10.98.0.1")
    check("relayed to a service address on another interface: answered as and from it",
          r is not None and r[2].get(54) == socket.inet_aton("10.98.0.1") and r[2].get(66, b"").rstrip(b"\0") == b"10.98.0.1"
          and r[3] == "10.98.0.1", r and (r[2].get(54), r[2].get(66), r[3]))
    r = dhcp_relayed(6767, True, "10.99.0.255")
    check("relayed to the subnet broadcast: answered as the interface's first address, not the broadcast one",
          r is not None and r[2].get(54) == socket.inet_aton(SERVER) and r[2].get(66, b"").rstrip(b"\0") == SERVER.encode(),
          r and (r[2].get(54), r[2].get(66)))

    # Without -a the API listens on every address: ctl finds it, and its token, from
    # netbootd.yml alone.
    rc, out = ctl_run("--config", os.path.join(WORK, "netbootd.yml"), "status", env={})
    check("ctl with only netbootd.yml: the API on 127.0.0.1 and api.authorization", rc == 0 and "version:" in out, (rc, out[:300]))


def persistence():
    st, _, body = req("GET", API_PORT, "/api/manifests", headers={**AUTH, "Accept": "application/json"})
    ids = sorted(json.loads(body)) if st == 200 else None
    check("sqlite store kept manifests across a restart", ids == ["client1", "probe", "temp"], ids)
    st, _, body = req("GET", API_PORT, "/api/profiles", headers={**AUTH, "Accept": "application/json"})
    ids = sorted(json.loads(body)) if st == 200 else None
    check("sqlite store kept profiles across a restart", ids == ["live", "shared"], ids)
    st, _, body = req("GET", HTTP_PORT, "/shared.txt", src=PROBE)
    check("restored profile serves its mount", st == 200 and body.startswith(b"shared probe"), (st, body))
    st, m = get_manifest("temp")
    check("restored manifest still names its profile", st == 200 and m.get("Profile") == "live", m)
    st, _, body = req("GET", HTTP_PORT, "/hello.txt", src=PROBE)
    check("restored manifest serves content", st == 200 and body.startswith(b"hello probe"), (st, body))


def set_stage(stage):
    """Switches client1's boot script (vars.stage) through the API."""
    st, m = get_manifest("client1")
    m["Vars"]["stage"] = stage
    st2, _, body = req("PUT", API_PORT, "/api/manifests/client1", headers={**AUTH, "Content-Type": "application/json"},
                       body=json.dumps(m))
    check(f"switch client1 to stage {stage} (PUT)", st == 200 and st2 == 201, (st, st2, body))


def mark(name):
    with open(os.path.join(WORK, f"mark.{name}"), "w") as f:
        f.write(str(len(log_text())))
    with open(os.path.join(WORK, f"after.{name}"), "w") as f:
        f.write(str(get_events("client1", "after=now")[1]))
    if name == "chain":
        set_stage("chain")
    elif name == "boot":
        set_stage("kernel")
    if name == "suspended":
        st, _, _ = req("POST", API_PORT, f"/api/self/suspend-boot?spoof={CLIENT_IP}", headers=AUTH)
        check("suspend client1 (spoofed, authorized)", st == 200, st)


def after(name):
    with open(os.path.join(WORK, f"after.{name}")) as f:
        return int(f.read())


def wait(name, query, secs):
    """Long-polls client1's events from mark <name>; run.sh starts this before booting."""
    # The API caps one wait at 10 minutes; poll again until secs are used up.
    deadline, evs = time.time() + int(secs), []
    while not evs and time.time() < deadline:
        left = max(1, int(deadline - time.time()))
        evs, _ = get_events("client1", f"after={after(name)}&{query}&wait={left}", timeout=min(left, 600) + 15)
    with open(os.path.join(WORK, f"wait.{name}"), "w") as f:
        json.dump(evs, f)


def serial(name):
    with open(os.path.join(WORK, f"{name}.serial"), errors="replace") as f:
        return f.read()


def chain():
    log = log_since("chain")
    size = os.path.getsize(os.path.join(REPO, "static", "undionly.kpxe"))
    sent = [l for l in log.splitlines() if re.search(r"transfer finished .*client=10\.99\.0\.101.*path=undionly\.kpxe", l)]
    check("TFTP: bundled undionly.kpxe sent to the client, complete",
          any("error=" not in l and re.search(rf"\bsent={size}\b", l) for l in sent), sent)
    m = re.search(r"path=/beacon/chained\?chip=(\S*)", log)
    check("bundled undionly.kpxe ran: fetched the script again and reported back",
          m is not None and m.group(1) not in ("", "virtio-net"), m.group(0) if m else None)
    evs, _ = get_events("client1", f"after={after('chain')}")
    steps = [(e["type"], e["message"].split(" ")[0] if e["type"] == "dhcp" else e["message"]) for e in evs]
    want = [("dhcp", "OFFER"), ("dhcp", "ACK"), ("tftp", "boot.ipxe"), ("tftp", "undionly.kpxe"),
            ("dhcp", "OFFER"), ("dhcp", "ACK"), ("tftp", "boot.ipxe"), ("http", "/beacon/chained")]
    it = iter(steps)
    check("events: the chain boot, in order", all(w in it for w in want), steps)


def boot():
    log, con = log_since("boot"), serial("boot")
    check("HTTP: boot script rendered for the client (beacon)",
          "/beacon/script?id=client1&ip=10.99.0.101&host=E2E-CLIENT&var=hello-from-vars" in log)
    check("HTTP: localDir file fetched by iPXE", re.search(r"client=10\.99\.0\.101.*path=/files/payload\.txt", log) is not None)
    check("HTTP: kernel and initramfs requested through the proxy mount",
          "path=/alpine/vmlinuz-virt" in log and "path=/alpine/initramfs-virt" in log)
    check("kernel booted with the manifest's command line", "E2E_MARKER=netbootd" in con)
    check("Alpine took its DHCP lease from netbootd", f"udhcpc: lease of {CLIENT_IP} obtained from {SERVER}" in con,
          con.strip().splitlines()[-1:] if con.strip() else "empty serial log")

    try:
        with open(os.path.join(WORK, "wait.boot")) as f:
            waited = json.load(f)
    except (FileNotFoundError, json.JSONDecodeError):
        waited = None
    check("wait: long poll started before power-on returned the initramfs request",
          isinstance(waited, list) and [e.get("message") for e in waited] == ["/alpine/initramfs-virt"],
          waited if waited is not None else "no result: the long poll failed or was stopped after the boot")
    evs, _ = get_events("client1", f"after={after('boot')}")
    steps = [(e["type"], e["message"].split(" ")[0] if e["type"] == "dhcp" else e["message"]) for e in evs]
    want = [("dhcp", "OFFER"), ("dhcp", "ACK"), ("tftp", "boot.ipxe"), ("http", "/beacon/script"),
            ("http", "/files/payload.txt"), ("http", "/alpine/vmlinuz-virt"), ("http", "/alpine/initramfs-virt"),
            ("dhcp", "OFFER"), ("dhcp", "ACK")]
    it = iter(steps)
    check("events: the whole boot, in order", all(w in it for w in want), steps)
    acks = [e for e in evs if e["type"] == "dhcp" and e["message"].startswith("ACK")]
    check("events: DHCP ACKs name the boot file iPXE got", [e.get("fields", {}).get("bootFile") for e in acks][:1] == ["boot.ipxe"],
          [e["message"] for e in acks])


def suspended():
    log = log_since("suspended")
    evs, _ = get_events("client1", f"after={after('suspended')}")
    check("events: suspend recorded as spoofed by the test", any(e["type"] == "suspend" and e.get("fields", {}).get("spoofedBy") == SERVER for e in evs), evs[:2])
    dhcp = [e for e in evs if e["type"] == "dhcp"]
    check("events: suspended client got DHCP replies without a boot file", dhcp and all("bootFile" not in e.get("fields", {}) for e in dhcp),
          [e["message"] for e in dhcp])
    check("events: no transfers while suspended", not [e for e in evs if e["type"] in ("tftp", "http")])
    st, _, _ = req("POST", API_PORT, f"/api/self/unsuspend-boot?spoof={CLIENT_IP}", headers=AUTH)
    # The client only sends a REQUEST after it accepted netbootd's OFFER.
    check("suspended client still gets a DHCP offer", "Message Type: REQUEST" in log)
    check("suspended client fetched nothing", re.search(r"client=10\.99\.0\.101 .*path=", log) is None)
    check("unsuspend client1", st == 200, st)


def uefi():
    log, con = log_since("uefi"), serial("uefi")
    size = os.path.getsize(os.path.join(REPO, "static", "ipxe.efi"))
    evs, _ = get_events("client1", f"after={after('uefi')}")
    first = next((e for e in evs if e["type"] == "dhcp"), None)
    check("UEFI HTTP boot: the firmware got the URL of ipxe.efi",
          first is not None and first.get("fields", {}).get("bootFile") == f"http://{SERVER}:{HTTP_PORT}/ipxe.efi",
          first)
    check("UEFI HTTP boot: the firmware sent the HTTPClient vendor class",
          "HTTPClient:Arch:00016" in log, re.findall(r"Class Identifier: \S+", log)[:3])
    sent = [l for l in log.splitlines() if re.search(r"transfer finished .*client=10\.99\.0\.101 .*path=/ipxe\.efi ", l)]
    check("HTTP: ipxe.efi sent to the firmware, complete", any(re.search(rf"\bsent={size}\b", l) for l in sent), sent)
    steps = [(e["type"], e["message"].split(" ")[0] if e["type"] == "dhcp" else e["message"]) for e in evs]
    want = [("dhcp", "OFFER"), ("dhcp", "ACK"), ("http", "/ipxe.efi"), ("dhcp", "OFFER"), ("dhcp", "ACK"),
            ("tftp", "boot.ipxe"), ("http", "/beacon/script"), ("http", "/alpine/vmlinuz-virt"), ("http", "/alpine/initramfs-virt")]
    it = iter(steps)
    check("events: the UEFI HTTP boot, in order", all(w in it for w in want), steps)
    check("UEFI: Alpine took its DHCP lease from netbootd", f"udhcpc: lease of {CLIENT_IP} obtained from {SERVER}" in con,
          con.strip().splitlines()[-1:] if con.strip() else "empty serial log")


def pxe():
    log, con = log_since("pxe"), serial("pxe")
    evs, _ = get_events("client1", f"after={after('pxe')}")
    dhcp = [e for e in evs if e["type"] == "dhcp"]
    first = dhcp[0] if dhcp else None
    check("UEFI PXE: the firmware got ipxe.efi as its boot file",
          first is not None and first.get("fields", {}).get("bootFile") == "ipxe.efi", first)
    size = os.path.getsize(os.path.join(REPO, "static", "ipxe.efi"))
    sent = [l for l in log.splitlines() if re.search(r"transfer finished .*client=10\.99\.0\.101.*path=ipxe\.efi", l)]
    check("TFTP: ipxe.efi sent to the firmware, complete", any("error=" not in l and re.search(rf"\bsent={size}\b", l) for l in sent), sent)
    steps = [(e["type"], e["message"].split(" ")[0] if e["type"] == "dhcp" else e["message"]) for e in evs]
    want = [("dhcp", "OFFER"), ("dhcp", "ACK"), ("tftp", "ipxe.efi"), ("dhcp", "OFFER"), ("dhcp", "ACK"),
            ("tftp", "boot.ipxe"), ("http", "/alpine/vmlinuz-virt"), ("http", "/alpine/initramfs-virt")]
    it = iter(steps)
    check("events: the UEFI PXE boot, in order", all(w in it for w in want), steps)
    # How long the firmware took from netbootd's offer to its request: a PXE
    # ROM that holds the offer while it waits for ProxyDHCP shows here.
    times = [(e["message"].split(" ")[0], e["time"]) for e in dhcp[:2]]
    print("  firmware DHCP:", times)
    check("UEFI PXE: Alpine took its DHCP lease from netbootd", f"udhcpc: lease of {CLIENT_IP} obtained from {SERVER}" in con,
          con.strip().splitlines()[-1:] if con.strip() else "empty serial log")


if __name__ == "__main__":
    phase = sys.argv[1]
    if phase == "mark":
        mark(sys.argv[2])
    elif phase == "wait":
        wait(sys.argv[2], sys.argv[3], sys.argv[4])
    else:
        {"services": lambda: (services(), profiles(), discovered(), ctl(), dashboard(), metrics()), "persistence": persistence, "relay": relay, "chain": chain, "boot": boot, "suspended": suspended, "uefi": uefi, "pxe": pxe}[phase]()
    if failures:
        print(f"{len(failures)} check(s) failed in phase {phase}")
        sys.exit(1)
