#!/usr/bin/env bash
# End-to-end test for netbootd.
#
# Runs netbootd inside a throwaway network namespace (its own bridge and tap, no
# route to the host's networks, so its DHCP server cannot reach a real LAN),
# probes every service with checks.py, then PXE-boots a QEMU client from it all
# the way to an Alpine Linux kernel that takes its DHCP lease from netbootd.
#
# Usage: test/e2e/run.sh [--no-boot] [--keep]
#   --no-boot  skip the QEMU boot (no qemu-system-x86_64 or KVM needed)
#   --keep     leave the work directory in place after the run
#
# Needs: Linux, root (re-executes itself with sudo), Go (unless NETBOOTD_BIN is
# set), iproute2, python3, curl; for the
# boot also qemu-system-x86_64 with its iPXE option ROMs (Debian/Ubuntu:
# qemu-system-x86 ipxe-qemu) and ideally /dev/kvm; for the UEFI HTTP boot also
# OVMF (ovmf: /usr/share/OVMF/OVMF_CODE_4M.fd), also used for a boot through
# a PXE ROM that is not iPXE (OVMF's UEFI PXE), without which those boots are
# skipped (except with $CI set, where that fails). Downloads the Alpine netboot
# kernel and initramfs once into $E2E_CACHE.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)
NS=${E2E_NETNS:-netbootd-e2e}
CACHE=${E2E_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/netbootd-e2e}
ALPINE_URL=${E2E_ALPINE_URL:-https://dl-cdn.alpinelinux.org/alpine/v3.23/releases/x86_64/netboot}
BOOT_TIMEOUT=${E2E_BOOT_TIMEOUT:-180}
CHAIN_TIMEOUT=${E2E_CHAIN_TIMEOUT:-60}
BOOT=1
KEEP=0
for arg in "$@"; do
	case $arg in
	--no-boot) BOOT=0 ;;
	--keep) KEEP=1 ;;
	*) echo "unknown argument: $arg" >&2; exit 2 ;;
	esac
done

log() { printf '\n==> %s\n' "$*"; }

# Unprivileged part: build the binary and fetch the boot images, then re-run as root.
if [ "$(id -u)" -ne 0 ]; then
	if [ -z "${NETBOOTD_BIN:-}" ]; then
		log "building netbootd"
		mkdir -p "$CACHE"
		(cd "$REPO" && CGO_ENABLED=0 go build -o "$CACHE/netbootd" .)
		NETBOOTD_BIN=$CACHE/netbootd
	fi
	if [ "$BOOT" = 1 ]; then
		mkdir -p "$CACHE/alpine"
		for f in vmlinuz-virt initramfs-virt; do
			if [ ! -s "$CACHE/alpine/$f" ]; then
				log "downloading Alpine $f"
				curl -fsSL --retry 3 --retry-all-errors -o "$CACHE/alpine/$f.part" "$ALPINE_URL/$f"
				mv "$CACHE/alpine/$f.part" "$CACHE/alpine/$f"
			fi
		done
	fi
	exec sudo CI="${CI:-}" NETBOOTD_BIN="$NETBOOTD_BIN" E2E_CACHE="$CACHE" E2E_NETNS="$NS" \
		E2E_BOOT_TIMEOUT="$BOOT_TIMEOUT" E2E_CHAIN_TIMEOUT="$CHAIN_TIMEOUT" E2E_ALPINE_URL="$ALPINE_URL" E2E_WORKDIR="${E2E_WORKDIR:-}" bash "$HERE/run.sh" "$@"
fi

if [ -z "${NETBOOTD_BIN:-}" ]; then
	echo "as root, set NETBOOTD_BIN or run this script as a normal user so it can build netbootd" >&2
	exit 2
fi
if [ "$BOOT" = 1 ] && [ ! -s "$CACHE/alpine/initramfs-virt" ]; then
	echo "Alpine images missing from $CACHE/alpine; run as a normal user to download them" >&2
	exit 2
fi
if [ "$BOOT" = 1 ] && ! command -v qemu-system-x86_64 >/dev/null; then
	echo "qemu-system-x86_64 not found; install it or pass --no-boot" >&2
	exit 2
fi
if ip netns list | awk '{print $1}' | grep -qxF -- "$NS"; then
	echo "network namespace $NS already exists (a previous run still going?); remove it with: ip netns del $NS" >&2
	exit 2
fi

if [ -n "${E2E_WORKDIR:-}" ]; then
	# A fixed place, e.g. for CI to upload after a failure. Must not exist yet.
	mkdir "$E2E_WORKDIR"
	WORK=$(cd "$E2E_WORKDIR" && pwd)
else
	WORK=$(mktemp -d /tmp/netbootd-e2e.XXXXXX)
fi
chmod 755 "$WORK"
NB_PID=
UP_PID=
# Prints what is needed to tell why a run failed.
diagnostics() {
	DIAG_DONE=1
	echo
	echo "==> last lines of $WORK/netbootd.log:"
	grep -v "found mount" "$WORK/netbootd.log" 2>/dev/null | tail -n 40 | cut -c1-300
	for f in "$WORK"/*.qemu.log "$WORK"/*.serial "$WORK/upstream.log"; do
		[ -s "$f" ] || continue
		echo "==> last lines of $f:"
		tail -n 15 "$f" | cut -c1-300
	done
}

cleanup() {
	local rc=$?
	set +e
	# Any non-zero exit, including one from set -e, counts as a failure.
	if [ "$rc" -ne 0 ]; then
		FAILED=1
		[ -n "${DIAG_DONE:-}" ] || diagnostics
	fi
	[ -n "$NB_PID" ] && kill "$NB_PID" 2>/dev/null && wait "$NB_PID" 2>/dev/null
	[ -n "$UP_PID" ] && kill "$UP_PID" 2>/dev/null && wait "$UP_PID" 2>/dev/null
	ip netns pids "$NS" 2>/dev/null | xargs -r kill 2>/dev/null
	ip netns del "$NS" 2>/dev/null
	if [ "$KEEP" = 1 ] || [ "${FAILED:-0}" = 1 ]; then
		echo "work directory kept: $WORK"
	else
		rm -rf "$WORK"
	fi
}
trap cleanup EXIT

nsx() { ip netns exec "$NS" "$@"; }

log "creating network namespace $NS"
ip netns add "$NS"
ip -n "$NS" link set lo up
ip -n "$NS" link add br0 type bridge
ip -n "$NS" addr add 10.99.0.1/24 dev br0
# Second address on the bridge: source address of the "probe" manifest's requests.
ip -n "$NS" addr add 10.99.0.50/24 dev br0
# Third: the address checks.py's DHCP relay sends to; netbootd, run with
# -a 10.99.0.1, must still answer relayed clients as 10.99.0.1, and without
# -a as 10.99.0.2.
ip -n "$NS" addr add 10.99.0.2/24 dev br0
# A service address on another interface, as routers have on a loopback or
# dummy one: a relay sending there gets it too (without -a and -i).
ip -n "$NS" link add svc0 type dummy
ip -n "$NS" addr add 10.98.0.1/32 dev svc0
ip -n "$NS" link set svc0 up
ip -n "$NS" tuntap add dev tap0 mode tap
ip -n "$NS" link set tap0 master br0
ip -n "$NS" link set tap0 up
ip -n "$NS" link set br0 up

log "preparing $WORK"
mkdir -p "$WORK/files/sub" "$WORK/upstream"
echo "E2E payload from localDir" >"$WORK/files/payload.txt"
echo "nested file" >"$WORK/files/sub/nested.txt"
echo "SECRET outside the mount" >"$WORK/secret.txt"
head -c 3000 /dev/urandom >"$WORK/files/big.bin"
echo "E2E upstream file" >"$WORK/upstream/hello.txt"
if [ "$BOOT" = 1 ]; then
	ln -s "$CACHE/alpine" "$WORK/upstream/alpine"
fi
cp -r "$HERE/manifests" "$WORK/manifests"
cp "$HERE/netbootd.yml" "$WORK/netbootd.yml"

# Local stand-in for an HTTP upstream, so proxy mounts are tested without internet access.
ip netns exec "$NS" python3 -I -m http.server --bind 10.99.0.1 9000 --directory "$WORK/upstream" >"$WORK/upstream.log" 2>&1 &
UP_PID=$!
wait_listening() { # wait_listening <port> <pid> <name>
	for _ in $(seq 1 50); do
		if nsx python3 -I -c "import socket; socket.create_connection(('10.99.0.1', $1), 0.2)" 2>/dev/null; then
			return 0
		fi
		if ! kill -0 "$2" 2>/dev/null; then
			echo "$3 exited during startup" >&2
			FAILED=1
			exit 1
		fi
		sleep 0.2
	done
	echo "$3 did not start listening on port $1" >&2
	FAILED=1
	exit 1
}
wait_listening 9000 "$UP_PID" "upstream HTTP server"

# Background jobs run "ip netns exec" directly (never through a shell function),
# so that $! is the PID of the program itself: ip execs it in the namespace.
# NB_ADDR and NB_IF are the -a and -i options (none if empty).
NB_ADDR=(-a 10.99.0.1)
NB_IF=(-i br0)
start_netbootd() {
	ip netns exec "$NS" "$NETBOOTD_BIN" --config "$WORK/netbootd.yml" --trace --no-color --disable-journal-logger \
		server "${NB_IF[@]}" "${NB_ADDR[@]}" --root "$WORK" --store-backend sqlite --sqlite-path "$WORK/manifests.sqlite3" \
		"$@" >>"$WORK/netbootd.log" 2>&1 &
	NB_PID=$!
	# netbootd binds the API port last, after DHCP, TFTP, HTTP and syslog.
	wait_listening 8081 "$NB_PID" netbootd
}

stop_netbootd() {
	if ! kill "$NB_PID" 2>/dev/null; then
		echo "netbootd died during the checks" >&2
		FAILED=1
		exit 1
	fi
	wait "$NB_PID" 2>/dev/null || true
	NB_PID=
	if ip netns pids "$NS" | xargs -r ps -o comm= -p | grep -qx "$(basename "$NETBOOTD_BIN" | cut -c1-15)"; then
		echo "netbootd is still running after stop" >&2
		FAILED=1
		exit 1
	fi
}

checks() {
	if ! nsx env E2E_WORK="$WORK" E2E_REPO="$REPO" NETBOOTD_BIN="$NETBOOTD_BIN" python3 -I "$HERE/checks.py" "$@"; then
		FAILED=1
	fi
}

log "starting netbootd (importing $WORK/manifests)"
start_netbootd -m "$WORK/manifests"
checks services

log "restarting netbootd without -m (store must keep the manifests)"
stop_netbootd
start_netbootd
checks persistence

# Without -i too: the checks' relayed requests to the svc0 address are
# delivered locally, not through br0, which a socket bound to br0 would miss.
log "restarting netbootd without -a and -i (relayed clients get the address the relay sent to)"
stop_netbootd
NB_ADDR=() NB_IF=()
start_netbootd
checks relay
stop_netbootd
NB_ADDR=(-a 10.99.0.1) NB_IF=(-i br0)
start_netbootd

if [ "$BOOT" = 1 ]; then
	ACCEL=(-accel tcg)
	if [ -w /dev/kvm ]; then
		ACCEL=(-enable-kvm -cpu host)
	else
		echo "warning: /dev/kvm not usable, booting with TCG (slow)" >&2
	fi
	# boot <name> <seconds> <file> <regex in file that ends the boot early> [QEMU options]
	# The NIC boots with QEMU's iPXE option ROM unless the options set NIC.
	NIC=""
	boot() {
		local name=$1 secs=$2 file=$3 until=$4 qpid
		shift 4
		: >"$WORK/$name.serial"
		ip netns exec "$NS" qemu-system-x86_64 "${ACCEL[@]}" -m 512 -smp 1 -display none -monitor none \
			-serial "file:$WORK/$name.serial" -no-reboot -boot n "$@" \
			-netdev tap,id=n0,ifname=tap0,script=no,downscript=no \
			-device "virtio-net-pci,netdev=n0,mac=52:54:00:00:00:01$NIC" >"$WORK/$name.qemu.log" 2>&1 &
		qpid=$!
		for _ in $(seq 1 "$secs"); do
			if grep -aqE "$until" "$file"; then break; fi
			if ! kill -0 "$qpid" 2>/dev/null; then break; fi
			sleep 1
		done
		kill "$qpid" 2>/dev/null || true
		wait "$qpid" 2>/dev/null || true
	}

	log "booting client1: QEMU iPXE -> bundled undionly.kpxe -> boot.ipxe again (up to ${CHAIN_TIMEOUT}s)"
	checks mark chain
	boot chain "$CHAIN_TIMEOUT" "$WORK/netbootd.log" 'path=/beacon/chained'
	checks chain

	log "booting client1: QEMU iPXE -> boot.ipxe -> Alpine (up to ${BOOT_TIMEOUT}s)"
	checks mark boot
	# Long-poll the events API, as a provisioning script would, from before power-on.
	# Not through nsx: $! must be python itself, so that kill below reaches it.
	ip netns exec "$NS" env E2E_WORK="$WORK" E2E_REPO="$REPO" python3 -I "$HERE/checks.py" \
		wait boot "type=http&message=/alpine/initramfs-virt" "$BOOT_TIMEOUT" &
	WAITER=$!
	boot boot "$BOOT_TIMEOUT" "$WORK/boot.serial" 'udhcpc: lease of'
	# The poll should have returned during the boot; don't sit out its timeout
	# if the boot ended early (QEMU failed). checks.py reports a missing result.
	for _ in $(seq 1 15); do kill -0 "$WAITER" 2>/dev/null || break; sleep 1; done
	kill "$WAITER" 2>/dev/null || true
	wait "$WAITER" 2>/dev/null || true
	checks boot

	log "booting client1 with boot suspended (must not get a boot file)"
	checks mark suspended
	boot suspended 30 "$WORK/suspended.serial" 'udhcpc: lease of'
	checks suspended

	# UEFI HTTP boot: OVMF's own network stack (no iPXE option ROM), with its
	# PXE turned off so that it goes straight to HTTP boot over IPv4; it gets
	# the URL of the bundled ipxe.efi, which then boots Alpine as above.
	OVMF_CODE=/usr/share/OVMF/OVMF_CODE_4M.fd OVMF_VARS=/usr/share/OVMF/OVMF_VARS_4M.fd
	if [ -r "$OVMF_CODE" ] && [ -r "$OVMF_VARS" ]; then
		log "booting client1 with UEFI HTTP boot: OVMF -> http://.../ipxe.efi -> boot.ipxe -> Alpine (up to ${BOOT_TIMEOUT}s)"
		checks mark uefi
		cp "$OVMF_VARS" "$WORK/ovmf-vars.fd"
		NIC=",romfile="
		boot uefi "$BOOT_TIMEOUT" "$WORK/uefi.serial" 'udhcpc: lease of' -machine q35 \
			-drive "if=pflash,format=raw,readonly=on,file=$OVMF_CODE" -drive "if=pflash,format=raw,file=$WORK/ovmf-vars.fd" \
			-fw_cfg name=opt/org.tianocore/IPv4PXESupport,string=n -fw_cfg name=opt/org.tianocore/IPv6PXESupport,string=n
		checks uefi

		# A PXE ROM that is not iPXE: OVMF's own UEFI PXE client (PXE over IPv4
		# first; IPv6 PXE off), which gets ipxe.efi by TFTP.
		log "booting client1 with OVMF's UEFI PXE: -> tftp ipxe.efi -> boot.ipxe -> Alpine (up to ${BOOT_TIMEOUT}s)"
		checks mark pxe
		cp "$OVMF_VARS" "$WORK/ovmf-vars.fd"
		boot pxe "$BOOT_TIMEOUT" "$WORK/pxe.serial" 'udhcpc: lease of' -machine q35 \
			-drive "if=pflash,format=raw,readonly=on,file=$OVMF_CODE" -drive "if=pflash,format=raw,file=$WORK/ovmf-vars.fd" \
			-fw_cfg name=opt/org.tianocore/IPv6PXESupport,string=n
		NIC=""
		checks pxe
	elif [ -n "${CI:-}" ]; then
		echo "FAIL no OVMF ($OVMF_CODE): CI must run the UEFI HTTP and PXE boots" >&2
		FAILED=1
	else
		echo "warning: no OVMF ($OVMF_CODE), skipping the UEFI HTTP and PXE boots" >&2
	fi
fi

if [ "${FAILED:-0}" = 1 ]; then
	log "FAILED"
	diagnostics
	exit 1
fi
log "all end-to-end checks passed"
