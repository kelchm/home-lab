# Realtek receive stalls and the HP PCIe power setting

[December 30 incident](realtek-pause.md) · [Offline evidence checks](../../tools/realtek-pause/README.md) · [Firmware and BIOS baseline work](https://github.com/kelchm/home-lab/issues/356)

The onboard link used Linux `r8169` on Talos 1.14.8, kernel 6.18.67. All three HP EliteDesk 705 G4 Minis identified the controller as RTL8168ep/8111ep, PCI `10ec:8168` revision `0e`, XID `502`. The observed `TxConfig` selected Linux MAC version 51 (EP3) and Realtek method 28. The RTL8125B on the separate storage network is a different controller.

The NIC decides when to generate PAUSE. The driver initializes thresholds, supplies receive buffers and handles interrupts. A late refill could start a problem. A repeated near-maximum hold with no timely release still needs an explanation in the controller, its interaction with the switch, or both. No trace from the failed state records the interrupt status and control frames together.

## What the software replay established

A userspace replay exercised the interrupt, poll and buffer-return paths from [6.18.67](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L4593-L4751) and [6.18.70](https://github.com/gregkh/linux/blob/v6.18.70/drivers/net/ethernet/realtek/r8169_main.c#L4593-L4756) with simulated registers. The order of operations mattered.

1. The driver read the interrupt status with a receive completion pending.
2. The simulated device ran out of descriptors immediately after that read. It set `0x10`, named `RxOverflow` by Linux and `RxDescUnavail` by Realtek.
3. The driver acknowledged the status it had seen and returned all 256 buffers. The older kernel left `0x10` pending. A later handled transmit completion cleared it. The newer kernel cleared the flag at the end of polling.

The [upstream fix](https://github.com/torvalds/linux/commit/9d71a9bfd9cb92614d171af1b95b83db6a5d1d25) describes a stall on an RTL8125B. Its code also reaches the onboard controller. Both software versions drained the [72 observed groups](../../tools/realtek-pause/data/bursts.csv) supplied as input. Neither generated the repeated 33.59 ms delay. The model could test software ordering but could not reproduce how EP3 silicon reacts to a pending bit.

About 11.6 packets per inferred opening reached Linux before isolation and 10.4 after reconnection. That volume could not exhaust a fresh 256-entry ring on every cycle. Persistent partial starvation or a brief stall at onset remains possible. A [link change](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L4753-L4766) with runtime power management held on does not repeat the full [controller initialization](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L5283-L5324). Cycling the switch port was therefore a weak test of controller recovery.

A separate 5.58-second transmit watchdog event on node 1 on December 23 UTC ended with driver recovery. It is a reason to watch the whole fleet. Its signature differed from the prolonged receive problem.

## Three open implementation questions

### 1. Could a PCIe wake delay have started the stall?

The [Linux rationale for permitting L0s](https://github.com/torvalds/linux/commit/18a9eae240cb24d4771fed746c70662c0926a9e8) describes devices advertising a 512 ns acceptable exit latency. The PCI core could reject a slower link. On each of the three controllers, all five functions advertised **no limit** on acceptable L0s exit latency and an exit class **above 4 µs**. These are [capability encodings](https://github.com/gregkh/linux/blob/v6.18.67/drivers/pci/pcie/aspm.c#L477-L494). They give no measured transition duration or evidence of L0s entry during the fault.

[Linux EP3 initialization](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L3456-L3476) clears bit 15 of PCIe PHY register `0x19`. The Realtek driver changed its write from [`0x7c00` in 8.048.03](https://github.com/mtorromeo/r8168/blob/8.048.03/src/r8168_n.c#L9804-L9812) to [`0xfc00` in 8.049.02](https://github.com/mtorromeo/r8168/blob/8.049.02/src/r8168_n.c#L9255-L9268). [DPDK](https://github.com/DPDK/dpdk/blob/v26.11/drivers/net/r8169/base/rtl8168ep.c#L41-L51) and the [FreeBSD vendor driver](https://github.com/alexdupre/rtl_bsd_drv/blob/701a20319239f6e061742a0c1782383aab74ef5b/if_re.c#L34939-L34953) also set that bit.

The direction matters. On [RTL8168G, Realtek associated clearing it with correcting a slow L0s exit](https://github.com/torvalds/linux/commit/5fbea33740aeb948422d7b7e8aafbeac362264b2). The effect on EP3 is undocumented. Copying the newer write is unjustified. The separate copper PHY tables agreed on 21 ordered channel-estimation pairs across [Linux](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_phy_config.c#L833-L881), [Realtek](https://github.com/mtorromeo/r8168/blob/8.057.00/src/r8168_n.c#L25451-L25522) and [DPDK](https://github.com/DPDK/dpdk/blob/v26.11/drivers/net/r8169/base/rtl8168ep.c#L92-L157).

### 2. Which receive FIFO threshold bits does EP3 use?

[Realtek identified ERI offsets `0xcc` and `0xd0`](https://lists.openwall.net/linux-kernel/2026/08/03/222) as receive FIFO near-full and near-empty thresholds. Linux programs [`0x2f` and `0x5f`](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L3429-L3436) with [one-byte enables](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L2995-L3011). The vendor driver widened the updates from [one byte](https://github.com/mtorromeo/r8168/blob/8.053.00/src/r8168_n.c#L29758-L29768) to [two](https://github.com/mtorromeo/r8168/blob/8.054.00/src/r8168_n.c#L29907-L29918), keeping both values. Of 152 literal-address ERI write expressions in each version, eight changed. All eight concerned these thresholds.

This matters only if the upper byte is implemented and nonzero. A [related FP controller dump](https://lists.openwall.net/netdev/2020/02/19/142) showed zero upper bytes. [DPDK still updates one byte](https://github.com/DPDK/dpdk/blob/v26.11/drivers/net/r8169/base/rtl8168ep.c#L161-L177) with a different FIFO configuration. Deriving the threshold units from an apparent resemblance to Ethernet frame lengths is speculative.

### 3. What happens when Linux acknowledges FIFO overflow?

FIFO overflow (`0x40`) is distinct from descriptor shortage (`0x10`). Given a mixed receive and FIFO status of `0x41`, the [Linux handler](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L4679-L4703) acknowledges `0x41` and the [vendor handler](https://github.com/mtorromeo/r8168/blob/8.057.00/src/r8168_n.c#L4742-L4762) acknowledges `0x01`. These writes acknowledge interrupts. They do not put a PAUSE frame on the cable. The bit might never have appeared, or the chip might ignore that part of the write.

## What to verify at maintenance

As of December 31 EST, PCIe Link Control showed L0s enabled at the LAN bridge and all five controller functions on every node. ASPM was already off for the storage NIC. NVMe had L1 enabled. The inspection followed node 3's reboot. All three hosts had [left ASPM to the BIOS](https://github.com/gregkh/linux/blob/v6.18.67/drivers/acpi/pci_root.c#L598-L613). The [kernel parameter](https://docs.kernel.org/admin-guide/kernel-parameters.html) `pcie_aspm=off` preserves firmware configuration. Ethernet EEE and NVMe APST are separate mechanisms.

[HP's guide, printed page 57](https://h10032.www1.hp.com/ctg/Manual/c06112892.pdf#page=65) describes **F10 → Advanced → Power Management Options → PCI Express Power Management**. Treat it as a platform-wide control. [The maintenance issue](https://github.com/kelchm/home-lab/issues/356) tracks its availability on the installed firmware, testing one node separately from a flash, and verifying all settings after the update. No BIOS change is credited here.

Check [Link Control bits 1 and 0](https://github.com/gregkh/linux/blob/v6.18.67/include/uapi/linux/pci_regs.h) at both ends. Before maintenance the LAN bridge read `0x0c41` and all five controller functions read `0x0041`. Check that `Link Control & 0x03` reads zero on each after disabling ASPM. Other bits can change independently. Recheck the storage NIC and NVMe, including negotiated generation and width. Keep PAUSE disabled. A successful readback establishes a configuration change. With the original feedback path already interrupted, an uneventful observation window cannot prove the initiating cause.

## What would distinguish the remaining causes

On an isolated equivalent system, capture both wire directions with a recorder verified to retain link-local MAC control frames. Correlate opcode, operand, timing, valid frame checks and queued demand with receive descriptors, interrupt status before acknowledgement, polling progress and PCIe transitions.

- A timely valid zero release with data queued, no replacement stop and continued blocking until expiry would implicate the switch or a separate constraint.
- Repeated large stops with available descriptors and no timely release would favor controller buffer accounting or release logic.
- A loss of driver progress before the first stop would make descriptor starvation, an interrupt discrepancy or a measured PCIe transition a stronger lead. Vary one factor per trial.

On production hosts, use existing telemetry first. Reading [ordinary network statistics](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L4926-L4958) can also initiate a [hardware tally transfer](https://github.com/gregkh/linux/blob/v6.18.67/drivers/net/ethernet/realtek/r8169_main.c#L1832-L1859). Intensive polling adds device work. The application records already showed the rhythm hours before that sampling began.
