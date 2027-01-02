# How one stalled Ethernet link disrupted etcd quorum

On December 30, 2026, `k8s-prod-3` stayed online at 1 Gb/s full duplex but received only about 1 Mbit/s. For just over five hours, the other two voters also struggled to reach each other. The cluster elected leaders in **842 distinct terms**.

**Keep Ethernet flow control off on the three main links.** The strongest explanation is repeated 802.3x PAUSE requests from node 3, followed by backpressure from the switch to the other senders. The observations explain how the fault persisted and spread. **What triggered the first request remains unknown.**

[Reproduce the calculations](../../tools/realtek-pause/README.md) · [Driver and PCIe findings](realtek-pause-driver.md) · [BIOS follow-up](https://github.com/kelchm/home-lab/issues/356)

## The most useful test was taking one node off the network

The three [EliteDesk 705 G4 Minis](../architecture.md#network-interface-assignments-per-705-g4-node) carry management and etcd traffic on the onboard `eno1` links. Nodes 1, 2 and 3 use Lab Switch ports 4, 5 and 6 respectively. The 2.5 GbE storage links are separate.

At 09:51:20 UTC, a request from node 3 to node 1 took 37 ms against a 3 ms median. A routed HTTPS request then finished in its usual 38 ms. Within the next half second, completions from different machines lined up with the rhythm that persisted for hours. The first slow etcd read spent nearly 318 ms waiting for agreement. Snapshot retries began over a minute later.

At 14:16 UTC, port 6 went down for about 66 seconds. Mean ping times from the same workstation tell the story. Each row is a short sample. The first includes the forwarding transition after carrier returned, and the last includes recovery.

| Port 6 state | Node 1 | Node 2 | Node 3 |
| --- | ---: | ---: | ---: |
| Before forwarding resumed | 4.1 ms | 4.2 ms | 0 of 25 replies |
| Reconnected with PAUSE enabled | 520 ms | 293 ms | 1,795 ms, 8 of 25 lost |
| Reconnected with PAUSE disabled | 13.6 ms | 13.4 ms | 12.9 ms, 40 of 40 replies |

During the 87 seconds of isolation and forwarding transition, node 2 still logged 2,476 full send-queue warnings for heartbeats to node 3. Neither surviving voter started an election. When forwarding resumed with PAUSE enabled, the delay returned. A blocked queue toward node 3 alone could not explain the disruption.

At 15:02 UTC, port 6 renegotiated without PAUSE. Node 3 saved a 208 MB etcd snapshot about 1.9 seconds after the sender logged its start. The host reboot came more than two hours later. The successful switch operation also changed the port profile and spanning-tree edge setting. The earlier unsuccessful link cycle makes renegotiation alone a weaker explanation, but this was an imperfect control.

## Why the timing points to PAUSE

A receiver can ask its link partner to stop transmitting data for up to 65,535 units of 512 bit times. At 1 Gb/s that is **33.55392 ms**. If a request arrives during a frame, [the transmitter can finish that frame before timing the hold](https://www.iol.unh.edu/sites/default/files/testsuites/ethernet/CL31_FC/flow_control_testsuite_v1.7.pdf#page=15).

Node 3 received traffic in bursts roughly **33.59 ms** apart. The extra 36–37 microseconds varied with the time needed to send each burst at gigabit speed. Each point below represents two minutes. The lines fit the three event streams separately. An extra microsecond of traffic added about a microsecond to the interval in all three.

![The time above a maximum hold rises with burst transmission time in DNS, Raft and remote monitoring observations.](realtek-pause-timing.svg)

Could a fixed timer predict the next opening just as well? The comparison below fits each model on the first 46 minutes with one free parameter per model. The last two columns give median absolute errors on later five-minute intervals.

| Observation on node 3 | Extra µs per µs of traffic | Later intervals | Fixed period | Accounting for received traffic |
| --- | ---: | ---: | ---: | ---: |
| UDP DNS requests | 1.002 | 47 | 7.662 ms | 0.738 ms |
| Raft messages | 0.929 | 37 | 8.010 ms | 0.735 ms |
| Remote monitoring completions | 0.976 | 47 | 7.647 ms | 0.844 ms |

A retrospective search found the rhythm in **153 of 154** eligible two-minute DNS windows on the impaired path and **0 of 44,239** comparison windows. The miss coincided with a clock correction. The rhythm appeared in multiple applications long before intensive counter sampling. Local completions and the monitoring schedule lacked it.

The switch reported **888,516 PAUSE frames received** on port 6, versus 294 and 115 on ports 4 and 5. Those are totals over about 42 days. They carry neither per-incident timestamps nor requested durations. The switch also recorded 2,584,761 new egress discards toward node 3 and zero toward the other two in the surrounding interval. Node 3's hardware receive-miss counter stayed at its pre-incident value of 149.

## How it reached the other voters

PAUSE acts on one link. As the queue toward node 3 backed up, the switch could [issue its own requests to the senders](https://www.ieee802.org/3/ar/public/0507/brunner_1_0507.pdf#page=6). That would delay unrelated traffic from those senders, including their messages to each other. Several independent observations support this explanation.

- **Queues.** A ten-second sample found backlog on 60 of 99 readings on node 1 and 38 of 98 on node 2, versus 0 of 100 on node 3. These samples cannot measure how long either sender was held over the whole outage.
- **Peer traffic.** Nodes 1 and 2 supplied the winning votes together in 839 of 842 elections. Among 471 pre-vote requests between them delayed at least 100 ms, only 40 sends fell within 2 ms of an inferred opening at node 3, compared with **349 arrivals**. Fast messages showed little change, with 55 sends and 52 arrivals aligned out of 409. The same separation appeared before either clock step.
- **Outside Raft.** Even allowing the two slowest successful ICMP observations per five-target round to be self and node 3, at least 249 slow replies involved other machines. This bound assumes complete rounds. The histograms do not identify individual destination pairs.
- **Switch accounting.** Across windows bracketing the fault, the switch counted about 355,000 extra non-multicast transmissions to node 1 and 308,000 to node 2 beyond what the hosts accounted for. After adjusting for shared traffic using a second switch, the estimated mean was **66–67 bytes** on each port. That fits mostly minimum-size frames such as PAUSE. A frame size cannot identify a command. The [comparison and its failed control](../../tools/realtek-pause/README.md#switch-accounting) explain the limits.

## What else the alarms told us

| Observation | Interpretation |
| --- | --- |
| About 41,000 TCP input errors across five hosts | At least 38,855 followed non-checksum paths. A late or repeated handshake can increment [Linux's input-error and SYN-challenge counters](https://github.com/gregkh/linux/blob/v6.18.67/net/ipv4/tcp_input.c#L6182-L6329). The pre-reboot reading covered only part of node 3's outage. No per-socket trace identified the cause of every error. |
| 133 failed HTTPS probes to the NAS, KVM and UniFi console | All spent essentially five seconds in DNS. The gateway answered 311 of 311 direct pings. An isolated [Blackbox Exporter 0.29.1](https://github.com/prometheus/blackbox_exporter/blob/v0.29.1/prober/utils.go#L62-L92) test reproduced the timeout with a prompt A answer and no AAAA response. With fallback enabled, an IPv4 preference still allowed the dual-stack lookup to consume the deadline. |
| 535 receive drops on node 1 after mitigation | All occurred in six windows with database standby traffic. Standbys had moved before the switch change. The closest same-host comparison showed zero drops over 81 transfers with PAUSE enabled and 81 disabled. The burst association is real. The effect of the setting is unresolved. |
| No obvious overload at onset | The same six scheduled checks had coincided 3,065 times before. The closest database archive starts were 65.7 seconds before and 23.6 seconds after onset. CPU idle time, temperature and rack power showed no sustained precursor. These samples cannot exclude a short burst, an interrupt delay or a PCIe transition. |

## Operating decision and recurrence

Port 6 recovered first. One database standby stayed disconnected despite healthy CloudNativePG cluster status. Restarting the standby restored streaming. The primary stayed online and reported zero bytes of lag afterward. Check actual replication progress after a network incident.

Ports 5 and 4 were changed individually later that day. From December 30 at 20:00 through December 31 at 23:46 UTC, node 3 was the recorded leader throughout 3,332 observations per member, with no leader changes. Occasional switch discards continued. Direct driver checks on January 1 UTC confirmed RX and TX PAUSE off on all three main links. Two cached Talos partner-mode records still dated from December 16.

Preserve the [per-port settings](../../network/unifi/README.md#control-plane-ethernet-flow-control) when editing profiles. Raising etcd election timeouts would leave the impaired peer path in place. Distinguish infrastructure reachability from DNS health in any follow-up on the probe alarms.

If the symptom recurs, prioritize restoring service. When time permits, record both directions of the switch's PAUSE and discard counters twice with timestamps, actual negotiation, carrier, host queue progress and latency between the two remaining voters. Save application timestamps before they expire. An ordinary packet capture can miss link-local control frames. The [driver investigation](realtek-pause-driver.md#what-would-distinguish-the-remaining-causes) describes the measurements needed to identify the trigger without provoking it on the production cluster.
