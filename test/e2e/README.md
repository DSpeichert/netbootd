# End-to-end test

```sh
test/e2e/run.sh            # full run, about a minute with KVM
test/e2e/run.sh --no-boot  # services only, no QEMU needed
test/e2e/run.sh --keep     # keep the work directory (logs, serial console) afterwards
```

Run it as a normal user with sudo rights: it builds netbootd and downloads the Alpine netboot kernel and initramfs
(once, into `~/.cache/netbootd-e2e`), then re-executes itself as root.

Everything runs in a throwaway network namespace, `netbootd-e2e`, with its own bridge `br0` (10.99.0.1/24 and
10.99.0.50) and tap `tap0`. Nothing in it can reach the host's networks, so netbootd's DHCP server never answers on a
real LAN. The namespace and everything in it are removed when the script exits.

The script:

1. starts netbootd with the sqlite store, importing `manifests/`, plus a local HTTP server standing in for a proxy
   upstream;
2. runs `checks.py services`: HTTP, TFTP, API, DHCP (raw DISCOVERs for BIOS, UEFI, ARM64, iPXE and UEFI HTTP boot
   clients, with the BOOTP header) and
   syslog, from the `probe` manifest's address;
3. restarts netbootd without `-m` and checks that the manifests survived;
4. PXE-boots a QEMU client (SeaBIOS with QEMU's iPXE ROM) as `client1`, twice, switching its boot script through the
   API in between (`vars.stage`):
   * `chain`: the script chains into netbootd's bundled `undionly.kpxe`, which DHCPs again, fetches the script again
     and reports back with a beacon request;
   * `kernel`: the script boots Alpine through the proxy mount. The run passes when Alpine's own DHCP client takes
     its lease from netbootd. (The kernel is not booted through `undionly.kpxe`: under QEMU's iPXE ROM that hangs now
     and then before the kernel starts, which has nothing to do with netbootd.)
5. suspends `client1` and boots it again; it must get a lease but no boot file;
6. boots `client1` with OVMF (UEFI) twice, with OVMF's own network stack instead of QEMU's iPXE ROM:
   * UEFI HTTP boot (OVMF's PXE turned off): the firmware gets the URL of the bundled `ipxe.efi`, which boots Alpine;
   * UEFI PXE, a PXE ROM that is not iPXE: the firmware gets `ipxe.efi` by TFTP, which boots Alpine.

Requirements: Linux, sudo, Go (unless `NETBOOTD_BIN` is set), iproute2, python3, curl; for the boot also `qemu-system-x86_64` with its iPXE option ROMs
(Debian/Ubuntu: `qemu-system-x86 ipxe-qemu`), ideally with `/dev/kvm`, and for step 6 OVMF (`ovmf`,
`/usr/share/OVMF/OVMF_CODE_4M.fd`); without it step 6 is skipped, except with `CI` set, where that fails. Without KVM it falls back to TCG, which is
slow; raise `E2E_BOOT_TIMEOUT` (seconds, default 180) and `E2E_CHAIN_TIMEOUT` (the `undionly.kpxe` boot, default 60).

Other environment variables: `NETBOOTD_BIN` (use this binary, don't build), `E2E_WORKDIR` (use this new directory
instead of a temporary one; CI uploads it when the run fails), `E2E_CACHE`, `E2E_NETNS`, `E2E_ALPINE_URL`.
