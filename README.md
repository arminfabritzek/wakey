# wakey

Wake a GPU machine on demand, and let it power itself off when it is not
needed.

A GPU machine running [Ollama](https://ollama.com) draws a lot of power while
it sits idle. With wakey it can stay powered off:

1. **`proxy/`** runs in a container on an always-on host (for example a NAS).
   It accepts TCP connections on behalf of the GPU machine. If the GPU machine
   does not answer, it wakes it with Wake-on-LAN, holds the connection until
   the service accepts connections, and then forwards the bytes.
2. **`idle-shutdown/`** runs on the GPU machine. Every 5 minutes a systemd
   timer checks whether the machine is *really* idle (nobody logged in, no
   model loaded, GPU and CPU idle). After 30 minutes of
   uninterrupted idleness, it powers the machine off (or suspends it).

Design goal: minimal and auditable. The proxy is a few hundred lines of Go
with no dependencies outside the standard library. There is no web UI and no
management API, each container runs exactly one forward, and configuration
comes only from environment variables. The idle check is a single bash script
that parses its config file as data and never executes it.

## Architecture

```mermaid
flowchart LR
    client["Client<br/>(Open WebUI, IDE, CLI)"]

    subgraph nas["Always-on host (NAS)"]
        proxy["wakey proxy<br/>container, network_mode: host"]
    end

    subgraph gpu["GPU machine (Ubuntu 22.04)"]
        ollama["Ollama :11434"]
        timer["wod-idle.timer<br/>every 5 min"]
        check["wod-idle-check"]
        timer --> check
        check -. "idle for 30 min" .-> off(["systemctl poweroff"])
    end

    client -- "TCP" --> proxy
    proxy -- "1 · magic packet (UDP broadcast)" --> gpu
    proxy -- "2 · TCP probe every 1s" --> ollama
    proxy -- "3 · forward bytes" --> ollama
```

```mermaid
sequenceDiagram
    participant C as Client
    participant P as wakey proxy
    participant G as GPU machine
    C->>P: TCP connect
    P->>G: TCP dial (1s timeout)
    alt target is up
        G-->>P: accepted
    else target is down
        P->>G: magic packet (resent every WOL_RESEND)
        loop every PROBE_INTERVAL until WAKE_TIMEOUT
            P->>G: TCP probe
        end
        G-->>P: accepted
    end
    C->>P: request bytes
    P->>G: request bytes
    G-->>P: streamed response
    P-->>C: streamed response
```

### Proxy behaviour

- Each accepted connection first tries a TCP dial to `TARGET_ADDR` (1 s
  timeout). If that succeeds, bytes are forwarded at once.
- If it fails, the proxy sends a magic packet, resends it every `WOL_RESEND`,
  probes every `PROBE_INTERVAL`, and holds the client connection until the
  target accepts or `WAKE_TIMEOUT` expires. While waiting it never reads from
  the client.
- **Concurrent connections share one wake cycle.** Ten clients arriving
  during a boot cause one stream of magic packets, not ten. Once a cycle
  ends, whether it succeeded or timed out, the next connection that finds
  the target down starts a new one.
- Forwarding copies bytes in both directions and handles half-close: when one
  side finishes sending, only the write half of the other side is closed.
  There is **no idle timeout**, because LLM responses can stream for minutes.
  TCP keep-alive (on by default) detects dead peers.
- On timeout the client connection is closed and the event is logged.
- Logs contain **metadata only**: time, client address, wake duration, bytes
  in each direction and connection duration. Payload is never inspected or
  logged.
- `SIGTERM` stops the listener, drops clients that are still waiting for a
  wake, gives open connections 5 s to finish and then closes them.
- `wakey-proxy -healthcheck` exits 0 if `LISTEN_ADDR` is bound. It checks this
  by trying to bind the address itself, not by connecting, so a Docker health
  check never wakes the GPU machine.

### When does the GPU machine count as idle?

Only if **all** of these hold at a check:

| Check | Idle when |
|---|---|
| Ollama | `GET $OLLAMA_URL/api/ps` reports no loaded models |
| Logins | systemd-logind (`loginctl`) knows no logged-in user session, neither desktop nor SSH |
| Connections | no established inbound TCP connection on `KEEPAWAKE_PORTS` (default `22 4000`: SSH, NoMachine) |
| GPU | every GPU's utilisation is below `GPU_UTIL_MAX` % and `nvidia-smi` lists no compute processes |
| CPU | the average load since the previous check is below `CPU_BUSY_MAX` % of one core (default `50`, i.e. half a core) |
| Override | the flag file `/etc/wakey/stay-awake` does not exist |
| Uptime | the machine has been up for at least `MIN_UPTIME_MIN` minutes |

**Logins.** A desktop session counts until you log out, also when it is
locked, has no program open, or was opened through NoMachine and the
NoMachine window has been closed. So a desktop you forget to log out of
keeps the machine on. These do *not* count: the login screen (gdm greeter),
cron and background sessions, sessions that are closing (logged out, but
some processes still run), and the helper session NoMachine opens for each
connection (the connection itself is covered by `KEEPAWAKE_PORTS`).

**CPU.** This catches jobs that run without a connection, for example
started with `nohup` or in a detached `tmux`. The load is averaged over the
whole time between two checks and given in percent of *one* core, as in
`top`: a single busy process is about 100, on any machine. On the reference
machine (32 threads), desktop, NoMachine connection and system services
together used about 17 %. Every idle check logs the measured load, so you can
adjust `CPU_BUSY_MAX`. A job that mostly waits (network, disk, `sleep`) can
stay below the limit; use `wod-stay-awake on` for those. The first check
after boot or installation has nothing to compare with and counts as not
idle.

The number of consecutive idle checks is kept in `/run/wakey/idle-count`
(tmpfs, cleared on boot). **Any non-idle check resets it.** A check that
cannot be evaluated counts as *not idle* and the reason is logged. That
includes Ollama being unreachable, `nvidia-smi` missing or failing, and
unexpected output. After `IDLE_CHECKS` consecutive idle checks, `ACTION`
runs, but only if `DRY_RUN=0` is set explicitly. The default is `DRY_RUN=1`,
which only logs what would happen. All checks run every time, and the log
names every reason for staying awake:

```text
not idle: logged-in session: 4 (user alice, gdm-password, x11, active)
not idle: CPU load 512% of one core since the previous check is not below CPU_BUSY_MAX=50%
```

## Security model and its limits

**Run wakey on a trusted LAN only. Never expose it to the internet.**

- **Plain TCP, no authentication, no encryption.** The proxy forwards bytes
  as-is. Anyone who can reach `LISTEN_ADDR` can use the Ollama API, which has
  no authentication of its own, and can wake the GPU machine. Do not
  port-forward it from your router. For remote access, use a VPN into your
  LAN.
- **`ALLOW_CIDRS` is a filter, not authentication.** It drops connections from
  other source addresses before anything else happens: no wake and no dial
  to the target. On a LAN, source addresses can be spoofed by anyone who can
  manipulate ARP. Use it to reduce exposure, not as an access-control
  boundary.
- **Bind to one interface.** `LISTEN_ADDR` is required and has no default.
  Use the host's LAN IP. `0.0.0.0` is accepted but logs a warning.
- **`network_mode: host`** is required so the broadcast reaches the LAN. The
  container shares the host's network stack. To limit the impact, the image is
  distroless (no shell), runs as an unprivileged user, works with a read-only
  root filesystem, and the example drops all capabilities and sets
  `no-new-privileges`.
- **Wake-on-LAN is unauthenticated by design.** Anyone on the LAN segment can
  wake the machine with or without wakey. wakey does not make this worse.
- **Availability is not protected.** Anyone allowed to connect can keep the
  GPU machine awake by connecting regularly. There is no connection limit, so
  a flood from an allowed address costs memory and file descriptors on the
  proxy host (the example sets `pids_limit` and `mem_limit`).
- **idle-shutdown runs as root**, because it powers off the machine. Its config
  file is root-owned and parsed as `KEY=VALUE` data (never `source`d). The
  systemd unit adds `NoNewPrivileges`, `ProtectSystem=full`,
  `ProtectHome=read-only` and `PrivateTmp`.
- **Supply chain.** The proxy has no third-party Go modules. Base images are
  pinned by digest and GitHub Actions by commit SHA. Release images carry
  SLSA provenance and an SBOM.

## Setup

### 0. Prerequisites on the GPU machine

1. Enable Wake-on-LAN in the BIOS/UEFI ("Wake on PCI-E", "Power on by LAN" or
   similar).
2. Enable it on the network interface and make it persistent, for example with
   netplan (`/etc/netplan/*.yaml`):

   ```yaml
   network:
     ethernets:
       enp5s0:            # your interface
         wakeonlan: true
   ```

   Then run `sudo netplan apply` and check with
   `sudo ethtool enp5s0 | grep Wake-on`, which should show `g`.
3. Make Ollama listen on the LAN, for example with
   `sudo systemctl edit ollama`:

   ```ini
   [Service]
   Environment="OLLAMA_HOST=192.0.2.20:11434"
   ```

   Optionally, allow only the proxy host to connect, so that every client
   goes through wakey: `sudo ufw allow from 192.0.2.10 to any port 11434 proto tcp`.

### 1. Proxy (on the always-on host)

```sh
mkdir wakey && cd wakey
# copy examples/docker-compose.yml and examples/.env.example from this repo
cp .env.example .env
$EDITOR .env          # your addresses and MAC
docker compose up -d
docker compose logs -f
```

The image `ghcr.io/arminfabritzek/wakey` exists only after the first release
tag. Until then, or if you prefer to build from source, replace the `image:`
line in `docker-compose.yml` with `build: ../proxy` (path to this repo's
`proxy/` directory). While the repository is private, the package is private
too; pulling it requires `docker login ghcr.io` with a token that has
`read:packages`.

Then point your clients at `LISTEN_ADDR` instead of the GPU machine.
Each container runs one forward; copy the service block (with its own env
file) for another port.

| Variable | Required | Default | Meaning |
|---|---|---|---|
| `LISTEN_ADDR` | yes | none | `ip:port` to listen on. Literal IP; there is no default of `0.0.0.0`. |
| `TARGET_ADDR` | yes | none | `ip:port` of the service on the GPU machine |
| `TARGET_MAC` | yes | none | MAC address to wake |
| `WOL_BROADCAST` | yes | none | directed broadcast `ip:port`, e.g. `192.0.2.255:9` |
| `WAKE_TIMEOUT` | no | `120s` | maximum wait for the target |
| `WOL_RESEND` | no | `10s` | resend interval for the magic packet while waiting |
| `PROBE_INTERVAL` | no | `1s` | how often to probe the target while waiting |
| `ALLOW_CIDRS` | no | (all) | comma-separated CIDRs or IPs; others are closed immediately and never wake |

Durations use Go syntax (`500ms`, `10s`, `2m`). Invalid configuration stops
the container with a message that lists every problem.

**Clients must tolerate the wait.** During a cold boot the client is connected
but receives nothing until the GPU machine is up (often 30 to 90 s). Set the
client's timeouts above `WAKE_TIMEOUT`.

### 2. idle-shutdown (on the GPU machine)

```sh
git clone https://github.com/arminfabritzek/wakey && cd wakey/idle-shutdown
sudo ./install.sh
```

`install.sh` is idempotent and prints each step. It installs:

| File | Purpose |
|---|---|
| `/usr/local/bin/wod-idle-check` | the idle check (run by the timer) |
| `/usr/local/bin/wod-stay-awake` | `on` / `off` / `status` for the override flag |
| `/etc/wakey/idle.conf` | configuration (never overwritten on reinstall) |
| `/etc/systemd/system/wod-idle.service` | oneshot unit running the check |
| `/etc/systemd/system/wod-idle.timer` | every 5 minutes, first run 5 min after boot |

It starts in **dry-run mode**. Watch it for a while:

```sh
journalctl -u wod-idle.service -f
# idle (1/6), CPU load 3% of one core
# DRY_RUN: idle for 6 consecutive checks, would run 'systemctl poweroff' ...
```

When the decisions look right, set `DRY_RUN=0` in `/etc/wakey/idle.conf`. The
next check picks it up; no restart is needed. A setting that is missing from
an existing `idle.conf` uses its default. Settings in `idle.conf`:

| Key | Default | Meaning |
|---|---|---|
| `IDLE_CHECKS` | `6` | consecutive idle checks before acting (6 × 5 min = 30 min) |
| `MIN_UPTIME_MIN` | `10` | never act sooner than this after boot |
| `KEEPAWAKE_PORTS` | `"22 4000"` | established inbound TCP connections on these ports keep the machine awake |
| `OLLAMA_URL` | `http://127.0.0.1:11434` | where to ask `/api/ps` |
| `GPU_UTIL_MAX` | `5` | each GPU must be below this utilisation (%) |
| `CPU_BUSY_MAX` | `50` | average CPU load since the previous check must be below this, in percent of one core (100 = one core fully busy) |
| `ACTION` | `poweroff` | `poweroff` or `suspend` |
| `DRY_RUN` | `1` | anything other than exactly `0` only logs |

Keep the machine on for a while, regardless of idleness:

```sh
sudo wod-stay-awake on      # e.g. before a job that mostly waits for the network
wod-stay-awake status
sudo wod-stay-awake off
```

## Testing

```sh
# proxy: vet and tests (with the race detector)
cd proxy && go vet ./... && go test -race ./...

# idle-shutdown: shellcheck and script tests (plain bash, mocked commands)
shellcheck -x idle-shutdown/wod-idle-check idle-shutdown/wod-stay-awake \
  idle-shutdown/install.sh idle-shutdown/uninstall.sh \
  idle-shutdown/tests/run-tests.sh idle-shutdown/tests/mocks/*
bash idle-shutdown/tests/run-tests.sh
```

The proxy tests run against loopback listeners with a fake Wake-on-LAN sender.
No packet ever leaves the machine. They cover: target already up; target down
then up; magic-packet resend; timeout; a new cycle after a timeout; 20
concurrent connections sharing one wake cycle; half-close in both directions;
`ALLOW_CIDRS` (rejected clients neither wake nor reach the target); graceful
shutdown; and a health check that never triggers a wake.

The script tests replace `curl`, `loginctl`, `nvidia-smi`, `ss` and `systemctl`
with mocks.
They run with a `PATH` that contains only the mocks and a few coreutils, so
the real `systemctl` cannot be reached.

CI (`.github/workflows/ci.yml`) runs all of this on every push. It also checks
that only documentation addresses appear in the repo, validates the compose
example, and builds the image for amd64 and arm64.

### Manual end-to-end test on one computer (loopback only)

```sh
# terminal 1: proxy; the "GPU machine" is 127.0.0.1:18080, which is still down
cd proxy
LISTEN_ADDR=127.0.0.1:18081 TARGET_ADDR=127.0.0.1:18080 \
TARGET_MAC=00:00:5E:00:53:01 WOL_BROADCAST=127.0.0.1:9 WAKE_TIMEOUT=60s \
go run .

# terminal 2: a client; it waits because the target is down
curl -v http://127.0.0.1:18081/

# terminal 3, within 60 s: "boot" the target; the curl in terminal 2 completes
python3 -m http.server 18080 --bind 127.0.0.1
```

## Rollback

**Proxy:** `docker compose down` on the always-on host and point the clients
back at the GPU machine's address. To return to an earlier release, change the
image tag in `docker-compose.yml` (pin versions or digests rather than
`latest`) and run `docker compose up -d`.

**idle-shutdown**, from quickest to most complete:

```sh
sudo wod-stay-awake on                                 # pause immediately
sudo sed -i 's/^DRY_RUN=.*/DRY_RUN=1/' /etc/wakey/idle.conf   # back to log-only
sudo ./uninstall.sh                                    # remove units and scripts, keep /etc/wakey
sudo ./uninstall.sh --purge                            # also remove /etc/wakey
```

`uninstall.sh` is idempotent and prints what it removes. Wake-on-LAN settings
on the GPU machine are left untouched.

## Releases

Pushing a tag `v*` runs `.github/workflows/release.yml`. It runs CI, builds
`linux/amd64` and `linux/arm64` images with buildx, pushes them to
`ghcr.io/arminfabritzek/wakey` (tags `X.Y.Z`, `X.Y`, `latest`), and attaches
SLSA build provenance and an SBOM. When the repository is public, it also
creates a GitHub artifact attestation (`gh attestation verify`). GitHub offers
those for private repositories only on Enterprise Cloud.

## License

MIT, see [LICENSE](LICENSE).
