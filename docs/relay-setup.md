# Set up a Linux relay

[Quick start](../README.md) · [Testing](testing.md#relay-tests) · [How it works](how-it-works.md#optional-system-wide-tunnel)

A relay lets other Mac apps use both links through a single public exit address. These steps use a dedicated Ubuntu 24.04 VM outside your home network. Choose a server with a public IPv4 address, SSH access, `sudo`, and `/dev/net/tun`. Use a host you trust, since the tunnel terminates there. Check its network capacity and transfer allowance. A download enters the relay once and leaves it once. The part delivered to the iPad also uses cellular data.

## 1. Build the relay and create credentials

On the Mac, build LinkBond as described in the [quick start](../README.md#quick-start-on-macos). Run these commands from the checkout root. Replace the documentation address and SSH username with the relay's details. On the first SSH connection, compare the host fingerprint with the one from your server console.

```sh
relay=203.0.113.10
vm="ubuntu@$relay"
ssh "$vm" uname -m
./linkbond keygen
```

Set `arch` to `amd64` for `x86_64` or `arm64` for `aarch64`. Keep `client.key` on your Mac. Copy `relay.key` to the server over SSH. LinkBond refuses to overwrite an existing key bundle, so reuse your matching pair if you already created one.

```sh
arch=amd64
mkdir -p relay
(cd src && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o "../relay/linkbond-linux-$arch" .)
ssh "$vm" 'install -d -m 700 ~/.linkbond'
scp "relay/linkbond-linux-$arch" "$vm:.linkbond/linkbond"
scp ~/.linkbond/relay.key "$vm:.linkbond/relay.key"
ssh "$vm"
```

The relay can use its built-in settings. For custom settings, place a separate `linkbond.json` beside each executable or use flags. A custom relay port must match on the client and server and be allowed by the firewall. [Configuration](../README.md#configuration)

## 2. Prepare forwarding and the firewall

Run these commands in the relay's SSH session. Keep the existing SSH firewall rule. Allow inbound TCP 7443 from both uplinks in the hosting provider's firewall. Restrict source addresses when practical. Mobile public IP addresses can change. Allow outbound traffic for the destinations you intend to use.

```sh
sudo apt update
sudo apt install iproute2 nftables tmux
ls -l /dev/net/tun
tmux new -s linkbond
```

Inside tmux, save the current IPv4 forwarding setting for cleanup, then enable forwarding. The route lookup prints the relay's internet-facing interface after `dev`. Use that value for `wan` in the next block.

```sh
cd ~/.linkbond
chmod 700 linkbond
chmod 600 relay.key
old4=$(sysctl -n net.ipv4.ip_forward)
sudo sysctl -w net.ipv4.ip_forward=1
ip -4 route get 1.1.1.1
```

LinkBond creates its own temporary nftables table with forwarding and address translation rules after both paths authenticate. If a separate host firewall is active, it also needs to allow the relay listener and forwarding. For UFW, the following rules allow the listener and forwarding from the tunnel's IPv4 client address. Replace `ens3` below with the interface from the route lookup, and keep source restrictions in your provider firewall. [UFW manual](https://manpages.ubuntu.com/manpages/noble/man8/ufw.8.html)

```sh
wan=ens3
sudo ufw allow 7443/tcp
sudo ufw route allow in on linkbond0 out on "$wan" from 10.203.47.2
```

### Optional IPv6

By default, the Mac uses its ordinary route for IPv6. To tunnel global IPv6 traffic, check that the server has working public IPv6 with `ip -6 route get 2606:4700:4700::1111`. Set `wan6` to the interface reported after `dev`. If the uplink learns its route through router advertisements, set `accept_ra` to `2` before enabling forwarding so the route can renew. [Linux IP settings](https://docs.kernel.org/networking/ip-sysctl.html)

```sh
wan6=ens3
old6=$(sysctl -n net.ipv6.conf.all.forwarding)
oldra=$(sysctl -n "net.ipv6.conf.$wan6.accept_ra")
# Run this line when the uplink uses router advertisements.
sudo sysctl -w "net.ipv6.conf.$wan6.accept_ra=2"
sudo sysctl -w net.ipv6.conf.all.forwarding=1
```

If UFW manages IPv6, also allow forwarding to global IPv6 destinations.

```sh
sudo ufw route allow in on linkbond0 out on "$wan6" from fd47:203:47::2 to 2000::/3
```

## 3. Start the relay and connect

In the relay's tmux shell, start the listener. For global IPv6, append `--ipv6` or set `relay_ipv6` in the server's configuration.

```sh
sudo ./linkbond relay
```

Press **Ctrl-B**, then **D** to detach. Type `exit` to return to the Mac. Stop the local download service if it is running. Check both uplinks before changing any Mac routes.

```sh
./linkbond links
./linkbond test --relay "$relay" --mib 8
sudo ./linkbond connect --relay "$relay"
```

The test downloads 8 MiB from the relay and leaves Mac routes alone. After `Bond active`, check the route and the public exit address. The relay accepts one connected client session at a time. [Relay tests](testing.md#relay-tests)

## 4. Disconnect and clean up

Press **Ctrl-C** on the Mac. A normal disconnect removes the tunnel routes and the relay's temporary nftables table. To stop the listener, reattach to its tmux session and press **Ctrl-C**.

```sh
ssh -t "$vm" tmux attach -t linkbond
```

Restore forwarding from the same relay shell where you saved its values.

```sh
sudo sysctl -w "net.ipv4.ip_forward=$old4"
```

If you configured IPv6, restore its saved values too.

```sh
sudo sysctl -w "net.ipv6.conf.all.forwarding=$old6"
sudo sysctl -w "net.ipv6.conf.$wan6.accept_ra=$oldra"
```

When retiring the relay, remove its provider firewall rule. If you added UFW rules, find them with `sudo ufw status numbered` and remove them with `sudo ufw delete NUMBER`, starting from the highest matching number.

## Rotate credentials

Both bundles hold private keys and must be kept private with permissions `600`. The certificates expire after five years. On the Mac, generate a matching pair in a new private directory using `./linkbond keygen NEW_DIRECTORY`. Stop both processes, install the new `client.key` on the Mac, copy the new `relay.key` over SSH, then restart and run the two-link test. Both processes must use bundles from the same generation.
