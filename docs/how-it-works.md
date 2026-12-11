# How LinkBond combines two connections

[Quick start](../README.md) · [Relay setup](relay-setup.md) · [Testing](testing.md)

## Local downloads

With `relay` empty, `linkbond connect` runs as your normal Mac user. It opens a local service on `127.0.0.1:49731`. To start a download, paste a direct HTTPS link into the dashboard or use the browser extension.

```mermaid
flowchart LR
    Site["HTTPS file server"] --> ETH["Ethernet"]
    Site --> USB["iPad USB hotspot"]
    ETH --> Client["LinkBond on Mac"]
    USB --> Client
    Client --> Browser["One browser download"]
```

1. Linkbond requests the first byte over Ethernet and the last over the iPad. Both must reach the same file. The server must return HTTP 206 with the requested byte positions, the total file size and a reliable version identifier.
2. Both links choose random positions from the unclaimed byte ranges. Some requests can reach anywhere in the file. Others stay closer to the next byte the browser needs. Ethernet gets first priority and regularly fills the earliest gap. As the buffer fills, LinkBond prioritizes nearby gaps so the browser can keep writing. The dashboard shows how many requests are in flight on each link.
3. LinkBond checks the URL, version and byte positions before counting data in parts of up to 2 MiB. For files of 48 MiB or larger, a request can cover up to 16 parts (32 MiB). Grouping parts reduces the time spent waiting for the server to start each response.
4. The initial range request has 12 seconds to complete its first part. Completing a part resets a 30-second timer. If a timeout or network read failure occurs, LinkBond can retry the range once on the other link, starting after the last complete part. A changed file or unsuccessful retry interrupts the download.

The browser receives ranges in file order as LinkBond verifies and assembles them. Each active download can hold up to 384 MiB of file data in memory. If an earlier range is late, LinkBond can move completed ranges into up to 1 GiB of private temporary disk space per file. That frees the connections to fetch more data. LinkBond removes the temporary filename before writing any data. Closing the download or stopping LinkBond releases the space. If it can't allocate more space, LinkBond waits for the earlier range.

For files of at least 512 MiB, LinkBond assigns up to eight requests to Ethernet and measures its rate for three seconds before adding iPad requests. If the rate drops sufficiently below the baseline over two successive measurement windows, LinkBond cuts the iPad limit to one. If the slowdown persists, it lets those requests finish, measures Ethernet again and retries using both links. Throughput depends on both links and the file server. New requests shrink to at most 8 MiB when 128 MiB or less remains unassigned.

Smaller files start on both links. For all files, LinkBond estimates how quickly each request finishes, including the wait for the server. That determines how many iPad requests to run, up to three, and whether to shorten them. When selecting devices manually with `--via`, put Ethernet first and the iPad second.

The version identifier is a strong ETag. When the server omits ETag, LinkBond accepts a Last-Modified time at least a minute before the server’s Date. That margin allows for differences between server clocks. [HTTP validators](https://www.rfc-editor.org/rfc/rfc9110.html#section-8.8.2.2)

### Progress and data usage

The local page tracks downloads started there or through the extension. Up to four files download at once. Additional requests wait for a slot. Each file shows its progress and estimated time remaining. The dashboard reports combined speed, data received and each link’s percentage for individual files and the whole session.

![Dark-mode LinkBond dashboard showing a selected per-file speed sample and the details of a completed part](screenshots/download-detail.png)

The example shows the speed chart and file map for one transfer.

LinkBond counts a part after verifying it. A link’s percentage is its share of the verified bytes. Completed parts still count if the file fails or you cancel it. Range checks, discarded partial reads and protocol overhead can increase the mobile data billed by your carrier.

Read the piece map left to right, then down. Each position corresponds to a byte offset even if pieces arrive in a different order. Blue means Ethernet, orange means iPad USB and gray means waiting. Stripes indicate an outstanding request. Solid colors show completed parts. A retry can change the color of the unfinished portion. Hover or use the arrow keys to inspect a byte range. Up to 8,192 parts (16 GiB) appear individually. Larger maps show 8,192 evenly spaced samples and carry a sample label. Counts and percentages always cover the entire file.

The **Speed** chart plots Ethernet, iPad USB and their sum in Mbit/s. Choose a filename to see one transfer. **All downloads** adds simultaneous transfers and counts overlapping seconds once. The active clock pauses between downloads and excludes the initial file checks and time spent in the queue. When idle, the headline speeds show session averages. Each finished file shows its own average.

LinkBond records a speed sample every second starting at three seconds, plus a final sample at completion. Each sample averages up to three seconds of verified data. A file that finishes in under three seconds has one sample and identical low and peak values. The combined peak is the highest sum measured at a single time. The two links can peak at different times.

The service records samples even when the page is closed. It keeps up to 512 points per chart, preserving lows and peaks as it reduces older samples. Filenames, counters and charts for active downloads and up to 20 recent transfers stay in memory. **Cancel** stops one download. **Clear finished** removes recent entries and their charts while retaining the session totals and chart. **Ctrl-C** in Terminal stops all downloads and clears this state.

### Scope and privacy

The file server sees HTTPS requests from both connections. The extension sends the selected link to the local service, which fetches it without browser cookies. A signed URL can work if the server accepts it repeatedly from both addresses. The browser receives a one-use local download link. Unclaimed links expire after 90 seconds. If all transfer slots are full, LinkBond extends that window.

The service listens on IPv4 loopback and accepts public HTTPS file URLs. The extension reads eligible links on permitted HTTPS sites and sends a link to the loopback service when you start a download. If preparation fails, the extension opens the original link. Browsing, speed tests outside LinkBond, uploads and other apps use ordinary routes.

## Optional system-wide tunnel

With a relay address and administrator access, `connect` creates a Mac virtual network interface. Websites reached through the tunnel see the Linux relay’s public address.

```mermaid
flowchart LR
    Mac["Mac apps"] <--> Client["Mac tunnel (utun)"]
    Client <--> ETH["Ethernet + home broadband"]
    Client <--> USB["iPad USB hotspot"]
    ETH <--> Relay["Linux relay (linkbond0)"]
    USB <--> Relay
    Relay <--> Site["Website or service"]
```

### Why the relay sits off-site

A website sends the reply to the address that opened the connection. The relay receives that reply and divides its packets between two encrypted connections back to your Mac. For uploads, the Mac divides the packets and the relay puts them back in order.

A relay behind your home router would still fetch the entire download over your home broadband line. An off-site relay needs enough capacity to receive the full download from the website and send it to the Mac at the same time.

### Which traffic uses the tunnel

The Mac binds one IPv4 TCP socket to each physical interface using `IP_BOUND_IF`. Both dial the relay, by default on port 7443. After authentication, `connect` creates a virtual interface with a 1,400-byte MTU.

| Traffic | Route |
| --- | --- |
| IPv4 | Two routes, `0.0.0.0/1` and `128.0.0.0/1`, take precedence over the default route. |
| IPv6 | Uses the usual network by default. Setting `relay_ipv6` to `true` on the server or starting it with `--ipv6` routes `2000::/3` through the bond. |
| Local networks, VPNs and DNS | More specific routes take precedence. Apps bound to a particular interface and queries to a local DNS server can bypass the tunnel. |

Linux forwards packets from `10.203.47.2` or `fd47:203:47::2` and translates their source address on the relay’s internet interface. Connection tracking directs replies back to the Mac. The relay blocks forwarding to private IPv4 networks. [Linux TUN](https://docs.kernel.org/networking/tuntap.html) · [nftables address translation](https://wiki.nftables.org/wiki-nftables/index.php/Performing_Network_Address_Translation_%28NAT%29)

### Authentication and packet order

On each link, both ends authenticate with TLS 1.3. Each key file contains an Ed25519 private key, its certificate and the exact peer certificate to trust. Certificates expire after five years. Tunnel encryption ends at the relay, where destination addresses and unencrypted application data are visible. HTTPS still protects the connection to the website. [TLS 1.3](https://www.rfc-editor.org/rfc/rfc8446)

The client sends the protocol version, a random 16-byte session ID, the test size and a path index on each link. The relay pairs matching requests with different indexes and reports each source IPv4 address to the Mac.

Each direction has its own sequence starting at zero. The sender alternates paths while both queues have room and uses the available path when one queue fills. Each packet travels whole inside a TLS stream with a 10-byte header.

| Bytes | Contents |
| --- | --- |
| 0–7 | Unsigned 64-bit sequence number shared across both paths, big-endian |
| 8–9 | Unsigned 16-bit payload length, big-endian |
| 10 onward | Up to 1,400 bytes of IP packet or test data |

A zero-length frame is a heartbeat and consumes no sequence number. If Ethernet delivers packet 2 before the USB hotspot delivers packet 1, the receiver holds packet 2 until it can deliver both in order.

### Tunnel speed and interruptions

Two 500 Mbit/s links give a theoretical ceiling of 1 Gbit/s. Actual throughput depends on sustained rates, USB speed, relay capacity, the destination and protocol overhead. A lost packet forces the outer TCP connection to retransmit. Because all traffic in one direction shares a sequence, that wait can stall unrelated apps too. On an unstable link, bonding can reduce throughput.

`test` downloads synthetic data through both encrypted paths. `connect` also exercises the virtual interfaces, forwarding and the destination. The Mac reports per-link and combined payload rates every two seconds. The iPad’s share counts toward mobile data usage.

Press **Ctrl-C** on the Mac to disconnect. A failed link or an I/O stall of roughly eight seconds also ends the session. Closing the tunnel removes its routes and the relay cleans up its firewall table. Ordinary routing resumes and active transfers may need to restart. The relay accepts one session at a time and listens again after disconnect. Restore both links and rerun `connect` to reconnect.

## Source map

LinkBond looks for `linkbond.json` beside the executable. If you launch it through a symlink, it uses the target directory. Command-line flags override the file’s settings.

| Responsibility | Source |
| --- | --- |
| Commands and shutdown signals | [main.go](../src/main.go), [cli_darwin.go](../src/cli_darwin.go), [cli_linux.go](../src/cli_linux.go) |
| Configuration file | [config.go](../src/config.go) |
| Local dashboard and download service | [download.html](../src/download.html), [browser_darwin.go](../src/browser_darwin.go) |
| Download progress, session totals and charts | [progress_darwin.go](../src/progress_darwin.go), [speed_darwin.go](../src/speed_darwin.go) |
| Browser link handling | [links.js](../extension/links.js), [background.js](../extension/background.js) |
| Parallel downloads, range selection and HTTP checks | [download_darwin.go](../src/download_darwin.go), [layout_darwin.go](../src/layout_darwin.go), [ranges_darwin.go](../src/ranges_darwin.go) |
| Interface selection, socket binding and Mac routes | [mac_darwin.go](../src/mac_darwin.go) |
| Certificates, authentication and path pairing | [keys.go](../src/keys.go), [session.go](../src/session.go) |
| Packet framing, scheduling, ordering and rate reporting | [bond.go](../src/bond.go) |
| Linux tunnel, forwarding rules and address translation | [relay_linux.go](../src/relay_linux.go) |
