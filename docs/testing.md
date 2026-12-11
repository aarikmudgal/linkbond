# Testing and troubleshooting

[Quick start](../README.md) · [Relay setup](relay-setup.md) · [How it works](how-it-works.md)

## Build and check the source

Run these checks from the checkout root with Go 1.24 or later. Run them on macOS to include the tests for downloads, progress, and link scheduling. On Linux, the tests exercise shared transport code. The Go race detector needs a native C compiler. On macOS, install the Xcode Command Line Tools if needed.

```sh
(cd src && go test -race ./... && go vet ./...)
```

Compile the Mac client for the architecture on which you plan to run it and compile both Linux relay targets. Run from the checkout root.

```sh
(cd src && go build -trimpath -o ../linkbond .)
mkdir -p relay
(
  cd src
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o ../relay/linkbond-linux-amd64 .
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o ../relay/linkbond-linux-arm64 .
)
```

After changing browser code, reload or rebuild the extension in each browser and reload the test tab before checking link handling. Node.js can check JavaScript syntax without running the extension.

```sh
node --check extension/background.js
node --check extension/links.js
```

## Local downloads

1. Run `./linkbond links` and confirm that Ethernet and iPad USB each have an IPv4 address. Run `./linkbond connect --relay ""` as your normal user. For Chrome, append `--open=false` and open [127.0.0.1:49731](http://127.0.0.1:49731/) manually.
2. Paste a public direct HTTPS file link from a server that supports byte ranges. If the browser prompts for permission, allow downloads from the dashboard. Use a larger file when measuring sustained performance and account for the iPad's cellular data usage.
3. Check that the dashboard shows verified bytes on both links. For a file whose publisher provides SHA-256 checksums, compare the download with the published digest.

   ```sh
   shasum -a 256 "/path/to/downloaded/file"
   ```

4. Open an eligible link on a site the extension can access. Repeat using **Download with LinkBond** in the link context menu. Confirm that both transfers appear in the dashboard. Stop LinkBond and repeat once to check that the browser opens the original link.

### Dashboard behavior

- Start two downloads and switch `Speed` between each filename and **All downloads**. At a selected point the combined rate should equal the two link rates, allowing for rounding. A short transfer may have one sample.
- Reload the dashboard during a transfer. The earlier speed samples and piece map should remain visible. Inspect both by pointer or with the arrow keys after focusing the chart or map.
- Cancel one transfer and let the other finish. **Clear finished** should clear their entries. **All downloads** retains the session chart and verified byte totals until LinkBond stops.
- On a file of at least 512 MiB, look for a short Ethernet measurement at the start. Orange pieces can arrive after LinkBond adds the USB connection. A successfully finished file has a solid piece map.

### Compare throughput

Pause other downloads and use the same file and host for both runs. First start the transfer through LinkBond. Then stop LinkBond, confirm Ethernet is the Mac's route to the file server, and download the same file normally. Time both runs from start to completion and check the file size or digest. Repeat the pair if rates vary. The LinkBond chart shows verified payload speed and excludes initial file checks and time in the queue.

Look at per-link request counts during a dip. If many requests remain active on a slow link, the origin or its network path may be the bottleneck. A slow tail can also occur when only a few unassigned ranges remain.

## Relay tests

Run these tests after deploying the relay and stopping local download mode. Replace the documentation IPv4 address with your relay's address.

```sh
relay=203.0.113.10
./linkbond links
./linkbond test --relay "$relay" --mib 8
```

Confirm both interfaces authenticate and carry data. This tests the encrypted paths without creating a tunnel or changing Mac routes. Increase `--mib` for a longer measurement if your data plan allows it.

### Check forwarding

Start the tunnel and wait for `Bond active`.

```sh
sudo ./linkbond connect --relay "$relay"
```

From a second Mac terminal, check the selected interface and public exit address.

```sh
route -n get 9.9.9.9
curl -4fsS https://checkip.amazonaws.com/
```

Expect a `utun` interface and the relay's public outbound IPv4 address. Run the same `curl` command on the relay to compare. For a relay with IPv6 enabled, also check the global IPv6 route.

```sh
route -n get -inet6 2606:4700:4700::1111
```

### Measure one TCP download

Install `iperf3` on both hosts. With the tunnel active, bind a single-use server to the relay's tunnel address. If your firewall blocks it, allow TCP 5201 on `linkbond0` from `10.203.47.2` for this test.

```sh
iperf3 -s -1 -B 10.203.47.1
```

Run a ten-second reverse test from the Mac. At 1 Gbit/s this transfers about 1.25 GB.

```sh
iperf3 -c 10.203.47.1 -R -P 1 -t 10
```

Read the final receiver rate and confirm LinkBond reports traffic over both paths. This measures a single stream through the two virtual interfaces. [iperf3 options](https://software.es.net/iperf/invoking.html)

Press **Ctrl-C** on the Mac and repeat the route check to confirm that normal routing resumed. Remove the temporary test firewall rule if you added one.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| Ethernet or iPad USB is missing | Check the cable, Personal Hotspot, trust prompt, and the USB service's **Disable Unless Needed** setting. Run `./linkbond links` and use `--via` with Ethernet first if auto-detection misses a service. |
| The dashboard cannot open or says the session restarted | Confirm LinkBond is running and open the exact loopback address and port. If the port is in use, stop the other LinkBond process. Reload the page after restarting. |
| A file is rejected | Use a direct public HTTPS URL with byte ranges and a stable version identifier. Test that the server permits both connections. A normal browser download may work for a site that requires browser cookies or presents a browser challenge. |
| The browser never starts or has no completed file | Allow downloads from the loopback dashboard in the browser, then enter the original URL again. If the dashboard shows an interrupted transfer, check both network connections and retry. |
| The extension skips a link | Confirm the background service is running, site permissions are granted, and the tab has reloaded since installation. Try the context menu on the link or paste the URL into the dashboard to see the service's error. |
| Only the Ethernet rate shows at first | Files of at least 512 MiB start with an Ethernet baseline. LinkBond adds USB requests after measuring it and can reduce USB use when it slows the transfer. |
| The relay connection times out | Check that the listener is running and reachable on the configured TCP port from both uplinks. Check provider and host firewall rules and the relay terminal. |
| The relay rejects authentication | Confirm both hosts have the matching, unexpired key bundles, with permissions `600`. Check the executable's configuration directory or use `--key` to select the intended file. |
| The tunnel connects but sites fail | Check Linux IP forwarding, the uplink route, and host firewall rules. Compare the Mac's route with the relay's outbound route. More-specific VPN or local routes can take precedence. |
