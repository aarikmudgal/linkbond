# LinkBond

<img src="docs/assets/linkbond-logo.svg" alt="" width="96" height="96">

LinkBond downloads one file over Ethernet and an iPad USB Personal Hotspot at the same time. It combines the parts into one browser download and shows how much each connection contributed. Local downloads run on your Mac without administrator access or a relay.

An optional Linux relay carries traffic from other Mac apps over the same two connections and gives tunneled traffic one public exit address. [Relay setup](docs/relay-setup.md)

![LinkBond dashboard with per-link throughput, a speed chart, and an active download](docs/screenshots/downloads-dashboard.png)

The screenshots show the LinkBond dashboard with example transfers. [Download detail](docs/screenshots/download-detail.png)

## Quick start on macOS

1. Install Git and Go 1.24 or later. LinkBond uses the Go standard library. [Go installation](https://go.dev/doc/install)
2. Connect Ethernet and plug a cellular iPad into your Mac with a data-capable USB cable. Enable **Personal Hotspot** on the iPad and tap **Trust** if prompted. On your Mac, open **System Settings → Network → iPad USB → Details** and turn off **Disable Unless Needed** if that option appears. Both connections need an IPv4 address. [Apple USB setup](https://support.apple.com/en-my/guide/mac-help/mchl7594e36f/mac)
3. Clone and build the project in Terminal.

   ```sh
   git clone https://github.com/aarikmudgal/linkbond.git
   cd linkbond
   (cd src && go build -trimpath -o ../linkbond .)
   ./linkbond links
   ./linkbond connect --relay ""
   ```

4. Open the dashboard and paste a direct public HTTPS file link, then select **Download**. Allow downloads from the local service if your browser asks. LinkBond opens Safari automatically. To use Chrome, start LinkBond with `--open=false` and open [127.0.0.1:49731](http://127.0.0.1:49731/) in Chrome.
5. Keep Terminal open until the download finishes. Press **Ctrl-C** to stop LinkBond.

After building, you can also double-click **Start Linkbond.command** in Finder to start local downloads. Run `./linkbond connect --relay "" --open=false` to start the service without opening Safari.

If automatic detection misses a connection, run `./linkbond links` and pass the two interface names shown on your Mac to `--via`, separated by a comma. Put Ethernet first and USB second.

## Downloading files

- **Speed and data usage.** The dashboard shows verified bytes and throughput for each link and the combined transfer. Choose an individual file or **All downloads** in the **Speed** section. Point at the chart or focus it and use the arrow keys to inspect each sample.
- **File map.** Blue marks Ethernet and orange marks iPad USB. Solid pieces have arrived, striped pieces are in flight, and gray pieces are waiting. Hover over the map or use the arrow keys to inspect byte ranges.
- **Queue and history.** Up to four downloads run at once. Additional files wait for a slot. **Cancel** stops one transfer. **Clear finished** removes finished entries and their charts. Session totals and the aggregate chart stay available until LinkBond stops.

The file server must support HTTP byte ranges and present the same identifiable file version on both connections. It sees two source connections and may see two public IP addresses. LinkBond makes separate HTTPS requests without browser cookies, so login-protected files, browser challenges, and links tied to one IP can fail. The iPad's share uses cellular data. Browsing, uploads, and other apps use normal Mac routing in local mode. [How downloads work](docs/how-it-works.md#local-downloads)

## Optional browser extension

The [extension source](extension/) is shared by Chrome and Safari. On sites you allow, it can send ordinary same-tab clicks on archive links and links marked for download to LinkBond. For another direct HTTPS link, open its context menu and choose **Download with LinkBond**. If the extension cannot prepare a download, the browser opens the original link. New-tab links and scripted download buttons may skip automatic handling.

### Chrome

1. Start LinkBond with `./linkbond connect --relay "" --open=false`.
2. In Chrome 123 or later, open `chrome://extensions`, enable **Developer mode**, then choose **Load unpacked** and select this checkout's `extension` directory. [Chrome's unpacked extension guide](https://developer.chrome.com/docs/extensions/get-started/tutorial/hello-world#load-unpacked)
3. If you limit site access in Chrome, allow the HTTPS sites where you want automatic link handling. Reload tabs that were already open when you loaded the extension. [Chrome site access settings](https://support.google.com/chrome/answer/2664769)
4. Click an eligible link or use the link context menu. Open the [dashboard](http://127.0.0.1:49731/) in Chrome to track the transfer.

![LinkBond enabled in Chrome's Extensions page](docs/screenshots/chrome-extension.png)

### Safari

Use Xcode to build the containing macOS app and sign it with your own development team.

1. Install and launch Xcode. From the project root, convert the extension and follow the prompts to create an Xcode project. [Apple's Safari Web Extension packaging guide](https://developer.apple.com/documentation/safariservices/packaging-a-web-extension-for-safari)

   ```sh
   xcrun safari-web-extension-converter extension
   ```

2. Set signing for the generated app and extension, then build and run the app once to register the extension.
3. In **Safari → Settings → Extensions**, enable **LinkBond**. Allow access to the HTTPS sites where you want it to work and to `127.0.0.1`. Reload the page after changing permissions.
4. With LinkBond running, click a same-tab archive link or Control-click another direct HTTPS link and choose **Download with LinkBond**.

## Configuration

`connect`, `test`, and `relay` read [linkbond.json](linkbond.json) next to the executable. If you launch it through a symlink, LinkBond reads the settings beside the symlink's target. A missing file uses the defaults below. Flags override settings for a single run.

| Setting | Default | Purpose |
| --- | --- | --- |
| `relay` | `""` | Empty enables local downloads on the Mac. Set a relay IPv4 address, optionally followed by `:port`, for tunnel mode. |
| `port` | `7443` | Relay TCP port. |
| `via` | `""` | Auto-detect Ethernet and iPad USB. To override, enter two interface names separated by a comma. |
| `test_mib` | `128` | Total size of a relay test, from 1 to 4,096 MiB. |
| `relay_ipv6` | `false` | Enable global IPv6 tunneling on the relay. The Mac follows the relay's setting. |
| `client_key` | `"~/.linkbond/client.key"` | Mac TLS credential bundle. |
| `relay_key` | `"relay.key"` | Linux TLS credential bundle. |

Relative paths in the configuration resolve beside the executable. `~/` refers to the invoking user's home directory, including under `sudo`. A relative `--key` argument resolves from the working directory. Generate private relay credentials with `./linkbond keygen` as your normal user. [Relay setup and credential rotation](docs/relay-setup.md)

## Guides

| Guide | Covers |
| --- | --- |
| [Relay setup](docs/relay-setup.md) | Linux relay deployment, firewall, IPv6, credentials, and cleanup. |
| [How it works](docs/how-it-works.md) | Range scheduling, dashboard measurement, privacy, and tunnel routing. |
| [Testing and troubleshooting](docs/testing.md) | Build checks, manual tests, file integrity, and throughput measurement. |

## Contributing

Open an issue for a bug or proposed change. Include the platform, Go version, command, expected behavior, and relevant error text. Remove private addresses, device names, credential files, and signed URLs before sharing logs or screenshots. Bug fixes should include a reproduction and the checks you ran. [Development checks](docs/testing.md#build-and-check-the-source)

## License

[MIT](LICENSE)
